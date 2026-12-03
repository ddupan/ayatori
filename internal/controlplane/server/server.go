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
	"strings"

	"github.com/ogen-go/ogen/ogenerrors"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

func New(resources *resource.Store, changes *broker.Broker, logger *slog.Logger) (http.Handler, error) {
	return api.NewServer(&handler{resources: resources, changes: changes, logger: logger})
}

type handler struct {
	resources *resource.Store
	changes   *broker.Broker
	logger    *slog.Logger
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
	status := http.StatusInternalServerError
	var invalid *resource.InvalidError
	switch {
	case errors.As(err, &invalid):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, resource.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, resource.ErrPreconditionFailed):
		status = http.StatusPreconditionFailed
	case errors.Is(err, resource.ErrAlreadyExists), errors.Is(err, resource.ErrProjectNotEmpty),
		errors.Is(err, resource.ErrDeleting), errors.Is(err, resource.ErrAddressInUse),
		errors.Is(err, resource.ErrPoolExhausted):
		status = http.StatusConflict
	case errors.Is(err, broker.ErrRevisionTooOld):
		status = http.StatusGone
	case errors.Is(err, errBadRevision), isDecodeError(err):
		status = http.StatusBadRequest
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

func (h *handler) ListProjects(ctx context.Context) (*api.ProjectList, error) {
	items, revision, err := h.resources.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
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
	items, revision, err := h.resources.ListLoadBalancers(ctx, string(params.Project))
	if err != nil {
		return nil, err
	}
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
// 结束，客户端以最后的事件 id 重连。
func (h *handler) WatchLoadBalancers(ctx context.Context, params api.WatchLoadBalancersParams) (*api.WatchLoadBalancersOK, error) {
	from, err := h.watchStart(ctx, params.LastEventID.Or(params.Revision.Value))
	if err != nil {
		return nil, err
	}
	sub, err := h.changes.Subscribe(ctx, resource.KindLoadBalancer, from)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, sub.Close)
	prefix := string(params.Project) + "/"
	return &api.WatchLoadBalancersOK{Events: func(ctx context.Context, s api.WatchLoadBalancersOKSender) error {
		for {
			event, err := sub.Next(ctx)
			if err != nil {
				return err
			}
			if !strings.HasPrefix(event.Key, prefix) {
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
