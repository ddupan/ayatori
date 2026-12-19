//go:build integration

package lb_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/app"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/lb"
	"go.ddupan.top/ayatori/internal/controlplane/server"
	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/powerdns"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	zoneName = "lb.example.test"
	team     = "team"
	web      = "web"
	vip      = "10.62.0.2"
	audience = "ayatori-test"
	admin    = "admin"
	hostname = web + "." + team + "." + zoneName
)

var pool = address.Pool{Prefix: netip.MustParsePrefix("10.62.0.0/29")}

func startZone(t *testing.T) *powerdns.Zone {
	t.Helper()
	return powerdns.New(testenv.PowerDNSZone(t, zoneName), testenv.PowerDNSAPIKey, zoneName, http.DefaultClient)
}

// unreachableZone 指向没有服务监听的端口：每次调用都真实地失败。
func unreachableZone() *powerdns.Zone {
	return powerdns.New("http://127.0.0.1:1", testenv.PowerDNSAPIKey, zoneName, http.DefaultClient)
}

// controlPlane 是一次主进程的运行；stop 模拟进程退出，同一数据库可以再启动一次。
type controlPlane struct {
	*api.Client
	// agent 以 lbAgent 的身份调用 API。
	agent *api.Client
	stop  func()
}

func run(t *testing.T, dsn string, dns lb.DNS) *controlPlane {
	t.Helper()
	options := lb.Options{Zone: zoneName, Retry: 100 * time.Millisecond, Observe: time.Second}
	if dns != nil {
		options.DNS = dns
	}
	users, spire := authntest.NewIssuer(t), authntest.NewSPIRE(t, "lab.example.test")
	spire.Serve(t)
	hostAgents, err := server.ParseHostAgents("spiffe://lab.example.test/node/{host}/ayatori-lb-agent", "lab.example.test")
	if err != nil {
		t.Fatal(err)
	}
	a, err := app.New(t.Context(), app.Config{DSN: dsn, Pool: pool, LoadBalancer: options,
		Authentication: authn.Config{Audience: audience, Users: users.Config(), Workloads: spire.Config()},
		Admins:         []string{"user:" + admin}, HostAgents: hostAgents,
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
	srv := httptest.NewServer(a.Handler)
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		<-done
		srv.CloseClientConnections()
		srv.Close()
		a.Close()
	}
	t.Cleanup(stop)
	token := authntest.Bearer(users.Token(t, authntest.Claims{Subject: admin, Audience: audience, Expiry: time.Now().Add(time.Hour)}))
	client, err := api.NewClient(srv.URL, token, api.WithClient(srv.Client()))
	if err != nil {
		t.Fatal("client:", err)
	}
	agentToken := authntest.Bearer(spire.Token(t, authntest.Claims{Subject: lbAgent, Audience: audience, Expiry: time.Now().Add(time.Hour)}))
	agent, err := api.NewClient(srv.URL, agentToken, api.WithClient(srv.Client()))
	if err != nil {
		t.Fatal("agent client:", err)
	}
	return &controlPlane{Client: client, agent: agent, stop: stop}
}

func (c *controlPlane) setUp(t *testing.T) {
	t.Helper()
	if _, err := c.CreateProject(t.Context(), &api.CreateProject{Name: team}); err != nil {
		t.Fatal("create project:", err)
	}
	if _, err := c.createLB(t.Context(), web); err != nil {
		t.Fatal("create loadbalancer:", err)
	}
}

func (c *controlPlane) createLB(ctx context.Context, name string) (*api.LoadBalancer, error) {
	return c.CreateLoadBalancer(ctx, &api.CreateLoadBalancer{Name: api.Name(name), Spec: api.LoadBalancerSpec{
		Address: api.NewOptIPv4(netip.MustParseAddr(vip)),
		Ports:   []api.LoadBalancerPort{{Port: 443, BackendRef: api.BackendRef{Name: web}}},
	}}, api.CreateLoadBalancerParams{Project: team})
}

func (c *controlPlane) get(t *testing.T) (*api.LoadBalancer, error) {
	t.Helper()
	return c.GetLoadBalancer(t.Context(), api.GetLoadBalancerParams{Project: team, Name: web})
}

func (c *controlPlane) delete(t *testing.T) {
	t.Helper()
	if _, err := c.DeleteLoadBalancer(t.Context(), api.DeleteLoadBalancerParams{Project: team, Name: web}); err != nil {
		t.Fatal("delete:", err)
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !condition(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

func isNotFound(err error) bool {
	var problem *api.ProblemStatusCode
	return errors.As(err, &problem) && problem.StatusCode == http.StatusNotFound
}

func hasRecord(t *testing.T, zone *powerdns.Zone, want ...netip.Addr) bool {
	t.Helper()
	record, err := zone.Record(t.Context(), hostname)
	if err != nil {
		t.Fatal("read record:", err)
	}
	return slices.Equal(record, want)
}

func TestHostnameIsPublishedAndRemovedBeforeAddressIsReleased(t *testing.T) {
	zone := startZone(t)
	c := run(t, testenv.PostgreSQLDatabase(t), zone)
	c.setUp(t)

	eventually(t, "the hostname is published", func() bool {
		got, err := c.get(t)
		return err == nil && got.Status.Hostname.Value == hostname
	})
	if !hasRecord(t, zone, netip.MustParseAddr(vip)) {
		t.Fatal("status reports a hostname the zone does not have")
	}

	list, err := c.ListLoadBalancers(t.Context(), api.ListLoadBalancersParams{Project: team})
	if err != nil {
		t.Fatal("list:", err)
	}
	c.delete(t)
	eventually(t, "the loadbalancer is removed", func() bool {
		_, err := c.get(t)
		return isNotFound(err)
	})
	if !hasRecord(t, zone) {
		t.Fatal("removed loadbalancer left its record behind")
	}
	if _, err := c.createLB(t.Context(), "other"); err != nil {
		t.Fatal("address was not released:", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	stream, err := c.WatchLoadBalancers(ctx, api.WatchLoadBalancersParams{Project: team,
		Revision: api.NewOptString(list.Revision)})
	if err != nil {
		t.Fatal("watch:", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		event, err := stream.Next(ctx)
		if err != nil {
			t.Fatal("watch ended before the removal:", err)
		}
		if event.Event == api.LoadBalancerEventEventDELETED {
			if event.Data.Metadata.Name != web {
				t.Fatalf("deleted %s, want %s", event.Data.Metadata.Name, web)
			}
			return
		}
	}
}

// 主进程重启、DNS 不可用都只推迟删除：记录删除得到确认之前不释放 VIP。
func TestDeletionWaitsForDNSAcrossRestarts(t *testing.T) {
	zone := startZone(t)
	dsn := testenv.PostgreSQLDatabase(t)

	first := run(t, dsn, zone)
	first.setUp(t)
	eventually(t, "the hostname is published", func() bool {
		got, err := first.get(t)
		return err == nil && got.Status.Hostname.Set
	})
	first.stop()

	broken := run(t, dsn, unreachableZone())
	broken.delete(t)
	time.Sleep(time.Second)
	got, err := broken.get(t)
	if err != nil {
		t.Fatal("loadbalancer removed while DNS was unreachable:", err)
	}
	if !got.Metadata.DeletionRequestedAt.Set {
		t.Fatal("deletion was not recorded")
	}
	if _, err := broken.createLB(t.Context(), "other"); err == nil {
		t.Fatal("address was released while DNS was unreachable")
	}
	broken.stop()

	recovered := run(t, dsn, zone)
	eventually(t, "the loadbalancer is removed", func() bool {
		_, err := recovered.get(t)
		return isNotFound(err)
	})
	if !hasRecord(t, zone) {
		t.Fatal("removed loadbalancer left its record behind")
	}
}

func TestWithoutDNSDeletionCompletesAtOnce(t *testing.T) {
	c := run(t, testenv.PostgreSQLDatabase(t), nil)
	c.setUp(t)
	c.delete(t)
	eventually(t, "the loadbalancer is removed", func() bool {
		_, err := c.get(t)
		return isNotFound(err)
	})
}

// 收敛循环写的 status 与最终移除以控制面的身份审计；status 没变时不写入，也不留下记录。
func TestControlPlaneWritesAreAudited(t *testing.T) {
	c := run(t, testenv.PostgreSQLDatabase(t), startZone(t))
	c.setUp(t)
	eventually(t, "the hostname is published", func() bool {
		got, err := c.get(t)
		return err == nil && got.Status.Hostname.Value == hostname
	})
	c.delete(t)
	eventually(t, "the loadbalancer is removed", func() bool {
		_, err := c.get(t)
		return isNotFound(err)
	})

	log, err := c.ListProjectAuditRecords(t.Context(), api.ListProjectAuditRecordsParams{Project: team})
	if err != nil {
		t.Fatal("read audit log:", err)
	}
	var got []string
	for _, r := range log.Items {
		got = append(got, r.Operation)
		if r.Operation == "createLoadBalancer" || r.Operation == "deleteLoadBalancer" {
			continue
		}
		if r.Subject != "system:control-plane" || r.Target != "loadbalancers/"+web || r.Status.Set || r.GrantedBy.Set ||
			!r.Revision.Set || len(r.Changes) != 1 {
			t.Errorf("%s record = %+v", r.Operation, r)
		}
	}
	want := []string{"removeLoadBalancer", "deleteLoadBalancer", "updateLoadBalancerStatus", "createLoadBalancer"}
	if !slices.Equal(got, want) {
		t.Errorf("audit log = %v, want %v", got, want)
	}
}
