package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"go.ddupan.top/ayatori/internal/infra/clientcert"
	"go.ddupan.top/ayatori/internal/infra/node"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

// Role 是 LB 主机的角色（ADR-0022）：Node label node-role.kubernetes.io/loadbalancer，
// condition loadbalancer.ayatori.ddupan.top/Ready，Lease <node>-loadbalancer。
const Role = "loadbalancer"

// Node condition 的 Reason。
const (
	reasonAgentReady   = "AgentReady"
	reasonHAProxyDown  = "HAProxyDown"
	reasonNoBGPSession = "NoBGPSession"
)

// newKubePlane 在 config.NodeName 设置时准备访问 API 的配置。用证书身份时，第一次调用 restConfig 才
// 启动申请与续签：部署方 join（写入 bootstrap-kubeconfig）之前 LB 主机就要宣告，这期间 restConfig
// 返回错误，由 Run 重试，宣告不受影响。返回的 stop 停止续签。
func newKubePlane(config Config, registry prometheus.Registerer, logger *slog.Logger) (plane *kubePlane, stop func()) {
	plane = &kubePlane{config: config, logger: logger}
	if config.CredentialsDir == "" {
		plane.restConfig = func() (*rest.Config, error) { return clientcmd.BuildConfigFromFlags("", config.Kubeconfig) }
		return plane, func() {}
	}
	dir := config.CredentialsDir
	// 控制面的证书到期指标覆盖不到主机上的证书；agent 停机超过剩余有效期就要重新首次签发（ADR-0022）。
	registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ayatori_lb_agent_client_certificate_not_after_timestamp_seconds",
		Help: "agent 客户端证书的到期时间；尚未签发时为 0。",
	}, func() float64 {
		notAfter, err := clientcert.NotAfter(dir)
		if err != nil {
			return 0
		}
		return float64(notAfter.Unix())
	}))
	var mu sync.Mutex
	var stopRenewal func()
	plane.restConfig = func() (*rest.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		if stopRenewal == nil {
			var err error
			if stopRenewal, err = clientcert.Start(context.Background(), node.Identity(dir, config.NodeName, Role)); err != nil {
				stopRenewal = nil
				return nil, fmt.Errorf("等待部署方 join：%w", err)
			}
		}
		return clientcert.RESTConfig(dir)
	}
	stop = func() {
		mu.Lock()
		defer mu.Unlock()
		if stopRenewal != nil {
			stopRenewal()
		}
	}
	return plane, stop
}

// nodeStatus 把本机事实转为 loadbalancer 角色的就绪：HAProxy 应答且至少一个 BGP 会话已建立，
// 本机才能承接新的 VIP。单个 VIP 是否宣告不影响它，那是 LoadBalancer 的 status。
func nodeStatus(s loadbalancer.AgentStatus) node.Status {
	switch {
	case !s.HAProxyUp:
		return node.Status{Reason: reasonHAProxyDown, Message: "HAProxy stats socket 不应答"}
	case !slices.ContainsFunc(s.Neighbors, func(n loadbalancer.NeighborStatus) bool { return n.Established }):
		return node.Status{Reason: reasonNoBGPSession, Message: fmt.Sprintf("%d 个 BGP 邻居均未建立会话", len(s.Neighbors))}
	default:
		return node.Status{Ready: true, Reason: reasonAgentReady}
	}
}
