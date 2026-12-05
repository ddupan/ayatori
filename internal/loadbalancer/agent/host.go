package agent

import (
	"context"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkv1alpha1 "go.ddupan.top/ayatori/api/network/v1alpha1"
	"go.ddupan.top/ayatori/internal/infra/node"
	"go.ddupan.top/ayatori/internal/loadbalancer/controller"
)

const (
	fieldOwner     = client.FieldOwner(Role + "-agent")
	agentReadyType = "AgentReady"
)

// kubeReport 是写入 LoadBalancerHost status 的 agent 报告；与上次写入相同且未到 node.StatusInterval
// 时不写。
type kubeReport struct {
	ready           bool
	reason, message string
	vips            []networkv1alpha1.AgentVIPStatus
	// loadBalancers 为 nil 时不在本机收敛，agent 不持有该字段。
	loadBalancers []networkv1alpha1.HostLoadBalancerStatus
	purged        bool
}

// reportHost 以 SSA 注册与 Node 同名的 LoadBalancerHost（不带 spec，ADR-0022），并写入 AgentReady 与
// vips。agent 只拥有这些字段：spec 与 finalizer 归管理员与 controller，准入策略也禁止 agent 改动。
func (p *kubePlane) reportHost(ctx context.Context, kube client.Client, observe func() hostReport, logf func(string, error)) {
	ticker := time.NewTicker(node.RenewInterval)
	defer ticker.Stop()
	var last *kubeReport
	var lastWrite time.Time
	var transition metav1.Time
	for {
		report := toKubeReport(observe())
		if last == nil || last.ready != report.ready {
			transition = metav1.Now()
		}
		if last == nil || !reflect.DeepEqual(*last, report) || time.Since(lastWrite) > node.StatusInterval {
			if err := p.applyHost(ctx, kube, report, transition); err != nil {
				logf("apply LoadBalancerHost", err)
			} else {
				last, lastWrite = &report, time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func toKubeReport(r hostReport) kubeReport {
	report := kubeReport{ready: r.ready, reason: "Ready", message: r.message, purged: r.purged}
	if !r.ready {
		report.reason = "NotReady"
	}
	if r.loadBalancers != nil {
		report.loadBalancers = make([]networkv1alpha1.HostLoadBalancerStatus, 0, len(r.loadBalancers))
	}
	for _, lb := range r.loadBalancers {
		status := networkv1alpha1.HostLoadBalancerStatus{Namespace: lb.owner.Namespace, Name: lb.owner.Name, UID: lb.owner.UID,
			Digest: lb.digest, Present: lb.present, Reload: lb.reload.String(), Message: lb.message}
		for _, s := range lb.servers {
			status.Servers = append(status.Servers, networkv1alpha1.HostServerStatus{
				Port: s.Port, Address: s.Endpoint.Address, EndpointPort: s.Endpoint.Port,
				State: s.State, CheckStatus: s.CheckStatus, CheckCode: s.CheckCode,
			})
		}
		report.loadBalancers = append(report.loadBalancers, status)
	}
	for _, vip := range r.status.VIPs {
		report.vips = append(report.vips, networkv1alpha1.AgentVIPStatus{
			Address: vip.Address.String(), Announced: vip.Announced, Reason: string(vip.Reason),
		})
	}
	return report
}

func (p *kubePlane) applyHost(ctx context.Context, kube client.Client, report kubeReport, transition metav1.Time) error {
	if err := kube.Apply(ctx, client.ApplyConfigurationFromUnstructured(p.hostObject()), fieldOwner, client.ForceOwnership); err != nil {
		return err
	}
	ready := metav1.ConditionFalse
	if report.ready {
		ready = metav1.ConditionTrue
	}
	vips := make([]any, 0, len(report.vips))
	for _, vip := range report.vips {
		item := map[string]any{"address": vip.Address, "announced": vip.Announced}
		if vip.Reason != "" {
			item["reason"] = vip.Reason
		}
		vips = append(vips, item)
	}
	// Apply 会把服务端返回的对象（含 managedFields）写回参数，status 用新的对象。
	object := p.hostObject()
	conditions := []metav1.Condition{{
		Type: agentReadyType, Status: ready, Reason: report.reason, Message: report.message, LastTransitionTime: transition,
	}}
	if report.purged {
		// 只在清除完毕时写；不再持有时 SSA 移除它。
		conditions = append(conditions, metav1.Condition{Type: controller.PurgedType, Status: metav1.ConditionTrue,
			Reason: controller.PurgedType, Message: "LoadBalancerHost 删除中，本机配置已全部清除", LastTransitionTime: metav1.Now()})
	}
	status := map[string]any{"vips": vips}
	var err error
	if status["conditions"], err = unstructuredList(conditions); err != nil {
		return err
	}
	if report.loadBalancers != nil {
		if status["loadBalancers"], err = unstructuredList(report.loadBalancers); err != nil {
			return err
		}
	}
	object.Object["status"] = status
	// controller 在 Lease 过期时覆盖 AgentReady 与 vips；agent 恢复后以 force 收回。
	return kube.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(object), fieldOwner, client.ForceOwnership)
}

// hostObject 是只含身份的 LoadBalancerHost：agent 不拥有 spec、label、finalizer。
func (p *kubePlane) hostObject() *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(networkv1alpha1.GroupVersion.WithKind("LoadBalancerHost"))
	object.SetName(p.config.NodeName)
	return object
}

// unstructuredList 把 status 中的列表转为 SSA 所用的 unstructured 形式。
func unstructuredList[T any](items []T) ([]any, error) {
	result := make([]any, 0, len(items))
	for i := range items {
		item, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&items[i])
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, nil
}
