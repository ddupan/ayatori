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
	projected := h.projection.Projected()
	out := &api.RoleBindingList{Items: make([]api.RoleBinding, 0, len(items)), Revision: formatRevision(revision)}
	for _, b := range items {
		out.Items = append(out.Items, toRoleBinding(b, projected))
	}
	return out, nil
}

func (h *handler) createRoleBinding(ctx context.Context, scope resource.Scope, role api.Role, subject api.Subject) (*api.RoleBinding, error) {
	b, err := h.resources.CreateRoleBinding(ctx, scope, string(role), string(subject))
	if err != nil {
		return nil, err
	}
	out := toRoleBinding(b, h.projection.Projected())
	return &out, nil
}

func (h *handler) getRoleBinding(ctx context.Context, scope resource.Scope, id uuid.UUID) (*api.RoleBinding, error) {
	b, err := h.resources.GetRoleBinding(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	out := toRoleBinding(b, h.projection.Projected())
	return &out, nil
}

func (h *handler) ListPlatformRoleBindings(ctx context.Context) (*api.RoleBindingList, error) {
	return h.listRoleBindings(ctx, resource.PlatformScope())
}

func (h *handler) CreatePlatformRoleBinding(ctx context.Context, req *api.CreatePlatformRoleBinding) (*api.RoleBinding, error) {
	return h.createRoleBinding(ctx, resource.PlatformScope(), req.Role, req.Subject)
}

func (h *handler) GetPlatformRoleBinding(ctx context.Context, params api.GetPlatformRoleBindingParams) (*api.RoleBinding, error) {
	return h.getRoleBinding(ctx, resource.PlatformScope(), params.Binding)
}

func (h *handler) DeletePlatformRoleBinding(ctx context.Context, params api.DeletePlatformRoleBindingParams) error {
	return h.resources.DeleteRoleBinding(ctx, resource.PlatformScope(), params.Binding)
}

func projectScope(project api.Name, target api.OptTarget) (resource.Scope, error) {
	if t, ok := target.Get(); ok {
		return resource.ObjectScope(string(project), string(t))
	}
	return resource.ProjectScope(string(project)), nil
}

func (h *handler) ListProjectRoleBindings(ctx context.Context, params api.ListProjectRoleBindingsParams) (*api.RoleBindingList, error) {
	scope, err := projectScope(params.Project, params.Target)
	if err != nil {
		return nil, err
	}
	return h.listRoleBindings(ctx, scope)
}

func (h *handler) CreateProjectRoleBinding(ctx context.Context, req *api.CreateProjectRoleBinding,
	params api.CreateProjectRoleBindingParams) (*api.RoleBinding, error) {
	scope, err := projectScope(params.Project, req.Target)
	if err != nil {
		return nil, err
	}
	return h.createRoleBinding(ctx, scope, req.Role, req.Subject)
}

func (h *handler) GetProjectRoleBinding(ctx context.Context, params api.GetProjectRoleBindingParams) (*api.RoleBinding, error) {
	return h.getRoleBinding(ctx, resource.ProjectScope(string(params.Project)), params.Binding)
}

func (h *handler) DeleteProjectRoleBinding(ctx context.Context, params api.DeleteProjectRoleBindingParams) error {
	return h.resources.DeleteRoleBinding(ctx, resource.ProjectScope(string(params.Project)), params.Binding)
}
