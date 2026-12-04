// Package server 是控制面的 HTTP API：实现 OpenAPI 契约（api/controlplane），在边界把请求翻译为
// 资源操作，把资源与变更翻译回契约。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/ogen-go/ogen/ogenerrors"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

type Options struct {
	Authenticator Authenticator
	Authorizer    Authorizer
	// Projection 给出授权引擎中已生效的 revision，角色绑定的 state 据此计算。
	Projection Projection
	// Admins 是始终拥有全部权限的主体（API 上的写法，如 group:ayatori-admins），由部署方声明，不经授权引擎，
	// 也不能经 API 撤销（ADR-0029「认证、授权与审计」）。
	Admins []string
	Logger *slog.Logger
}

func New(resources *resource.Store, changes *broker.Broker, options Options) (http.Handler, error) {
	if options.Authenticator == nil || options.Authorizer == nil || options.Projection == nil {
		return nil, errors.New("server: authenticator, authorizer and projection are required")
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	authorizer, err := newAuthorizer(options.Authorizer, resources, options.Admins, options.Logger)
	if err != nil {
		return nil, err
	}
	h := &handler{resources: resources, changes: changes, authorizer: authorizer, projection: options.Projection,
		logger: options.Logger}
	return api.NewServer(h, security{options.Authenticator}, api.WithMiddleware(authorizer.middleware))
}

// Projection 是授权事实的投射（projection.Projector）。
type Projection interface {
	// Projected 之前及当时提交的变更都已在授权引擎中生效。
	Projected() store.Revision
}

type handler struct {
	resources  *resource.Store
	changes    *broker.Broker
	authorizer *authorizer
	projection Projection
	logger     *slog.Logger
}

var errBadRevision = errors.New("revision is not one returned by this API")

// ifMatch 解析 If-Match；无法解析的值不可能与任何对象匹配。
func ifMatch(header api.OptString) (*store.Revision, error) {
	if !header.Set {
		return nil, nil
	}
	r, ok := parseRevision(header.Value)
	if !ok {
		return nil, resource.ErrPreconditionFailed
	}
	return &r, nil
}

func (h *handler) NewError(ctx context.Context, err error) *api.ProblemStatusCode {
	status := statusOf(err)
	var unauthenticated *ogenerrors.SecurityError
	switch {
	case status == http.StatusServiceUnavailable:
		h.logger.ErrorContext(ctx, "cannot verify bearer token", "error", err)
	case errors.As(err, &unauthenticated):
		h.logger.InfoContext(ctx, "authentication failed", "error", err)
	}
	detail := err.Error()
	if status == http.StatusInternalServerError {
		h.logger.ErrorContext(ctx, "request failed", "error", err)
		detail = "internal error"
	}
	return &api.ProblemStatusCode{StatusCode: status, Response: api.Problem{
		Title:  http.StatusText(status),
		Status: status,
		Detail: api.NewOptString(detail),
	}}
}

// statusOf 是错误对应的 HTTP 状态码。
func statusOf(err error) int {
	var invalid *resource.InvalidError
	var unauthenticated *ogenerrors.SecurityError
	switch {
	case errors.Is(err, authn.ErrIssuerUnavailable):
		return http.StatusServiceUnavailable
	case errors.As(err, &unauthenticated):
		return http.StatusUnauthorized
	case errors.Is(err, errForbidden):
		return http.StatusForbidden
	case errors.As(err, &invalid):
		return http.StatusUnprocessableEntity
	case errors.Is(err, resource.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, resource.ErrPreconditionFailed):
		return http.StatusPreconditionFailed
	case errors.Is(err, resource.ErrAlreadyExists), errors.Is(err, resource.ErrProjectNotEmpty),
		errors.Is(err, resource.ErrDeleting), errors.Is(err, resource.ErrAddressInUse),
		errors.Is(err, resource.ErrPoolExhausted):
		return http.StatusConflict
	case errors.Is(err, broker.ErrRevisionTooOld):
		return http.StatusGone
	case errors.Is(err, errBadRevision), errors.Is(err, errBadPageToken), isDecodeError(err):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func isDecodeError(err error) bool {
	var params *ogenerrors.DecodeParamsError
	var body *ogenerrors.DecodeRequestError
	return errors.As(err, &params) || errors.As(err, &body)
}

func (h *handler) CreateProject(ctx context.Context, req *api.CreateProject) (*api.Project, error) {
	p, err := h.resources.CreateProject(ctx, string(req.Name))
	if err != nil {
		return nil, err
	}
	out := toProject(p)
	return &out, nil
}

func (h *handler) GetProject(ctx context.Context, params api.GetProjectParams) (*api.Project, error) {
	p, err := h.resources.GetProject(ctx, string(params.Project))
	if err != nil {
		return nil, err
	}
	out := toProject(p)
	return &out, nil
}

// ListProjects 列出调用方能读取的项目；只有平台级权限才列出全部。
func (h *handler) ListProjects(ctx context.Context) (*api.ProjectList, error) {
	visible, err := h.authorizer.projects(ctx)
	if err != nil {
		return nil, err
	}
	items, revision, err := h.resources.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(p resource.Project) bool { return !visible.contains(p.Meta.Name) })
	return &api.ProjectList{Items: mapSlice(items, toProject), Revision: formatRevision(revision)}, nil
}

func (h *handler) DeleteProject(ctx context.Context, params api.DeleteProjectParams) error {
	precondition, err := ifMatch(params.IfMatch)
	if err != nil {
		return err
	}
	return h.resources.DeleteProject(ctx, string(params.Project), precondition)
}

func (h *handler) CreateBackend(ctx context.Context, req *api.CreateBackend, params api.CreateBackendParams) (*api.Backend, error) {
	b, err := h.resources.CreateBackend(ctx, string(params.Project), string(req.Name), fromBackendSpec(req.Spec))
	if err != nil {
		return nil, err
	}
	out := toBackend(b)
	return &out, nil
}

func (h *handler) GetBackend(ctx context.Context, params api.GetBackendParams) (*api.Backend, error) {
	b, err := h.resources.GetBackend(ctx, string(params.Project), string(params.Name))
	if err != nil {
		return nil, err
	}
	out := toBackend(b)
	return &out, nil
}

func (h *handler) ListBackends(ctx context.Context, params api.ListBackendsParams) (*api.BackendList, error) {
	items, revision, err := h.resources.ListBackends(ctx, string(params.Project))
	if err != nil {
		return nil, err
	}
	return &api.BackendList{Items: mapSlice(items, toBackend), Revision: formatRevision(revision)}, nil
}

func (h *handler) ReplaceBackend(ctx context.Context, req *api.ReplaceBackend, params api.ReplaceBackendParams) (*api.Backend, error) {
	precondition, err := ifMatch(params.IfMatch)
	if err != nil {
		return nil, err
	}
	b, err := h.resources.ReplaceBackend(ctx, string(params.Project), string(params.Name),
		fromBackendSpec(req.Spec), precondition)
	if err != nil {
		return nil, err
	}
	out := toBackend(b)
	return &out, nil
}

func (h *handler) DeleteBackend(ctx context.Context, params api.DeleteBackendParams) error {
	precondition, err := ifMatch(params.IfMatch)
	if err != nil {
		return err
	}
	return h.resources.DeleteBackend(ctx, string(params.Project), string(params.Name), precondition)
}

func (h *handler) CreateLoadBalancer(ctx context.Context, req *api.CreateLoadBalancer,
	params api.CreateLoadBalancerParams) (*api.LoadBalancer, error) {
	lb, err := h.resources.CreateLoadBalancer(ctx, string(params.Project), string(req.Name),
		fromLoadBalancerSpec(req.Spec))
	if err != nil {
		return nil, err
	}
	out := toLoadBalancer(lb)
	return &out, nil
}

func (h *handler) GetLoadBalancer(ctx context.Context, params api.GetLoadBalancerParams) (*api.LoadBalancer, error) {
	lb, err := h.resources.GetLoadBalancer(ctx, string(params.Project), string(params.Name))
	if err != nil {
		return nil, err
	}
	out := toLoadBalancer(lb)
	return &out, nil
}

func (h *handler) ListLoadBalancers(ctx context.Context, params api.ListLoadBalancersParams) (*api.LoadBalancerList, error) {
	visible, err := h.authorizer.visible(ctx, string(params.Project), canListLoadBalancers, loadBalancerType)
	if err != nil {
		return nil, err
	}
	items, revision, err := h.resources.ListLoadBalancers(ctx, string(params.Project))
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(lb resource.LoadBalancer) bool { return !visible.contains(lb.Meta.Name) })
	return &api.LoadBalancerList{Items: mapSlice(items, toLoadBalancer), Revision: formatRevision(revision)}, nil
}

func (h *handler) ReplaceLoadBalancer(ctx context.Context, req *api.ReplaceLoadBalancer,
	params api.ReplaceLoadBalancerParams) (*api.LoadBalancer, error) {
	precondition, err := ifMatch(params.IfMatch)
	if err != nil {
		return nil, err
	}
	lb, err := h.resources.ReplaceLoadBalancer(ctx, string(params.Project), string(params.Name),
		fromLoadBalancerSpec(req.Spec), precondition)
	if err != nil {
		return nil, err
	}
	out := toLoadBalancer(lb)
	return &out, nil
}

func (h *handler) DeleteLoadBalancer(ctx context.Context, params api.DeleteLoadBalancerParams) (*api.LoadBalancer, error) {
	precondition, err := ifMatch(params.IfMatch)
	if err != nil {
		return nil, err
	}
	lb, err := h.resources.DeleteLoadBalancer(ctx, string(params.Project), string(params.Name), precondition)
	if err != nil {
		return nil, err
	}
	out := toLoadBalancer(lb)
	return &out, nil
}

var eventTypes = map[store.EventType]api.LoadBalancerEventEvent{
	store.Added:    api.LoadBalancerEventEventADDED,
	store.Modified: api.LoadBalancerEventEventMODIFIED,
	store.Deleted:  api.LoadBalancerEventEventDELETED,
}

// WatchLoadBalancers 在返回前完成订阅，起点过期时以 410 拒绝；流在客户端断开或订阅结束（跟不上）时
// 结束，客户端以最后的事件 id 重连。授权与 list 相同，并对每个事件单独检查：撤销在流中途生效。
func (h *handler) WatchLoadBalancers(ctx context.Context, params api.WatchLoadBalancersParams) (*api.WatchLoadBalancersOK, error) {
	project := string(params.Project)
	visible, err := h.authorizer.visible(ctx, project, canListLoadBalancers, loadBalancerType)
	if err != nil {
		return nil, err
	}
	from, err := h.watchStart(ctx, params.LastEventID.Or(params.Revision.Value))
	if err != nil {
		return nil, err
	}
	sub, err := h.changes.Subscribe(ctx, from, resource.KindLoadBalancer)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, sub.Close)
	prefix := project + "/"
	return &api.WatchLoadBalancersOK{Events: func(ctx context.Context, s api.WatchLoadBalancersOKSender) error {
		for {
			event, err := sub.Next(ctx)
			if err != nil {
				return err
			}
			name, ok := strings.CutPrefix(event.Key, prefix)
			if !ok {
				continue
			}
			if send, err := visible.event(ctx, h.authorizer, project, name, event.Type); err != nil || !send {
				if err != nil {
					return err
				}
				continue
			}
			var lb resource.LoadBalancer
			if err := json.Unmarshal(event.Object, &lb); err != nil {
				return fmt.Errorf("decode change at revision %d: %w", event.Revision, err)
			}
			// HACK: 事件 id 只精确到 revision，从它重连会跳过同一 revision 中尚未送达的事件。现在每个写事务
			// 至多改一个 LoadBalancer，所以不会发生；出现批量写入时把 id 扩展为 revision 加事务内序号。
			if err := s.Send(ctx, api.LoadBalancerEvent{
				ID:    formatRevision(event.Revision),
				Event: eventTypes[event.Type],
				Data:  toLoadBalancer(lb),
			}); err != nil {
				return err
			}
		}
	}}, nil
}

// watchStart 解析起点；没有给出时从当前 revision 开始，只推送之后的变更。
func (h *handler) watchStart(ctx context.Context, token string) (store.Revision, error) {
	if token == "" {
		return h.resources.Revision(ctx)
	}
	r, ok := parseRevision(token)
	if !ok {
		return 0, errBadRevision
	}
	return r, nil
}
