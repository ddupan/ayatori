package loadbalancer

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// AgentStaleAfter 内没有心跳的 agent 视为失联。
const AgentStaleAfter = time.Minute

// LoadBalancerHost 是一台 LB 主机，由它的 agent 注册（ADR-0022、ADR-0029）。agent 读取主机、
// 写入 status 与心跳；删除时 agent 清空本机配置后报告 purged，主机在同一写入中移除。
type LoadBalancerHost struct {
	Meta   resource.Meta          `json:"metadata"`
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
		return &resource.InvalidError{Problems: []string{fmt.Sprintf("agent %q: %v", spec.Agent, err)}}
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
	var p resource.Problems
	for _, vip := range status.VIPs {
		if vip.Announced == (vip.Reason != "") {
			p.Addf("vip %s: reason is given exactly when it is not announced", vip.Address)
		}
	}
	return p.Err()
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

func (h LoadBalancerHost) Metadata() resource.Meta { return h.Meta }

var loadBalancerHosts = resource.Table[LoadBalancerHost]{
	Kind: KindLoadBalancerHost, Name: "load_balancer_hosts",
	Columns: fmt.Sprintf(`name, uid, revision, created_revision, created_at, deletion_requested_at, agent,
	status, last_seen, coalesce(last_seen > now() - make_interval(secs => %d), false)`, int(AgentStaleAfter.Seconds())),
	Keys: resource.ByName,
	Scan: func(row pgx.CollectableRow) (LoadBalancerHost, error) {
		var h LoadBalancerHost
		err := row.Scan(&h.Meta.Name, &h.Meta.UID, &h.Meta.Revision, &h.Created, &h.Meta.CreatedAt, &h.Meta.DeletionRequestedAt,
			&h.Spec.Agent, &h.Status, &h.Agent.LastSeen, &h.Agent.Connected)
		return h, err
	},
	Describe: func(key ...any) string { return fmt.Sprintf("loadbalancerhost %q", key[0]) },
}

// RegisterLoadBalancerHost 注册主机，spec.Agent 是注册它的 agent。同名主机已由同一 agent 持有（包括删除中）时
// 原样返回，不写入：agent 每次启动都注册，删除中的主机仍要由它清空本机配置。名字或 agent 已属于另一台主机时
// 返回 resource.ErrAlreadyExists。
func (s *Operations) RegisterLoadBalancerHost(ctx context.Context, name string, spec LoadBalancerHostSpec) (LoadBalancerHost, error) {
	if err := spec.validate(); err != nil {
		return LoadBalancerHost{}, err
	}
	var h LoadBalancerHost
	err := resource.Write(ctx, s.db, func(tx *store.Tx) error {
		current, err := loadBalancerHosts.Lock(ctx, tx, name)
		switch {
		case err == nil && current.Spec.Agent == spec.Agent:
			h = current
			return nil
		case err == nil:
			return fmt.Errorf("%s belongs to agent %s: %w", loadBalancerHosts.Describe(name), current.Spec.Agent, resource.ErrAlreadyExists)
		case !errors.Is(err, resource.ErrNotFound):
			return err
		}
		// 并发注册同名主机时另一个事务先提交，插入得到 resource.ErrAlreadyExists。
		h, err = loadBalancerHosts.Insert(ctx, tx, `name, revision, created_revision, agent`,
			name, tx.Revision(), tx.Revision(), spec.Agent)
		return err
	})
	if resource.Constraint(err, resource.UniqueViolation) == "load_balancer_hosts_agent_key" {
		return h, fmt.Errorf("agent %s already belongs to another host: %w", spec.Agent, resource.ErrAlreadyExists)
	}
	return h, err
}

func (s *Operations) GetLoadBalancerHost(ctx context.Context, name string) (LoadBalancerHost, error) {
	return loadBalancerHosts.Get(ctx, s.db, name)
}

func (s *Operations) ListLoadBalancerHosts(ctx context.Context) ([]LoadBalancerHost, store.Revision, error) {
	return loadBalancerHosts.List(ctx, s.db, "", resource.NameColumn)
}

// DeleteLoadBalancerHost 让主机进入删除流程，agent 报告 purged 后移除。force 时立即移除，返回移除前的最后状态。
func (s *Operations) DeleteLoadBalancerHost(ctx context.Context, name string, force bool) (LoadBalancerHost, error) {
	var h LoadBalancerHost
	err := resource.Write(ctx, s.db, func(tx *store.Tx) error {
		if !force {
			var err error
			h, err = loadBalancerHosts.RequestDeletion(ctx, tx, nil, name)
			return err
		}
		current, err := loadBalancerHosts.Lock(ctx, tx, name)
		if err != nil {
			return err
		}
		if current.Meta.DeletionRequestedAt == nil {
			now := time.Now()
			current.Meta.DeletionRequestedAt = &now
		}
		h = current
		return loadBalancerHosts.Remove(ctx, tx, h)
	})
	return h, err
}

// UpdateLoadBalancerHostStatus 写入 agent 的报告；与当前相同时不写入。删除中的主机报告 purged 时在同一事务中
// 移除，返回移除前的最后状态。
func (s *Operations) UpdateLoadBalancerHostStatus(ctx context.Context, name string, status LoadBalancerHostStatus) (LoadBalancerHost, error) {
	if err := status.validate(); err != nil {
		return LoadBalancerHost{}, err
	}
	var h LoadBalancerHost
	err := resource.Write(ctx, s.db, func(tx *store.Tx) error {
		current, err := loadBalancerHosts.Lock(ctx, tx, name)
		if err != nil {
			return err
		}
		if status.Purged {
			if current.Meta.DeletionRequestedAt == nil {
				return &resource.InvalidError{Problems: []string{"purged is only reported for a host being deleted"}}
			}
			h = current
			h.Status = status
			return loadBalancerHosts.Remove(ctx, tx, h)
		}
		if same, err := resource.SameJSON(current.Status, status); err != nil || same {
			h = current
			return err
		}
		h, err = loadBalancerHosts.Update(ctx, tx, current, `status = $1`, status)
		return err
	})
	return h, err
}

// HeartbeatLoadBalancerHost 记录 agent 在线。不是对象的写入：没有 revision、变更与审计记录。
func (s *Operations) HeartbeatLoadBalancerHost(ctx context.Context, name string) error {
	return s.db.Unversioned(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE load_balancer_hosts SET last_seen = now() WHERE name = $1`, name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%s: %w", loadBalancerHosts.Describe(name), resource.ErrNotFound)
		}
		return nil
	})
}
