// Package loadbalancer 是控制面的 LoadBalancer 模块（ADR-0030）：LoadBalancer、LoadBalancerBackend、LB 主机与分配的
// 持久化与不变量。
package loadbalancer

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	domain "go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

// 变更记录中的 Kind。
const (
	KindLoadBalancerBackend = "LoadBalancerBackend"
	KindLoadBalancer        = "LoadBalancer"
	KindLoadBalancerHost    = "LoadBalancerHost"
)

var (
	ErrAddressInUse  = errors.New("address is in use")
	ErrPoolExhausted = errors.New("address pool is exhausted")
)

// Operations 执行 LoadBalancer、LoadBalancerBackend 与 LB 主机的读写。pool 是 LoadBalancer 的 VIP 地址池。
type Operations struct {
	db   *store.DB
	pool address.Pool
}

func New(db *store.DB, pool address.Pool) *Operations {
	return &Operations{db: db, pool: pool}
}

// LoadBalancer 是项目中的 L4 TCP 入口。Address 是分配的 VIP，与对象在同一事务中写入，对象存续期间
// 不变，由唯一约束保证不与其他 LoadBalancer 重复。
type LoadBalancer struct {
	Meta    resource.Meta      `json:"metadata"`
	Spec    LoadBalancerSpec   `json:"spec"`
	Address netip.Addr         `json:"address"`
	Status  LoadBalancerStatus `json:"status"`
	// Observed 是对象在各主机上的落地，读取时按主机 agent 的报告判定；不是对象的状态，不进入变更记录。
	Observed *domain.LoadBalancer `json:"-"`
}

// LoadBalancerStatus 是收敛循环观察到的事实，只由它写入。
type LoadBalancerStatus struct {
	// Hostname 是已确认指向 VIP 的 DNS 名称；未启用 DNS 或尚未发布时为空。
	Hostname string `json:"hostname,omitempty"`
}

type LoadBalancerSpec struct {
	// Address 是请求的 VIP；零值表示自动分配。不可变。
	Address netip.Addr `json:"address,omitzero"`
	Ports   []Port     `json:"ports"`
}

// Port 是 VIP 上的一个 TCP 端口；LoadBalancerBackend 是同项目 LoadBalancerBackend 的名称，不存在时该端口拒绝连接。
type Port struct {
	Name        string        `json:"name,omitempty"`
	Port        int32         `json:"port"`
	Backend     string        `json:"backend"`
	IdleTimeout time.Duration `json:"idleTimeout"`
}

func (spec LoadBalancerSpec) validate(pool address.Pool) error {
	var p resource.Problems
	if spec.Address.IsValid() && !pool.Contains(spec.Address) {
		p.Addf("address %s is not in the pool %s", spec.Address, pool.Prefix)
	}
	seen := map[int32]bool{}
	for _, port := range spec.Ports {
		if seen[port.Port] {
			p.Addf("port %d is listed more than once", port.Port)
		}
		seen[port.Port] = true
		if port.IdleTimeout <= 0 {
			p.Addf("port %d: idleTimeout must be positive", port.Port)
		}
	}
	return p.Err()
}

func (lb LoadBalancer) Metadata() resource.Meta { return lb.Meta }

var loadBalancers = resource.Table[LoadBalancer]{
	Kind: KindLoadBalancer, Name: "load_balancers",
	Columns: `project, name, uid, revision, generation, created_at, deletion_requested_at, spec, address, status`,
	Keys:    resource.ByProjectName,
	Scan: func(row pgx.CollectableRow) (LoadBalancer, error) {
		var lb LoadBalancer
		err := row.Scan(&lb.Meta.Project, &lb.Meta.Name, &lb.Meta.UID, &lb.Meta.Revision, &lb.Meta.Generation,
			&lb.Meta.CreatedAt, &lb.Meta.DeletionRequestedAt, &lb.Spec, &lb.Address, &lb.Status)
		return lb, err
	},
	Describe: func(key ...any) string { return fmt.Sprintf("loadbalancer %s/%s", key...) },
}

// CreateLoadBalancer 在同一事务中分配 VIP 并创建对象。请求的地址已被占用时返回 ErrAddressInUse；
// 自动分配时取池中第一个空闲地址，池耗尽时返回 ErrPoolExhausted。
func (s *Operations) CreateLoadBalancer(ctx context.Context, project, name string, spec LoadBalancerSpec) (LoadBalancer, error) {
	if err := spec.validate(s.pool); err != nil {
		return LoadBalancer{}, err
	}
	var lb LoadBalancer
	err := resource.Write(ctx, s.db, func(tx *store.Tx) error {
		addr := spec.Address
		if !addr.IsValid() {
			var err error
			if addr, err = s.nextAddress(ctx, tx); err != nil {
				return err
			}
		}
		var err error
		if lb, err = loadBalancers.Insert(ctx, tx, `project, name, revision, spec, address`,
			project, name, tx.Revision(), spec, addr); err != nil {
			return err
		}
		return observe(ctx, tx, &lb)
	})
	if resource.Constraint(err, resource.UniqueViolation) == "load_balancers_address_key" {
		return lb, fmt.Errorf("%s: %w", spec.Address, ErrAddressInUse)
	}
	return lb, resource.ProjectMissing(err, project)
}

// nextAddress 依赖写事务按 revision 行串行化：读到的占用在提交前不会被其他写入改变。
func (s *Operations) nextAddress(ctx context.Context, tx *store.Tx) (netip.Addr, error) {
	rows, err := tx.Query(ctx, `SELECT address FROM load_balancers WHERE address << $1`, s.pool.Prefix)
	if err != nil {
		return netip.Addr{}, err
	}
	addrs, err := pgx.CollectRows(rows, pgx.RowTo[netip.Addr])
	if err != nil {
		return netip.Addr{}, err
	}
	taken := make(map[netip.Addr]address.Owner, len(addrs))
	for _, addr := range addrs {
		taken[addr] = address.Owner{}
	}
	addr, ok := s.pool.Next(taken)
	if !ok {
		return netip.Addr{}, fmt.Errorf("%s: %w", s.pool.Prefix, ErrPoolExhausted)
	}
	return addr, nil
}

func (s *Operations) GetLoadBalancer(ctx context.Context, project, name string) (LoadBalancer, error) {
	lbs, _, err := s.readLoadBalancers(ctx, `project = $1 AND name = $2`, project, name)
	if err != nil {
		return LoadBalancer{}, err
	}
	if len(lbs) == 0 {
		return LoadBalancer{}, fmt.Errorf("%s: %w", loadBalancers.Describe(project, name), resource.ErrNotFound)
	}
	return lbs[0], nil
}

func (s *Operations) ListLoadBalancers(ctx context.Context, project string) ([]LoadBalancer, store.Revision, error) {
	return s.readLoadBalancers(ctx, `project = $1`, project)
}

// readLoadBalancers 在一个快照中读出满足 where 的对象并判定落地，按名称排序，并给出该快照的 revision。
func (s *Operations) readLoadBalancers(ctx context.Context, where string, args ...any) ([]LoadBalancer, store.Revision, error) {
	var lbs []LoadBalancer
	var revision store.Revision
	err := s.db.Read(ctx, func(tx pgx.Tx, current store.Revision) error {
		revision = current
		rows, err := tx.Query(ctx, `SELECT `+loadBalancers.Columns+` FROM load_balancers WHERE `+where+` ORDER BY name`, args...)
		if err != nil {
			return err
		}
		if lbs, err = pgx.CollectRows(rows, loadBalancers.Scan); err != nil {
			return err
		}
		observing := make([]*LoadBalancer, len(lbs))
		for i := range lbs {
			observing[i] = &lbs[i]
		}
		return observe(ctx, tx, observing...)
	})
	return lbs, revision, err
}

// ReplaceLoadBalancer 整体替换 spec。address 不可变；删除中的对象不可修改；spec 不变时不写入。
func (s *Operations) ReplaceLoadBalancer(ctx context.Context, project, name string, spec LoadBalancerSpec,
	ifMatch *store.Revision) (LoadBalancer, error) {
	if err := spec.validate(s.pool); err != nil {
		return LoadBalancer{}, err
	}
	var lb LoadBalancer
	err := resource.Write(ctx, s.db, func(tx *store.Tx) error {
		current, err := loadBalancers.Writable(ctx, tx, ifMatch, project, name)
		if err != nil {
			return err
		}
		if spec.Address != current.Spec.Address {
			return &resource.InvalidError{Problems: []string{"address is immutable"}}
		}
		if lb, err = loadBalancers.ReplaceSpec(ctx, tx, current, current.Spec, spec); err != nil {
			return err
		}
		return observe(ctx, tx, &lb)
	})
	return lb, err
}

// DeleteLoadBalancer 让对象进入删除流程；各主机与 DNS 清理完成后对象才消失，VIP 随之释放。
// 已在删除流程中时不再写入。
func (s *Operations) DeleteLoadBalancer(ctx context.Context, project, name string, ifMatch *store.Revision) (LoadBalancer, error) {
	var lb LoadBalancer
	err := resource.Write(ctx, s.db, func(tx *store.Tx) error {
		var err error
		if lb, err = loadBalancers.RequestDeletion(ctx, tx, ifMatch, project, name); err != nil {
			return err
		}
		return observe(ctx, tx, &lb)
	})
	return lb, err
}

// LoadBalancerKeys 返回全部 LoadBalancer 的 key（project/name）与读取时的 revision，供收敛循环全量入队。
func (s *Operations) LoadBalancerKeys(ctx context.Context) ([]string, store.Revision, error) {
	return resource.List(ctx, s.db, pgx.RowTo[string], `SELECT project || '/' || name FROM load_balancers`)
}

// UpdateLoadBalancerStatus 写入按 revision 时的对象算出的 status；对象此后被改过则返回
// resource.ErrPreconditionFailed，由调用方按新对象重算。status 不变时不写入。
func (s *Operations) UpdateLoadBalancerStatus(ctx context.Context, project, name string, revision store.Revision,
	status LoadBalancerStatus) error {
	return resource.Write(ctx, s.db, func(tx *store.Tx) error {
		current, err := loadBalancers.Lock(ctx, tx, project, name)
		if err != nil {
			return err
		}
		if err := resource.CheckRevision(&revision, current.Meta.Revision); err != nil {
			return err
		}
		if current.Status == status {
			return nil
		}
		_, err = loadBalancers.Update(ctx, tx, current, `status = $1`, status)
		return err
	})
}

// RemoveLoadBalancer 在清理完成后删除对象，VIP 随之释放。只删除 uid 相同且在删除流程中的对象：
// 同名重建的新对象不受影响。对象已不存在时什么也不做。
func (s *Operations) RemoveLoadBalancer(ctx context.Context, project, name string, uid uuid.UUID) error {
	return resource.Write(ctx, s.db, func(tx *store.Tx) error {
		current, err := loadBalancers.Lock(ctx, tx, project, name)
		if errors.Is(err, resource.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.Meta.UID != uid {
			return nil
		}
		if current.Meta.DeletionRequestedAt == nil {
			return fmt.Errorf("%s: removal requested before deletion", loadBalancers.Describe(project, name))
		}
		if err := resource.DropRoleBindings(ctx, tx, resource.LoadBalancerScope(project, name)); err != nil {
			return err
		}
		return loadBalancers.Remove(ctx, tx, current)
	})
}
