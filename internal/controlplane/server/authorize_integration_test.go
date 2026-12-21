//go:build integration

package server_test

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
)

const (
	opListLBs      = "list load balancers"
	opGetLB        = "get load balancer"
	opListBackends = "list loadbalancerbackends"
)

// grant 在项目 team 中授予角色；target 为空时授予整个项目。
func grant(t *testing.T, c *testServer, target, role, subject string) *api.RoleBinding {
	t.Helper()
	req := &api.CreateProjectRoleBinding{Role: api.Role(role), Subject: api.Subject(subject)}
	if target != "" {
		req.Target = api.NewOptTarget(api.Target(target))
	}
	b, err := c.CreateProjectRoleBinding(t.Context(), req, api.CreateProjectRoleBindingParams{Project: team})
	if err != nil {
		t.Fatalf("grant %s on %q to %s: %v", role, target, subject, err)
	}
	return b
}

// removeLB 删除并移除 LoadBalancer，释放它的地址。
func removeLB(t *testing.T, c *testServer, name string) {
	t.Helper()
	lb, err := c.DeleteLoadBalancer(t.Context(), api.DeleteLoadBalancerParams{Project: team, Name: api.Name(name)})
	if err != nil {
		t.Fatal("delete:", err)
	}
	if err := c.loadBalancers.RemoveLoadBalancer(resource.ControlPlane(t.Context(), "removeLoadBalancer", team), team, name, lb.Metadata.UID); err != nil {
		t.Fatal("remove:", err)
	}
}

func lbNames(t *testing.T, c *testServer, project string) ([]string, error) {
	t.Helper()
	list, err := c.ListLoadBalancers(t.Context(), api.ListLoadBalancersParams{Project: api.Name(project)})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list.Items))
	for _, lb := range list.Items {
		out = append(out, string(lb.Metadata.Name))
	}
	return out, nil
}

func projectNames(t *testing.T, c *testServer) []string {
	t.Helper()
	list, err := c.ListProjects(t.Context())
	if err != nil {
		t.Fatal("list projects:", err)
	}
	out := make([]string, 0, len(list.Items))
	for _, p := range list.Items {
		out = append(out, string(p.Metadata.Name))
	}
	return out
}

func TestRequestsWithoutAValidTokenAreUnauthenticated(t *testing.T) {
	c := start(t, broker.Options{})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, c.url+"/v1/projects", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: got %d, want 401", resp.StatusCode)
	}
	_, err = c.client(t, "not-a-jwt").ListProjects(t.Context())
	wantStatus(t, err, http.StatusUnauthorized)

	// 无法验证（签发方不可达）不是调用方的错：503。签发方的 discovery 在第一次验证它的 token 时进行。
	c.users.SetDown(true)
	_, err = c.ListProjects(t.Context())
	wantStatus(t, err, http.StatusServiceUnavailable)
	c.users.SetDown(false)

	otherEnvironment := c.users.Token(t, authntest.Claims{Subject: root, Audience: "ayatori-prod"})
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, err = c.client(t, otherEnvironment).ListProjects(t.Context())
		if !isStatus(err, http.StatusServiceUnavailable) || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	wantStatus(t, err, http.StatusUnauthorized)
}

func TestPermissionIsCheckedBeforeExistence(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	mustCreateLB(t, c, team, web, "")
	grant(t, c, "", viewRole, "user:viewer")

	stranger, viewer := c.as(t, "stranger"), c.as(t, "viewer")
	for _, project := range []api.Name{team, missing} {
		_, err := stranger.GetProject(ctx, api.GetProjectParams{Project: project})
		wantStatus(t, err, http.StatusForbidden)
		_, err = stranger.GetLoadBalancer(ctx, api.GetLoadBalancerParams{Project: project, Name: web})
		wantStatus(t, err, http.StatusForbidden)
	}
	_, err := viewer.GetProject(ctx, api.GetProjectParams{Project: missing})
	wantStatus(t, err, http.StatusForbidden)
	_, err = viewer.GetLoadBalancer(ctx, api.GetLoadBalancerParams{Project: team, Name: missing})
	wantStatus(t, err, http.StatusNotFound)
}

func TestRolesGrantTheirOperations(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	mustCreateLB(t, c, team, web, "")
	grant(t, c, "", viewRole, "user:viewer")
	grant(t, c, "", editRole, "group:editors")
	grant(t, c, "", adminRole, "user:project-admin")
	grant(t, c, "", serviceRole, cloudProvider)
	grant(t, c, webTarget, viewRole, "user:lb-viewer")
	if _, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: adminRole, Subject: "user:platform-admin"}); err != nil {
		t.Fatal(err)
	}

	type operation struct {
		name string
		call func(u *testServer) error
	}
	created := 0
	operations := []operation{
		{"get project", func(u *testServer) error {
			_, err := u.GetProject(ctx, api.GetProjectParams{Project: team})
			return err
		}},
		{"delete project", func(u *testServer) error {
			// team 不为空：有权限时以 409 拒绝，不会真的删除。
			err := u.DeleteProject(ctx, api.DeleteProjectParams{Project: team})
			if isStatus(err, http.StatusConflict) {
				return nil
			}
			return err
		}},
		{"create project", func(u *testServer) error {
			created++
			_, err := u.CreateProject(ctx, &api.CreateProject{Name: api.Name(fmt.Sprintf("new-%d", created))})
			return err
		}},
		{"list platform bindings", func(u *testServer) error {
			_, err := u.ListPlatformRoleBindings(ctx)
			return err
		}},
		{"list project bindings", func(u *testServer) error {
			_, err := u.ListProjectRoleBindings(ctx, api.ListProjectRoleBindingsParams{Project: team})
			return err
		}},
		{opListLBs, func(u *testServer) error {
			_, err := u.ListLoadBalancers(ctx, api.ListLoadBalancersParams{Project: team})
			return err
		}},
		{opGetLB, func(u *testServer) error {
			_, err := u.GetLoadBalancer(ctx, api.GetLoadBalancerParams{Project: team, Name: web})
			return err
		}},
		{"create load balancer", func(u *testServer) error {
			_, err := createLB(ctx, u, team, "created", "")
			if err == nil {
				removeLB(t, c, "created")
			}
			return err
		}},
		{"replace load balancer", func(u *testServer) error {
			_, err := u.ReplaceLoadBalancer(ctx, &api.ReplaceLoadBalancer{Spec: lbSpec("", 443)},
				api.ReplaceLoadBalancerParams{Project: team, Name: web})
			return err
		}},
		{"delete load balancer", func(u *testServer) error {
			doomed := mustCreateLB(t, c, team, "doomed", "")
			_, err := u.DeleteLoadBalancer(ctx, api.DeleteLoadBalancerParams{Project: team, Name: "doomed"})
			if err != nil {
				removeLB(t, c, "doomed")
				return err
			}
			if err := c.loadBalancers.RemoveLoadBalancer(resource.ControlPlane(ctx, "removeLoadBalancer", team), team, "doomed", doomed.Metadata.UID); err != nil {
				t.Fatal("remove:", err)
			}
			return nil
		}},
		{opListBackends, func(u *testServer) error {
			_, err := u.ListLoadBalancerBackends(ctx, api.ListLoadBalancerBackendsParams{Project: team})
			return err
		}},
		{"read project audit log", func(u *testServer) error {
			_, err := u.ListProjectAuditRecords(ctx, api.ListProjectAuditRecordsParams{Project: team})
			return err
		}},
		{"read platform audit log", func(u *testServer) error {
			_, err := u.ListPlatformAuditRecords(ctx, api.ListPlatformAuditRecordsParams{})
			return err
		}},
		{"create backend", func(u *testServer) error {
			_, err := u.CreateLoadBalancerBackend(ctx, &api.CreateLoadBalancerBackend{Name: "b", Spec: api.LoadBalancerBackendSpec{}}, api.CreateLoadBalancerBackendParams{Project: team})
			if err == nil {
				if err := c.DeleteLoadBalancerBackend(ctx, api.DeleteLoadBalancerBackendParams{Project: team, Name: "b"}); err != nil {
					t.Fatal("delete backend:", err)
				}
			}
			return err
		}},
	}
	view := []string{"get project", opListLBs, opGetLB, opListBackends}
	edit := append(slices.Clone(view), "create load balancer", "replace load balancer", "create backend")
	projectAdmin := append(slices.Clone(edit), "delete load balancer", "list project bindings", "read project audit log")
	all := make([]string, 0, len(operations))
	for _, op := range operations {
		all = append(all, op.name)
	}
	for _, tc := range []struct {
		name    string
		client  *testServer
		allowed []string
	}{
		{"viewer", c.as(t, "viewer"), view},
		{"editor through a token group", c.as(t, "someone", "editors"), edit},
		{"project admin", c.as(t, "project-admin"), projectAdmin},
		{"platform admin", c.as(t, "platform-admin"), all},
		{"service", c.asWorkload(t, cloudProvider), []string{opListLBs, opGetLB, opListBackends}},
		{"viewer of one load balancer", c.as(t, "lb-viewer"), []string{opListLBs, opGetLB}},
		{"stranger", c.as(t, "stranger"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, op := range operations {
				err := op.call(tc.client)
				if slices.Contains(tc.allowed, op.name) {
					if err != nil {
						t.Errorf("%s: %v", op.name, err)
					}
				} else if !isStatus(err, http.StatusForbidden) {
					t.Errorf("%s: got %v, want 403", op.name, err)
				}
			}
		})
	}
}

func isStatus(err error, status int) bool {
	var problem *api.ProblemStatusCode
	return errors.As(err, &problem) && problem.StatusCode == status
}

func TestListsShowOnlyWhatTheCallerCanSee(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateProject(t, c, otherProject)
	mustCreateLB(t, c, team, web, "")
	mustCreateLB(t, c, team, "api", "")
	mustCreateLB(t, c, otherProject, "x", "")
	grant(t, c, "", viewRole, "user:viewer")
	grant(t, c, webTarget, viewRole, "user:lb-viewer")

	for _, tc := range []struct {
		name     string
		client   *testServer
		projects []string
		lbs      []string // team 中可见的；nil 表示 403
	}{
		{"admin", c, []string{otherProject, team}, []string{"api", web}},
		{"project viewer", c.as(t, "viewer"), []string{team}, []string{"api", web}},
		{"viewer of one load balancer", c.as(t, "lb-viewer"), nil, []string{web}},
		{"stranger", c.as(t, "stranger"), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := projectNames(t, tc.client); !slices.Equal(got, tc.projects) {
				t.Errorf("projects: got %v, want %v", got, tc.projects)
			}
			got, err := lbNames(t, tc.client, team)
			if tc.lbs == nil {
				wantStatus(t, err, http.StatusForbidden)
				return
			}
			if err != nil || !slices.Equal(got, tc.lbs) {
				t.Errorf("load balancers: got %v %v, want %v", got, err, tc.lbs)
			}
		})
	}
	_, err := lbNames(t, c.as(t, "lb-viewer"), otherProject)
	wantStatus(t, err, http.StatusForbidden)
}

func TestWatchChecksEveryEvent(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	mustCreateLB(t, c, team, web, "")
	mustCreateLB(t, c, team, "api", "")
	binding := grant(t, c, webTarget, viewRole, "user:lb-viewer")
	viewer := c.as(t, "lb-viewer")
	_, err := c.as(t, "stranger").WatchLoadBalancers(ctx, api.WatchLoadBalancersParams{Project: team})
	wantStatus(t, err, http.StatusForbidden)

	replace := func(name string, ports ...int32) {
		t.Helper()
		if _, err := c.ReplaceLoadBalancer(ctx, &api.ReplaceLoadBalancer{Spec: lbSpec("", ports...)},
			api.ReplaceLoadBalancerParams{Project: team, Name: api.Name(name)}); err != nil {
			t.Fatal("replace:", err)
		}
	}
	s := watch(t, viewer, api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString(listRevision(t, viewer))})
	replace("api", 443, 80)
	replace(web, 443, 80)
	if e := next(t, s); e.Data.Metadata.Name != web {
		t.Fatalf("got %s %s, want only %s", e.Event, e.Data.Metadata.Name, web)
	}

	// 撤销后同一个流不再推送该对象的变更。
	if err := c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: team, Binding: binding.ID}); err != nil {
		t.Fatal(err)
	}
	replace(web, 443)
	expectNothingMore(t, s)

	// 移除对象时授予它的绑定一并删除，看到过它的调用方仍收到删除事件。
	grant(t, c, webTarget, viewRole, "user:lb-viewer")
	replace(web, 443, 80)
	if e := next(t, s); e.Event != api.LoadBalancerEventEventMODIFIED {
		t.Fatalf("got %s, want MODIFIED", e.Event)
	}
	removeLB(t, c, web)
	for {
		e := next(t, s)
		if e.Event == api.LoadBalancerEventEventDELETED && e.Data.Metadata.Name == web {
			break
		}
	}
	expectNothingMore(t, s)
}

func TestAdminsDoNotDependOnTheAuthorizationEngine(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	grant(t, c, "", viewRole, "user:viewer")
	c.engine.failing.Store(true)

	// 引擎出错时拒绝（fail closed）。
	_, err := c.as(t, "viewer").GetProject(t.Context(), api.GetProjectParams{Project: team})
	wantStatus(t, err, http.StatusInternalServerError)
	for _, admin := range []*testServer{c, c.as(t, "someone", adminGroup)} {
		if _, err := admin.GetProject(t.Context(), api.GetProjectParams{Project: team}); err != nil {
			t.Fatal("admin while the engine fails:", err)
		}
		if got := projectNames(t, admin); !slices.Equal(got, []string{team}) {
			t.Fatalf("admin lists %v", got)
		}
	}
}
