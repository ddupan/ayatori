//go:build integration

package lb_test

import (
	"testing"
	"time"

	"uuid"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	lbHost  = "lb-1"
	lbAgent = "spiffe://lab.example.test/node/lb-1/ayatori-lb-agent"
)

// registerHost 是主机的 agent 注册它。
func (c *controlPlane) registerHost(t *testing.T) {
	t.Helper()
	if _, err := c.agent.RegisterLoadBalancerHost(t.Context(), api.RegisterLoadBalancerHostParams{Name: lbHost}); err != nil {
		t.Fatal("register host:", err)
	}
}

// hostHas 让主机的 agent 报告本机是否还有 team/web 的配置。agent 的权限经投射生效，生效前重试。
func (c *controlPlane) hostHas(t *testing.T, uid uuid.UUID, present bool) {
	t.Helper()
	status := api.LoadBalancerHostStatus{Ready: true}
	if present {
		status.LoadBalancers = []api.HostLoadBalancer{{Project: team, Name: web, UID: uid, Present: true,
			Reload: api.HostLoadBalancerReloadSucceeded}}
	}
	eventually(t, "the agent reports", func() bool {
		if err := c.agent.HeartbeatLoadBalancerHost(t.Context(), api.HeartbeatLoadBalancerHostParams{Name: lbHost}); err != nil {
			return false
		}
		_, err := c.agent.ReplaceLoadBalancerHostStatus(t.Context(), &status, api.ReplaceLoadBalancerHostStatusParams{Name: lbHost})
		return err == nil
	})
}

// holdsAddress 确认删除中的对象在 d 内（收敛循环每 100ms 复查一次）一直在，VIP 没有释放。
func (c *controlPlane) holdsAddress(t *testing.T, d time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := c.get(t); err != nil {
			t.Fatal("loadbalancer removed while a host may still announce its address:", err)
		}
	}
	if _, err := c.createLB(t.Context(), "other"); err == nil {
		t.Fatal("address was released while a host may still announce it")
	}
}

func (c *controlPlane) removed(t *testing.T) {
	t.Helper()
	eventually(t, "the loadbalancer is removed", func() bool {
		_, err := c.get(t)
		return isNotFound(err)
	})
	if _, err := c.createLB(t.Context(), "other"); err != nil {
		t.Fatal("address was not released:", err)
	}
}

func TestAddressIsReleasedOnlyAfterEveryHostRemovedItsConfig(t *testing.T) {
	c := run(t, testenv.PostgreSQLDatabase(t), nil)
	c.setUp(t)
	c.registerHost(t)
	lb, err := c.get(t)
	if err != nil {
		t.Fatal(err)
	}
	c.hostHas(t, lb.Metadata.UID, true)

	c.delete(t)
	c.holdsAddress(t, time.Second)
	c.hostHas(t, lb.Metadata.UID, false)
	c.removed(t)
}

// 失联的主机可能仍在宣告 VIP：等它报告，或由平台 admin 强制移除主机。
func TestUnreachableHostHoldsTheAddressUntilForceRemoved(t *testing.T) {
	c := run(t, testenv.PostgreSQLDatabase(t), nil)
	c.setUp(t)
	c.registerHost(t)

	c.delete(t)
	c.holdsAddress(t, time.Second)
	if _, err := c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lbHost,
		Force: api.NewOptBool(true)}); err != nil {
		t.Fatal("force remove host:", err)
	}
	c.removed(t)
}
