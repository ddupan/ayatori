//go:build integration

package sdk_test

import (
	"context"
	"errors"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/sdk"
)

// TestWaiters：等待角色绑定生效、对象删除完成，或等到 ctx 结束。
func TestWaiters(t *testing.T) {
	c := start(t)
	client := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))))
	if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: web}); err != nil {
		t.Fatal(err)
	}

	binding, err := client.CreateProjectRoleBinding(t.Context(), &api.CreateProjectRoleBinding{Role: "edit",
		Subject: "user:carol"}, api.CreateProjectRoleBindingParams{Project: web})
	if err != nil {
		t.Fatal(err)
	}
	getBinding := func(ctx context.Context) (*api.RoleBinding, error) {
		return client.GetProjectRoleBinding(ctx, api.GetProjectRoleBindingParams{Project: web, Binding: binding.ID})
	}
	active, err := sdk.WaitForActive(t.Context(), getBinding)
	if err != nil || active.State != api.RoleBindingStateActive {
		t.Fatalf("wait for active: %+v, %v", active, err)
	}
	carol := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "carol"))))
	createLoadBalancer(t, carol, lbOne)

	deleting := api.DeleteLoadBalancerParams{Project: web, Name: lbOne}
	if _, err := client.DeleteLoadBalancer(t.Context(), deleting); err != nil {
		t.Fatal(err)
	}
	getLB := func(ctx context.Context) (*api.LoadBalancer, error) {
		return client.GetLoadBalancer(ctx, api.GetLoadBalancerParams{Project: web, Name: lbOne})
	}
	if err := sdk.WaitForDeleted(t.Context(), getLB); err != nil {
		t.Fatal("wait for deleted:", err)
	}
	if _, err := getLB(t.Context()); !sdk.IsNotFound(err) {
		t.Fatalf("after wait for deleted: got %v, want not found", err)
	}

	// 读取出错时立即返回，不等到 ctx 结束。
	bounded, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	if _, err := sdk.WaitFor(bounded, getLB, func(*api.LoadBalancer) bool { return true }); !sdk.IsNotFound(err) {
		t.Fatalf("wait for a missing object: got %v, want not found at once", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	getProject := func(ctx context.Context) (*api.Project, error) {
		return client.GetProject(ctx, api.GetProjectParams{Project: web})
	}
	last, err := sdk.WaitFor(ctx, getProject, func(*api.Project) bool { return false })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("condition never met: got %v, want deadline exceeded", err)
	}
	if last == nil || last.Metadata.Name != web {
		t.Errorf("condition never met: last observed %+v, want the project", last)
	}
}

// TestRetryOnConflict：revision 过期（412）时重新执行读-改-写；其他错误与多次过期后返回错误。
func TestRetryOnConflict(t *testing.T) {
	c := start(t)
	client := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))))
	if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: web}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateLoadBalancerBackend(t.Context(), &api.CreateLoadBalancerBackend{Name: web},
		api.CreateLoadBalancerBackendParams{Project: web}); err != nil {
		t.Fatal(err)
	}
	// replace 读取 LoadBalancerBackend，期间另一个写入方先写，然后以读到的 revision 写入。
	writes := 0
	replace := func(ctx context.Context, interleave bool, port int) error {
		backend, err := client.GetLoadBalancerBackend(ctx, api.GetLoadBalancerBackendParams{Project: web, Name: web})
		if err != nil {
			return err
		}
		if interleave {
			other := backend.Spec
			writes++ // 每次写入不同的内容：相同的写入不产生新 revision。
			other.Endpoints = []api.Endpoint{{Address: "192.0.2.1", Port: api.Port(writes)}}
			if _, err := client.ReplaceLoadBalancerBackend(ctx, &api.ReplaceLoadBalancerBackend{Spec: other},
				api.ReplaceLoadBalancerBackendParams{Project: web, Name: web}); err != nil {
				return err
			}
		}
		spec := backend.Spec
		spec.Endpoints = append(spec.Endpoints, api.Endpoint{Address: "192.0.2.2", Port: api.Port(port)})
		_, err = client.ReplaceLoadBalancerBackend(ctx, &api.ReplaceLoadBalancerBackend{Spec: spec},
			api.ReplaceLoadBalancerBackendParams{Project: web, Name: web,
				IfMatch: api.NewOptString(backend.Metadata.Revision)})
		return err
	}

	attempts := 0
	err := sdk.RetryOnConflict(t.Context(), func() error {
		attempts++
		return replace(t.Context(), attempts == 1, 8080)
	})
	if err != nil || attempts != 2 {
		t.Fatalf("one interleaved write: %d attempts, %v; want 2 attempts and success", attempts, err)
	}
	backend, err := client.GetLoadBalancerBackend(t.Context(), api.GetLoadBalancerBackendParams{Project: web, Name: web})
	if err != nil {
		t.Fatal(err)
	}
	if got := backend.Spec.Endpoints; len(got) != 2 || got[0].Address != "192.0.2.1" || got[1].Port != 8080 {
		t.Errorf("endpoints %+v, want the other writer's endpoint kept and ours added", got)
	}

	attempts = 0
	err = sdk.RetryOnConflict(t.Context(), func() error {
		attempts++
		return replace(t.Context(), true, 9090)
	})
	if !sdk.IsConflict(err) || attempts != 5 {
		t.Errorf("always interleaved: %d attempts, %v; want 5 attempts and the conflict", attempts, err)
	}

	attempts = 0
	err = sdk.RetryOnConflict(t.Context(), func() error {
		attempts++
		_, err := client.CreateProject(t.Context(), &api.CreateProject{Name: web})
		return err
	})
	if !sdk.IsConflict(err) || attempts != 1 {
		t.Errorf("project exists (409): %d attempts, %v; want 1 attempt, not retried", attempts, err)
	}
}
