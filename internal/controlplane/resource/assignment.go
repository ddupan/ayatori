package resource

import (
	"context"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

// HostAssignments 是 LB 主机的期望配置（ADR-0022）：每台主机都落地全部项目中未在删除的 LoadBalancer，引用的
// LoadBalancerBackend 已展开。Purge 表示主机删除中，没有分配：agent 清空本机配置后报告 purged。
type HostAssignments struct {
	Purge         bool
	LoadBalancers []loadbalancer.Snapshot
}

// Assignments 在一个快照中读出主机的分配，并给出该快照的 revision。
func (s *Store) Assignments(ctx context.Context, host string) (HostAssignments, store.Revision, error) {
	var out HostAssignments
	var revision store.Revision
	err := s.db.Read(ctx, func(tx pgx.Tx, current store.Revision) error {
		revision = current
		var deleting bool
		err := tx.QueryRow(ctx, `SELECT deletion_requested_at IS NOT NULL FROM load_balancer_hosts WHERE name = $1`,
			host).Scan(&deleting)
		if err := notFound(err, loadBalancerHosts.describe(host)); err != nil {
			return err
		}
		if deleting {
			out.Purge = true
			return nil
		}
		out.LoadBalancers, err = assigned(ctx, tx, `true`)
		return err
	})
	return out, revision, err
}

// Assignment 是 LoadBalancer 当前的分配；ok 为假表示它已不存在或在删除中，不再分配。
func (s *Store) Assignment(ctx context.Context, project, name string) (snapshot loadbalancer.Snapshot, ok bool, err error) {
	err = s.db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		snapshots, err := assigned(ctx, tx, `project = $1 AND name = $2`, project, name)
		if len(snapshots) == 1 {
			snapshot, ok = snapshots[0], true
		}
		return err
	})
	return snapshot, ok, err
}

// AssignmentsUsing 是项目中端口引用 backend 的 LoadBalancer 当前的分配。
func (s *Store) AssignmentsUsing(ctx context.Context, project, backend string) ([]loadbalancer.Snapshot, error) {
	var snapshots []loadbalancer.Snapshot
	err := s.db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		var err error
		snapshots, err = assigned(ctx, tx, `project = $1 AND spec->'ports' @> jsonb_build_array(jsonb_build_object('backend', $2::text))`,
			project, backend)
		return err
	})
	return snapshots, err
}

// Expand 按当前的 LoadBalancerBackend 展开 lb，用于已不再分配的 LoadBalancer 最后的分配。
func (s *Store) Expand(ctx context.Context, lb LoadBalancer) (loadbalancer.Snapshot, error) {
	var snapshot loadbalancer.Snapshot
	err := s.db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		backends, err := projectLoadBalancerBackends(ctx, tx, []string{lb.Meta.Project})
		snapshot = expand(lb, backends)
		return err
	})
	return snapshot, err
}

// assigned 展开满足 where 且未在删除的 LoadBalancer，按项目与名称排序。
func assigned(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]loadbalancer.Snapshot, error) {
	rows, err := tx.Query(ctx, `SELECT `+loadBalancers.columns+` FROM load_balancers
		WHERE deletion_requested_at IS NULL AND (`+where+`) ORDER BY project, name`, args...)
	if err != nil {
		return nil, err
	}
	lbs, err := pgx.CollectRows(rows, loadBalancers.scan)
	if err != nil {
		return nil, err
	}
	projects := make([]string, 0, len(lbs))
	for _, lb := range lbs {
		projects = append(projects, lb.Meta.Project)
	}
	backends, err := projectLoadBalancerBackends(ctx, tx, projects)
	if err != nil {
		return nil, err
	}
	snapshots := make([]loadbalancer.Snapshot, 0, len(lbs))
	for _, lb := range lbs {
		snapshots = append(snapshots, expand(lb, backends))
	}
	return snapshots, nil
}

// projectLoadBalancerBackends 以 project/name 为 key 读出这些项目的 LoadBalancerBackend。
func projectLoadBalancerBackends(ctx context.Context, tx pgx.Tx, projects []string) (map[string]LoadBalancerBackend, error) {
	rows, err := tx.Query(ctx, `SELECT `+loadBalancerBackends.columns+` FROM load_balancer_backends WHERE project = ANY($1)`, projects)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, loadBalancerBackends.scan)
	backends := make(map[string]LoadBalancerBackend, len(items))
	for _, b := range items {
		backends[b.Meta.key()] = b
	}
	return backends, err
}

// expand 是 lb 落地到主机的期望配置。引用的 LoadBalancerBackend 不存在时端口没有 endpoint，拒绝连接。
func expand(lb LoadBalancer, backends map[string]LoadBalancerBackend) loadbalancer.Snapshot {
	snapshot := loadbalancer.Snapshot{
		Owner:     address.Owner{Namespace: lb.Meta.Project, Name: lb.Meta.Name, UID: lb.Meta.UID.String()},
		Requested: lb.Spec.Address,
		Address:   lb.Address,
		Ports:     make([]loadbalancer.Port, 0, len(lb.Spec.Ports)),
	}
	for _, p := range lb.Spec.Ports {
		port := loadbalancer.Port{Port: p.Port, Backend: p.Backend, IdleTimeout: p.IdleTimeout, Endpoints: []loadbalancer.Endpoint{}}
		backend, ok := backends[Meta{Project: lb.Meta.Project, Name: p.Backend}.key()]
		if !ok {
			port.MissingBackend = true
			snapshot.Ports = append(snapshot.Ports, port)
			continue
		}
		spec := backend.Spec
		for _, e := range spec.Endpoints {
			port.Endpoints = append(port.Endpoints, loadbalancer.Endpoint{Address: e.Address, Port: e.Port})
		}
		port.ProxyProtocol = loadbalancer.ProxyProtocol(spec.ProxyProtocol)
		port.DrainTimeout = spec.DrainTimeout
		hc := spec.HealthCheck
		port.HealthCheck = loadbalancer.HealthCheck{Port: hc.Port, Path: hc.Path, ExpectedStatuses: hc.ExpectedStatuses,
			Interval: hc.Interval, Timeout: hc.Timeout, HealthyThreshold: hc.HealthyThreshold, UnhealthyThreshold: hc.UnhealthyThreshold}
		snapshot.Ports = append(snapshot.Ports, port)
	}
	return snapshot
}
