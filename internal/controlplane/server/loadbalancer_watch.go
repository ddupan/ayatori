package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

var eventTypes = map[store.EventType]api.LoadBalancerEventEvent{
	store.Added:    api.LoadBalancerEventEventADDED,
	store.Modified: api.LoadBalancerEventEventMODIFIED,
	store.Deleted:  api.LoadBalancerEventEventDELETED,
}

// WatchLoadBalancers 在返回前完成订阅，起点过期时以 410 拒绝；流在客户端断开或订阅结束（跟不上）时
// 结束，客户端以最后的事件 id 重连。授权与 list 相同，并对每个事件单独检查：撤销在流中途生效。
//
// status 中按主机报告算出的部分没有自己的变更：主机报告或 LoadBalancerBackend 变更时，以及每隔 statusResync（agent
// 失联只体现在心跳超时上），重新判定项目中的对象，推送 status 与这条流上送出的不同的。
func (h *handler) WatchLoadBalancers(ctx context.Context, params api.WatchLoadBalancersParams) (*api.WatchLoadBalancersOK, error) {
	project := string(params.Project)
	visible, err := h.authorizer.visible(ctx, project, canListLoadBalancers, loadBalancerType)
	if err != nil {
		return nil, err
	}
	from, err := h.watchStart(ctx, params.LastEventID.Or(params.Revision.Value))
	if err != nil {
		return nil, err
	}
	sub, err := h.changes.Subscribe(ctx, from, loadbalancer.KindLoadBalancer, loadbalancer.KindLoadBalancerBackend, loadbalancer.KindLoadBalancerHost)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, sub.Close)
	w := &loadBalancerWatch{handler: h, project: project, visible: visible, position: from, sent: map[string]api.LoadBalancer{}}
	return &api.WatchLoadBalancersOK{Events: func(ctx context.Context, s api.WatchLoadBalancersOKSender) error {
		for {
			events, err := w.next(ctx, sub)
			if err != nil {
				return err
			}
			for _, event := range events {
				if err := s.Send(ctx, event); err != nil {
					return err
				}
			}
		}
	}}, nil
}

// loadBalancerWatch 是一条 LoadBalancer 流的状态。position 是已处理的最后一个变更的 revision；sent 是这条流上
// 送出的各对象的最后状态。
type loadBalancerWatch struct {
	*handler
	project  string
	visible  visibility
	position store.Revision
	sent     map[string]api.LoadBalancer
	resync   time.Time
}

// next 等待下一个变更或到期的重新判定，返回要推送的事件。
func (w *loadBalancerWatch) next(ctx context.Context, sub *broker.Subscription) ([]api.LoadBalancerEvent, error) {
	if w.resync.IsZero() {
		w.resync = time.Now().Add(w.statusResync)
	}
	wait, cancel := context.WithDeadline(ctx, w.resync)
	defer cancel()
	event, err := sub.Next(wait)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		return w.restatus(ctx)
	case err != nil:
		return nil, err
	}
	w.position = event.Revision
	project, _, _ := resource.SplitKey(event.Key)
	switch {
	case event.Kind == loadbalancer.KindLoadBalancer && project == w.project:
		return w.changed(ctx, event)
	case event.Kind == loadbalancer.KindLoadBalancerHost, event.Kind == loadbalancer.KindLoadBalancerBackend && project == w.project:
		return w.restatus(ctx)
	}
	return nil, nil
}

// changed 推送对象自己的变更，status 按当前的主机报告判定。
func (w *loadBalancerWatch) changed(ctx context.Context, event store.Event) ([]api.LoadBalancerEvent, error) {
	_, name, _ := resource.SplitKey(event.Key)
	if send, err := w.visible.event(ctx, w.authorizer, w.project, name, event.Type); err != nil || !send {
		return nil, err
	}
	var lb loadbalancer.LoadBalancer
	if err := json.Unmarshal(event.Object, &lb); err != nil {
		return nil, fmt.Errorf("decode change at revision %d: %w", event.Revision, err)
	}
	lb, err := w.loadBalancers.ObserveLoadBalancer(ctx, lb)
	if err != nil {
		return nil, err
	}
	data := toLoadBalancer(lb)
	if event.Type == store.Deleted {
		delete(w.sent, name)
	} else {
		w.sent[name] = data
	}
	// HACK: 事件 id 只精确到 revision，从它重连会跳过同一 revision 中尚未送达的事件。现在每个写事务
	// 至多改一个 LoadBalancer，所以不会发生；出现批量写入时把 id 扩展为 revision 加事务内序号。
	return []api.LoadBalancerEvent{{ID: formatRevision(event.Revision), Event: eventTypes[event.Type], Data: data}}, nil
}

// restatus 重新判定项目中的对象，推送 status 变了的。在 position 之后改过的对象跳过：它自己的变更随后送达，
// 先推送它会让客户端在 ADDED 之前看到 MODIFIED。只有最后一个事件带 id，从它重连时这批事件都已送达。
func (w *loadBalancerWatch) restatus(ctx context.Context) ([]api.LoadBalancerEvent, error) {
	w.resync = time.Now().Add(w.statusResync)
	lbs, _, err := w.loadBalancers.ListLoadBalancers(ctx, w.project)
	if err != nil {
		return nil, err
	}
	var events []api.LoadBalancerEvent
	for _, lb := range lbs {
		if lb.Meta.Revision > w.position {
			continue
		}
		data := toLoadBalancer(lb)
		if last, ok := w.sent[lb.Meta.Name]; ok && last.Metadata.Revision == data.Metadata.Revision &&
			reflect.DeepEqual(last.Status, data.Status) {
			continue
		}
		send, err := w.visible.event(ctx, w.authorizer, w.project, lb.Meta.Name, store.Modified)
		if err != nil {
			return nil, err
		}
		if !send {
			continue
		}
		w.sent[lb.Meta.Name] = data
		events = append(events, api.LoadBalancerEvent{Event: api.LoadBalancerEventEventMODIFIED, Data: data})
	}
	if len(events) > 0 {
		events[len(events)-1].ID = formatRevision(w.position)
	}
	return events, nil
}
