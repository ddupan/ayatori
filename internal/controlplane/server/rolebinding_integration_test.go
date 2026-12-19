//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/projection"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

const (
	alice         = "user:0f6c1d2e-alice"
	cloudProvider = "spiffe://lab.example.test/ns/ayatori/sa/cloud-provider"
	webTarget     = "loadbalancers/web"
	viewRole      = "view"
	editRole      = "edit"
	adminRole     = "admin"
	serviceRole   = "service"
	otherProject  = "other"
	missing       = "missing"
)

// bind 在项目 team 中授予角色；target 为空时授予整个项目。
func bind(t *testing.T, c *testServer, target, role, subject string) (*api.RoleBinding, error) {
	t.Helper()
	req := &api.CreateProjectRoleBinding{Role: api.Role(role), Subject: api.Subject(subject)}
	if target != "" {
		req.Target = api.NewOptTarget(api.Target(target))
	}
	return c.CreateProjectRoleBinding(t.Context(), req, api.CreateProjectRoleBindingParams{Project: team})
}

func mustBind(t *testing.T, c *testServer, target, role, subject string) *api.RoleBinding {
	t.Helper()
	b, err := bind(t, c, target, role, subject)
	if err != nil {
		t.Fatalf("bind %s to %s on %q: %v", role, subject, target, err)
	}
	return b
}

func listBindings(t *testing.T, c *testServer, target string) ([]string, error) {
	t.Helper()
	params := api.ListProjectRoleBindingsParams{Project: team}
	if target != "" {
		params.Target = api.NewOptTarget(api.Target(target))
	}
	list, err := c.ListProjectRoleBindings(t.Context(), params)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list.Items))
	for _, b := range list.Items {
		out = append(out, strings.TrimSpace(string(b.Target.Or(""))+" "+string(b.Role)+" "+string(b.Subject)))
	}
	return out, nil
}

func projectBindings(t *testing.T, c *testServer, target string) []string {
	t.Helper()
	out, err := listBindings(t, c, target)
	if err != nil {
		t.Fatal("list:", err)
	}
	return out
}

func post(t *testing.T, c *testServer, path, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.userToken(t, root))
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestRoleBindingLifecycle(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateProject(t, c, otherProject)
	ctx := t.Context()

	mustCreateLB(t, c, team, web, "")
	if got := projectBindings(t, c, ""); len(got) != 0 {
		t.Fatalf("new project has bindings: %v", got)
	}
	view := mustBind(t, c, "", viewRole, alice)
	mustBind(t, c, "", editRole, "group:ops")
	mustBind(t, c, "", serviceRole, cloudProvider)
	onWeb := mustBind(t, c, webTarget, viewRole, alice)
	_, err := bind(t, c, "", viewRole, alice)
	wantStatus(t, err, http.StatusConflict)
	_, err = bind(t, c, webTarget, viewRole, alice)
	wantStatus(t, err, http.StatusConflict)

	// 项目的列表包括授予其中对象的绑定；按 target 过滤只剩该对象的。
	want := []string{"edit group:ops", "service " + cloudProvider, "view " + alice, webTarget + " view " + alice}
	if got := projectBindings(t, c, ""); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("bindings: got %v, want %v", got, want)
	}
	if got := projectBindings(t, c, webTarget); len(got) != 1 || got[0] != webTarget+" view "+alice {
		t.Fatalf("bindings on %s: %v", webTarget, got)
	}
	_, err = listBindings(t, c, "loadbalancers/missing")
	wantStatus(t, err, http.StatusNotFound)
	if got, err := c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: team, Binding: onWeb.ID}); err != nil ||
		got.Target.Or("") != webTarget {
		t.Fatalf("get object binding: %+v %v", got, err)
	}
	got, err := c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: team, Binding: view.ID})
	if err != nil || got.Role != viewRole || string(got.Subject) != alice || got.Revision != view.Revision {
		t.Fatalf("get: %+v %v", got, err)
	}
	// 绑定只能经它的范围访问。
	_, err = c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: otherProject, Binding: view.ID})
	wantStatus(t, err, http.StatusNotFound)
	err = c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: otherProject, Binding: view.ID})
	wantStatus(t, err, http.StatusNotFound)

	if err := c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: team, Binding: view.ID}); err != nil {
		t.Fatal("delete:", err)
	}
	err = c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: team, Binding: view.ID})
	wantStatus(t, err, http.StatusNotFound)
	if got := projectBindings(t, c, ""); len(got) != 3 {
		t.Fatalf("after delete: %v", got)
	}
	// 删除后可以重新授予同一角色。
	mustBind(t, c, "", viewRole, alice)

	platform, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: adminRole, Subject: "group:platform-admins"})
	if err != nil {
		t.Fatal("platform binding:", err)
	}
	list, err := c.ListPlatformRoleBindings(ctx)
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != platform.ID {
		t.Fatalf("platform bindings: %+v %v", list, err)
	}
}

func TestRoleBindingRejectsWhatTheScopeCannotGrant(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateLB(t, c, team, web, "")
	ctx := t.Context()

	for _, tc := range []struct {
		name                  string
		target, role, subject string
	}{
		{"unknown role on a project", "", "owner", alice},
		{"service granted to a user", "", serviceRole, alice},
		{"invalid SPIFFE ID", "", viewRole, "spiffe://Lab.Example/x"},
		{"service on a load balancer", webTarget, serviceRole, cloudProvider},
		{"unknown collection", "loadbalancerbackends/b", viewRole, alice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := bind(t, c, tc.target, tc.role, tc.subject)
			wantStatus(t, err, http.StatusUnprocessableEntity)
		})
	}
	_, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: viewRole, Subject: alice})
	wantStatus(t, err, http.StatusUnprocessableEntity)
	if got := projectBindings(t, c, ""); len(got) != 0 {
		t.Fatalf("rejected bindings were stored: %v", got)
	}

	// 契约拒绝的格式（400）。每个请求只把合法请求中的一个字段换掉；合法请求本身被接受。
	const role, subject, target = "role", "subject", "target"
	valid := map[string]string{role: viewRole, subject: "group:ops", target: webTarget}
	request := func(field, value string) string {
		body := maps.Clone(valid)
		body[field] = value
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, tc := range []struct{ field, value string }{
		{subject, "user:a:b"},
		{subject, "group:"},
		{subject, "alice"},
		{subject, "user:a b"},
		{target, "web"},
		{target, "loadbalancers/Web"},
	} {
		if got := post(t, c, "/v1/projects/team/rolebindings", request(tc.field, tc.value)); got != http.StatusBadRequest {
			t.Errorf("%s %q: got %d, want 400", tc.field, tc.value, got)
		}
	}
	if got := post(t, c, "/v1/projects/team/rolebindings", request(role, viewRole)); got != http.StatusCreated {
		t.Errorf("valid request: got %d, want 201", got)
	}
}

func TestRoleBindingsLiveAndDieWithTheirScope(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()

	_, err := bind(t, c, "", viewRole, alice)
	wantStatus(t, err, http.StatusNotFound)
	_, err = listBindings(t, c, "")
	wantStatus(t, err, http.StatusNotFound)

	mustCreateProject(t, c, team)
	_, err = bind(t, c, webTarget, viewRole, alice)
	wantStatus(t, err, http.StatusNotFound)

	lb := mustCreateLB(t, c, team, web, "")
	kept := mustBind(t, c, webTarget, viewRole, alice)
	projectWide := mustBind(t, c, "", viewRole, alice)
	if _, err := c.DeleteLoadBalancer(ctx, api.DeleteLoadBalancerParams{Project: team, Name: web}); err != nil {
		t.Fatal("delete:", err)
	}
	_, err = bind(t, c, webTarget, editRole, alice)
	wantStatus(t, err, http.StatusConflict)
	if got := projectBindings(t, c, webTarget); len(got) != 1 {
		t.Fatalf("bindings of a load balancer being deleted: %v", got)
	}

	if err := c.loadBalancers.RemoveLoadBalancer(resource.ControlPlane(ctx, "removeLoadBalancer", team), team, web, lb.Metadata.UID); err != nil {
		t.Fatal("remove:", err)
	}
	_, err = listBindings(t, c, webTarget)
	wantStatus(t, err, http.StatusNotFound)
	_, err = c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: team, Binding: kept.ID})
	wantStatus(t, err, http.StatusNotFound)
	// 移除对象只删除授予它的绑定。
	if got, err := c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: team, Binding: projectWide.ID}); err != nil {
		t.Fatalf("project binding after removing a load balancer: %+v %v", got, err)
	}
	mustCreateLB(t, c, team, web, "")
	if got := projectBindings(t, c, webTarget); len(got) != 0 {
		t.Fatalf("recreated load balancer inherited bindings: %v", got)
	}
}

func TestRoleBindingChangesAreRecorded(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	from, err := c.resources.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := c.changes.Subscribe(ctx, from, resource.KindRoleBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	first := mustBind(t, c, "", viewRole, alice)
	if err := c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: team, Binding: first.ID}); err != nil {
		t.Fatal(err)
	}
	second := mustBind(t, c, "", editRole, alice)
	if err := c.DeleteProject(ctx, api.DeleteProjectParams{Project: team}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		typ store.EventType
		id  uuid.UUID
	}{{store.Added, first.ID}, {store.Deleted, first.ID}, {store.Added, second.ID}, {store.Deleted, second.ID}} {
		next, cancel := context.WithTimeout(ctx, 5*time.Second)
		event, err := sub.Next(next)
		cancel()
		if err != nil {
			t.Fatalf("waiting for %s %s: %v", want.typ, want.id, err)
		}
		if event.Type != want.typ || event.Key != want.id.String() {
			t.Fatalf("got %s %s, want %s %s", event.Type, event.Key, want.typ, want.id)
		}
	}
}

// 绑定在投射到授权引擎之后才是 Active：Terraform 等到 Active 再使用权限。主进程重启后水位从 0 开始，
// 全量修复完成前不报告 Active。
func TestRoleBindingIsActiveOnceProjected(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)

	c.projection.stop()
	created := mustBind(t, c, "", viewRole, "user:v")
	platform, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: adminRole, Subject: "user:p"})
	if err != nil {
		t.Fatal(err)
	}
	if created.State != api.RoleBindingStatePending || platform.State != api.RoleBindingStatePending {
		t.Fatalf("created while projection is stopped: %s and %s, want Pending", created.State, platform.State)
	}
	got, err := c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: team, Binding: created.ID})
	if err != nil || got.State != api.RoleBindingStatePending {
		t.Fatalf("get while projection is stopped: %v, %v", got, err)
	}

	c.projection.start(t)
	deadline := time.Now().Add(10 * time.Second)
	for {
		list, err := c.ListProjectRoleBindings(ctx, api.ListProjectRoleBindingsParams{Project: team})
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Items) == 1 && list.Items[0].State == api.RoleBindingStateActive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("binding is still %s", list.Items[0].State)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Active 意味着已经生效：直接问授权引擎，不等投射。
	scope := resource.ProjectScope(team)
	if ok, err := c.engine.Engine.Check(ctx, authz.User("v"), "can_get", scope.String(), projection.Structure(scope)); err != nil || !ok {
		t.Errorf("active binding does not grant view: %v, %v", ok, err)
	}
	platforms, err := c.ListPlatformRoleBindings(ctx)
	if err != nil || len(platforms.Items) != 1 || platforms.Items[0].State != api.RoleBindingStateActive {
		t.Errorf("platform bindings = %+v, %v", platforms, err)
	}
}
