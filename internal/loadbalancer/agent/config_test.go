package agent_test

import (
	"os"
	"path/filepath"
	"testing"

	"go.ddupan.top/ayatori/internal/loadbalancer/agent"
)

const baseConfig = `asn: 65100
routerID: 10.60.0.30
neighbors: [{address: 10.60.0.1, asn: 65002}]
vipPool: 10.62.0.0/24
haproxySocket: /run/haproxy/agent.sock
`

const dataPlane = `dataPlane: {url: "http://127.0.0.1:5556", username: lb-agent, passwordFile: /etc/password}
`

// TestConfigChoosesOneControlPlane：加入控制面时恰好选择一种控制面，native 控制面需要在本机收敛。
func TestConfigChoosesOneControlPlane(t *testing.T) {
	for _, c := range []struct {
		name, config string
		ok           bool
	}{
		{"只在本机宣告", "", true},
		{"native", "nodeName: lb-1\ncontrolPlane: {url: https://ayatori, audience: ayatori}\n" + dataPlane, true},
		{"Kubernetes", "nodeName: lb-1\nkubeconfig: /etc/kubeconfig\n" + dataPlane, true},
		{"native 不能同时有 Kubernetes 凭据", "nodeName: lb-1\ncontrolPlane: {url: https://ayatori, audience: ayatori}\ncredentialsDir: /etc/lb\n" + dataPlane, false},
		{"native 需要 dataPlane", "nodeName: lb-1\ncontrolPlane: {url: https://ayatori, audience: ayatori}\n", false},
		{"native 需要 audience", "nodeName: lb-1\ncontrolPlane: {url: https://ayatori}\n" + dataPlane, false},
		{"controlPlane 需要 nodeName", "controlPlane: {url: https://ayatori, audience: ayatori}\n" + dataPlane, false},
		{"nodeName 需要一种控制面", "nodeName: lb-1\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lb-agent.yaml")
			if err := os.WriteFile(path, []byte(baseConfig+c.config), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := agent.LoadConfig(path); (err == nil) != c.ok {
				t.Errorf("LoadConfig() error = %v, want ok = %v", err, c.ok)
			}
		})
	}
}
