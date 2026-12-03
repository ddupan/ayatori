package resource

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
)

// LoadBalancer 是项目中的 L4 TCP 入口。Address 是分配的 VIP，与对象在同一事务中写入，对象存续期间
// 不变，由唯一约束保证不与其他 LoadBalancer 重复。
type LoadBalancer struct {
	Meta    Meta             `json:"metadata"`
	Spec    LoadBalancerSpec `json:"spec"`
	Address netip.Addr       `json:"address"`
}

type LoadBalancerSpec struct {
	// Address 是请求的 VIP；零值表示自动分配。不可变。
	Address netip.Addr `json:"address,omitzero"`
	Ports   []Port     `json:"ports"`
}

// Port 是 VIP 上的一个 TCP 端口；Backend 是同项目 Backend 的名称，不存在时该端口拒绝连接。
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

const loadBalancerColumns = `project, name, uid, revision, generation, created_at, deletion_requested_at, spec, address`

func scanLoadBalancer(row pgx.CollectableRow) (LoadBalancer, error) {
	var lb LoadBalancer
	err := row.Scan(&lb.Meta.Project, &lb.Meta.Name, &lb.Meta.UID, &lb.Meta.Revision, &lb.Meta.Generation,
		&lb.Meta.CreatedAt, &lb.Meta.DeletionRequestedAt, &lb.Spec, &lb.Address)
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
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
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
		return record(tx, KindLoadBalancer, store.Added, lb.Meta.key(), lb)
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
	return get(ctx, s.db, scanLoadBalancer, loadBalancerName(project, name), selectLoadBalancer, project, name)
}

func (s *Store) ListLoadBalancers(ctx context.Context, project string) ([]LoadBalancer, store.Revision, error) {
	return list(ctx, s.db, scanLoadBalancer,
		`SELECT `+loadBalancerColumns+` FROM load_balancers WHERE project = $1 ORDER BY name`, project)
}

// ReplaceLoadBalancer 整体替换 spec。address 不可变；删除中的对象不可修改；spec 不变时不写入。
func (s *Store) ReplaceLoadBalancer(ctx context.Context, project, name string, spec LoadBalancerSpec,
	ifMatch *store.Revision) (LoadBalancer, error) {
	if err := spec.validate(s.pool); err != nil {
		return LoadBalancer{}, err
	}
	var lb LoadBalancer
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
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
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE load_balancers SET spec = $3, revision = $4, generation = generation + 1
			WHERE project = $1 AND name = $2 RETURNING `+loadBalancerColumns, project, name, spec, tx.Revision())
		if err != nil {
			return err
		}
		if lb, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancer); err != nil {
			return err
		}
		return record(tx, KindLoadBalancer, store.Modified, lb.Meta.key(), lb)
	})
	return lb, err
}

// DeleteLoadBalancer 让对象进入删除流程；各主机与 DNS 清理完成后对象才消失，VIP 随之释放。
// 已在删除流程中时不再写入。
func (s *Store) DeleteLoadBalancer(ctx context.Context, project, name string, ifMatch *store.Revision) (LoadBalancer, error) {
	var lb LoadBalancer
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancer, loadBalancerName(project, name), selectLoadBalancer, project, name)
		if err != nil {
			return err
		}
		if err := checkRevision(ifMatch, current.Meta.Revision); err != nil {
			return err
		}
		if current.Meta.DeletionRequestedAt != nil {
			lb = current
			return nil
		}
		rows, err := tx.Query(ctx, `UPDATE load_balancers SET deletion_requested_at = now(), revision = $3
			WHERE project = $1 AND name = $2 RETURNING `+loadBalancerColumns, project, name, tx.Revision())
		if err != nil {
			return err
		}
		if lb, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancer); err != nil {
			return err
		}
		return record(tx, KindLoadBalancer, store.Modified, lb.Meta.key(), lb)
	})
	return lb, err
}
