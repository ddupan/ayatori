package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"sync"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/ayatoriclient"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

const (
	// heartbeatInterval 是心跳与重写报告的间隔；控制面一分钟没有心跳即视为失联（ADR-0029）。
	heartbeatInterval = 20 * time.Second
	// reportInterval 是检查本机报告是否变化的间隔。
	reportInterval = 2 * time.Second
	callTimeout    = 10 * time.Second
	minRetry       = time.Second
	maxRetry       = 30 * time.Second
)

// nativePlane 是 native 控制面（ADR-0029）：agent 以本机 SPIRE agent 签发的 JWT-SVID 认证，list 后 watch
// 本机的分配，写 status 并发送心跳。控制面不可达或拒绝时保留最后读到的分配，重试直到恢复。
type nativePlane struct {
	host   string
	client *api.Client
	logger *slog.Logger

	mu sync.Mutex
	// synced 在第一次 list 成功后为 true。
	synced      bool
	purge       bool
	assignments map[string]assigned
}

func newNativePlane(config Config, logger *slog.Logger) (*nativePlane, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if config.ControlPlane.CAFile != "" {
		pem, err := os.ReadFile(config.ControlPlane.CAFile)
		if err != nil {
			return nil, err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("controlPlane.caFile %s: no PEM certificate", config.ControlPlane.CAFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	// 生成的客户端默认无限重连，4xx 也重试：只重连一次，之后由 follow 重新 list。
	client, err := api.NewClient(config.ControlPlane.URL, spiffeBearer(config.ControlPlane.Audience),
		api.WithClient(&http.Client{Transport: transport}), api.WithSSEClientOptions(api.WithSSEMaxRetries(1)))
	if err != nil {
		return nil, err
	}
	return &nativePlane{host: config.NodeName, client: client, logger: logger}, nil
}

// spiffeBearer 每次调用从本机 Workload API 取 audience 为它的 JWT-SVID。
type spiffeBearer string

func (b spiffeBearer) Bearer(ctx context.Context, _ api.OperationName) (api.Bearer, error) {
	token, err := ayatoriclient.SPIFFEToken(ctx, ayatoriclient.Profile{ClientID: string(b)})
	return api.Bearer{Token: token}, err
}

func (p *nativePlane) Run(ctx context.Context, report func() hostReport, changed chan<- struct{}) {
	go p.report(ctx, report)
	p.follow(ctx, changed)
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

// follow list 本机的分配后从 list 的 revision 开始 watch；流中断（包括起点过期的 410、权限尚未生效的 403、
// 主机已移除的 404）后退避重来。list 成功才替换分配。
func (p *nativePlane) follow(ctx context.Context, changed chan<- struct{}) {
	retry := minRetry
	for {
		listed, err := p.listAndWatch(ctx, changed)
		if ctx.Err() != nil {
			return
		}
		if listed {
			retry = minRetry
		}
		p.logger.Warn("跟随分配中断，稍后重新 list", "error", err, "retry", retry)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
		retry = min(2*retry, maxRetry)
	}
}

func (p *nativePlane) listAndWatch(ctx context.Context, changed chan<- struct{}) (listed bool, err error) {
	list, err := p.list(ctx)
	if err != nil {
		return false, err
	}
	assignments := make(map[string]assigned, len(list.Items))
	for _, item := range list.Items {
		a := fromAssignment(item)
		assignments[key(item)] = a
	}
	p.mu.Lock()
	p.synced, p.purge, p.assignments = true, list.Purge, assignments
	p.mu.Unlock()
	signal(changed)

	stream, err := p.client.WatchLoadBalancerHostAssignments(ctx, api.WatchLoadBalancerHostAssignmentsParams{
		Name: api.Name(p.host), Revision: api.NewOptString(list.Revision)})
	if err != nil {
		return true, err
	}
	defer func() { _ = stream.Close() }()
	for {
		event, err := stream.Next(ctx)
		if err != nil {
			return true, err
		}
		p.apply(event)
		signal(changed)
	}
}

func (p *nativePlane) list(ctx context.Context) (*api.HostAssignments, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return p.client.ListLoadBalancerHostAssignments(ctx, api.ListLoadBalancerHostAssignmentsParams{Name: api.Name(p.host)})
}

func (p *nativePlane) apply(event api.WatchLoadBalancerHostAssignmentsOKEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if event.Type == api.PurgeEventWatchLoadBalancerHostAssignmentsOKEvent {
		p.purge, p.assignments = true, map[string]assigned{}
		return
	}
	data := event.AssignmentEvent.Data
	if event.AssignmentEvent.Event == api.AssignmentEventEventDELETED {
		delete(p.assignments, key(data))
		return
	}
	p.assignments[key(data)] = fromAssignment(data)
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
