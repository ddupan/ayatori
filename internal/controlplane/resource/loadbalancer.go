package resource

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

// LoadBalancer 是项目中的 L4 TCP 入口。Address 是分配的 VIP，与对象在同一事务中写入，对象存续期间
// 不变，由唯一约束保证不与其他 LoadBalancer 重复。
type LoadBalancer struct {
	Meta    Meta               `json:"metadata"`
	Spec    LoadBalancerSpec   `json:"spec"`
	Address netip.Addr         `json:"address"`
	Status  LoadBalancerStatus `json:"status"`
	// Observed 是对象在各主机上的落地，读取时按主机 agent 的报告判定；不是对象的状态，不进入变更记录。
	Observed *loadbalancer.LoadBalancer `json:"-"`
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
	var p problems
	if spec.Address.IsValid() && !pool.Contains(spec.Address) {
		p.addf("address %s is not in the pool %s", spec.Address, pool.Prefix)
	}
	seen := map[int32]bool{}
	for _, port := range spec.Ports {
		if seen[port.Port] {
			p.addf("port %d is listed more than once", port.Port)
		}
		seen[port.Port] = true
		if port.IdleTimeout <= 0 {
			p.addf("port %d: idleTimeout must be positive", port.Port)
		}
	}
	return p.err()
}

const loadBalancerColumns = `project, name, uid, revision, generation, created_at, deletion_requested_at, spec, address, status`

func scanLoadBalancer(row pgx.CollectableRow) (LoadBalancer, error) {
	var lb LoadBalancer
	err := row.Scan(&lb.Meta.Project, &lb.Meta.Name, &lb.Meta.UID, &lb.Meta.Revision, &lb.Meta.Generation,
		&lb.Meta.CreatedAt, &lb.Meta.DeletionRequestedAt, &lb.Spec, &lb.Address, &lb.Status)
	return lb, err
}

func loadBalancerName(project, name string) string {
	return fmt.Sprintf("loadbalancer %s/%s", project, name)
}

const selectLoadBalancer = `SELECT ` + loadBalancerColumns + ` FROM load_balancers WHERE project = $1 AND name = $2`

// CreateLoadBalancer 在同一事务中分配 VIP 并创建对象。请求的地址已被占用时返回 ErrAddressInUse；
// 自动分配时取池中第一个空闲地址，池耗尽时返回 ErrPoolExhausted。
func (s *Store) CreateLoadBalancer(ctx context.Context, project, name string, spec LoadBalancerSpec) (LoadBalancer, error) {
	if err := spec.validate(s.pool); err != nil {
		return LoadBalancer{}, err
	}
	var lb LoadBalancer
	err := s.write(ctx, func(tx *store.Tx) error {
		addr := spec.Address
		if !addr.IsValid() {
			var err error
			if addr, err = s.nextAddress(ctx, tx); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `INSERT INTO load_balancers (project, name, revision, spec, address)
			VALUES ($1, $2, $3, $4, $5) RETURNING `+loadBalancerColumns, project, name, tx.Revision(), spec, addr)
		if err != nil {
			return err
		}
		if lb, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancer); err != nil {
			return err
		}
		if err := record(tx, KindLoadBalancer, store.Added, lb.Meta.key(), lb); err != nil {
			return err
		}
		return observe(ctx, tx, &lb)
	})
	switch constraint(err, uniqueViolation) {
	case "load_balancers_pkey":
		return lb, fmt.Errorf("%s: %w", loadBalancerName(project, name), ErrAlreadyExists)
	case "load_balancers_address_key":
		return lb, fmt.Errorf("%s: %w", spec.Address, ErrAddressInUse)
	}
	return lb, projectMissing(err, project)
}

// nextAddress 依赖写事务按 revision 行串行化：读到的占用在提交前不会被其他写入改变。
func (s *Store) nextAddress(ctx context.Context, tx *store.Tx) (netip.Addr, error) {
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

func (s *Store) GetLoadBalancer(ctx context.Context, project, name string) (LoadBalancer, error) {
	lbs, _, err := s.readLoadBalancers(ctx, `project = $1 AND name = $2`, project, name)
	if err != nil {
		return LoadBalancer{}, err
	}
	if len(lbs) == 0 {
		return LoadBalancer{}, fmt.Errorf("%s: %w", loadBalancerName(project, name), ErrNotFound)
	}
	return lbs[0], nil
}

func (s *Store) ListLoadBalancers(ctx context.Context, project string) ([]LoadBalancer, store.Revision, error) {
	return s.readLoadBalancers(ctx, `project = $1`, project)
}

// readLoadBalancers 在一个快照中读出满足 where 的对象并判定落地，按名称排序，并给出该快照的 revision。
func (s *Store) readLoadBalancers(ctx context.Context, where string, args ...any) ([]LoadBalancer, store.Revision, error) {
	var lbs []LoadBalancer
	var revision store.Revision
	err := s.db.Read(ctx, func(tx pgx.Tx, current store.Revision) error {
		revision = current
		rows, err := tx.Query(ctx, `SELECT `+loadBalancerColumns+` FROM load_balancers WHERE `+where+` ORDER BY name`, args...)
		if err != nil {
			return err
		}
		if lbs, err = pgx.CollectRows(rows, scanLoadBalancer); err != nil {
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
func (s *Store) ReplaceLoadBalancer(ctx context.Context, project, name string, spec LoadBalancerSpec,
	ifMatch *store.Revision) (LoadBalancer, error) {
	if err := spec.validate(s.pool); err != nil {
		return LoadBalancer{}, err
	}
	var lb LoadBalancer
	err := s.write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancer, loadBalancerName(project, name), selectLoadBalancer, project, name)
		if err != nil {
			return err
		}
		if err := checkRevision(ifMatch, current.Meta.Revision); err != nil {
			return err
		}
		if current.Meta.DeletionRequestedAt != nil {
			return fmt.Errorf("%s: %w", loadBalancerName(project, name), ErrDeleting)
		}
		if spec.Address != current.Spec.Address {
			return &InvalidError{Problems: []string{"address is immutable"}}
		}
		if same, err := sameJSON(current.Spec, spec); err != nil || same {
			lb = current
			if err != nil {
				return err
			}
			return observe(ctx, tx, &lb)
		}
		rows, err := tx.Query(ctx, `UPDATE load_balancers SET spec = $3, revision = $4, generation = generation + 1
			WHERE project = $1 AND name = $2 RETURNING `+loadBalancerColumns, project, name, spec, tx.Revision())
		if err != nil {
			return err
		}
		if lb, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancer); err != nil {
			return err
		}
		if err := record(tx, KindLoadBalancer, store.Modified, lb.Meta.key(), lb); err != nil {
			return err
		}
		return observe(ctx, tx, &lb)
	})
	return lb, err
}

// DeleteLoadBalancer 让对象进入删除流程；各主机与 DNS 清理完成后对象才消失，VIP 随之释放。
// 已在删除流程中时不再写入。
func (s *Store) DeleteLoadBalancer(ctx context.Context, project, name string, ifMatch *store.Revision) (LoadBalancer, error) {
	var lb LoadBalancer
	err := s.write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancer, loadBalancerName(project, name), selectLoadBalancer, project, name)
		if err != nil {
			return err
		}
		if err := checkRevision(ifMatch, current.Meta.Revision); err != nil {
			return err
		}
		if current.Meta.DeletionRequestedAt != nil {
			lb = current
			return observe(ctx, tx, &lb)
		}
		rows, err := tx.Query(ctx, `UPDATE load_balancers SET deletion_requested_at = now(), revision = $3
			WHERE project = $1 AND name = $2 RETURNING `+loadBalancerColumns, project, name, tx.Revision())
		if err != nil {
			return err
		}
		if lb, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancer); err != nil {
			return err
		}
		if err := record(tx, KindLoadBalancer, store.Modified, lb.Meta.key(), lb); err != nil {
			return err
		}
		return observe(ctx, tx, &lb)
	})
	return lb, err
}

// LoadBalancerKeys 返回全部 LoadBalancer 的 key（project/name）与读取时的 revision，供收敛循环全量入队。
func (s *Store) LoadBalancerKeys(ctx context.Context) ([]string, store.Revision, error) {
	return list(ctx, s.db, pgx.RowTo[string], `SELECT project || '/' || name FROM load_balancers`)
}

// UpdateLoadBalancerStatus 写入按 revision 时的对象算出的 status；对象此后被改过则返回
// ErrPreconditionFailed，由调用方按新对象重算。status 不变时不写入。
func (s *Store) UpdateLoadBalancerStatus(ctx context.Context, project, name string, revision store.Revision,
	status LoadBalancerStatus) error {
	err := s.write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancer, loadBalancerName(project, name), selectLoadBalancer, project, name)
		if err != nil {
			return err
		}
		if err := checkRevision(&revision, current.Meta.Revision); err != nil {
			return err
		}
		if current.Status == status {
			return nil
		}
		rows, err := tx.Query(ctx, `UPDATE load_balancers SET status = $3, revision = $4
			WHERE project = $1 AND name = $2 RETURNING `+loadBalancerColumns, project, name, status, tx.Revision())
		if err != nil {
			return err
		}
		lb, err := pgx.CollectExactlyOneRow(rows, scanLoadBalancer)
		if err != nil {
			return err
		}
		return record(tx, KindLoadBalancer, store.Modified, lb.Meta.key(), lb)
	})
	return err
}

// RemoveLoadBalancer 在清理完成后删除对象，VIP 随之释放。只删除 uid 相同且在删除流程中的对象：
// 同名重建的新对象不受影响。对象已不存在时什么也不做。
func (s *Store) RemoveLoadBalancer(ctx context.Context, project, name string, uid uuid.UUID) error {
	err := s.write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancer, loadBalancerName(project, name), selectLoadBalancer, project, name)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.Meta.UID != uid {
			return nil
		}
		if current.Meta.DeletionRequestedAt == nil {
			return fmt.Errorf("%s: removal requested before deletion", loadBalancerName(project, name))
		}
		if _, err := tx.Exec(ctx, `DELETE FROM load_balancers WHERE project = $1 AND name = $2`, project, name); err != nil {
			return err
		}
		if err := dropRoleBindings(ctx, tx, LoadBalancerScope(project, name)); err != nil {
			return err
		}
		return record(tx, KindLoadBalancer, store.Deleted, current.Meta.key(), current)
	})
	return err
}
