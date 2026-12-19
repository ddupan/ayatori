package resource

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// AgentStaleAfter 内没有心跳的 agent 视为失联。
const AgentStaleAfter = time.Minute

// LoadBalancerHost 是一台 LB 主机，由它的 agent 注册（ADR-0022、ADR-0029）。agent 读取主机、
// 写入 status 与心跳；删除时 agent 清空本机配置后报告 purged，主机在同一写入中移除。
type LoadBalancerHost struct {
	Meta   Meta                   `json:"metadata"`
	Spec   LoadBalancerHostSpec   `json:"spec"`
	Status LoadBalancerHostStatus `json:"status"`
	// Agent 在读取时按心跳算出，不是对象的状态，不进入变更记录。
	Agent HostAgent `json:"-"`
	// Created 是主机创建时的 revision：同名重建的主机是新的集合，assignments 的 watch 不能从它之前开始。
	Created store.Revision `json:"-"`
}

type LoadBalancerHostSpec struct {
	// Agent 是 agent 的 SPIFFE ID，不可修改；一个 SPIFFE ID 只属于一台主机。
	Agent string `json:"agent"`
}

func (spec LoadBalancerHostSpec) validate() error {
	if _, err := spiffeid.FromString(spec.Agent); err != nil {
		return &InvalidError{Problems: []string{fmt.Sprintf("agent %q: %v", spec.Agent, err)}}
	}
	return nil
}

// LoadBalancerHostStatus 是 agent 报告的本机事实，整体替换。
type LoadBalancerHostStatus struct {
	Ready         bool               `json:"ready"`
	Reason        string             `json:"reason,omitempty"`
	VIPs          []HostVIP          `json:"vips,omitempty"`
	LoadBalancers []HostLoadBalancer `json:"loadBalancers,omitempty"`
	// Purged 表示删除中的主机已清空本机配置。
	Purged bool `json:"purged,omitempty"`
}

// HostVIP 中 Reason 是未宣告的原因：未宣告时必须给出，已宣告时没有。
type HostVIP struct {
	Address   netip.Addr `json:"address"`
	Announced bool       `json:"announced"`
	Reason    string     `json:"reason,omitempty"`
}

func (status LoadBalancerHostStatus) validate() error {
	var p problems
	for _, vip := range status.VIPs {
		if vip.Announced == (vip.Reason != "") {
			p.addf("vip %s: reason is given exactly when it is not announced", vip.Address)
		}
	}
	return p.err()
}

// HostLoadBalancer 是一个 LoadBalancer 在本机的代理配置事实。
type HostLoadBalancer struct {
	Project string       `json:"project"`
	Name    string       `json:"name"`
	UID     uuid.UUID    `json:"uid"`
	Digest  string       `json:"digest,omitempty"`
	Present bool         `json:"present"`
	Reload  string       `json:"reload"`
	Message string       `json:"message,omitempty"`
	Servers []HostServer `json:"servers,omitempty"`
}

type HostServer struct {
	Port         int32  `json:"port"`
	Address      string `json:"address"`
	EndpointPort int32  `json:"endpointPort"`
	State        string `json:"state"`
	CheckStatus  string `json:"checkStatus,omitempty"`
	CheckCode    int32  `json:"checkCode,omitempty"`
}

// HostAgent 是 agent 的在线状态：AgentStaleAfter 内有心跳即在线。
type HostAgent struct {
	LastSeen  *time.Time
	Connected bool
}

var loadBalancerHostColumns = fmt.Sprintf(`name, uid, revision, created_revision, created_at, deletion_requested_at, agent,
	status, last_seen, coalesce(last_seen > now() - make_interval(secs => %d), false)`, int(AgentStaleAfter.Seconds()))

func scanLoadBalancerHost(row pgx.CollectableRow) (LoadBalancerHost, error) {
	var h LoadBalancerHost
	err := row.Scan(&h.Meta.Name, &h.Meta.UID, &h.Meta.Revision, &h.Created, &h.Meta.CreatedAt, &h.Meta.DeletionRequestedAt,
		&h.Spec.Agent, &h.Status, &h.Agent.LastSeen, &h.Agent.Connected)
	return h, err
}

func loadBalancerHostName(name string) string { return fmt.Sprintf("loadbalancerhost %q", name) }

var selectLoadBalancerHost = `SELECT ` + loadBalancerHostColumns + ` FROM load_balancer_hosts WHERE name = $1`

// RegisterLoadBalancerHost 注册主机，spec.Agent 是注册它的 agent。同名主机已由同一 agent 持有（包括删除中）时
// 原样返回，不写入：agent 每次启动都注册，删除中的主机仍要由它清空本机配置。名字或 agent 已属于另一台主机时
// 返回 ErrAlreadyExists。
func (s *Store) RegisterLoadBalancerHost(ctx context.Context, name string, spec LoadBalancerHostSpec) (LoadBalancerHost, error) {
	if err := spec.validate(); err != nil {
		return LoadBalancerHost{}, err
	}
	var h LoadBalancerHost
	err := s.write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancerHost, loadBalancerHostName(name), selectLoadBalancerHost, name)
		switch {
		case err == nil && current.Spec.Agent == spec.Agent:
			h = current
			return nil
		case err == nil:
			return fmt.Errorf("%s belongs to agent %s: %w", loadBalancerHostName(name), current.Spec.Agent, ErrAlreadyExists)
		case !errors.Is(err, ErrNotFound):
			return err
		}
		rows, err := tx.Query(ctx, `INSERT INTO load_balancer_hosts (name, revision, created_revision, agent) VALUES ($1, $2, $2, $3)
			RETURNING `+loadBalancerHostColumns, name, tx.Revision(), spec.Agent)
		if err != nil {
			return err
		}
		if h, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancerHost); err != nil {
			return err
		}
		return record(tx, KindLoadBalancerHost, store.Added, h.Meta.key(), h)
	})
	switch constraint(err, uniqueViolation) {
	case "load_balancer_hosts_pkey":
		// 并发注册同名主机：另一个事务先提交了。
		return h, fmt.Errorf("%s: %w", loadBalancerHostName(name), ErrAlreadyExists)
	case "load_balancer_hosts_agent_key":
		return h, fmt.Errorf("agent %s already belongs to another host: %w", spec.Agent, ErrAlreadyExists)
	}
	return h, err
}

func (s *Store) GetLoadBalancerHost(ctx context.Context, name string) (LoadBalancerHost, error) {
	return get(ctx, s.db, scanLoadBalancerHost, loadBalancerHostName(name), selectLoadBalancerHost, name)
}

func (s *Store) ListLoadBalancerHosts(ctx context.Context) ([]LoadBalancerHost, store.Revision, error) {
	return list(ctx, s.db, scanLoadBalancerHost, `SELECT `+loadBalancerHostColumns+` FROM load_balancer_hosts ORDER BY name`)
}

// DeleteLoadBalancerHost 让主机进入删除流程，agent 报告 purged 后移除。force 时立即移除，返回移除前的最后状态。
func (s *Store) DeleteLoadBalancerHost(ctx context.Context, name string, force bool) (LoadBalancerHost, error) {
	var h LoadBalancerHost
	err := s.write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancerHost, loadBalancerHostName(name), selectLoadBalancerHost, name)
		if err != nil {
			return err
		}
		switch {
		case force:
			if current.Meta.DeletionRequestedAt == nil {
				now := time.Now()
				current.Meta.DeletionRequestedAt = &now
			}
			h = current
			return removeLoadBalancerHost(ctx, tx, h)
		case current.Meta.DeletionRequestedAt != nil:
			h = current
			return nil
		}
		rows, err := tx.Query(ctx, `UPDATE load_balancer_hosts SET deletion_requested_at = now(), revision = $2
			WHERE name = $1 RETURNING `+loadBalancerHostColumns, name, tx.Revision())
		if err != nil {
			return err
		}
		if h, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancerHost); err != nil {
			return err
		}
		return record(tx, KindLoadBalancerHost, store.Modified, h.Meta.key(), h)
	})
	return h, err
}

// UpdateLoadBalancerHostStatus 写入 agent 的报告；与当前相同时不写入。删除中的主机报告 purged 时在同一事务中
// 移除，返回移除前的最后状态。
func (s *Store) UpdateLoadBalancerHostStatus(ctx context.Context, name string, status LoadBalancerHostStatus) (LoadBalancerHost, error) {
	if err := status.validate(); err != nil {
		return LoadBalancerHost{}, err
	}
	var h LoadBalancerHost
	err := s.write(ctx, func(tx *store.Tx) error {
		current, err := lock(ctx, tx, scanLoadBalancerHost, loadBalancerHostName(name), selectLoadBalancerHost, name)
		if err != nil {
			return err
		}
		if status.Purged {
			if current.Meta.DeletionRequestedAt == nil {
				return &InvalidError{Problems: []string{"purged is only reported for a host being deleted"}}
			}
			h = current
			h.Status = status
			return removeLoadBalancerHost(ctx, tx, h)
		}
		if same, err := sameJSON(current.Status, status); err != nil || same {
			h = current
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE load_balancer_hosts SET status = $2, revision = $3
			WHERE name = $1 RETURNING `+loadBalancerHostColumns, name, status, tx.Revision())
		if err != nil {
			return err
		}
		if h, err = pgx.CollectExactlyOneRow(rows, scanLoadBalancerHost); err != nil {
			return err
		}
		return record(tx, KindLoadBalancerHost, store.Modified, h.Meta.key(), h)
	})
	return h, err
}

func removeLoadBalancerHost(ctx context.Context, tx *store.Tx, h LoadBalancerHost) error {
	if _, err := tx.Exec(ctx, `DELETE FROM load_balancer_hosts WHERE name = $1`, h.Meta.Name); err != nil {
		return err
	}
	return record(tx, KindLoadBalancerHost, store.Deleted, h.Meta.key(), h)
}

// HeartbeatLoadBalancerHost 记录 agent 在线。不是对象的写入：没有 revision、变更与审计记录。
func (s *Store) HeartbeatLoadBalancerHost(ctx context.Context, name string) error {
	return s.db.Unversioned(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE load_balancer_hosts SET last_seen = now() WHERE name = $1`, name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%s: %w", loadBalancerHostName(name), ErrNotFound)
		}
		return nil
	})
}

func hostExists(ctx context.Context, tx pgx.Tx, name string) error {
	var found bool
	err := tx.QueryRow(ctx, `SELECT true FROM load_balancer_hosts WHERE name = $1`, name).Scan(&found)
	return notFound(err, loadBalancerHostName(name))
}
