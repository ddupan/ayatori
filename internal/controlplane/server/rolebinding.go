package server

import (
	"context"
	"uuid"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
)

func (h *handler) listRoleBindings(ctx context.Context, scope resource.Scope) (*api.RoleBindingList, error) {
	items, revision, err := h.resources.ListRoleBindings(ctx, scope)
	if err != nil {
		return nil, err
	}
	return &api.RoleBindingList{Items: mapSlice(items, toRoleBinding), Revision: formatRevision(revision)}, nil
}

func (h *handler) createRoleBinding(ctx context.Context, scope resource.Scope, req *api.CreateRoleBinding) (*api.RoleBinding, error) {
	b, err := h.resources.CreateRoleBinding(ctx, scope, req.Role, string(req.Subject))
	if err != nil {
		return nil, err
	}
	out := toRoleBinding(b)
	return &out, nil
}

func (h *handler) getRoleBinding(ctx context.Context, scope resource.Scope, id uuid.UUID) (*api.RoleBinding, error) {
	b, err := h.resources.GetRoleBinding(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	out := toRoleBinding(b)
	return &out, nil
}

func (h *handler) ListPlatformRoleBindings(ctx context.Context) (*api.RoleBindingList, error) {
	return h.listRoleBindings(ctx, resource.PlatformScope())
}

func (h *handler) CreatePlatformRoleBinding(ctx context.Context, req *api.CreateRoleBinding) (*api.RoleBinding, error) {
	return h.createRoleBinding(ctx, resource.PlatformScope(), req)
}

func (h *handler) GetPlatformRoleBinding(ctx context.Context, params api.GetPlatformRoleBindingParams) (*api.RoleBinding, error) {
	return h.getRoleBinding(ctx, resource.PlatformScope(), params.Binding)
}

func (h *handler) DeletePlatformRoleBinding(ctx context.Context, params api.DeletePlatformRoleBindingParams) error {
	return h.resources.DeleteRoleBinding(ctx, resource.PlatformScope(), params.Binding)
}

func projectScope(project api.Name) resource.Scope { return resource.ProjectScope(string(project)) }

func (h *handler) ListProjectRoleBindings(ctx context.Context, params api.ListProjectRoleBindingsParams) (*api.RoleBindingList, error) {
	return h.listRoleBindings(ctx, projectScope(params.Project))
}

func (h *handler) CreateProjectRoleBinding(ctx context.Context, req *api.CreateRoleBinding,
	params api.CreateProjectRoleBindingParams) (*api.RoleBinding, error) {
	return h.createRoleBinding(ctx, projectScope(params.Project), req)
}

func (h *handler) GetProjectRoleBinding(ctx context.Context, params api.GetProjectRoleBindingParams) (*api.RoleBinding, error) {
	return h.getRoleBinding(ctx, projectScope(params.Project), params.Binding)
}

func (h *handler) DeleteProjectRoleBinding(ctx context.Context, params api.DeleteProjectRoleBindingParams) error {
	return h.resources.DeleteRoleBinding(ctx, projectScope(params.Project), params.Binding)
}

func lbScope(project, name api.Name) resource.Scope {
	return resource.LoadBalancerScope(string(project), string(name))
}

func (h *handler) ListLoadBalancerRoleBindings(ctx context.Context,
	params api.ListLoadBalancerRoleBindingsParams) (*api.RoleBindingList, error) {
	return h.listRoleBindings(ctx, lbScope(params.Project, params.Name))
}

func (h *handler) CreateLoadBalancerRoleBinding(ctx context.Context, req *api.CreateRoleBinding,
	params api.CreateLoadBalancerRoleBindingParams) (*api.RoleBinding, error) {
	return h.createRoleBinding(ctx, lbScope(params.Project, params.Name), req)
}

func (h *handler) GetLoadBalancerRoleBinding(ctx context.Context, params api.GetLoadBalancerRoleBindingParams) (*api.RoleBinding, error) {
	return h.getRoleBinding(ctx, lbScope(params.Project, params.Name), params.Binding)
}

func (h *handler) DeleteLoadBalancerRoleBinding(ctx context.Context, params api.DeleteLoadBalancerRoleBindingParams) error {
	return h.resources.DeleteRoleBinding(ctx, lbScope(params.Project, params.Name), params.Binding)
}
