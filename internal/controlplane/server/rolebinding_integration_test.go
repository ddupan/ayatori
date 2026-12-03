//go:build integration

package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

const (
	alice         = "user:0f6c1d2e-alice"
	cloudProvider = "spiffe://lab.example.test/ns/ayatori/sa/cloud-provider"
)

func grant(role, subject string) *api.CreateRoleBinding {
	return &api.CreateRoleBinding{Role: role, Subject: api.Subject(subject)}
}

func bindInProject(t *testing.T, c *testServer, role, subject string) (*api.RoleBinding, error) {
	t.Helper()
	return c.CreateProjectRoleBinding(t.Context(), grant(role, subject), api.CreateProjectRoleBindingParams{Project: team})
}

func mustBindInProject(t *testing.T, c *testServer, role, subject string) *api.RoleBinding {
	t.Helper()
	b, err := bindInProject(t, c, role, subject)
	if err != nil {
		t.Fatalf("bind %s to %s: %v", role, subject, err)
	}
	return b
}

func projectBindings(t *testing.T, c *testServer) []string {
	t.Helper()
	list, err := c.ListProjectRoleBindings(t.Context(), api.ListProjectRoleBindingsParams{Project: team})
	if err != nil {
		t.Fatal("list:", err)
	}
	out := make([]string, 0, len(list.Items))
	for _, b := range list.Items {
		out = append(out, b.Role+" "+string(b.Subject))
	}
	return out
}

func TestRoleBindingLifecycle(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateProject(t, c, "other")
	ctx := t.Context()

	if got := projectBindings(t, c); len(got) != 0 {
		t.Fatalf("new project has bindings: %v", got)
	}
	view := mustBindInProject(t, c, "view", alice)
	mustBindInProject(t, c, "edit", "group:ops")
	mustBindInProject(t, c, "service", cloudProvider)
	_, err := bindInProject(t, c, "view", alice)
	wantStatus(t, err, http.StatusConflict)

	want := []string{"edit group:ops", "service " + cloudProvider, "view " + alice}
	if got := projectBindings(t, c); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("bindings: got %v, want %v", got, want)
	}
	got, err := c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: team, Binding: view.ID})
	if err != nil || got.Role != "view" || string(got.Subject) != alice || got.Revision != view.Revision {
		t.Fatalf("get: %+v %v", got, err)
	}
	// 绑定只能经它的范围访问。
	_, err = c.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: "other", Binding: view.ID})
	wantStatus(t, err, http.StatusNotFound)
	err = c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: "other", Binding: view.ID})
	wantStatus(t, err, http.StatusNotFound)

	if err := c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: team, Binding: view.ID}); err != nil {
		t.Fatal("delete:", err)
	}
	err = c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: team, Binding: view.ID})
	wantStatus(t, err, http.StatusNotFound)
	if got := projectBindings(t, c); len(got) != 2 {
		t.Fatalf("after delete: %v", got)
	}
	// 删除后可以重新授予同一角色。
	mustBindInProject(t, c, "view", alice)

	platform, err := c.CreatePlatformRoleBinding(ctx, grant("admin", "group:platform-admins"))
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
		name string
		bind func() error
	}{
		{"unknown role on a project", func() error { _, err := bindInProject(t, c, "owner", alice); return err }},
		{"service granted to a user", func() error { _, err := bindInProject(t, c, "service", alice); return err }},
		{"invalid SPIFFE ID", func() error { _, err := bindInProject(t, c, "view", "spiffe://Lab.Example/x"); return err }},
		{"service on a load balancer", func() error {
			_, err := c.CreateLoadBalancerRoleBinding(ctx, grant("service", cloudProvider),
				api.CreateLoadBalancerRoleBindingParams{Project: team, Name: web})
			return err
		}},
		{"view on the platform", func() error {
			_, err := c.CreatePlatformRoleBinding(ctx, grant("view", alice))
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantStatus(t, tc.bind(), http.StatusUnprocessableEntity)
		})
	}
	if got := projectBindings(t, c); len(got) != 0 {
		t.Fatalf("rejected bindings were stored: %v", got)
	}

	for _, subject := range []string{"user:a:b", "group:", "alice", "user:a b"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/projects/team/roleBindings",
			strings.NewReader(`{"role":"view","subject":"`+subject+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("subject %q: got %d, want 400", subject, resp.StatusCode)
		}
	}
}

func TestRoleBindingsLiveAndDieWithTheirScope(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	lbBindings := api.ListLoadBalancerRoleBindingsParams{Project: team, Name: web}
	bindLB := func() (*api.RoleBinding, error) {
		return c.CreateLoadBalancerRoleBinding(ctx, grant("view", alice), api.CreateLoadBalancerRoleBindingParams{Project: team, Name: web})
	}

	_, err := bindInProject(t, c, "view", alice)
	wantStatus(t, err, http.StatusNotFound)
	_, err = c.ListProjectRoleBindings(ctx, api.ListProjectRoleBindingsParams{Project: team})
	wantStatus(t, err, http.StatusNotFound)

	mustCreateProject(t, c, team)
	_, err = bindLB()
	wantStatus(t, err, http.StatusNotFound)

	lb := mustCreateLB(t, c, team, web, "")
	kept, err := bindLB()
	if err != nil {
		t.Fatal("bind on load balancer:", err)
	}
	if _, err := c.DeleteLoadBalancer(ctx, api.DeleteLoadBalancerParams{Project: team, Name: web}); err != nil {
		t.Fatal("delete:", err)
	}
	_, err = c.CreateLoadBalancerRoleBinding(ctx, grant("edit", alice), api.CreateLoadBalancerRoleBindingParams{Project: team, Name: web})
	wantStatus(t, err, http.StatusConflict)
	if list, err := c.ListLoadBalancerRoleBindings(ctx, lbBindings); err != nil || len(list.Items) != 1 {
		t.Fatalf("bindings of a load balancer being deleted: %+v %v", list, err)
	}

	if err := c.resources.RemoveLoadBalancer(ctx, team, web, lb.Metadata.UID); err != nil {
		t.Fatal("remove:", err)
	}
	_, err = c.ListLoadBalancerRoleBindings(ctx, lbBindings)
	wantStatus(t, err, http.StatusNotFound)
	mustCreateLB(t, c, team, web, "")
	if list, err := c.ListLoadBalancerRoleBindings(ctx, lbBindings); err != nil || len(list.Items) != 0 {
		t.Fatalf("recreated load balancer inherited bindings: %+v %v", list, err)
	}
	_, err = c.GetLoadBalancerRoleBinding(ctx, api.GetLoadBalancerRoleBindingParams{Project: team, Name: web, Binding: kept.ID})
	wantStatus(t, err, http.StatusNotFound)
}

func TestRoleBindingChangesAreRecorded(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	from, err := c.resources.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := c.changes.Subscribe(ctx, resource.KindRoleBinding, from)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	first := mustBindInProject(t, c, "view", alice)
	if err := c.DeleteProjectRoleBinding(ctx, api.DeleteProjectRoleBindingParams{Project: team, Binding: first.ID}); err != nil {
		t.Fatal(err)
	}
	second := mustBindInProject(t, c, "edit", alice)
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
