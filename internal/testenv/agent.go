//go:build integration

package testenv

import (
	"net"
	"net/netip"
	"sync"
	"testing"

	api "github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/server"
)

// Loopback 是进程内 BGP 对端与 agent 会话使用的地址。
const Loopback = "127.0.0.1"

// FreePort 返回 Loopback 上当前空闲的 TCP 端口。
func FreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", Loopback+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

// StartRouter 在进程内运行作为对端的 GoBGP（模拟 VyOS：被动，接受全部路径，与 FRR 默认一样是
// graceful restart helper）。
func StartRouter(t *testing.T, port int) *server.BgpServer {
	t.Helper()
	router := server.NewBgpServer()
	go router.Serve()
	t.Cleanup(router.Stop)
	if err := router.StartBgp(t.Context(), &api.StartBgpRequest{Global: &api.Global{
		Asn: 65002, RouterId: "10.60.0.1", ListenPort: int32(port), ListenAddresses: []string{Loopback},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := router.AddPeer(t.Context(), &api.AddPeerRequest{Peer: &api.Peer{
		Conf: &api.PeerConf{NeighborAddress: Loopback, PeerAsn: 65100}, Transport: &api.Transport{PassiveMode: true},
		GracefulRestart: &api.GracefulRestart{Enabled: true, HelperOnly: true},
		AfiSafis: []*api.AfiSafi{{
			Config:            &api.AfiSafiConfig{Family: &api.Family{Afi: api.Family_AFI_IP, Safi: api.Family_SAFI_UNICAST}, Enabled: true},
			MpGracefulRestart: &api.MpGracefulRestart{Config: &api.MpGracefulRestartConfig{Enabled: true}},
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	return router
}

// FakeVIPs 代替 lo（修改它需要 CAP_NET_ADMIN，由 TestLoopback 在容器中验证）。
// Refuse 的地址无法成为本机地址。
type FakeVIPs struct {
	mu      sync.Mutex
	held    map[netip.Addr]bool
	refused map[netip.Addr]bool
}

func NewFakeVIPs() *FakeVIPs {
	return &FakeVIPs{held: map[netip.Addr]bool{}, refused: map[netip.Addr]bool{}}
}

func (f *FakeVIPs) Sync(want []netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = map[netip.Addr]bool{}
	for _, vip := range want {
		f.held[vip] = !f.refused[vip]
	}
	return nil
}

func (f *FakeVIPs) Local(vip netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held[vip]
}

func (f *FakeVIPs) Refuse(vip netip.Addr, refused bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused[vip] = refused
}
