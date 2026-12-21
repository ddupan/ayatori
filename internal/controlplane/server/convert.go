package server

import (
	"slices"
	"strconv"
	"strings"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	domain "go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

// revision 在 API 上是不透明令牌。

func formatRevision(r store.Revision) string { return strconv.FormatInt(int64(r), 10) }

func parseRevision(s string) (store.Revision, bool) {
	r, err := strconv.ParseInt(s, 10, 64)
	return store.Revision(r), err == nil && r >= 0
}

func toMetadata(m resource.Meta) api.Metadata {
	out := api.Metadata{
		Name:      api.Name(m.Name),
		UID:       m.UID,
		Revision:  formatRevision(m.Revision),
		CreatedAt: m.CreatedAt,
	}
	if m.Project != "" {
		out.Project = api.NewOptName(api.Name(m.Project))
	}
	if m.Generation != 0 {
		out.Generation = api.NewOptInt64(m.Generation)
	}
	if m.DeletionRequestedAt != nil {
		out.DeletionRequestedAt = api.NewOptDateTime(*m.DeletionRequestedAt)
	}
	return out
}

func toProject(p resource.Project) api.Project { return api.Project{Metadata: toMetadata(p.Meta)} }

// defaultHealthCheck 取契约中各字段的默认值，默认值只在 OpenAPI 文档中声明。
var defaultHealthCheck = func() api.HealthCheck {
	var hc api.HealthCheck
	if err := hc.UnmarshalJSON([]byte("{}")); err != nil {
		panic(err)
	}
	return hc
}()

func fromLoadBalancerBackendSpec(spec api.LoadBalancerBackendSpec) loadbalancer.LoadBalancerBackendSpec {
	endpoints := make([]loadbalancer.Endpoint, len(spec.Endpoints))
	for i, e := range spec.Endpoints {
		endpoints[i] = loadbalancer.Endpoint{Address: e.Address, Port: int32(e.Port)}
	}
	hc := spec.HealthCheck.Or(defaultHealthCheck)
	return loadbalancer.LoadBalancerBackendSpec{
		Endpoints:     endpoints,
		ProxyProtocol: loadbalancer.ProxyProtocol(spec.ProxyProtocol.Value),
		DrainTimeout:  spec.DrainTimeout.Value,
		HealthCheck: loadbalancer.HealthCheck{
			Type:               loadbalancer.HealthCheckType(hc.Type.Value),
			Port:               int32(hc.Port.Value),
			Path:               hc.Path.Value,
			ExpectedStatuses:   hc.ExpectedStatuses,
			Interval:           hc.Interval.Value,
			Timeout:            hc.Timeout.Value,
			HealthyThreshold:   hc.HealthyThreshold.Value,
			UnhealthyThreshold: hc.UnhealthyThreshold.Value,
		},
	}
}

func toLoadBalancerBackend(b loadbalancer.LoadBalancerBackend) api.LoadBalancerBackend {
	endpoints := make([]api.Endpoint, len(b.Spec.Endpoints))
	for i, e := range b.Spec.Endpoints {
		endpoints[i] = api.Endpoint{Address: e.Address, Port: api.Port(e.Port)}
	}
	hc := b.Spec.HealthCheck
	out := api.HealthCheck{
		Type:               api.NewOptHealthCheckType(api.HealthCheckType(hc.Type)),
		ExpectedStatuses:   hc.ExpectedStatuses,
		Interval:           api.NewOptDuration(hc.Interval),
		Timeout:            api.NewOptDuration(hc.Timeout),
		HealthyThreshold:   api.NewOptInt32(hc.HealthyThreshold),
		UnhealthyThreshold: api.NewOptInt32(hc.UnhealthyThreshold),
	}
	if hc.Port != 0 {
		out.Port = api.NewOptPort(api.Port(hc.Port))
	}
	if hc.Path != "" {
		out.Path = api.NewOptString(hc.Path)
	}
	return api.LoadBalancerBackend{
		Metadata: toMetadata(b.Meta),
		Spec: api.LoadBalancerBackendSpec{
			Endpoints:     endpoints,
			ProxyProtocol: api.NewOptLoadBalancerBackendSpecProxyProtocol(api.LoadBalancerBackendSpecProxyProtocol(b.Spec.ProxyProtocol)),
			DrainTimeout:  api.NewOptDuration(b.Spec.DrainTimeout),
			HealthCheck:   api.NewOptHealthCheck(out),
		},
	}
}

func fromLoadBalancerSpec(spec api.LoadBalancerSpec) loadbalancer.LoadBalancerSpec {
	ports := make([]loadbalancer.Port, len(spec.Ports))
	for i, p := range spec.Ports {
		ports[i] = loadbalancer.Port{
			Name:        string(p.Name.Value),
			Port:        int32(p.Port),
			Backend:     string(p.BackendRef.Name),
			IdleTimeout: p.IdleTimeout.Value,
		}
	}
	return loadbalancer.LoadBalancerSpec{Address: spec.Address.Value, Ports: ports}
}

func toLoadBalancer(lb loadbalancer.LoadBalancer) api.LoadBalancer {
	ports := make([]api.LoadBalancerPort, len(lb.Spec.Ports))
	for i, p := range lb.Spec.Ports {
		ports[i] = api.LoadBalancerPort{
			Port:        api.Port(p.Port),
			BackendRef:  api.BackendRef{Name: api.Name(p.Backend)},
			IdleTimeout: api.NewOptDuration(p.IdleTimeout),
		}
		if p.Name != "" {
			ports[i].Name = api.NewOptName(api.Name(p.Name))
		}
	}
	spec := api.LoadBalancerSpec{Ports: ports}
	if lb.Spec.Address.IsValid() {
		spec.Address = api.NewOptIPv4(lb.Spec.Address)
	}
	status := api.LoadBalancerStatus{Address: lb.Address, Conditions: toConditions(lb.Observed),
		Ports: toPortStatuses(lb.Spec.Ports, lb.Observed.Health())}
	if lb.Status.Hostname != "" {
		status.Hostname = api.NewOptString(lb.Status.Hostname)
	}
	return api.LoadBalancer{Metadata: toMetadata(lb.Meta), Spec: spec, Status: status}
}

func toConditions(lb *domain.LoadBalancer) []api.LoadBalancerCondition {
	condition := func(typ api.LoadBalancerConditionType, status bool, reason, message string) api.LoadBalancerCondition {
		c := api.LoadBalancerCondition{Type: typ, Status: status, Reason: reason}
		if message != "" {
			c.Message = api.NewOptString(message)
		}
		return c
	}
	programmed, programmedReason, programmedMessage := lb.Programmed()
	resolved, resolvedReason, resolvedMessage := lb.ResolvedRefs()
	ready, readyReason, readyMessage := lb.EndpointsReady()
	degraded := condition(api.LoadBalancerConditionTypeDegraded, false, domain.ReasonAllHostsReady, "")
	if hosts := lb.Degraded(); len(hosts) > 0 {
		degraded = condition(api.LoadBalancerConditionTypeDegraded, true, domain.ReasonHostsDegraded,
			"未就绪的主机："+strings.Join(hosts, ", "))
	}
	return []api.LoadBalancerCondition{
		condition(api.LoadBalancerConditionTypeProgrammed, programmed, programmedReason, programmedMessage),
		condition(api.LoadBalancerConditionTypeResolvedRefs, resolved, resolvedReason, resolvedMessage),
		condition(api.LoadBalancerConditionTypeEndpointsReady, ready, readyReason, readyMessage),
		degraded,
	}
}

func toPortStatuses(ports []loadbalancer.Port, health []domain.PortHealth) []api.LoadBalancerPortStatus {
	out := make([]api.LoadBalancerPortStatus, len(health))
	for i, port := range health {
		out[i] = api.LoadBalancerPortStatus{Port: api.Port(port.Port), Endpoints: int32(len(port.Endpoints))}
		for _, endpoint := range port.Endpoints {
			if endpoint.Ready() {
				out[i].ReadyEndpoints++
			}
		}
		if j := slices.IndexFunc(ports, func(p loadbalancer.Port) bool { return p.Port == port.Port }); j >= 0 && ports[j].Name != "" {
			out[i].Name = api.NewOptName(api.Name(ports[j].Name))
		}
	}
	return out
}

func mapSlice[T, U any](items []T, f func(T) U) []U {
	out := make([]U, len(items))
	for i, item := range items {
		out[i] = f(item)
	}
	return out
}

// toRoleBinding 按投射的水位给出 state：绑定不可修改，它的 revision 就是创建时的 revision。
func toRoleBinding(b resource.RoleBinding, projected store.Revision) api.RoleBinding {
	out := api.RoleBinding{
		ID:        b.ID,
		Role:      api.Role(b.Role),
		Subject:   api.Subject(b.Subject),
		Revision:  formatRevision(b.Revision),
		CreatedAt: b.CreatedAt,
		State:     api.RoleBindingStatePending,
	}
	if b.Revision <= projected {
		out.State = api.RoleBindingStateActive
	}
	if b.Target != "" {
		out.Target = api.NewOptTarget(api.Target(b.Target))
	}
	return out
}
