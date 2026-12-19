package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
	"go.ddupan.top/ayatori/sdk"
)

const (
	// heartbeatInterval 是心跳与重写报告的间隔；控制面一分钟没有心跳即视为失联（ADR-0029）。
	heartbeatInterval = 20 * time.Second
	// reportInterval 是检查本机报告是否变化的间隔。
	reportInterval = 2 * time.Second
	callTimeout    = 10 * time.Second
	// registerBackoff、registerMaxBackoff：注册失败后的等待从 registerBackoff 起翻倍，不超过 registerMaxBackoff。
	registerBackoff    = time.Second
	registerMaxBackoff = 30 * time.Second
)

// nativePlane 是 native 控制面（ADR-0029）：agent 以本机 SPIRE agent 签发的 JWT-SVID 认证，跟随本机的分配，
// 写 status 并发送心跳。控制面不可达或拒绝时保留最后读到的分配，重试直到恢复。
type nativePlane struct {
	host   string
	client *sdk.Client
	logger *slog.Logger

	mu sync.Mutex
	// synced 在第一次 list 成功后为 true。
	synced      bool
	purge       bool
	assignments map[string]assigned
}

func newNativePlane(config Config, logger *slog.Logger) (*nativePlane, error) {
	env := sdk.Environment{Endpoint: config.ControlPlane.URL, ClientID: config.ControlPlane.Audience}
	if config.ControlPlane.CAFile != "" {
		ca, err := os.ReadFile(config.ControlPlane.CAFile)
		if err != nil {
			return nil, err
		}
		env.CA = ca
	}
	client, err := sdk.New(env, sdk.WithCredentials(sdk.SPIFFE("")), sdk.WithUserAgent("ayatori-lb-agent"))
	if err != nil {
		return nil, fmt.Errorf("controlPlane: %w", err)
	}
	return &nativePlane{host: config.NodeName, client: client, logger: logger}, nil
}

func (p *nativePlane) Run(ctx context.Context, report func() hostReport, changed chan<- struct{}) {
	if !p.register(ctx) {
		return
	}
	go p.report(ctx, report)
	// 中断包括起点过期的 410、注册后权限尚未生效的 403、主机已移除的 404：Follow 退避后继续。
	for event, err := range p.client.FollowLoadBalancerHostAssignments(ctx, p.host) {
		if err != nil {
			p.logger.Warn("跟随分配中断，稍后重试", "error", err)
			continue
		}
		p.apply(event)
		signal(changed)
	}
}

// register 注册本机，成功前退避重试；之后不再注册（ADR-0029，与 kubelet 注册 Node 相同）：运行中被移除的主机在
// agent 重启后才回来。ctx 结束时返回 false。
func (p *nativePlane) register(ctx context.Context) bool {
	delay := registerBackoff
	for {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		_, err := p.client.RegisterLoadBalancerHost(callCtx, api.RegisterLoadBalancerHostParams{Name: api.Name(p.host)})
		cancel()
		if err == nil {
			p.logger.Info("已注册本机", "host", p.host)
			return true
		}
		p.logger.Warn("注册本机失败，稍后重试", "host", p.host, "error", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
		delay = min(2*delay, registerMaxBackoff)
	}
}

func (p *nativePlane) Desired(context.Context) (desired, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case !p.synced:
		return desired{}, errNotSynced
	case p.purge:
		return desired{purge: true}, nil
	}
	out := desired{loadBalancers: make([]assigned, 0, len(p.assignments))}
	for _, a := range p.assignments {
		out.loadBalancers = append(out.loadBalancers, a)
	}
	return out, nil
}

func (p *nativePlane) apply(event sdk.Event[api.Assignment]) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch event.Type {
	case sdk.Replaced:
		p.synced, p.purge, p.assignments = true, false, make(map[string]assigned, len(event.Objects))
		for _, a := range event.Objects {
			p.assignments[key(a)] = fromAssignment(a)
		}
	case sdk.Purged:
		p.synced, p.purge, p.assignments = true, true, map[string]assigned{}
	case sdk.Deleted:
		delete(p.assignments, key(event.Object))
	default:
		p.assignments[key(event.Object)] = fromAssignment(event.Object)
	}
}

func key(a api.Assignment) string { return string(a.Project) + "/" + string(a.Name) }

// report 在本机报告变化时写 status，并按 heartbeatInterval 发送心跳、重写报告：主机重新声明后也能拿到报告。
// 本机收敛成功一轮之前既不报告也不发心跳：控制面把空的报告当作本机已没有配置，可能提前释放 VIP；
// 主机显示失联则保留 VIP。
func (p *nativePlane) report(ctx context.Context, observe func() hostReport) {
	ticker := time.NewTicker(reportInterval)
	defer ticker.Stop()
	var last *api.LoadBalancerHostStatus
	var lastBeat time.Time
	for {
		report := observe()
		if !report.converged {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			continue
		}
		status := toHostStatus(report)
		beat := time.Since(lastBeat) >= heartbeatInterval
		if beat {
			if err := p.heartbeat(ctx); err != nil {
				p.logger.Warn("心跳失败", "error", err)
			} else {
				lastBeat = time.Now()
			}
		}
		if beat || last == nil || !reflect.DeepEqual(*last, status) {
			if err := p.writeStatus(ctx, status); err != nil {
				p.logger.Warn("写本机报告失败", "error", err)
				last = nil
			} else {
				last = &status
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *nativePlane) heartbeat(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return p.client.HeartbeatLoadBalancerHost(ctx, api.HeartbeatLoadBalancerHostParams{Name: api.Name(p.host)})
}

func (p *nativePlane) writeStatus(ctx context.Context, status api.LoadBalancerHostStatus) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := p.client.ReplaceLoadBalancerHostStatus(ctx, &status, api.ReplaceLoadBalancerHostStatusParams{Name: api.Name(p.host)})
	return err
}

// fromAssignment 还原分配的期望配置。摘要原样保留：本机配置一致时报告控制面给出的摘要。
func fromAssignment(a api.Assignment) assigned {
	snapshot := loadbalancer.Snapshot{
		Owner:   address.Owner{Namespace: string(a.Project), Name: string(a.Name), UID: a.UID.String()},
		Address: a.Address,
		Ports:   make([]loadbalancer.Port, 0, len(a.Ports)),
	}
	for _, p := range a.Ports {
		port := loadbalancer.Port{Port: int32(p.Port), Backend: string(p.Backend), IdleTimeout: time.Duration(p.IdleTimeout),
			Endpoints: make([]loadbalancer.Endpoint, 0, len(p.Endpoints)), DrainTimeout: time.Duration(p.DrainTimeout),
			ProxyProtocol: loadbalancer.ProxyProtocol(p.ProxyProtocol)}
		for _, e := range p.Endpoints {
			port.Endpoints = append(port.Endpoints, loadbalancer.Endpoint{Address: e.Address, Port: int32(e.Port)})
		}
		// 引用的 Backend 不存在时没有健康检查（openapi.yaml AssignedPort.backend）。
		check, ok := p.HealthCheck.Get()
		if !ok {
			port.MissingBackend = true
			port.ProxyProtocol = ""
			snapshot.Ports = append(snapshot.Ports, port)
			continue
		}
		port.HealthCheck = loadbalancer.HealthCheck{Port: int32(check.Port.Or(0)), Path: check.Path.Or(""),
			ExpectedStatuses: check.ExpectedStatuses, Interval: check.Interval.Or(0), Timeout: check.Timeout.Or(0),
			HealthyThreshold: check.HealthyThreshold.Or(0), UnhealthyThreshold: check.UnhealthyThreshold.Or(0)}
		snapshot.Ports = append(snapshot.Ports, port)
	}
	return assigned{snapshot: snapshot, digest: a.Digest}
}

func toHostStatus(r hostReport) api.LoadBalancerHostStatus {
	status := api.LoadBalancerHostStatus{Ready: r.ready, Vips: []api.HostVIP{}, LoadBalancers: []api.HostLoadBalancer{}}
	if !r.ready {
		status.Reason = api.NewOptString(r.message)
	}
	if r.purged {
		status.Purged = api.NewOptBool(true)
	}
	for _, vip := range r.status.VIPs {
		v := api.HostVIP{Address: vip.Address, Announced: vip.Announced}
		if !vip.Announced {
			v.Reason = api.NewOptHostVIPReason(api.HostVIPReason(vip.Reason))
		}
		status.Vips = append(status.Vips, v)
	}
	for _, lb := range r.loadBalancers {
		report := api.HostLoadBalancer{Project: api.Name(lb.owner.Namespace), Name: api.Name(lb.owner.Name),
			Present: lb.present, Reload: api.HostLoadBalancerReload(lb.reload.String())}
		// owner 来自控制面给出的分配，UID 一定可解析。
		_ = report.UID.UnmarshalText([]byte(lb.owner.UID))
		if lb.digest != "" {
			report.Digest = api.NewOptString(lb.digest)
		}
		if lb.message != "" {
			report.Message = api.NewOptString(lb.message)
		}
		for _, s := range lb.servers {
			server := api.HostServer{Port: api.Port(s.Port), Address: s.Endpoint.Address, EndpointPort: api.Port(s.Endpoint.Port),
				State: s.State}
			if s.CheckStatus != "" {
				server.CheckStatus = api.NewOptString(s.CheckStatus)
			}
			if s.CheckCode != 0 {
				server.CheckCode = api.NewOptInt32(s.CheckCode)
			}
			report.Servers = append(report.Servers, server)
		}
		status.LoadBalancers = append(status.LoadBalancers, report)
	}
	return status
}
