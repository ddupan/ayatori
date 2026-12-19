package loadbalancer

import (
	"context"
	"errors"
	"net/netip"
	"slices"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/store"
	domain "go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

var errAgentNotReporting = errors.New("agent 未报告")

// ObserveLoadBalancer 按当前的主机报告与 LoadBalancerBackend 判定 lb 的落地，用于变更记录中的对象。
func (s *Operations) ObserveLoadBalancer(ctx context.Context, lb LoadBalancer) (LoadBalancer, error) {
	err := s.db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		return observe(ctx, tx, &lb)
	})
	return lb, err
}

// observe 让聚合按各主机 agent 的报告判定 lbs 在每台主机上的落地（ADR-0022），在读出对象的事务中调用：
// 对象、LoadBalancerBackend 与主机报告出自同一快照。删除中的主机也参与：清空本机配置之前它仍可能宣告 VIP。
func observe(ctx context.Context, tx pgx.Tx, lbs ...*LoadBalancer) error {
	if len(lbs) == 0 {
		return nil
	}
	projects := make([]string, 0, len(lbs))
	for _, lb := range lbs {
		projects = append(projects, lb.Meta.Project)
	}
	backends, err := projectLoadBalancerBackends(ctx, tx, projects)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT `+loadBalancerHosts.Columns+` FROM load_balancer_hosts ORDER BY name`)
	if err != nil {
		return err
	}
	hosts, err := pgx.CollectRows(rows, loadBalancerHosts.Scan)
	if err != nil {
		return err
	}
	for _, lb := range lbs {
		lb.Observed = observed(*lb, backends, hosts)
	}
	return nil
}

func observed(lb LoadBalancer, backends map[string]LoadBalancerBackend, hosts []LoadBalancerHost) *domain.LoadBalancer {
	aggregate := domain.Reconstitute(expand(lb, backends))
	// VIP 在创建对象的同一事务中分配，读到的对象都已确认占用。
	aggregate.AddressClaimed(lb.Address)
	deleting := lb.Meta.DeletionRequestedAt != nil
	digest := aggregate.Snapshot().Digest()
	for _, h := range hosts {
		facts, err := reported(h, lb, digest)
		aggregate.PlanHost(h.Meta.Name, facts, agentReport(h), err, deleting)
	}
	return aggregate
}

// reported 把主机 agent 对 lb 的报告还原为代理事实。agent 失联时无法观察；没有该对象的报告（agent 尚未
// 看到它，或已清理完成）时为不存在。配置与期望的摘要相同才算一致。
func reported(h LoadBalancerHost, lb LoadBalancer, digest string) (domain.ProxyFacts, error) {
	if !h.Agent.Connected {
		return domain.ProxyFacts{}, errAgentNotReporting
	}
	i := slices.IndexFunc(h.Status.LoadBalancers, func(r HostLoadBalancer) bool {
		return r.Project == lb.Meta.Project && r.Name == lb.Meta.Name && r.UID == lb.Meta.UID
	})
	if i < 0 {
		return domain.ProxyFacts{}, nil
	}
	report := h.Status.LoadBalancers[i]
	facts := domain.ProxyFacts{
		Present: report.Present, Matches: report.Digest != "" && report.Digest == digest,
		Reload: domain.ParseReload(report.Reload), Message: report.Message,
	}
	for _, s := range report.Servers {
		facts.Servers = append(facts.Servers, domain.ServerHealth{
			Port: s.Port, Endpoint: domain.Endpoint{Address: s.Address, Port: s.EndpointPort},
			State: s.State, CheckStatus: s.CheckStatus, CheckCode: s.CheckCode,
		})
	}
	return facts, nil
}

// agentReport 是主机 agent 报告的宣告。已宣告的 VIP 没有原因，与聚合中空原因的含义相同。
func agentReport(h LoadBalancerHost) domain.AgentReport {
	report := domain.AgentReport{Reported: h.Agent.Connected,
		VIPs: make(map[netip.Addr]domain.Reason, len(h.Status.VIPs))}
	for _, vip := range h.Status.VIPs {
		report.VIPs[vip.Address] = domain.Reason(vip.Reason)
	}
	return report
}
