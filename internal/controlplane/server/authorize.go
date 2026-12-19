package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/ogen-go/ogen/middleware"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/projection"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// Authenticator 验证 bearer token，返回调用方。
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (authn.Principal, error)
}

// Authorizer 是授权引擎（authz.Engine）。
type Authorizer interface {
	Check(ctx context.Context, p authn.Principal, relation, object string, structure []authz.Tuple) (bool, error)
	ListObjects(ctx context.Context, p authn.Principal, typ, relation string) ([]string, error)
}

var errForbidden = errors.New("permission denied")

// rule 是操作要求的权限：调用方在 scope 上有 relation。filtered 的操作按对象过滤结果，由 handler 授权。
// written 是写操作成功时的 HTTP 状态码（与契约一致，见单元测试），读操作为 0：写入与失败的写入都被审计。
type rule struct {
	// anonymous：契约中 security: []，不认证、不授权、不审计。
	anonymous bool
	relation  string
	scope     func(middleware.Parameters) (resource.Scope, error)
	filtered  bool
	// hostAgent：调用方的 SPIFFE ID 必须是路径中主机的 agent 应有的 ID（HostAgents），不经授权引擎，管理员也不例外。
	hostAgent bool
	written   int
}

const (
	canGet                       = "can_get"
	canDelete                    = "can_delete"
	canListLoadBalancers         = "can_list_loadbalancers"
	canReadLoadBalancerBackends  = "can_read_loadbalancerbackends"
	canWriteLoadBalancerBackends = "can_write_loadbalancerbackends"
	canManageRoleBindings        = "can_manage_role_bindings"
	canReadAudit                 = "can_read_audit"
	canManageHosts               = "can_manage_loadbalancerhosts"
	canReport                    = "can_report"
	// registerHost 不是授权引擎中的关系：注册按 HostAgents 判定，审计中记作这一权限。
	registerHost = "register"
	// granted 是对象上只来自对象级绑定的可见性（model.fga）。
	granted = "granted"
)

// rules 覆盖全部操作；没有规则的操作被拒绝（500），不会默认放行。
var rules = map[api.OperationName]rule{
	api.GetDiscoveryOperation: {anonymous: true},

	api.ListProjectsOperation:  {filtered: true},
	api.CreateProjectOperation: {relation: "can_create_project", scope: platform, written: created},
	api.GetProjectOperation:    {relation: canGet, scope: project},
	api.DeleteProjectOperation: {relation: canDelete, scope: project, written: deleted},

	api.ListPlatformRoleBindingsOperation:  {relation: canManageRoleBindings, scope: platform},
	api.CreatePlatformRoleBindingOperation: {relation: canManageRoleBindings, scope: platform, written: created},
	api.GetPlatformRoleBindingOperation:    {relation: canManageRoleBindings, scope: platform},
	api.DeletePlatformRoleBindingOperation: {relation: canManageRoleBindings, scope: platform, written: deleted},
	api.ListProjectRoleBindingsOperation:   {relation: canManageRoleBindings, scope: project},
	api.CreateProjectRoleBindingOperation:  {relation: canManageRoleBindings, scope: project, written: created},
	api.GetProjectRoleBindingOperation:     {relation: canManageRoleBindings, scope: project},
	api.DeleteProjectRoleBindingOperation:  {relation: canManageRoleBindings, scope: project, written: deleted},

	api.ListPlatformAuditRecordsOperation: {relation: canReadAudit, scope: platform},
	api.ListProjectAuditRecordsOperation:  {relation: canReadAudit, scope: project},

	api.ListLoadBalancerBackendsOperation:   {relation: canReadLoadBalancerBackends, scope: project},
	api.GetLoadBalancerBackendOperation:     {relation: canReadLoadBalancerBackends, scope: project},
	api.CreateLoadBalancerBackendOperation:  {relation: canWriteLoadBalancerBackends, scope: project, written: created},
	api.ReplaceLoadBalancerBackendOperation: {relation: canWriteLoadBalancerBackends, scope: project, written: replaced},
	api.DeleteLoadBalancerBackendOperation:  {relation: canWriteLoadBalancerBackends, scope: project, written: deleted},

	api.ListLoadBalancersOperation:   {filtered: true},
	api.WatchLoadBalancersOperation:  {filtered: true},
	api.CreateLoadBalancerOperation:  {relation: "can_create_loadbalancer", scope: project, written: created},
	api.GetLoadBalancerOperation:     {relation: canGet, scope: loadBalancer},
	api.ReplaceLoadBalancerOperation: {relation: "can_update", scope: loadBalancer, written: replaced},
	api.DeleteLoadBalancerOperation:  {relation: canDelete, scope: loadBalancer, written: http.StatusAccepted},

	api.ListLoadBalancerHostsOperation:            {relation: canManageHosts, scope: platform},
	api.RegisterLoadBalancerHostOperation:         {hostAgent: true, scope: loadBalancerHost, written: replaced},
	api.GetLoadBalancerHostOperation:              {relation: canGet, scope: loadBalancerHost},
	api.DeleteLoadBalancerHostOperation:           {relation: canDelete, scope: loadBalancerHost, written: http.StatusAccepted},
	api.ReplaceLoadBalancerHostStatusOperation:    {relation: canReport, scope: loadBalancerHost, written: replaced},
	api.HeartbeatLoadBalancerHostOperation:        {relation: canReport, scope: loadBalancerHost, written: http.StatusNoContent},
	api.ListLoadBalancerHostAssignmentsOperation:  {relation: canGet, scope: loadBalancerHost},
	api.WatchLoadBalancerHostAssignmentsOperation: {relation: canGet, scope: loadBalancerHost},
}

const (
	created  = http.StatusCreated
	replaced = http.StatusOK
	deleted  = http.StatusNoContent
)

func platform(middleware.Parameters) (resource.Scope, error) { return resource.PlatformScope(), nil }

func project(params middleware.Parameters) (resource.Scope, error) {
	p, err := pathName(params, "project")
	return resource.ProjectScope(p), err
}

func loadBalancer(params middleware.Parameters) (resource.Scope, error) {
	p, err := pathName(params, "project")
	if err != nil {
		return resource.Scope{}, err
	}
	n, err := pathName(params, "name")
	return resource.LoadBalancerScope(p, n), err
}

func loadBalancerHost(params middleware.Parameters) (resource.Scope, error) {
	n, err := pathName(params, "name")
	return resource.LoadBalancerHostScope(n), err
}

func pathName(params middleware.Parameters, name string) (string, error) {
	v, ok := params[middleware.ParameterKey{Name: name, In: "path"}].(api.Name)
	if !ok || v == "" {
		return "", fmt.Errorf("authorization rule reads missing path parameter %q", name)
	}
	return string(v), nil
}

type principalKey struct{}

func principal(ctx context.Context) (authn.Principal, error) {
	p, ok := ctx.Value(principalKey{}).(authn.Principal)
	if !ok {
		return authn.Principal{}, errors.New("request reached authorization without a principal")
	}
	return p, nil
}

type security struct{ authenticator Authenticator }

func (s security) HandleBearer(ctx context.Context, _ api.OperationName, t api.Bearer) (context.Context, error) {
	p, err := s.authenticator.Authenticate(ctx, t.Token)
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, principalKey{}, p), nil
}

type authorizer struct {
	engine    Authorizer
	resources *resource.Store
	// admins 是始终拥有全部权限的主体（引擎中的写法），不经授权引擎：投射停住或引擎出错时仍能修复。
	admins     []string
	hostAgents HostAgents
	logger     *slog.Logger
}

func newAuthorizer(engine Authorizer, resources *resource.Store, admins []string, hostAgents HostAgents,
	logger *slog.Logger) (*authorizer, error) {
	a := &authorizer{engine: engine, resources: resources, hostAgents: hostAgents, logger: logger}
	for _, s := range admins {
		user, err := projection.Subject(s)
		if err != nil {
			return nil, fmt.Errorf("admin %q: %w", s, err)
		}
		a.admins = append(a.admins, user)
	}
	return a, nil
}

func (a *authorizer) admin(p authn.Principal) bool {
	if slices.Contains(a.admins, p.Subject) {
		return true
	}
	return slices.ContainsFunc(p.Groups, func(g string) bool { return slices.Contains(a.admins, "group:"+g+"#member") })
}

func (a *authorizer) middleware(req middleware.Request, next middleware.Next) (middleware.Response, error) {
	r, ok := rules[req.OperationName]
	if !ok {
		return middleware.Response{}, fmt.Errorf("no authorization rule for operation %s", req.OperationName)
	}
	if r.anonymous {
		return next(req)
	}
	p, err := principal(req.Context)
	if err != nil {
		return middleware.Response{}, err
	}
	audit := newAudit(req, p, r.written)
	req.SetContext(resource.WithAudit(req.Context, audit))
	if !r.filtered {
		scope, err := r.scope(req.Params)
		if err != nil {
			return middleware.Response{}, err
		}
		if r.hostAgent {
			err = a.authorizeHostAgent(req.Context, req.Params, scope)
		} else {
			err = a.authorize(req.Context, r.relation, scope)
		}
		if err != nil {
			a.audit(req.Context, audit, err, false)
			return middleware.Response{}, err
		}
	}
	resp, err := next(req)
	if err != nil {
		a.audit(req.Context, audit, err, r.written != 0)
	}
	return resp, err
}

// audit 记录没有提交写入的请求：授权拒绝（包括 handler 中按对象的拒绝），以及通过授权但失败的写入。提交的写入
// 已在写事务中记录。记录失败不改变响应：拒绝仍是拒绝，失败的写入也没有改变任何状态。
func (a *authorizer) audit(ctx context.Context, audit *resource.Audit, err error, written bool) {
	var recordErr error
	switch {
	case errors.Is(err, errForbidden):
		recordErr = a.resources.RecordAudit(ctx, audit, resource.Denied, http.StatusForbidden)
	case written:
		recordErr = a.resources.RecordAudit(ctx, audit, resource.Allowed, statusOf(err))
	default:
		return
	}
	if recordErr != nil {
		a.logger.ErrorContext(ctx, "cannot record audit", "operation", audit.Operation, "subject", audit.Subject, "error", recordErr)
	}
}

// authorize 在读取任何数据之前检查：没有权限时不论对象是否存在都拒绝。
func (a *authorizer) authorize(ctx context.Context, relation string, scope resource.Scope) error {
	grant, err := a.grant(ctx, relation, scope)
	if err != nil {
		return err
	}
	if grant == "" {
		return a.deny(ctx, relation, scope.String())
	}
	if audit, ok := resource.AuditFrom(ctx); ok {
		audit.GrantedBy, audit.Permission = grant, relation
	}
	return nil
}

// authorizeHostAgent 允许 SPIFFE ID 等于路径中主机的 agent 应有 ID 的调用方（agent 注册自己的主机）。
func (a *authorizer) authorizeHostAgent(ctx context.Context, params middleware.Parameters, scope resource.Scope) error {
	p, err := principal(ctx)
	if err != nil {
		return err
	}
	host, err := pathName(params, "name")
	if err != nil {
		return err
	}
	if want := a.hostAgents.agentOf(host); want == "" || p.APISubject() != want {
		return a.deny(ctx, registerHost, scope.String())
	}
	if audit, ok := resource.AuditFrom(ctx); ok {
		audit.GrantedBy, audit.Permission = resource.GrantedByAgentIdentity, registerHost
	}
	return nil
}

func (a *authorizer) allowed(ctx context.Context, relation string, scope resource.Scope) (bool, error) {
	grant, err := a.grant(ctx, relation, scope)
	return grant != "", err
}

// grant 是允许的依据，没有权限时为空。
func (a *authorizer) grant(ctx context.Context, relation string, scope resource.Scope) (resource.Grant, error) {
	p, err := principal(ctx)
	if err != nil {
		return "", err
	}
	if a.admin(p) {
		return resource.GrantedByDeploymentAdmin, nil
	}
	ok, err := a.engine.Check(ctx, p, relation, scope.String(), projection.Structure(scope))
	if !ok || err != nil {
		return "", err
	}
	return resource.GrantedByRoleBinding, nil
}

func (a *authorizer) deny(ctx context.Context, relation, object string) error {
	p, _ := principal(ctx)
	if audit, ok := resource.AuditFrom(ctx); ok {
		audit.Permission = relation
	}
	a.logger.InfoContext(ctx, "permission denied", "subject", p.Subject, "relation", relation, "object", object)
	return fmt.Errorf("%w: %s lacks %s on %s", errForbidden, p.Subject, relation, object)
}

// visibility 是调用方在一个项目中能看到的对象：all 为真时全部可见，否则只有 names 中的。
type visibility struct {
	all   bool
	names map[string]bool
}

func (v visibility) contains(name string) bool { return v.all || v.names[name] }

// visible 先检查项目级的 relation；没有时只有对象级绑定授予的对象可见（ADR-0029「list」），一个也没有则拒绝，
// 与对项目没有任何权限时相同。
func (a *authorizer) visible(ctx context.Context, project, relation, typ string) (visibility, error) {
	scope := resource.ProjectScope(project)
	ok, err := a.allowed(ctx, relation, scope)
	if err != nil || ok {
		return visibility{all: ok}, err
	}
	p, err := principal(ctx)
	if err != nil {
		return visibility{}, err
	}
	objects, err := a.engine.ListObjects(ctx, p, typ, granted)
	if err != nil {
		return visibility{}, err
	}
	prefix := typ + ":" + project + "/"
	v := visibility{names: map[string]bool{}}
	for _, o := range objects {
		if name, ok := strings.CutPrefix(o, prefix); ok {
			v.names[name] = true
		}
	}
	if len(v.names) == 0 {
		return visibility{}, a.deny(ctx, relation, scope.String())
	}
	return v, nil
}

const loadBalancerType = "loadbalancer"

// projects 是调用方能读取的项目：有平台级的 list 权限时全部可见，否则是授权引擎中它能读取的项目。
func (a *authorizer) projects(ctx context.Context) (visibility, error) {
	ok, err := a.allowed(ctx, "can_list_projects", resource.PlatformScope())
	if err != nil || ok {
		return visibility{all: ok}, err
	}
	p, err := principal(ctx)
	if err != nil {
		return visibility{}, err
	}
	objects, err := a.engine.ListObjects(ctx, p, "project", canGet)
	if err != nil {
		return visibility{}, err
	}
	v := visibility{names: map[string]bool{}}
	for _, o := range objects {
		v.names[strings.TrimPrefix(o, "project:")] = true
	}
	return v, nil
}

// event 决定是否把对象 name 的一个变更推送给调用方：每个事件都按当前权限检查，撤销在流中途生效。删除事件
// 还推送给此前看到过该对象的调用方：对象移除时授予它的绑定随之删除，检查已不能通过，调用方却需要知道它
// 消失了。
func (v visibility) event(ctx context.Context, a *authorizer, project, name string, typ store.EventType) (bool, error) {
	ok, err := a.allowed(ctx, canGet, resource.LoadBalancerScope(project, name))
	if err != nil {
		return false, err
	}
	if !ok {
		return typ == store.Deleted && v.names[name], nil
	}
	if v.names != nil {
		v.names[name] = true
	}
	return true, nil
}
