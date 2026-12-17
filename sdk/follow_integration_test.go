//go:build integration

package sdk_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/controlplanetest"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/testenv"
	"go.ddupan.top/ayatori/sdk"
)

// relay 是 follower 与控制面之间的代理：可以拒绝请求（503）、切断连接，或改为转发到另一个控制面实例。
type relay struct {
	server *httptest.Server

	mu      sync.Mutex
	target  *controlplanetest.ControlPlane
	refused bool
}

func newRelay(t *testing.T, target *controlplanetest.ControlPlane) *relay {
	t.Helper()
	r := &relay{target: target}
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		target, refused := r.target, r.refused
		r.mu.Unlock()
		if refused {
			http.Error(w, "relay refused", http.StatusServiceUnavailable)
			return
		}
		u, err := url.Parse(target.URL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(target.CA)
		upstream := httputil.NewSingleHostReverseProxy(u)
		upstream.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
		upstream.ServeHTTP(w, req)
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *relay) environment() sdk.Environment {
	return sdk.Environment{Endpoint: r.server.URL, ClientID: controlplanetest.Audience,
		CA: certificatePEM(r.server.Certificate().Raw)}
}

// cut 切断现有连接并拒绝之后的请求，直到 restore。
func (r *relay) cut() {
	r.mu.Lock()
	r.refused = true
	r.mu.Unlock()
	r.server.CloseClientConnections()
}

func (r *relay) restore(target *controlplanetest.ControlPlane) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused, r.target = false, target
}

// token 是当前目标实例签发的 alice 的 token：切换实例后旧 token 被拒绝，客户端换新的。
func (r *relay) token(t *testing.T) sdk.Credentials {
	return credentialsFunc(func(context.Context, sdk.Environment) (string, error) {
		r.mu.Lock()
		target := r.target
		r.mu.Unlock()
		return target.UserToken(t, "alice"), nil
	})
}

type credentialsFunc func(context.Context, sdk.Environment) (string, error)

func (f credentialsFunc) Token(ctx context.Context, env sdk.Environment) (string, error) {
	return f(ctx, env)
}

type update[T any] struct {
	event sdk.Event[T]
	err   error
}

// follow 在后台遍历 seq，测试结束时停止。
func follow[T any](t *testing.T, seq func(context.Context) iter.Seq2[sdk.Event[T], error]) <-chan update[T] {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	updates := make(chan update[T])
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event, err := range seq(ctx) {
			select {
			case updates <- update[T]{event, err}:
			case <-ctx.Done():
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return updates
}

// next 返回下一个事件；errs 收到其间 Follow 报告的错误。
func next[T any](t *testing.T, updates <-chan update[T], errs *[]error) sdk.Event[T] {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case u := <-updates:
			if u.err != nil {
				*errs = append(*errs, u.err)
				continue
			}
			return u.event
		case <-timeout:
			t.Fatal("no event in 30s")
		}
	}
}

// nextError 等到 Follow 报告一个错误。
func nextError[T any](t *testing.T, updates <-chan update[T]) error {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case u := <-updates:
			if u.err != nil {
				return u.err
			}
			t.Fatalf("got %s event while the relay refuses requests", u.event.Type)
		case <-timeout:
			t.Fatal("no error in 30s")
		}
	}
}

func names(lbs []api.LoadBalancer) []string {
	out := make([]string, 0, len(lbs))
	for _, lb := range lbs {
		out = append(out, string(lb.Metadata.Name))
	}
	slices.Sort(out)
	return out
}

const (
	lbOne = "one"
	lbTwo = "two"
)

func createLoadBalancer(t *testing.T, c *sdk.Client, name string) {
	t.Helper()
	spec := api.LoadBalancerSpec{Ports: []api.LoadBalancerPort{{Port: 443, BackendRef: api.BackendRef{Name: web}}}}
	if _, err := c.CreateLoadBalancer(t.Context(), &api.CreateLoadBalancer{Name: api.Name(name), Spec: spec},
		api.CreateLoadBalancerParams{Project: web}); err != nil {
		t.Fatalf("create loadbalancer %s: %v", name, err)
	}
}

// TestFollow：Follow 先给出集合的全部对象，再给出之后的变更；断线后从最后收到的 revision 继续，不重新 list；
// 起点已不在保留范围内（410）时重新 list，再次给出全部对象。
func TestFollow(t *testing.T) {
	dsn := testenv.PostgreSQLDatabase(t)
	first := controlplanetest.Start(t, controlplanetest.Options{DSN: dsn, Admins: []string{alice}})
	admin := newClient(t, environment(first), sdk.WithCredentials(sdk.Token(first.UserToken(t, "alice"))))
	if _, err := admin.CreateProject(t.Context(), &api.CreateProject{Name: web}); err != nil {
		t.Fatal(err)
	}
	createLoadBalancer(t, admin, lbOne)

	r := newRelay(t, first)
	follower := newClient(t, r.environment(), sdk.WithCredentials(r.token(t)))
	updates := follow(t, func(ctx context.Context) iter.Seq2[sdk.Event[api.LoadBalancer], error] {
		return follower.FollowLoadBalancers(ctx, web)
	})
	var errs []error

	event := next(t, updates, &errs)
	if event.Type != sdk.Replaced || !slices.Equal(names(event.Objects), []string{lbOne}) {
		t.Fatalf("first event: %s %v, want REPLACED [one]", event.Type, names(event.Objects))
	}

	createLoadBalancer(t, admin, lbTwo)
	if event := next(t, updates, &errs); event.Type != sdk.Added || event.Object.Metadata.Name != lbTwo {
		t.Fatalf("after create: %s %s, want ADDED two", event.Type, event.Object.Metadata.Name)
	}
	two, err := admin.GetLoadBalancer(t.Context(), api.GetLoadBalancerParams{Project: web, Name: lbTwo})
	if err != nil {
		t.Fatal(err)
	}
	two.Spec.Ports[0].Port = 8443
	if _, err := admin.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: two.Spec},
		api.ReplaceLoadBalancerParams{Project: web, Name: lbTwo}); err != nil {
		t.Fatal(err)
	}
	event = next(t, updates, &errs)
	if event.Type != sdk.Modified || event.Object.Metadata.Name != lbTwo || event.Object.Spec.Ports[0].Port != 8443 {
		t.Fatalf("after replace: %s %s %+v, want MODIFIED two on port 8443", event.Type, event.Object.Metadata.Name,
			event.Object.Spec.Ports)
	}

	// 断线期间的变更在恢复后作为事件给出：从最后收到的 revision 继续 watch。
	r.cut()
	if err := nextError(t, updates); sdk.IsGone(err) {
		t.Fatalf("relay refused: got %v", err)
	}
	createLoadBalancer(t, admin, "three")
	r.restore(first)
	if event := next(t, updates, &errs); event.Type != sdk.Added || event.Object.Metadata.Name != "three" {
		t.Fatalf("after reconnecting: %s %s %v, want ADDED three (resumed, not relisted)", event.Type,
			event.Object.Metadata.Name, names(event.Objects))
	}

	// 另一个实例只保留压缩点之后的变更：从旧 revision watch 得到 410，重新 list。
	r.cut()
	_ = nextError(t, updates)
	createLoadBalancer(t, admin, "four")
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Compact(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	second := controlplanetest.Start(t, controlplanetest.Options{DSN: dsn, Admins: []string{alice}})
	errs = nil
	r.restore(second)
	event = next(t, updates, &errs)
	if event.Type != sdk.Replaced || !slices.Equal(names(event.Objects), []string{"four", "one", "three", "two"}) {
		t.Fatalf("after the start revision was compacted: %s %v, want REPLACED [four one three two]", event.Type,
			names(event.Objects))
	}
	if !slices.ContainsFunc(errs, sdk.IsGone) {
		t.Errorf("relisted without a 410 from the watch: errors %v", errs)
	}

	admin = newClient(t, environment(second), sdk.WithCredentials(sdk.Token(second.UserToken(t, "alice"))))
	deleting := api.DeleteLoadBalancerParams{Project: web, Name: lbOne}
	if _, err := admin.DeleteLoadBalancer(t.Context(), deleting); err != nil {
		t.Fatal(err)
	}
	for {
		event := next(t, updates, &errs)
		if event.Object.Metadata.Name != lbOne {
			t.Fatalf("while deleting one: %s %s", event.Type, event.Object.Metadata.Name)
		}
		if event.Type == sdk.Deleted {
			break
		}
		if event.Type != sdk.Modified {
			t.Fatalf("while deleting one: %s, want MODIFIED until DELETED", event.Type)
		}
	}
}

// TestFollowStops：调用方结束遍历或 ctx 结束时 Follow 返回。
func TestFollowStops(t *testing.T) {
	c := start(t)
	client := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))))
	if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: web}); err != nil {
		t.Fatal(err)
	}
	for event, err := range client.FollowLoadBalancers(t.Context(), web) {
		if err != nil {
			t.Fatal(err)
		}
		if event.Type != sdk.Replaced || len(event.Objects) != 0 {
			t.Fatalf("got %s %v, want REPLACED []", event.Type, names(event.Objects))
		}
		break
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for _, err := range client.FollowLoadBalancers(ctx, web) {
			if err != nil {
				t.Errorf("follow reported %v", err)
			}
		}
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("follow did not return after ctx ended")
	}
}
