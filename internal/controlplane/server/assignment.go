package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"uuid"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	domain "go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

func (h *handler) ListLoadBalancerHostAssignments(ctx context.Context,
	params api.ListLoadBalancerHostAssignmentsParams) (*api.HostAssignments, error) {
	assignments, revision, err := h.loadBalancers.Assignments(ctx, string(params.Name))
	if err != nil {
		return nil, err
	}
	items := make([]api.Assignment, len(assignments.LoadBalancers))
	for i, snapshot := range assignments.LoadBalancers {
		if items[i], err = toAssignment(snapshot); err != nil {
			return nil, err
		}
	}
	return &api.HostAssignments{Purge: assignments.Purge, Items: items, Revision: formatRevision(revision)}, nil
}

// WatchLoadBalancerHostAssignments 跟随 LoadBalancer、LoadBalancerBackend 与主机自己的变更，对每个变更推送受影响的分配的
// 当前状态。授权与 list 相同，并在每次推送前重新检查：撤销在流中途生效。
func (h *handler) WatchLoadBalancerHostAssignments(ctx context.Context,
	params api.WatchLoadBalancerHostAssignmentsParams) (*api.WatchLoadBalancerHostAssignmentsOK, error) {
	from, err := h.watchStart(ctx, params.LastEventID.Or(params.Revision.Value))
	if err != nil {
		return nil, err
	}
	sub, err := h.changes.Subscribe(ctx, from, loadbalancer.KindLoadBalancer, loadbalancer.KindLoadBalancerBackend, loadbalancer.KindLoadBalancerHost)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, sub.Close)
	// 订阅之后再读主机：之间开始的删除也会在订阅中出现，purging 防止重复推送。
	host, err := h.loadBalancers.GetLoadBalancerHost(ctx, string(params.Name))
	if err != nil {
		sub.Close()
		return nil, err
	}
	if from < host.Created {
		sub.Close()
		return nil, fmt.Errorf("%w: loadbalancerhost %q was created at revision %d", broker.ErrRevisionTooOld,
			host.Meta.Name, host.Created)
	}
	w := &assignmentWatch{handler: h, host: host.Meta.Name, sent: map[string]sentAssignment{}}
	return &api.WatchLoadBalancerHostAssignmentsOK{Events: func(ctx context.Context, s api.WatchLoadBalancerHostAssignmentsOKSender) error {
		if host.Meta.DeletionRequestedAt != nil {
			if allowed, err := w.send(ctx, s, []api.WatchLoadBalancerHostAssignmentsOKEvent{w.purge(from)}); err != nil || !allowed {
				return err
			}
		}
		for {
			event, err := sub.Next(ctx)
			if err != nil {
				return err
			}
			events, done, err := w.step(ctx, event)
			if err != nil || done {
				return err
			}
			if allowed, err := w.send(ctx, s, events); err != nil || !allowed {
				return err
			}
		}
	}}, nil
}

// assignmentWatch 是一条 assignments 流的状态。sent 是这条流上送出的最后的分配：未变的分配不再推送，不再分配的
// LoadBalancer 只推送一次 DELETED，data 是送出过的最后状态。
type assignmentWatch struct {
	*handler
	host    string
	sent    map[string]sentAssignment
	purging bool
}

type sentAssignment struct {
	snapshot domain.Snapshot
	removed  bool
}

// step 把一个变更转为要推送的事件；done 表示主机已移除，流结束。
//
// HACK: 一个变更的事件只有最后一个带 id；同一 revision 的多个变更各自给出 id，从前一个重连会跳过后面的。现在每个
// 写事务至多改 LoadBalancer、LoadBalancerBackend、LoadBalancerHost 中的一个对象，所以不会发生；出现批量写入时，broker 按
// revision 成批送达，id 只给每批的最后一个事件。
func (w *assignmentWatch) step(ctx context.Context, event store.Event) (events []api.WatchLoadBalancerHostAssignmentsOKEvent,
	done bool, err error) {
	project, name, _ := resource.SplitKey(event.Key)
	switch {
	case event.Kind == loadbalancer.KindLoadBalancerHost:
		if name != w.host {
			return nil, false, nil
		}
		if event.Type == store.Deleted {
			return nil, true, nil
		}
		var h loadbalancer.LoadBalancerHost
		if err := json.Unmarshal(event.Object, &h); err != nil {
			return nil, false, fmt.Errorf("decode change at revision %d: %w", event.Revision, err)
		}
		if h.Meta.DeletionRequestedAt == nil || w.purging {
			return nil, false, nil
		}
		return []api.WatchLoadBalancerHostAssignmentsOKEvent{w.purge(event.Revision)}, false, nil
	case w.purging:
		return nil, false, nil
	case event.Kind == loadbalancer.KindLoadBalancer:
		snapshot, ok, err := w.loadBalancers.Assignment(ctx, project, name)
		if err != nil {
			return nil, false, err
		}
		if ok {
			events, err = w.upsert(events, snapshot, event.Type == store.Added)
		} else {
			events, err = w.remove(ctx, events, event)
		}
		return withID(events, event.Revision), false, err
	case event.Kind == loadbalancer.KindLoadBalancerBackend:
		snapshots, err := w.loadBalancers.AssignmentsUsing(ctx, project, name)
		if err != nil {
			return nil, false, err
		}
		for _, snapshot := range snapshots {
			if events, err = w.upsert(events, snapshot, false); err != nil {
				return nil, false, err
			}
		}
		return withID(events, event.Revision), false, nil
	}
	return nil, false, nil
}

func (w *assignmentWatch) purge(revision store.Revision) api.WatchLoadBalancerHostAssignmentsOKEvent {
	w.purging = true
	return api.WatchLoadBalancerHostAssignmentsOKEvent{Type: api.PurgeEventWatchLoadBalancerHostAssignmentsOKEvent,
		PurgeEvent: api.PurgeEvent{ID: formatRevision(revision), Event: api.PurgeEventEventPURGE,
			Data: api.PurgeEventData{Host: api.Name(w.host)}}}
}

func (w *assignmentWatch) upsert(events []api.WatchLoadBalancerHostAssignmentsOKEvent, snapshot domain.Snapshot,
	added bool) ([]api.WatchLoadBalancerHostAssignmentsOKEvent, error) {
	key := ownerKey(snapshot)
	last, seen := w.sent[key]
	if seen && !last.removed && last.snapshot.Digest() == snapshot.Digest() {
		return events, nil
	}
	typ := api.AssignmentEventEventMODIFIED
	if added && (!seen || last.removed) {
		typ = api.AssignmentEventEventADDED
	}
	w.sent[key] = sentAssignment{snapshot: snapshot}
	return appendAssignment(events, typ, snapshot)
}

// remove 推送不再分配的 LoadBalancer。这条流上没有送出过它时，data 按变更中的对象展开。
func (w *assignmentWatch) remove(ctx context.Context, events []api.WatchLoadBalancerHostAssignmentsOKEvent,
	event store.Event) ([]api.WatchLoadBalancerHostAssignmentsOKEvent, error) {
	key := event.Key
	last, seen := w.sent[key]
	if seen && last.removed {
		return events, nil
	}
	if !seen {
		var lb loadbalancer.LoadBalancer
		if err := json.Unmarshal(event.Object, &lb); err != nil {
			return nil, fmt.Errorf("decode change at revision %d: %w", event.Revision, err)
		}
		snapshot, err := w.loadBalancers.Expand(ctx, lb)
		if err != nil {
			return nil, err
		}
		last.snapshot = snapshot
	}
	w.sent[key] = sentAssignment{snapshot: last.snapshot, removed: true}
	return appendAssignment(events, api.AssignmentEventEventDELETED, last.snapshot)
}

// send 在推送前重新检查读取主机的权限；allowed 为假时不再有权限，流结束。
func (w *assignmentWatch) send(ctx context.Context, s api.WatchLoadBalancerHostAssignmentsOKSender,
	events []api.WatchLoadBalancerHostAssignmentsOKEvent) (allowed bool, err error) {
	if len(events) == 0 {
		return true, nil
	}
	if allowed, err = w.authorizer.allowed(ctx, canGet, resource.LoadBalancerHostScope(w.host)); err != nil || !allowed {
		return allowed, err
	}
	for _, event := range events {
		if err := s.Send(ctx, event); err != nil {
			return true, err
		}
	}
	return true, nil
}

func appendAssignment(events []api.WatchLoadBalancerHostAssignmentsOKEvent, typ api.AssignmentEventEvent,
	snapshot domain.Snapshot) ([]api.WatchLoadBalancerHostAssignmentsOKEvent, error) {
	data, err := toAssignment(snapshot)
	if err != nil {
		return nil, err
	}
	return append(events, api.WatchLoadBalancerHostAssignmentsOKEvent{
		Type:            api.WatchLoadBalancerHostAssignmentsOKEventType(typ),
		AssignmentEvent: api.AssignmentEvent{Event: typ, Data: data},
	}), nil
}

// withID 只给最后一个事件 id：客户端从它重连时，同一变更的事件都已送达。
func withID(events []api.WatchLoadBalancerHostAssignmentsOKEvent, revision store.Revision) []api.WatchLoadBalancerHostAssignmentsOKEvent {
	if len(events) > 0 {
		events[len(events)-1].AssignmentEvent.ID = formatRevision(revision)
	}
	return events
}

func ownerKey(s domain.Snapshot) string { return s.Owner.Namespace + "/" + s.Owner.Name }

func toAssignment(s domain.Snapshot) (api.Assignment, error) {
	uid, err := uuid.Parse(s.Owner.UID)
	if err != nil {
		return api.Assignment{}, fmt.Errorf("loadbalancer %s/%s: %w", s.Owner.Namespace, s.Owner.Name, err)
	}
	ports := make([]api.AssignedPort, len(s.Ports))
	for i, p := range s.Ports {
		ports[i] = toAssignedPort(p)
	}
	return api.Assignment{Project: api.Name(s.Owner.Namespace), Name: api.Name(s.Owner.Name), UID: uid, Address: s.Address,
		Digest: s.Digest(), Ports: ports}, nil
}

func toAssignedPort(p domain.Port) api.AssignedPort {
	out := api.AssignedPort{Port: api.Port(p.Port), IdleTimeout: api.Duration(p.IdleTimeout), Backend: api.Name(p.Backend),
		Endpoints: make([]api.Endpoint, len(p.Endpoints)), ProxyProtocol: api.AssignedPortProxyProtocolNone,
		DrainTimeout: api.Duration(p.DrainTimeout)}
	for i, e := range p.Endpoints {
		out.Endpoints[i] = api.Endpoint{Address: e.Address, Port: api.Port(e.Port)}
	}
	if p.MissingBackend {
		return out
	}
	out.ProxyProtocol = api.AssignedPortProxyProtocol(p.ProxyProtocol)
	hc := p.HealthCheck
	check := api.HealthCheck{
		Type:               api.NewOptHealthCheckType(api.HealthCheckTypeTCP),
		ExpectedStatuses:   hc.ExpectedStatuses,
		Interval:           api.NewOptDuration(hc.Interval),
		Timeout:            api.NewOptDuration(hc.Timeout),
		HealthyThreshold:   api.NewOptInt32(hc.HealthyThreshold),
		UnhealthyThreshold: api.NewOptInt32(hc.UnhealthyThreshold),
	}
	if hc.Path != "" {
		check.Type = api.NewOptHealthCheckType(api.HealthCheckTypeHTTP)
		check.Path = api.NewOptString(hc.Path)
		if len(check.ExpectedStatuses) == 0 {
			check.ExpectedStatuses = []int32{http.StatusOK}
		}
	}
	if hc.Port != 0 {
		check.Port = api.NewOptPort(api.Port(hc.Port))
	}
	out.HealthCheck = api.NewOptHealthCheck(check)
	return out
}
