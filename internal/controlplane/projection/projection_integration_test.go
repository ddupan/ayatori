//go:build integration

package projection_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/projection"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	team     = "team"
	web      = "web"
	alice    = "user:alice"
	ops      = "group:ops"
	provider = "spiffe://lab.example.test/ns/ayatori/sa/cloud-provider"
	canGet   = "can_get"

	grantView  = "grant_view"
	grantEdit  = "grant_edit"
	grantAdmin = "grant_admin"
)

var (
	teamObject = resource.ProjectScope(team).String()
	webObject  = resource.LoadBalancerScope(team, web).String()
	teamTuple  = authz.Tuple{User: platformObject, Relation: "platform", Object: teamObject}
	webTuple   = authz.Tuple{User: teamObject, Relation: "project", Object: webObject}
)

// flakyEngine 在 failing 时拒绝写入，模拟授权引擎不可用；hold 之后的写入阻塞到 release，模拟慢写入。
type flakyEngine struct {
	*authz.Engine
	failing atomic.Bool

	mu      sync.Mutex
	held    chan struct{}
	entered chan struct{}
}

var errUnavailable = errors.New("engine unavailable")

func (e *flakyEngine) Write(ctx context.Context, writes, deletes []authz.Tuple) error {
	if e.failing.Load() {
		return errUnavailable
	}
	e.mu.Lock()
	held, entered := e.held, e.entered
	e.mu.Unlock()
	if held != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return e.Engine.Write(ctx, writes, deletes)
}

// hold 让之后的写入阻塞；返回的通道在第一次写入进入阻塞时收到信号。
func (e *flakyEngine) hold() (entered <-chan struct{}, release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	held, ch := make(chan struct{}), make(chan struct{}, 1)
	e.held, e.entered = held, ch
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			e.mu.Lock()
			e.held, e.entered = nil, nil
			e.mu.Unlock()
			close(held)
		})
	}
}

type world struct {
	dsn           string
	db            *store.DB
	resources     *resource.Store
	loadBalancers *loadbalancer.Operations
	engine        *flakyEngine
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dsn := testenv.PostgreSQLDatabase(t)
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	engine, err := authz.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	pool := address.Pool{Prefix: netip.MustParsePrefix("10.62.0.0/29")}
	return &world{dsn: dsn, db: db, resources: resource.New(db), loadBalancers: loadbalancer.New(db, pool), engine: &flakyEngine{Engine: engine}}
}

type running struct {
	*projection.Projector
	metrics *prometheus.Registry
	stop    func()
}

func (w *world) start(t *testing.T, options projection.Options) *running {
	t.Helper()
	registry := prometheus.NewRegistry()
	options.Metrics = registry
	options.PollInterval = 50 * time.Millisecond
	options.Logger = slog.New(slog.DiscardHandler)
	p, err := projection.New(w.db, w.resources, w.engine, options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.Run(ctx)
	}()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
		}
	}
	t.Cleanup(stop)
	return &running{Projector: p, metrics: registry, stop: stop}
}

func (r *running) metric(t *testing.T, name string) float64 {
	t.Helper()
	families, err := r.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == name {
			m := f.GetMetric()[0]
			if g := m.GetGauge(); g != nil {
				return g.GetValue()
			}
			return m.GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s not registered", name)
	return 0
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// caughtUp 等到当前 revision 之前的变更都已投射。
func (w *world) caughtUp(t *testing.T, p *running) {
	t.Helper()
	current, err := w.resources.Revision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, fmt.Sprintf("projection to reach revision %d", current), func() bool { return p.Projected() >= current })
}

func format(tuples []authz.Tuple) []string {
	out := make([]string, 0, len(tuples))
	for _, t := range tuples {
		out = append(out, t.User+" "+t.Relation+" "+t.Object)
	}
	slices.Sort(out)
	return out
}

// wantTuples 断言引擎中恰好是这些 tuples：多余的与缺少的都算失败。
func (w *world) wantTuples(t *testing.T, want ...authz.Tuple) {
	t.Helper()
	have, err := w.engine.Tuples(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got, exp := format(have), format(want); !slices.Equal(got, exp) {
		t.Fatalf("tuples:\n got  %s\n want %s", strings.Join(got, "\n      "), strings.Join(exp, "\n      "))
	}
}

// writing 是测试直接写入资源时的审计上下文。
func writing(t *testing.T) context.Context {
	return resource.ControlPlane(t.Context(), "test", "")
}

func (w *world) setUp(t *testing.T) {
	t.Helper()
	if _, err := w.resources.CreateProject(writing(t), team); err != nil {
		t.Fatal(err)
	}
	spec := loadbalancer.LoadBalancerSpec{Ports: []loadbalancer.Port{{Port: 80, Backend: web, IdleTimeout: time.Minute}}}
	if _, err := w.loadBalancers.CreateLoadBalancer(writing(t), team, web, spec); err != nil {
		t.Fatal(err)
	}
}

func (w *world) bind(t *testing.T, scope resource.Scope, role, subject string) resource.RoleBinding {
	t.Helper()
	b, err := w.resources.CreateRoleBinding(writing(t), scope, role, subject)
	if err != nil {
		t.Fatalf("bind %s to %s on %s: %v", role, subject, scope, err)
	}
	return b
}

func (w *world) unbind(t *testing.T, b resource.RoleBinding) {
	t.Helper()
	if err := w.resources.DeleteRoleBinding(writing(t), b.Scope(), b.ID); err != nil {
		t.Fatal(err)
	}
}

func (w *world) removeLB(t *testing.T) {
	t.Helper()
	lb, err := w.loadBalancers.DeleteLoadBalancer(writing(t), team, web, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.loadBalancers.RemoveLoadBalancer(writing(t), team, web, lb.Meta.UID); err != nil {
		t.Fatal(err)
	}
}

func mustObjectScope(t *testing.T, project, target string) resource.Scope {
	t.Helper()
	s, err := resource.ObjectScope(project, target)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// check 不传结构 tuples：结构关系也必须来自投射。
func (w *world) check(t *testing.T, p authn.Principal, relation, object string) bool {
	t.Helper()
	ok, err := w.engine.Check(t.Context(), p, relation, object, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestBindingsAndStructureTakeEffect(t *testing.T) {
	w := newWorld(t)
	p := w.start(t, projection.Options{})
	w.setUp(t)
	viewer := w.bind(t, resource.ProjectScope(team), "view", alice)
	w.bind(t, mustObjectScope(t, team, "loadbalancers/"+web), "edit", ops)
	w.bind(t, resource.ProjectScope(team), "service", provider)
	w.bind(t, resource.PlatformScope(), "admin", "group:platform-admins")
	w.caughtUp(t, p)

	workload, err := authn.Workload(provider)
	if err != nil {
		t.Fatal(err)
	}
	w.wantTuples(t, teamTuple, webTuple,
		authz.Tuple{User: alice, Relation: grantView, Object: teamObject},
		authz.Tuple{User: ops + "#member", Relation: grantEdit, Object: webObject},
		authz.Tuple{User: workload.Subject, Relation: "service", Object: teamObject},
		authz.Tuple{User: "group:platform-admins#member", Relation: grantAdmin, Object: platformObject},
	)
	for _, tc := range []struct {
		who      string
		p        authn.Principal
		relation string
		want     bool
	}{
		{"project viewer reads the load balancer", authn.User("alice"), canGet, true},
		{"project viewer cannot update it", authn.User("alice"), "can_update", false},
		{"group member edits the load balancer", authn.User("bob", "ops"), "can_update", true},
		{"service writes status", workload, "can_update_status", true},
		{"platform admin deletes it", authn.User("root", "platform-admins"), canDelete, true},
		{"stranger reads nothing", authn.User("mallory"), canGet, false},
	} {
		if got := w.check(t, tc.p, tc.relation, webObject); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.who, got, tc.want)
		}
	}

	w.unbind(t, viewer)
	w.caughtUp(t, p)
	if w.check(t, authn.User("alice"), canGet, webObject) {
		t.Fatal("revoked viewer still reads the load balancer")
	}
	if lag := p.metric(t, "ayatori_authz_projection_lag_revisions"); lag != 0 {
		t.Fatalf("lag after catching up: %v", lag)
	}
}

func TestRemovingObjectsWithdrawsTheirTuples(t *testing.T) {
	w := newWorld(t)
	p := w.start(t, projection.Options{})
	w.setUp(t)
	w.bind(t, mustObjectScope(t, team, "loadbalancers/"+web), "view", alice)
	w.bind(t, resource.ProjectScope(team), "edit", ops)
	w.caughtUp(t, p)

	w.removeLB(t)
	w.caughtUp(t, p)
	w.wantTuples(t, teamTuple, authz.Tuple{User: ops + "#member", Relation: grantEdit, Object: teamObject})

	if err := w.resources.DeleteProject(writing(t), team, nil); err != nil {
		t.Fatal(err)
	}
	w.caughtUp(t, p)
	w.wantTuples(t)
}

func TestRepairRemovesDrift(t *testing.T) {
	w := newWorld(t)
	p := w.start(t, projection.Options{Repair: 200 * time.Millisecond})
	w.setUp(t)
	w.bind(t, resource.ProjectScope(team), "view", alice)
	w.caughtUp(t, p)

	stray := authz.Tuple{User: "user:mallory", Relation: grantAdmin, Object: teamObject}
	if err := w.engine.Write(t.Context(), []authz.Tuple{stray}, []authz.Tuple{webTuple}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "drift to be repaired", func() bool {
		return !w.check(t, authn.User("mallory"), canGet, teamObject) && w.check(t, authn.User("alice"), canGet, webObject)
	})
	w.wantTuples(t, teamTuple, webTuple, authz.Tuple{User: alice, Relation: grantView, Object: teamObject})
}

func TestRestartConvergesOnChangesMadeWhileStopped(t *testing.T) {
	w := newWorld(t)
	first := w.start(t, projection.Options{})
	w.setUp(t)
	viewer := w.bind(t, resource.ProjectScope(team), "view", alice)
	w.caughtUp(t, first)
	first.stop()

	w.unbind(t, viewer)
	w.bind(t, resource.ProjectScope(team), "edit", ops)
	w.removeLB(t)
	stray := authz.Tuple{User: "user:mallory", Relation: grantAdmin, Object: teamObject}
	if err := w.engine.Write(t.Context(), []authz.Tuple{stray}, nil); err != nil {
		t.Fatal(err)
	}

	second := w.start(t, projection.Options{})
	w.caughtUp(t, second)
	w.wantTuples(t, teamTuple, authz.Tuple{User: ops + "#member", Relation: grantEdit, Object: teamObject})
}

func TestFailureHoldsTheWatermarkUntilChangesApply(t *testing.T) {
	w := newWorld(t)
	p := w.start(t, projection.Options{})
	w.setUp(t)
	w.caughtUp(t, p)
	before := p.Projected()

	w.engine.failing.Store(true)
	granted := w.bind(t, resource.ProjectScope(team), "view", alice)
	w.unbind(t, granted)
	w.bind(t, resource.ProjectScope(team), "edit", ops)
	eventually(t, "a failed attempt", func() bool {
		return p.metric(t, "ayatori_authz_projection_failures_total") > 0
	})
	if p.Projected() != before {
		t.Fatalf("watermark moved past changes that were not applied: %d -> %d", before, p.Projected())
	}
	eventually(t, "lag to report the unapplied changes", func() bool {
		return p.metric(t, "ayatori_authz_projection_lag_revisions") >= 3
	})

	w.engine.failing.Store(false)
	w.caughtUp(t, p)
	w.wantTuples(t, teamTuple, webTuple, authz.Tuple{User: ops + "#member", Relation: grantEdit, Object: teamObject})
	eventually(t, "lag to return to zero", func() bool {
		return p.metric(t, "ayatori_authz_projection_lag_revisions") == 0
	})
}

// 投射正在应用一个变更时，之后的变更被压缩：下一次读取变更日志发现缺口，必须从事实修复，
// 而不是把水位推到当前 revision 却漏掉被压缩的变更。
func TestChangesCompactedWhileApplyingAreRepairedFromFacts(t *testing.T) {
	w := newWorld(t)
	p := w.start(t, projection.Options{})
	w.setUp(t)
	w.caughtUp(t, p)

	entered, release := w.engine.hold()
	defer release()
	w.bind(t, resource.ProjectScope(team), "view", alice)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("projection never tried to apply the binding")
	}
	w.bind(t, resource.ProjectScope(team), "edit", ops)
	w.removeLB(t)
	if err := w.db.Compact(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	release()

	w.caughtUp(t, p)
	w.wantTuples(t, teamTuple,
		authz.Tuple{User: alice, Relation: grantView, Object: teamObject},
		authz.Tuple{User: ops + "#member", Relation: grantEdit, Object: teamObject})
	if failures := p.metric(t, "ayatori_authz_projection_failures_total"); failures != 0 {
		t.Fatalf("compaction was handled as a failure: %v", failures)
	}
}

const (
	lbAgent        = "spiffe://lab.example.test/node/lb-1/ayatori-lb-agent"
	canDelete      = "can_delete"
	platformObject = "platform:ayatori"
)

var hostObject = resource.LoadBalancerHostScope("lb-1").String()

func (w *world) registerHost(t *testing.T) {
	t.Helper()
	if _, err := w.loadBalancers.RegisterLoadBalancerHost(writing(t), "lb-1", loadbalancer.LoadBalancerHostSpec{Agent: lbAgent}); err != nil {
		t.Fatal(err)
	}
}

func hostTuples(t *testing.T) []authz.Tuple {
	t.Helper()
	agent, err := authn.Workload(lbAgent)
	if err != nil {
		t.Fatal(err)
	}
	return []authz.Tuple{
		{User: platformObject, Relation: "platform", Object: hostObject},
		{User: agent.Subject, Relation: "agent", Object: hostObject},
	}
}

// LB 主机的 agent 来自主机的声明，不是角色绑定：主机存在期间 agent 能读取与报告，主机移除后权限随之收回。
func TestHostAgentFollowsTheHost(t *testing.T) {
	w := newWorld(t)
	p := w.start(t, projection.Options{})
	w.registerHost(t)
	admins := w.bind(t, resource.PlatformScope(), "admin", "group:platform-admins")
	w.caughtUp(t, p)
	w.wantTuples(t, append(hostTuples(t), authz.Tuple{User: "group:platform-admins#member", Relation: grantAdmin,
		Object: platformObject})...)

	agent, err := authn.Workload(lbAgent)
	if err != nil {
		t.Fatal(err)
	}
	other, err := authn.Workload(provider)
	if err != nil {
		t.Fatal(err)
	}
	admin := authn.User("root", "platform-admins")
	for _, tc := range []struct {
		who      string
		p        authn.Principal
		relation string
		want     bool
	}{
		{"agent reads its host", agent, canGet, true},
		{"agent reports", agent, "can_report", true},
		{"agent cannot delete its host", agent, canDelete, false},
		{"another workload reads nothing", other, canGet, false},
		{"platform admin reads the host", admin, canGet, true},
		{"platform admin deletes the host", admin, canDelete, true},
		{"platform admin cannot report for the agent", admin, "can_report", false},
	} {
		if got := w.check(t, tc.p, tc.relation, hostObject); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.who, got, tc.want)
		}
	}

	if _, err := w.loadBalancers.DeleteLoadBalancerHost(writing(t), "lb-1", true); err != nil {
		t.Fatal(err)
	}
	w.unbind(t, admins)
	w.caughtUp(t, p)
	w.wantTuples(t)
}

// 重启后从事实重建：停机期间声明的主机，以及引擎中丢失的 agent tuple。
func TestHostAgentIsRebuiltFromFacts(t *testing.T) {
	w := newWorld(t)
	first := w.start(t, projection.Options{})
	first.stop()
	w.registerHost(t)
	second := w.start(t, projection.Options{Repair: 200 * time.Millisecond})
	w.caughtUp(t, second)
	w.wantTuples(t, hostTuples(t)...)

	if err := w.engine.Write(t.Context(), nil, hostTuples(t)[1:]); err != nil {
		t.Fatal(err)
	}
	agent, err := authn.Workload(lbAgent)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the agent tuple to be repaired", func() bool { return w.check(t, agent, canGet, hostObject) })
}
