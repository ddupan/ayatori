package agent

import (
	"context"
	"errors"
	"time"

	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

// controlPlane 是 agent 与控制面之间的端口（ADR-0022）：跟随本机的期望配置，写回本机报告。每种控制面
// 一个实现；控制面不可用时由实现重试，宣告不受影响。
type controlPlane interface {
	// Run 连接控制面直到 ctx 结束：期望配置可能变化时向 changed 发信号，按 report 写回本机报告。
	Run(ctx context.Context, report func() hostReport, changed chan<- struct{})
	// Desired 是当前完整的期望配置。尚未完整读取时返回 errNotSynced：这时不能据此删除任何配置。
	Desired(ctx context.Context) (desired, error)
}

var errNotSynced = errors.New("尚未读到完整的期望配置")

// desired 是本机的期望配置。本机上不属于 loadBalancers 的配置都要删除。
type desired struct {
	// purge 表示主机删除中：清除本机全部配置，忽略 loadBalancers。
	purge         bool
	loadBalancers []assigned
}

type assigned struct {
	snapshot loadbalancer.Snapshot
	// digest 是控制面给出的这份期望配置的摘要，本机配置与之一致时原样报告。
	digest string
	// deleting 表示对象删除中：删除它在本机的配置并照常报告，直到本机不再有它。
	deleting bool
}

// hostReport 是写回控制面的本机报告。
type hostReport struct {
	// status 是最近一轮观察到的本机事实。
	status loadbalancer.AgentStatus
	// ready 由 status 判断，并要求宣告循环最近成功收敛过；message 是未就绪的原因。
	ready   bool
	message string
	// converged 表示本机收敛至少成功过一轮。在此之前 loadBalancers 为空不代表本机没有配置。
	converged bool
	// loadBalancers 为 nil 时不在本机收敛，agent 不报告这一项。
	loadBalancers []hostLoadBalancer
	// purged 表示主机删除中、本机配置已全部清除。
	purged bool
}

// hostLoadBalancer 是一个 LoadBalancer 在本机的代理配置事实。
type hostLoadBalancer struct {
	owner address.Owner
	// digest 是本机配置与之完全一致的期望配置的摘要；不一致时为空。
	digest  string
	present bool
	reload  loadbalancer.Reload
	message string
	servers []loadbalancer.ServerHealth
}

// staleRounds 是本机宣告循环多少轮没有成功收敛即报告未就绪：在线状态由另一个 goroutine 维持，宣告循环
// 卡住时控制面从在线状态看不出来。
const staleRounds = 5

func (a *Agent) hostReport() hostReport {
	status := a.Status()
	ready, message := status.Ready(time.Now(), staleRounds*a.config.Interval.Duration)
	report := hostReport{status: status, ready: ready, message: message}
	if a.config.DataPlane != nil {
		a.mu.Lock()
		report.loadBalancers = append([]hostLoadBalancer{}, a.loadBalancers...)
		report.purged = a.purged
		report.converged = a.converged
		a.mu.Unlock()
	}
	return report
}
