//go:build integration

package agent_test

import (
	"context"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/app"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	lbreconcile "go.ddupan.top/ayatori/internal/controlplane/lb"
	"go.ddupan.top/ayatori/internal/controlplane/server"
	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/haproxy"
	"go.ddupan.top/ayatori/internal/loadbalancer/agent"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	nativeAudience = "ayatori-test"
	nativeAdmin    = "admin"
	nativeProject  = "team"
	nativeAgent    = "spiffe://lab.example.test/node/" + lbHost + "/ayatori-lb-agent"
)

// TestAgentFollowsNativeControlPlane：agent 以本机 Workload API 签发的 JWT-SVID 认证，注册本机后跟随 native
// 控制面给本机的分配收敛 HAProxy，并在主机 status 中报告与哪份分配一致（ADR-0029）。控制面稍后才可达、权限
// 稍后才生效时重试；删除、重启、控制面不可达与删除主机的行为与 Kubernetes 控制面相同。
func TestAgentFollowsNativeControlPlane(t *testing.T) {
	port := resetHAProxy(t)
	proxy := loadbalancer.Host{Name: "fixture", ProxyURL: "http://127.0.0.1:" + strconv.Itoa(port)}
	hosts := &haproxy.Hosts{HTTP: http.DefaultClient, Username: dataPlaneUser, Password: dataPlanePassword, ConnectTimeout: 5 * time.Second}
	orphan := loadbalancer.Reconstitute(loadbalancer.Snapshot{Owner: address.Owner{UID: orphanUID},
		Address: netip.MustParseAddr("10.62.0.9"), Ports: []loadbalancer.Port{{Port: 7100, Backend: "gone", MissingBackend: true}}})
	if err := hosts.Apply(t.Context(), proxy, orphan); err != nil {
		t.Fatal(err)
	}

	f := startNative(t)
	f.hosts, f.proxy = hosts, proxy
	f.createBackend(t, "127.0.0.1")
	web := f.create(t, "web", "10.62.0.5")

	// agent 在控制面不可达时启动：注册不上、分配读不到时不清理任何配置，恢复后注册本机。
	start := func() func() { return f.startAgent(t, port) }
	f.api.cut()
	stop := start()
	time.Sleep(2 * agent.ConvergeInterval)
	if got, err := hosts.Owners(t.Context(), proxy); err != nil || !slices.Equal(got, []string{orphanUID}) {
		t.Fatalf("注册之前 Owners() = %v, %v", got, err)
	}
	if host := f.host(t); host != nil {
		t.Fatalf("控制面不可达时主机已存在：%+v", host)
	}
	f.api.restore(t)
	waitForLong(t, "agent 注册本机", f.registered(t))
	waitForLong(t, "收敛并报告与分配一致", f.matches(t, web))
	if host := f.host(t); host.Spec.Agent != nativeAgent {
		t.Fatalf("主机的 agent 是 %s", host.Spec.Agent)
	}
	waitForLong(t, "已不存在的 LoadBalancer 的配置被删除", f.owners(t, web.Metadata.UID.String()))
	if host := f.host(t); host == nil || !host.Agent.Connected {
		t.Fatalf("agent 应在线：%+v", host)
	}

	t.Run("Backend 变化后重新收敛", func(t *testing.T) {
		before := f.assignment(t, web).Digest
		f.replaceBackend(t, "127.0.0.2")
		if f.assignment(t, web).Digest == before {
			t.Fatal("Backend 变化应改变摘要")
		}
		waitForLong(t, "报告新的摘要", f.matches(t, web))
	})
	t.Run("删除时清理，主机不再有配置后对象消失", func(t *testing.T) {
		f.delete(t, web)
		waitForLong(t, "本机已没有任何配置", f.owners(t))
		waitForLong(t, "对象消失", f.gone(t, web))
		waitForLong(t, "不再报告", f.reported(t, web, func(r *api.HostLoadBalancer) bool { return r == nil }))
	})
	t.Run("重启后补上停机期间的增删", func(t *testing.T) {
		gone := f.create(t, "gone", "10.62.0.4")
		waitForLong(t, "收敛 gone", f.owners(t, gone.Metadata.UID.String()))
		stop()
		f.delete(t, gone)
		added := f.create(t, "added", "10.62.0.6")
		stop = start()
		waitForLong(t, "停机期间删除的配置被清理、新建的被下发", f.owners(t, added.Metadata.UID.String()))
		waitForLong(t, "报告新建的", f.matches(t, added))
		waitForLong(t, "删除的对象消失", f.gone(t, gone))
		f.delete(t, added)
		waitForLong(t, "清理 added", f.owners(t))
	})
	t.Run("控制面不可达期间不清理，恢复后清理", func(t *testing.T) {
		kept := f.create(t, "kept", "10.62.0.3")
		waitForLong(t, "收敛 kept", f.owners(t, kept.Metadata.UID.String()))
		f.api.cut()
		f.delete(t, kept)
		time.Sleep(3 * agent.ConvergeInterval)
		if got, err := hosts.Owners(t.Context(), proxy); err != nil || !slices.Equal(got, []string{kept.Metadata.UID.String()}) {
			t.Fatalf("控制面不可达期间 Owners() = %v, %v", got, err)
		}
		f.api.restore(t)
		waitForLong(t, "恢复后清理", f.owners(t))
		waitForLong(t, "对象消失", f.gone(t, kept))
	})
	t.Run("删除主机时清除本机全部配置，报告 purged 后主机移除", func(t *testing.T) {
		doomed := f.create(t, "doomed", "10.62.0.2")
		waitForLong(t, "收敛 doomed", f.owners(t, doomed.Metadata.UID.String()))
		if _, err := f.admin.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lbHost}); err != nil {
			t.Fatal("delete host:", err)
		}
		waitForLong(t, "本机配置全部清除", f.owners(t))
		waitForLong(t, "主机移除", func() bool { return f.host(t) == nil })
		// 运行中的 agent 不再注册（与 kubelet 相同）；重启后注册，照常收敛（退役须先删除 SPIRE 条目）。
		time.Sleep(2 * agent.ConvergeInterval)
		if host := f.host(t); host != nil {
			t.Fatalf("运行中的 agent 重新注册了主机：%+v", host)
		}
		stop()
		stop = start()
		waitForLong(t, "重启后注册本机", f.registered(t))
		waitForLong(t, "照常收敛", f.matches(t, doomed))
	})
}

// native 是 native 控制面与本机代理两侧的观察。
type native struct {
	admin *api.Client
	api   *apiProxy
	// ca 是控制面证书的 CA 文件。
	ca    string
	hosts *haproxy.Hosts
	proxy loadbalancer.Host
}

// startNative 启动控制面；agent 经可切断的代理访问它，测试以管理员身份直连。
func startNative(t *testing.T) *native {
	t.Helper()
	users, spire := authntest.NewIssuer(t), authntest.NewSPIRE(t, "lab.example.test")
	spire.Attest(nativeAgent)
	spire.Serve(t)
	t.Setenv("SPIFFE_ENDPOINT_SOCKET", spire.Socket())
	hostAgents, err := server.ParseHostAgents("spiffe://lab.example.test/node/{host}/ayatori-lb-agent", "lab.example.test")
	if err != nil {
		t.Fatal(err)
	}
	a, err := app.New(t.Context(), app.Config{DSN: testenv.PostgreSQLDatabase(t),
		Pool:           address.Pool{Prefix: netip.MustParsePrefix(vipPool)},
		LoadBalancer:   lbreconcile.Options{Retry: 100 * time.Millisecond, Observe: time.Second},
		Authentication: authn.Config{Audience: nativeAudience, Users: users.Config(), Workloads: spire.Config()},
		Admins:         []string{"user:" + nativeAdmin}, HostAgents: hostAgents,
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal("app:", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Run(ctx)
	}()
	srv := httptest.NewTLSServer(a.Handler)
	t.Cleanup(func() {
		cancel()
		<-done
		srv.CloseClientConnections()
		srv.Close()
		a.Close()
	})
	token := authntest.Bearer(users.Token(t, authntest.Claims{Subject: nativeAdmin, Audience: nativeAudience, Expiry: time.Now().Add(time.Hour)}))
	admin, err := api.NewClient(srv.URL, token, api.WithClient(srv.Client()))
	if err != nil {
		t.Fatal("client:", err)
	}
	if _, err := admin.CreateProject(t.Context(), &api.CreateProject{Name: nativeProject}); err != nil {
		t.Fatal("create project:", err)
	}
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &native{admin: admin, api: startAPIProxy(t, srv.URL), ca: ca}
}

// startAgent 启动跟随 native 控制面的 agent，返回停止它的函数。
func (f *native) startAgent(t *testing.T, dataPlanePort int) func() {
	t.Helper()
	dir := t.TempDir()
	password := filepath.Join(dir, "password")
	if err := os.WriteFile(password, []byte(dataPlanePassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	port := testenv.FreePort(t)
	testenv.StartRouter(t, port)
	ctx, cancel := context.WithCancel(t.Context())
	a, err := agent.New(ctx, agent.Config{
		ASN: 65100, RouterID: routerID, VIPPool: vipPool, HAProxySocket: filepath.Join(dir, "absent.sock"),
		Neighbors:    []agent.Neighbor{{Address: loopback, ASN: 65002, Port: uint32(port)}},
		Interval:     metav1.Duration{Duration: 200 * time.Millisecond},
		NodeName:     lbHost,
		ControlPlane: &agent.ControlPlane{URL: f.api.url(), Audience: nativeAudience, CAFile: f.ca},
		DataPlane: &agent.DataPlane{URL: "http://127.0.0.1:" + strconv.Itoa(dataPlanePort), Username: dataPlaneUser, PasswordFile: password,
			ConnectTimeout: metav1.Duration{Duration: 5 * time.Second}},
	}, testenv.NewFakeVIPs(), prometheus.NewRegistry(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
		}
	}
	t.Cleanup(stop)
	return stop
}

func (f *native) backend(endpoint string) api.LoadBalancerBackendSpec {
	return api.LoadBalancerBackendSpec{Endpoints: []api.Endpoint{{Address: endpoint, Port: 5555}}}
}

func (f *native) createBackend(t *testing.T, endpoint string) {
	t.Helper()
	if _, err := f.admin.CreateLoadBalancerBackend(t.Context(), &api.CreateLoadBalancerBackend{Name: "pg", Spec: f.backend(endpoint)},
		api.CreateLoadBalancerBackendParams{Project: nativeProject}); err != nil {
		t.Fatal("create backend:", err)
	}
}

// replaceBackend 同时改为 HTTP 健康检查：没有给出期望状态码时控制面在分配中补上缺省值，摘要仍按 Backend 计算。
func (f *native) replaceBackend(t *testing.T, endpoint string) {
	t.Helper()
	spec := f.backend(endpoint)
	spec.HealthCheck = api.NewOptHealthCheck(api.HealthCheck{Type: api.NewOptHealthCheckType(api.HealthCheckTypeHTTP),
		Path: api.NewOptString("/v3/health")})
	if _, err := f.admin.ReplaceLoadBalancerBackend(t.Context(), &api.ReplaceLoadBalancerBackend{Spec: spec},
		api.ReplaceLoadBalancerBackendParams{Project: nativeProject, Name: "pg"}); err != nil {
		t.Fatal("replace backend:", err)
	}
}

func (f *native) create(t *testing.T, name, vip string) *api.LoadBalancer {
	t.Helper()
	lb, err := f.admin.CreateLoadBalancer(t.Context(), &api.CreateLoadBalancer{Name: api.Name(name), Spec: api.LoadBalancerSpec{
		Address: api.NewOptIPv4(netip.MustParseAddr(vip)),
		Ports:   []api.LoadBalancerPort{{Port: 7000, BackendRef: api.BackendRef{Name: "pg"}}},
	}}, api.CreateLoadBalancerParams{Project: nativeProject})
	if err != nil {
		t.Fatal("create loadbalancer:", err)
	}
	return lb
}

func (f *native) delete(t *testing.T, lb *api.LoadBalancer) {
	t.Helper()
	if _, err := f.admin.DeleteLoadBalancer(t.Context(), api.DeleteLoadBalancerParams{Project: nativeProject,
		Name: lb.Metadata.Name}); err != nil {
		t.Fatal("delete loadbalancer:", err)
	}
}

func (f *native) gone(t *testing.T, lb *api.LoadBalancer) func() bool {
	return func() bool {
		_, err := f.admin.GetLoadBalancer(t.Context(), api.GetLoadBalancerParams{Project: nativeProject, Name: lb.Metadata.Name})
		var problem *api.ProblemStatusCode
		return errors.As(err, &problem) && problem.StatusCode == http.StatusNotFound
	}
}

// host 是管理员读到的主机；不存在时为 nil。
func (f *native) host(t *testing.T) *api.LoadBalancerHost {
	t.Helper()
	host, err := f.admin.GetLoadBalancerHost(t.Context(), api.GetLoadBalancerHostParams{Name: lbHost})
	if err != nil {
		return nil
	}
	return host
}

func (f *native) registered(t *testing.T) func() bool {
	return func() bool { return f.host(t) != nil }
}

// assignment 是控制面给主机的 lb 的分配。
func (f *native) assignment(t *testing.T, lb *api.LoadBalancer) api.Assignment {
	t.Helper()
	list, err := f.admin.ListLoadBalancerHostAssignments(t.Context(), api.ListLoadBalancerHostAssignmentsParams{Name: lbHost})
	if err != nil {
		t.Fatal("list assignments:", err)
	}
	i := slices.IndexFunc(list.Items, func(a api.Assignment) bool { return a.UID == lb.Metadata.UID })
	if i < 0 {
		t.Fatalf("没有 %s 的分配", lb.Metadata.Name)
	}
	return list.Items[i]
}

// reported 对主机 status 中 lb 的报告调用 check；没有该项时传入 nil。
func (f *native) reported(t *testing.T, lb *api.LoadBalancer, check func(*api.HostLoadBalancer) bool) func() bool {
	return func() bool {
		host := f.host(t)
		if host == nil {
			return false
		}
		i := slices.IndexFunc(host.Status.LoadBalancers, func(r api.HostLoadBalancer) bool { return r.UID == lb.Metadata.UID })
		if i < 0 {
			return check(nil)
		}
		return check(&host.Status.LoadBalancers[i])
	}
}

// matches 在主机报告本机配置与 lb 当前的分配一致、reload 成功时满足。
func (f *native) matches(t *testing.T, lb *api.LoadBalancer) func() bool {
	return func() bool {
		want := f.assignment(t, lb).Digest
		return f.reported(t, lb, func(r *api.HostLoadBalancer) bool {
			return r != nil && r.Digest.Or("") == want && r.Present && r.Reload == api.HostLoadBalancerReloadSucceeded
		})()
	}
}

func (f *native) owners(t *testing.T, want ...string) func() bool {
	return func() bool {
		got, err := f.hosts.Owners(t.Context(), f.proxy)
		return err == nil && slices.Equal(got, want)
	}
}
