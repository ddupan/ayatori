//go:build integration

package server_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/projection"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/server"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	adminGroup = "ayatori-admins"
	team       = "team"
	web        = "web"
	endpointIP = "10.0.0.1"
)

// pool 有 6 个可分配地址：10.62.0.1–10.62.0.6。
var pool = address.Pool{Prefix: netip.MustParsePrefix("10.62.0.0/29")}

const (
	audience = "ayatori-test"
	// root 是部署方声明的管理员（server.Options.Admins），不经授权引擎。
	root = "root"
	// hostAgentID 是 LB 主机 agent 的 SPIFFE ID 模板（server.Options.HostAgents）。
	hostAgentID = "spiffe://lab.example.test/node/{host}/ayatori-lb-agent"
)

func start(t *testing.T, options broker.Options, configure ...func(*server.Options)) *testServer {
	t.Helper()
	dsn := testenv.PostgreSQLDatabase(t)
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal("open store:", err)
	}
	t.Cleanup(db.Close)
	engine, err := authz.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal("open authorization engine:", err)
	}
	t.Cleanup(engine.Close)

	resources := resource.New(db)
	loadBalancers := loadbalancer.New(db, pool)
	changes := broker.New(db, options)
	projector := &runningProjection{db: db, resources: resources, engine: engine}
	projector.start(t)
	t.Cleanup(projector.stop)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = changes.Run(ctx) })

	users, spire := authntest.NewIssuer(t), authntest.NewSPIRE(t, "lab.example.test")
	spire.Serve(t)
	authenticator, err := authn.New(authn.Config{Audience: audience, Users: users.Config(), Workloads: spire.Config(),
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal("authn:", err)
	}
	wg.Go(func() { _ = authenticator.Run(ctx) })
	authorizer := &settled{Engine: engine, projector: projector, resources: resources}
	hostAgents, err := server.ParseHostAgents(hostAgentID, "lab.example.test")
	if err != nil {
		t.Fatal(err)
	}
	serverOptions := server.Options{Authenticator: authenticator, Authorizer: authorizer, Projection: projector,
		Admins: []string{"user:" + root, "group:" + adminGroup}, HostAgents: hostAgents, Logger: slog.New(slog.DiscardHandler)}
	for _, f := range configure {
		f(&serverOptions)
	}
	handler, err := server.New(resources, loadBalancers, changes, serverOptions)
	if err != nil {
		t.Fatal("server:", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		srv.Close()
	})

	c := &testServer{url: srv.URL, http: srv.Client(), db: db, resources: resources, loadBalancers: loadBalancers, changes: changes,
		users: users, workloads: spire, engine: authorizer, projection: projector}
	rootClient := c.as(t, root)
	c.Client, c.token = rootClient.Client, rootClient.token
	return c
}

// runningProjection 是当前运行的投射：测试可以停下它，或换成一个新的（同主进程重启，水位从 0 开始）。
type runningProjection struct {
	db        *store.DB
	resources *resource.Store
	engine    *authz.Engine

	mu      sync.Mutex
	current *projection.Projector
	cancel  context.CancelFunc
	done    chan struct{}
}

func (r *runningProjection) start(t *testing.T) {
	t.Helper()
	p, err := projection.New(r.db, r.resources, r.engine, projection.Options{PollInterval: 20 * time.Millisecond,
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal("projection:", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.Run(ctx)
	}()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current, r.cancel, r.done = p, cancel, done
}

func (r *runningProjection) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancel()
	<-r.done
}

func (r *runningProjection) Projected() store.Revision {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current.Projected()
}

// settled 让每次检查先等投射追上当前 revision：测试的是 API 的授权语义，不受投射滞后影响。failing 模拟引擎出错。
type settled struct {
	*authz.Engine
	projector *runningProjection
	resources *resource.Store
	failing   atomic.Bool
}

var errEngine = errors.New("authorization engine unavailable")

func (s *settled) wait(ctx context.Context) error {
	if s.failing.Load() {
		return errEngine
	}
	current, err := s.resources.Revision(ctx)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.projector.Projected() < current {
		if time.Now().After(deadline) {
			return fmt.Errorf("projection stuck at %d, current %d", s.projector.Projected(), current)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

func (s *settled) Check(ctx context.Context, p authz.Principal, relation, object string, structure []authz.Tuple) (bool, error) {
	if err := s.wait(ctx); err != nil {
		return false, err
	}
	return s.Engine.Check(ctx, p, relation, object, structure)
}

func (s *settled) ListObjects(ctx context.Context, p authz.Principal, typ, relation string) ([]string, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Engine.ListObjects(ctx, p, typ, relation)
}

type testServer struct {
	*api.Client
	// token 是 Client 使用的 bearer token。
	token         string
	url           string
	http          *http.Client
	db            *store.DB
	resources     *resource.Store
	loadBalancers *loadbalancer.Operations
	changes       *broker.Broker
	users         *authntest.Issuer
	workloads     *authntest.SPIRE
	engine        *settled
	projection    *runningProjection
}

func (c *testServer) userToken(t *testing.T, sub string, groups ...string) string {
	t.Helper()
	return c.users.Token(t, authntest.Claims{Subject: sub, Audience: audience, Groups: groups, Expiry: time.Now().Add(time.Hour)})
}

func (c *testServer) client(t *testing.T, token string) *testServer {
	t.Helper()
	client, err := api.NewClient(c.url, authntest.Bearer(token), api.WithClient(c.http))
	if err != nil {
		t.Fatal("client:", err)
	}
	other := *c
	other.Client, other.token = client, token
	return &other
}

// as 是以用户 sub（带 token 中的组）调用 API 的客户端。
func (c *testServer) as(t *testing.T, sub string, groups ...string) *testServer {
	t.Helper()
	return c.client(t, c.userToken(t, sub, groups...))
}

// asWorkload 是以 SPIFFE ID 调用 API 的客户端。
func (c *testServer) asWorkload(t *testing.T, id string) *testServer {
	t.Helper()
	return c.client(t, c.workloads.Token(t, authntest.Claims{Subject: id, Audience: audience, Expiry: time.Now().Add(time.Hour)}))
}

// stream 在后台读取事件。生成的客户端只在重连时使用 Next 的 ctx，读取阻塞时要靠关闭流来结束。
type stream struct {
	events chan api.LoadBalancerEvent
	errs   chan error
}

func watch(t *testing.T, c *testServer, params api.WatchLoadBalancersParams) *stream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	resp, err := c.WatchLoadBalancers(ctx, params)
	if err != nil {
		cancel()
		t.Fatal("watch:", err)
	}
	s := &stream{events: make(chan api.LoadBalancerEvent), errs: make(chan error, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			event, err := resp.Next(ctx)
			if err != nil {
				s.errs <- err
				return
			}
			select {
			case s.events <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = resp.Close()
		<-done
	})
	return s
}

func next(t *testing.T, s *stream) api.LoadBalancerEvent {
	t.Helper()
	select {
	case event := <-s.events:
		return event
	case err := <-s.errs:
		t.Fatal("next event:", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no event within 10s")
	}
	panic("unreachable")
}

func expectNothingMore(t *testing.T, s *stream) {
	t.Helper()
	select {
	case event := <-s.events:
		t.Fatalf("unexpected event %s %s", event.Event, event.Data.Metadata.Name)
	case err := <-s.errs:
		t.Fatal("stream ended:", err)
	case <-time.After(300 * time.Millisecond):
	}
}

func listRevision(t *testing.T, c *testServer) string {
	t.Helper()
	list, err := c.ListLoadBalancers(t.Context(), api.ListLoadBalancersParams{Project: team})
	if err != nil {
		t.Fatal("list:", err)
	}
	return list.Revision
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var problem *api.ProblemStatusCode
	if !errors.As(err, &problem) || problem.StatusCode != status {
		t.Fatalf("got error %v, want HTTP %d", err, status)
	}
}

func mustCreateProject(t *testing.T, c *testServer, name string) {
	t.Helper()
	if _, err := c.CreateProject(t.Context(), &api.CreateProject{Name: api.Name(name)}); err != nil {
		t.Fatal("create project:", err)
	}
}

func lbSpec(addr string, ports ...int32) api.LoadBalancerSpec {
	spec := api.LoadBalancerSpec{}
	if addr != "" {
		spec.Address = api.NewOptIPv4(netip.MustParseAddr(addr))
	}
	for _, port := range ports {
		spec.Ports = append(spec.Ports, api.LoadBalancerPort{Port: api.Port(port), BackendRef: api.BackendRef{Name: web}})
	}
	return spec
}

func createLB(ctx context.Context, c *testServer, project, name, addr string) (*api.LoadBalancer, error) {
	return c.CreateLoadBalancer(ctx, &api.CreateLoadBalancer{Name: api.Name(name), Spec: lbSpec(addr, 443)},
		api.CreateLoadBalancerParams{Project: api.Name(project)})
}

func mustCreateLB(t *testing.T, c *testServer, project, name, addr string) *api.LoadBalancer {
	t.Helper()
	lb, err := createLB(t.Context(), c, project, name, addr)
	if err != nil {
		t.Fatal("create loadbalancer:", err)
	}
	return lb
}

func TestConcurrentCreatesRequestingSameAddressOnlyOneSucceeds(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)

	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, errs[i] = createLB(t.Context(), c, team, "lb"+string(rune('a'+i)), "10.62.0.3")
		})
	}
	wg.Wait()

	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		wantStatus(t, err, http.StatusConflict)
	}
	if succeeded != 1 {
		t.Fatalf("%d creates succeeded, want exactly 1", succeeded)
	}
}

func TestConcurrentAutoAllocationsGetDistinctAddressesUntilPoolIsExhausted(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)

	const n = 6
	lbs := make([]*api.LoadBalancer, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			lbs[i], errs[i] = createLB(t.Context(), c, team, "lb"+string(rune('a'+i)), "")
		})
	}
	wg.Wait()

	seen := map[netip.Addr]bool{}
	for i, lb := range lbs {
		if errs[i] != nil {
			t.Fatal("create:", errs[i])
		}
		addr := lb.Status.Address
		if seen[addr] || !pool.Contains(addr) {
			t.Fatalf("address %s is duplicated or outside the pool; got %v", addr, seen)
		}
		seen[addr] = true
	}

	_, err := createLB(t.Context(), c, team, "overflow", "")
	wantStatus(t, err, http.StatusConflict)
}

func TestRequestedAddressOutsidePoolIsRejected(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)

	_, err := createLB(t.Context(), c, team, web, "10.62.1.1")
	wantStatus(t, err, http.StatusUnprocessableEntity)
}

func TestDeletingLoadBalancerKeepsItsAddress(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateLB(t, c, team, web, "10.62.0.2")

	params := api.DeleteLoadBalancerParams{Project: team, Name: web}
	deleted, err := c.DeleteLoadBalancer(t.Context(), params)
	if err != nil {
		t.Fatal("delete:", err)
	}
	if !deleted.Metadata.DeletionRequestedAt.Set {
		t.Fatal("deletionRequestedAt is not set")
	}
	again, err := c.DeleteLoadBalancer(t.Context(), params)
	if err != nil {
		t.Fatal("delete again:", err)
	}
	if again.Metadata.Revision != deleted.Metadata.Revision {
		t.Fatalf("repeated delete wrote again: revision %s -> %s", deleted.Metadata.Revision, again.Metadata.Revision)
	}

	_, err = createLB(t.Context(), c, team, otherProject, "10.62.0.2")
	wantStatus(t, err, http.StatusConflict)
	_, err = c.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: lbSpec("10.62.0.2", 80)},
		api.ReplaceLoadBalancerParams{Project: team, Name: web})
	wantStatus(t, err, http.StatusConflict)
}

func TestReplaceLoadBalancer(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	created := mustCreateLB(t, c, team, web, "")
	params := func(ifMatch string) api.ReplaceLoadBalancerParams {
		return api.ReplaceLoadBalancerParams{Project: team, Name: web, IfMatch: api.NewOptString(ifMatch)}
	}

	updated, err := c.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: lbSpec("", 443, 80)},
		params(created.Metadata.Revision))
	if err != nil {
		t.Fatal("replace:", err)
	}
	if updated.Metadata.Generation.Value != created.Metadata.Generation.Value+1 || len(updated.Spec.Ports) != 2 {
		t.Fatalf("replace did not apply: %+v", updated)
	}
	if updated.Status.Address != created.Status.Address {
		t.Fatalf("address changed from %s to %s", created.Status.Address, updated.Status.Address)
	}

	t.Run("stale revision", func(t *testing.T) {
		_, err := c.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: lbSpec("", 443)},
			params(created.Metadata.Revision))
		wantStatus(t, err, http.StatusPreconditionFailed)
	})
	t.Run("unchanged spec does not write", func(t *testing.T) {
		same, err := c.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: lbSpec("", 443, 80)},
			params(updated.Metadata.Revision))
		if err != nil {
			t.Fatal("replace:", err)
		}
		if same.Metadata.Revision != updated.Metadata.Revision {
			t.Fatalf("revision changed from %s to %s", updated.Metadata.Revision, same.Metadata.Revision)
		}
	})
	t.Run("address is immutable", func(t *testing.T) {
		_, err := c.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: lbSpec("10.62.0.5", 443)},
			params(updated.Metadata.Revision))
		wantStatus(t, err, http.StatusUnprocessableEntity)
	})
	t.Run("duplicate ports", func(t *testing.T) {
		_, err := c.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: lbSpec("", 443, 443)},
			params(updated.Metadata.Revision))
		wantStatus(t, err, http.StatusUnprocessableEntity)
	})
}

func TestProjectOwnsItsResources(t *testing.T) {
	c := start(t, broker.Options{})

	_, err := createLB(t.Context(), c, missing, web, "")
	wantStatus(t, err, http.StatusNotFound)

	mustCreateProject(t, c, team)
	_, err = c.CreateProject(t.Context(), &api.CreateProject{Name: team})
	wantStatus(t, err, http.StatusConflict)

	if _, err := c.CreateLoadBalancerBackend(t.Context(), &api.CreateLoadBalancerBackend{Name: web},
		api.CreateLoadBalancerBackendParams{Project: team}); err != nil {
		t.Fatal("create backend:", err)
	}
	_, err = c.CreateLoadBalancerBackend(t.Context(), &api.CreateLoadBalancerBackend{Name: web},
		api.CreateLoadBalancerBackendParams{Project: team})
	wantStatus(t, err, http.StatusConflict)
	err = c.DeleteProject(t.Context(), api.DeleteProjectParams{Project: team})
	wantStatus(t, err, http.StatusConflict)

	if err := c.DeleteLoadBalancerBackend(t.Context(), api.DeleteLoadBalancerBackendParams{Project: team, Name: web}); err != nil {
		t.Fatal("delete backend:", err)
	}
	if err := c.DeleteProject(t.Context(), api.DeleteProjectParams{Project: team}); err != nil {
		t.Fatal("delete project:", err)
	}
	_, err = c.GetProject(t.Context(), api.GetProjectParams{Project: team})
	wantStatus(t, err, http.StatusNotFound)
}

func TestBackendSpec(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	create := func(name string, spec api.LoadBalancerBackendSpec) (*api.LoadBalancerBackend, error) {
		return c.CreateLoadBalancerBackend(t.Context(), &api.CreateLoadBalancerBackend{Name: api.Name(name), Spec: spec},
			api.CreateLoadBalancerBackendParams{Project: team})
	}

	t.Run("defaults", func(t *testing.T) {
		b, err := create("defaults", api.LoadBalancerBackendSpec{
			Endpoints: []api.Endpoint{{Address: endpointIP, Port: 8080}, {Address: "web.example.internal", Port: 8080}},
		})
		if err != nil {
			t.Fatal("create:", err)
		}
		hc := b.Spec.HealthCheck.Value
		if b.Spec.ProxyProtocol.Value != api.LoadBalancerBackendSpecProxyProtocolNone || b.Spec.DrainTimeout.Value != 30*time.Second ||
			hc.Type.Value != api.HealthCheckTypeTCP || hc.Interval.Value != 5*time.Second ||
			hc.Timeout.Value != 3*time.Second || hc.HealthyThreshold.Value != 2 || hc.UnhealthyThreshold.Value != 3 {
			t.Fatalf("defaults not applied: %+v", b.Spec)
		}
		got, err := c.GetLoadBalancerBackend(t.Context(), api.GetLoadBalancerBackendParams{Project: team, Name: "defaults"})
		if err != nil {
			t.Fatal("get:", err)
		}
		if len(got.Spec.Endpoints) != 2 || got.Spec.HealthCheck.Value.Interval.Value != 5*time.Second {
			t.Fatalf("stored spec differs: %+v", got.Spec)
		}
	})

	invalid := map[string]api.LoadBalancerBackendSpec{
		"http-without-path": {HealthCheck: api.NewOptHealthCheck(api.HealthCheck{
			Type:     api.NewOptHealthCheckType(api.HealthCheckTypeHTTP),
			Interval: api.NewOptDuration(5 * time.Second), Timeout: api.NewOptDuration(3 * time.Second),
			HealthyThreshold: api.NewOptInt32(2), UnhealthyThreshold: api.NewOptInt32(3),
		})},
		"timeout-over-interval": {HealthCheck: api.NewOptHealthCheck(api.HealthCheck{
			Type:     api.NewOptHealthCheckType(api.HealthCheckTypeTCP),
			Interval: api.NewOptDuration(2 * time.Second), Timeout: api.NewOptDuration(3 * time.Second),
			HealthyThreshold: api.NewOptInt32(2), UnhealthyThreshold: api.NewOptInt32(3),
		})},
		"duplicate-endpoint": {Endpoints: []api.Endpoint{{Address: endpointIP, Port: 80}, {Address: endpointIP, Port: 80}}},
		"bad-address":        {Endpoints: []api.Endpoint{{Address: "Not_A_Host", Port: 80}}},
	}
	for name, spec := range invalid {
		t.Run(name, func(t *testing.T) {
			_, err := create(name, spec)
			wantStatus(t, err, http.StatusUnprocessableEntity)
		})
	}

	t.Run("schema violation", func(t *testing.T) {
		_, err := create("Upper", api.LoadBalancerBackendSpec{})
		if err == nil {
			t.Fatal("invalid name accepted")
		}
	})
}

func TestSchemaViolationIsBadRequest(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.url+"/v1/projects/team/loadbalancers",
		strings.NewReader(`{"name":"web","spec":{"ports":[{"port":70000,"backendRef":{"name":"web"}}]}}`))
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
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Content-Type") != "application/problem+json" {
		t.Fatalf("got %d %s, want 400 problem", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func TestWatchFromListRevisionSeesOnlyLaterChangesOfItsProject(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateProject(t, c, otherProject)
	mustCreateLB(t, c, team, "before", "")

	list, err := c.ListLoadBalancers(t.Context(), api.ListLoadBalancersParams{Project: team})
	if err != nil {
		t.Fatal("list:", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("list has %d items, want 1", len(list.Items))
	}

	mustCreateLB(t, c, team, web, "")
	mustCreateLB(t, c, otherProject, web, "")
	if _, err := c.ReplaceLoadBalancer(t.Context(), &api.ReplaceLoadBalancer{Spec: lbSpec("", 443, 80)},
		api.ReplaceLoadBalancerParams{Project: team, Name: web}); err != nil {
		t.Fatal("replace:", err)
	}
	if _, err := c.DeleteLoadBalancer(t.Context(), api.DeleteLoadBalancerParams{Project: team, Name: "before"}); err != nil {
		t.Fatal("delete:", err)
	}

	type seen struct {
		event api.LoadBalancerEventEvent
		name  api.Name
		ports int
	}
	want := []seen{
		{api.LoadBalancerEventEventADDED, web, 1},
		{api.LoadBalancerEventEventMODIFIED, web, 2},
		{api.LoadBalancerEventEventMODIFIED, "before", 1},
	}

	stream := watch(t, c, api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString(list.Revision)})
	ids := make([]string, 0, len(want))
	for i, w := range want {
		event := next(t, stream)
		got := seen{event.Event, event.Data.Metadata.Name, len(event.Data.Spec.Ports)}
		if got != w {
			t.Fatalf("event %d: got %+v, want %+v", i, got, w)
		}
		ids = append(ids, event.ID)
	}
	expectNothingMore(t, stream)

	t.Run("resume from an event id", func(t *testing.T) {
		resumed := watch(t, c, api.WatchLoadBalancersParams{Project: team, LastEventID: api.NewOptString(ids[0])})
		for i, w := range want[1:] {
			event := next(t, resumed)
			got := seen{event.Event, event.Data.Metadata.Name, len(event.Data.Spec.Ports)}
			if got != w {
				t.Fatalf("event %d: got %+v, want %+v", i, got, w)
			}
		}
	})
}

func TestWatchFromRevisionNoLongerRetainedIsGone(t *testing.T) {
	c := start(t, broker.Options{Window: 2})
	mustCreateProject(t, c, team)
	for _, name := range []string{"a", "b", "c", "d"} {
		mustCreateLB(t, c, team, name, "")
	}
	beforeLast := listRevision(t, c)
	mustCreateLB(t, c, team, "e", "")
	// 收到最后一次写入，说明 broker 已读到它，窗口已向前移动。
	caughtUp := watch(t, c, api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString(beforeLast)})
	if event := next(t, caughtUp); event.Data.Metadata.Name != "e" {
		t.Fatalf("got %s, want e", event.Data.Metadata.Name)
	}

	_, err := c.WatchLoadBalancers(t.Context(), api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString("0")})
	wantStatus(t, err, http.StatusGone)
}

func TestWatchWithMalformedRevisionIsBadRequest(t *testing.T) {
	c := start(t, broker.Options{})
	_, err := c.WatchLoadBalancers(t.Context(), api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString("x")})
	wantStatus(t, err, http.StatusBadRequest)
}
