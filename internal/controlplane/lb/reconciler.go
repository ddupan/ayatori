// Package lb 是主进程中 LoadBalancer 的收敛：发布与删除 Hostname 记录，删除时在清理完成后移除对象、
// 释放 VIP。判断由 LoadBalancer 聚合（internal/loadbalancer/domain）做出，这里只读写事实。
package lb

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

// DNS 维护 Ayatori 独占 zone 中的 A 记录。
type DNS interface {
	Record(context.Context, string) ([]netip.Addr, error)
	Publish(context.Context, string, netip.Addr) error
	Remove(context.Context, string) error
}

type Options struct {
	// DNS 为空时不维护 Hostname。
	DNS  DNS
	Zone string
	// Retry 是等待外部进度（DNS 写入、删除确认）时的复查间隔，默认 5s。
	Retry time.Duration
	// Observe 是已收敛对象的复查间隔，用于发现 DNS 漂移，默认 30s。
	Observe time.Duration
	// Timeout 是每次 DNS 调用的上限，默认 10s。
	Timeout time.Duration
}

type Reconciler struct {
	resources *resource.Store
	options   Options
}

func New(resources *resource.Store, options Options) *Reconciler {
	if options.Retry <= 0 {
		options.Retry = 5 * time.Second
	}
	if options.Observe <= 0 {
		options.Observe = 30 * time.Second
	}
	if options.Timeout <= 0 {
		options.Timeout = 10 * time.Second
	}
	return &Reconciler{resources: resources, options: options}
}

func (r *Reconciler) Keys(ctx context.Context) ([]string, store.Revision, error) {
	return r.resources.LoadBalancerKeys(ctx)
}

func (r *Reconciler) Reconcile(ctx context.Context, key string) (time.Duration, error) {
	project, name, ok := resource.SplitKey(key)
	if !ok {
		return 0, fmt.Errorf("malformed key %q", key)
	}
	object, err := r.resources.GetLoadBalancer(ctx, project, name)
	if errors.Is(err, resource.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	lb := loadbalancer.Reconstitute(snapshot(object))
	deleting := object.Meta.DeletionRequestedAt != nil
	r.record(ctx, lb, deleting)

	if deleting {
		// 先删除 DNS 记录，确认后再释放 VIP，避免名称指向可能分给他人的地址。
		if !lb.HostsReleased() || !lb.RecordReleased() {
			return r.options.Retry, nil
		}
		return 0, r.resources.RemoveLoadBalancer(resource.ControlPlane(ctx, "removeLoadBalancer", project),
			project, name, object.Meta.UID)
	}

	status := resource.LoadBalancerStatus{}
	_, published, _ := lb.Published()
	if published {
		status.Hostname = lb.Hostname(r.options.Zone)
	}
	err = r.resources.UpdateLoadBalancerStatus(resource.ControlPlane(ctx, "updateLoadBalancerStatus", project),
		project, name, object.Meta.Revision, status)
	if errors.Is(err, resource.ErrPreconditionFailed) || errors.Is(err, resource.ErrNotFound) {
		// 对象在本轮观察之后被改过，它的变更事件会再次触发收敛。
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if r.options.DNS != nil && !published {
		return r.options.Retry, nil
	}
	return r.options.Observe, nil
}

// record 观察并至多写入一次 Hostname 的 A 记录。
func (r *Reconciler) record(ctx context.Context, lb *loadbalancer.LoadBalancer, deleting bool) {
	if r.options.DNS == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, r.options.Timeout)
	defer cancel()
	name := lb.Hostname(r.options.Zone)
	record, err := r.options.DNS.Record(ctx, name)
	switch lb.PlanRecord(record, err, deleting) {
	case loadbalancer.PublishRecord:
		lb.RecordPublished(r.options.DNS.Publish(ctx, name, lb.Snapshot().Address))
	case loadbalancer.RemoveRecord:
		// 删除结果由下一轮回读确认后才放行 VIP 释放。
		_ = r.options.DNS.Remove(ctx, name)
	}
}

// snapshot 还不含端口：端口与 Backend 解析后的期望配置只供主机落地使用，随 LB 主机迁移时补上。
func snapshot(object resource.LoadBalancer) loadbalancer.Snapshot {
	return loadbalancer.Snapshot{
		Owner:     address.Owner{Namespace: object.Meta.Project, Name: object.Meta.Name, UID: object.Meta.UID.String()},
		Requested: object.Spec.Address,
		Address:   object.Address,
	}
}
