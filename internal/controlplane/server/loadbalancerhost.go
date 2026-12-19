package server

import (
	"context"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
)

// RegisterLoadBalancerHost 以调用方为 agent 注册主机；授权已确认调用方是这台主机应有的 agent。
func (h *handler) RegisterLoadBalancerHost(ctx context.Context, params api.RegisterLoadBalancerHostParams) (*api.LoadBalancerHost, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	return toLoadBalancerHostResult(h.loadBalancers.RegisterLoadBalancerHost(ctx, string(params.Name),
		loadbalancer.LoadBalancerHostSpec{Agent: p.APISubject()}))
}

func (h *handler) GetLoadBalancerHost(ctx context.Context, params api.GetLoadBalancerHostParams) (*api.LoadBalancerHost, error) {
	return toLoadBalancerHostResult(h.loadBalancers.GetLoadBalancerHost(ctx, string(params.Name)))
}

func (h *handler) ListLoadBalancerHosts(ctx context.Context) (*api.LoadBalancerHostList, error) {
	items, revision, err := h.loadBalancers.ListLoadBalancerHosts(ctx)
	if err != nil {
		return nil, err
	}
	return &api.LoadBalancerHostList{Items: mapSlice(items, toLoadBalancerHost), Revision: formatRevision(revision)}, nil
}

func (h *handler) DeleteLoadBalancerHost(ctx context.Context, params api.DeleteLoadBalancerHostParams) (*api.LoadBalancerHost, error) {
	return toLoadBalancerHostResult(h.loadBalancers.DeleteLoadBalancerHost(ctx, string(params.Name), params.Force.Value))
}

func (h *handler) ReplaceLoadBalancerHostStatus(ctx context.Context, req *api.LoadBalancerHostStatus,
	params api.ReplaceLoadBalancerHostStatusParams) (*api.LoadBalancerHost, error) {
	return toLoadBalancerHostResult(h.loadBalancers.UpdateLoadBalancerHostStatus(ctx, string(params.Name), fromHostStatus(*req)))
}

func (h *handler) HeartbeatLoadBalancerHost(ctx context.Context, params api.HeartbeatLoadBalancerHostParams) error {
	return h.loadBalancers.HeartbeatLoadBalancerHost(ctx, string(params.Name))
}

func toLoadBalancerHostResult(host loadbalancer.LoadBalancerHost, err error) (*api.LoadBalancerHost, error) {
	if err != nil {
		return nil, err
	}
	out := toLoadBalancerHost(host)
	return &out, nil
}

func fromHostStatus(s api.LoadBalancerHostStatus) loadbalancer.LoadBalancerHostStatus {
	return loadbalancer.LoadBalancerHostStatus{
		Ready:  s.Ready,
		Reason: s.Reason.Value,
		Purged: s.Purged.Value,
		VIPs: mapSlice(s.Vips, func(v api.HostVIP) loadbalancer.HostVIP {
			return loadbalancer.HostVIP{Address: v.Address, Announced: v.Announced, Reason: string(v.Reason.Value)}
		}),
		LoadBalancers: mapSlice(s.LoadBalancers, func(lb api.HostLoadBalancer) loadbalancer.HostLoadBalancer {
			return loadbalancer.HostLoadBalancer{Project: string(lb.Project), Name: string(lb.Name), UID: lb.UID,
				Digest: lb.Digest.Value, Present: lb.Present, Reload: string(lb.Reload), Message: lb.Message.Value,
				Servers: mapSlice(lb.Servers, func(s api.HostServer) loadbalancer.HostServer {
					return loadbalancer.HostServer{Port: int32(s.Port), Address: s.Address, EndpointPort: int32(s.EndpointPort),
						State: s.State, CheckStatus: s.CheckStatus.Value, CheckCode: s.CheckCode.Value}
				})}
		}),
	}
}

func toLoadBalancerHost(h loadbalancer.LoadBalancerHost) api.LoadBalancerHost {
	s := h.Status
	status := api.LoadBalancerHostStatus{
		Ready:  s.Ready,
		Reason: optString(s.Reason),
		Vips: mapSlice(s.VIPs, func(v loadbalancer.HostVIP) api.HostVIP {
			out := api.HostVIP{Address: v.Address, Announced: v.Announced}
			if v.Reason != "" {
				out.Reason = api.NewOptHostVIPReason(api.HostVIPReason(v.Reason))
			}
			return out
		}),
		LoadBalancers: mapSlice(s.LoadBalancers, func(lb loadbalancer.HostLoadBalancer) api.HostLoadBalancer {
			return api.HostLoadBalancer{Project: api.Name(lb.Project), Name: api.Name(lb.Name), UID: lb.UID,
				Digest: optString(lb.Digest), Present: lb.Present, Reload: api.HostLoadBalancerReload(lb.Reload),
				Message: optString(lb.Message),
				Servers: mapSlice(lb.Servers, func(s loadbalancer.HostServer) api.HostServer {
					out := api.HostServer{Port: api.Port(s.Port), Address: s.Address, EndpointPort: api.Port(s.EndpointPort),
						State: s.State, CheckStatus: optString(s.CheckStatus)}
					if s.CheckCode != 0 {
						out.CheckCode = api.NewOptInt32(s.CheckCode)
					}
					return out
				})}
		}),
	}
	if s.Purged {
		status.Purged = api.NewOptBool(true)
	}
	agent := api.HostAgent{Connected: h.Agent.Connected}
	if h.Agent.LastSeen != nil {
		agent.LastSeen = api.NewOptDateTime(*h.Agent.LastSeen)
	}
	return api.LoadBalancerHost{Metadata: toMetadata(h.Meta), Spec: api.LoadBalancerHostSpec{Agent: h.Spec.Agent},
		Status: status, Agent: agent}
}

func optString(s string) api.OptString {
	if s == "" {
		return api.OptString{}
	}
	return api.NewOptString(s)
}
