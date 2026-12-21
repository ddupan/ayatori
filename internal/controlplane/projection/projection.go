// Package projection 把授权依据的事实投射到授权引擎（ADR-0029「认证、授权与审计」）：角色绑定成为
// grant tuple，对象的结构（属于哪个项目、项目属于平台）成为结构 tuple。
//
// 投射按 revision 顺序应用变更日志，维护已投射的 revision（水位）：水位为 R 表示 R 及之前提交的变更
// （包括撤销）都已生效。启动时、变更日志过期时与定期用全量比对修复漂移。修复与应用在同一个循环中串行：
// 修复读取 revision R 的快照，之后从 R 继续应用变更；若与应用并发，修复可能把刚撤销的 tuple 写回。
package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// Engine 是被投射的授权引擎。Write 必须幂等：重放变更时会重复写入与删除。
type Engine interface {
	Write(ctx context.Context, writes, deletes []authz.Tuple) error
	Tuples(ctx context.Context) ([]authz.Tuple, error)
}

type Options struct {
	// Repair 是全量比对的间隔，默认 10 分钟。
	Repair time.Duration
	// PollInterval 是没有收到变更通知时重新读取变更日志的间隔，默认 1s。通知只用来提前唤醒。
	PollInterval time.Duration
	// Timeout 是每一步（读取变更、读取事实、写入引擎）的上限，默认 30s。
	Timeout time.Duration
	// Metrics 为空时不注册指标。
	Metrics prometheus.Registerer
	Logger  *slog.Logger
}

type Projector struct {
	db        *store.DB
	resources *resource.Store
	engine    Engine
	options   Options

	projected atomic.Int64
	lag       prometheus.Gauge
	failures  prometheus.Counter
}

func New(db *store.DB, resources *resource.Store, engine Engine, options Options) (*Projector, error) {
	if options.Repair <= 0 {
		options.Repair = 10 * time.Minute
	}
	if options.PollInterval <= 0 {
		options.PollInterval = time.Second
	}
	if options.Timeout <= 0 {
		options.Timeout = 30 * time.Second
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	options.Logger = options.Logger.With("component", "authz-projection")
	p := &Projector{
		db: db, resources: resources, engine: engine, options: options,
		lag: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "ayatori_authz_projection_lag_revisions",
			Help: "当前 revision 与已投射到授权引擎的 revision 之差；持续大于零表示授权变更（包括撤销）未生效。",
		}),
		failures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "ayatori_authz_projection_failures_total",
			Help: "投射失败后重试的次数。",
		}),
	}
	if options.Metrics != nil {
		for _, c := range []prometheus.Collector{p.lag, p.failures} {
			if err := options.Metrics.Register(c); err != nil {
				return nil, err
			}
		}
	}
	return p, nil
}

// Projected 是已投射的 revision：它及之前提交的变更都已在授权引擎中生效。启动后第一次修复完成前为 0。
func (p *Projector) Projected() store.Revision { return store.Revision(p.projected.Load()) }

// Run 投射到 ctx 结束。失败时按退避重试，水位停在最后一次成功处，滞后随新变更增长。
func (p *Projector) Run(ctx context.Context) error {
	backoff := time.Second
	for ctx.Err() == nil {
		before := p.Projected()
		err := p.follow(ctx)
		if ctx.Err() != nil {
			break
		}
		p.failures.Inc()
		p.updateLag(ctx)
		if p.Projected() > before {
			backoff = time.Second
		}
		p.options.Logger.Error("authorization projection failed; retrying",
			"error", err, "projected", p.Projected(), "retryIn", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
	return ctx.Err()
}

func (p *Projector) follow(ctx context.Context) error {
	listener, err := p.db.Listen(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close(context.WithoutCancel(ctx)) }()
	if err := p.repair(ctx); err != nil {
		return err
	}
	nextRepair := time.Now().Add(p.options.Repair)
	for {
		if !time.Now().Before(nextRepair) {
			if err := p.repair(ctx); err != nil {
				return err
			}
			nextRepair = time.Now().Add(p.options.Repair)
		}
		if err := p.catchUp(ctx); err != nil {
			return err
		}
		wait, cancel := context.WithTimeout(ctx, min(p.options.PollInterval, time.Until(nextRepair)))
		err := listener.Wait(wait)
		timedOut := wait.Err() != nil
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !timedOut {
			return err
		}
	}
}

// catchUp 按 revision 顺序应用水位之后的变更，每完成一个 revision 推进一次水位。
func (p *Projector) catchUp(ctx context.Context) error {
	from := p.Projected()
	log, err := withTimeout(ctx, p.options.Timeout, func(ctx context.Context) (store.Log, error) {
		return p.db.ChangesAfter(ctx, from)
	})
	if err != nil {
		return err
	}
	p.lag.Set(float64(log.Current - from))
	if log.Compacted > from {
		p.options.Logger.Warn("changes since the projected revision were compacted; repairing",
			"projected", from, "compacted", log.Compacted)
		return p.repair(ctx)
	}
	for start := 0; start < len(log.Events); {
		revision := log.Events[start].Revision
		end := start
		var writes, deletes []authz.Tuple
		for ; end < len(log.Events) && log.Events[end].Revision == revision; end++ {
			w, d, err := effect(log.Events[end])
			if err != nil {
				return fmt.Errorf("revision %d: %w", revision, err)
			}
			writes, deletes = append(writes, w...), append(deletes, d...)
		}
		if err := p.write(ctx, writes, deletes); err != nil {
			return fmt.Errorf("revision %d: %w", revision, err)
		}
		p.advance(revision, log.Current)
		start = end
	}
	p.advance(log.Current, log.Current)
	return nil
}

// repair 让引擎与一个快照中的事实一致，并把水位设为快照的 revision。
func (p *Projector) repair(ctx context.Context) error {
	type snapshot struct {
		facts    resource.AuthorizationFacts
		revision store.Revision
	}
	snap, err := withTimeout(ctx, p.options.Timeout, func(ctx context.Context) (snapshot, error) {
		facts, revision, err := p.resources.AuthorizationFacts(ctx)
		return snapshot{facts, revision}, err
	})
	if err != nil {
		return err
	}
	want, err := desired(snap.facts)
	if err != nil {
		return err
	}
	have, err := withTimeout(ctx, p.options.Timeout, p.engine.Tuples)
	if err != nil {
		return err
	}
	writes, deletes := diff(want, have)
	if len(writes) > 0 || len(deletes) > 0 {
		p.options.Logger.Warn("authorization engine drifted from the recorded facts; repairing",
			"revision", snap.revision, "missing", len(writes), "unexpected", len(deletes))
	}
	if err := p.write(ctx, writes, deletes); err != nil {
		return err
	}
	p.projected.Store(int64(snap.revision))
	p.updateLag(ctx)
	return nil
}

func (p *Projector) write(ctx context.Context, writes, deletes []authz.Tuple) error {
	if len(writes) == 0 && len(deletes) == 0 {
		return nil
	}
	_, err := withTimeout(ctx, p.options.Timeout, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, p.engine.Write(ctx, writes, deletes)
	})
	return err
}

func (p *Projector) advance(projected, current store.Revision) {
	p.projected.Store(int64(projected))
	p.lag.Set(float64(current - projected))
}

// updateLag 在没有读到变更日志时（修复后、失败后）按当前 revision 刷新滞后。读取失败时保留旧值，由失败计数报告。
func (p *Projector) updateLag(ctx context.Context) {
	current, err := withTimeout(ctx, p.options.Timeout, p.resources.Revision)
	if err == nil {
		p.lag.Set(float64(current - p.Projected()))
	}
}

func withTimeout[T any](ctx context.Context, timeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return fn(ctx)
}

// effect 是一个变更对引擎中 tuples 的影响。
func effect(e store.Event) (writes, deletes []authz.Tuple, err error) {
	var tuples []authz.Tuple
	switch e.Kind {
	case resource.KindRoleBinding:
		var b resource.RoleBinding
		if err := json.Unmarshal(e.Object, &b); err != nil {
			return nil, nil, fmt.Errorf("decode role binding %s: %w", e.Key, err)
		}
		t, err := grant(b)
		if err != nil {
			return nil, nil, err
		}
		tuples = []authz.Tuple{t}
	case resource.KindProject:
		_, name, _ := resource.SplitKey(e.Key)
		tuples = []authz.Tuple{structure(resource.ProjectScope(name))}
	case loadbalancer.KindLoadBalancer:
		project, name, ok := resource.SplitKey(e.Key)
		if !ok {
			return nil, nil, fmt.Errorf("malformed load balancer key %q", e.Key)
		}
		tuples = []authz.Tuple{structure(resource.LoadBalancerScope(project, name))}
	case loadbalancer.KindLoadBalancerHost:
		var h loadbalancer.LoadBalancerHost
		if err := json.Unmarshal(e.Object, &h); err != nil {
			return nil, nil, fmt.Errorf("decode load balancer host %s: %w", e.Key, err)
		}
		if tuples, err = hostTuples(h.Meta.Name, h.Spec.Agent); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, nil
	}
	switch e.Type {
	case store.Added:
		return tuples, nil, nil
	case store.Deleted:
		return nil, tuples, nil
	default:
		// 修改不改变绑定（不可修改）、结构（对象不会换项目）与主机的 agent（不可修改）。
		return nil, nil, nil
	}
}

func desired(facts resource.AuthorizationFacts) ([]authz.Tuple, error) {
	out := make([]authz.Tuple, 0, len(facts.Objects)+len(facts.RoleBindings))
	for _, s := range facts.Objects {
		out = append(out, structure(s))
	}
	for _, b := range facts.RoleBindings {
		t, err := grant(b)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	for host, agent := range facts.Agents {
		t, err := agentTuple(host, agent)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// hostTuples 是 LB 主机在引擎中的 tuples：属于平台，agent 是声明的 SPIFFE ID。
func hostTuples(host, agent string) ([]authz.Tuple, error) {
	t, err := agentTuple(host, agent)
	return []authz.Tuple{structure(resource.LoadBalancerHostScope(host)), t}, err
}

func agentTuple(host, agent string) (authz.Tuple, error) {
	user, err := Subject(agent)
	if err != nil {
		return authz.Tuple{}, fmt.Errorf("load balancer host %s: %w", host, err)
	}
	return authz.Tuple{User: user, Relation: "agent", Object: resource.LoadBalancerHostScope(host).String()}, nil
}

// Structure 是从 s 到平台的结构 tuples。检查时作为 contextual tuples 传入：刚创建、尚未投射的对象与
// 不存在的对象一样按所在范围的授权求值。
func Structure(s resource.Scope) []authz.Tuple {
	var out []authz.Tuple
	for parent, ok := s.Parent(); ok; parent, ok = s.Parent() {
		out = append(out, structure(s))
		s = parent
	}
	return out
}

// structure 把范围连到包含它的范围；关系名是父对象的类型（model.fga 中的 platform、project）。
func structure(s resource.Scope) authz.Tuple {
	parent, _ := s.Parent()
	relation, _, _ := strings.Cut(parent.String(), ":")
	return authz.Tuple{User: parent.String(), Relation: relation, Object: s.String()}
}

// grant 是绑定在模型中的 tuple：service 是项目上的独立关系，其余角色投射为 grant_<role>。
func grant(b resource.RoleBinding) (authz.Tuple, error) {
	user, err := Subject(b.Subject)
	if err != nil {
		return authz.Tuple{}, fmt.Errorf("role binding %s: %w", b.ID, err)
	}
	relation := "grant_" + b.Role
	if b.Role == "service" {
		relation = "service"
	}
	return authz.Tuple{User: user, Relation: relation, Object: b.Scope().String()}, nil
}

var errSubject = errors.New("unknown subject form")

// Subject 把 API 上的主体映射为引擎中的用户：组以成员关系授予，workload 去掉 SPIFFE scheme。
func Subject(s string) (string, error) {
	switch {
	case strings.HasPrefix(s, "user:"):
		return s, nil
	case strings.HasPrefix(s, "group:"):
		return s + "#member", nil
	case strings.HasPrefix(s, "spiffe://"):
		w, err := authn.Workload(s)
		return w.Subject, err
	default:
		return "", fmt.Errorf("%w: %q", errSubject, s)
	}
}

func diff(want, have []authz.Tuple) (writes, deletes []authz.Tuple) {
	wanted := make(map[authz.Tuple]bool, len(want))
	for _, t := range want {
		wanted[t] = true
	}
	present := make(map[authz.Tuple]bool, len(have))
	for _, t := range have {
		present[t] = true
		if !wanted[t] {
			deletes = append(deletes, t)
		}
	}
	for t := range wanted {
		if !present[t] {
			writes = append(writes, t)
		}
	}
	return writes, deletes
}
