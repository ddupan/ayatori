//go:build integration

package server_test

import (
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	"uuid"

	"github.com/jackc/pgx/v5"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/server"
)

const (
	lb1        = "lb-1"
	lb2        = "lb-2"
	lb1Agent   = "spiffe://lab.example.test/node/lb-1/ayatori-lb-agent"
	lb2Agent   = "spiffe://lab.example.test/node/lb-2/ayatori-lb-agent"
	reportOp   = "replaceLoadBalancerHostStatus"
	registerOp = "registerLoadBalancerHost"
	heartbeat  = "heartbeatLoadBalancerHost"
	deleteHost = "deleteLoadBalancerHost"
	// platformAdmin 由角色绑定授予平台 admin，与部署方声明的 root 不同，经授权引擎检查。
	platformAdmin = "user:pat"
)

// registerHost 是 agent 注册自己的主机。
func registerHost(t *testing.T, c *testServer, name, agent string) *api.LoadBalancerHost {
	t.Helper()
	h, err := register(c.asWorkload(t, agent), t, name)
	if err != nil {
		t.Fatalf("register host %s: %v", name, err)
	}
	return h
}

func register(c *testServer, t *testing.T, name string) (*api.LoadBalancerHost, error) {
	return c.RegisterLoadBalancerHost(t.Context(), api.RegisterLoadBalancerHostParams{Name: api.Name(name)})
}

func getHost(c *testServer, t *testing.T, name string) (*api.LoadBalancerHost, error) {
	return c.GetLoadBalancerHost(t.Context(), api.GetLoadBalancerHostParams{Name: api.Name(name)})
}

func report(c *testServer, t *testing.T, name string, status api.LoadBalancerHostStatus) (*api.LoadBalancerHost, error) {
	return c.ReplaceLoadBalancerHostStatus(t.Context(), &status, api.ReplaceLoadBalancerHostStatusParams{Name: api.Name(name)})
}

func beat(c *testServer, t *testing.T, name string) error {
	return c.HeartbeatLoadBalancerHost(t.Context(), api.HeartbeatLoadBalancerHostParams{Name: api.Name(name)})
}

// serving 是 agent 在本机收敛了 team/web 一个 LoadBalancer 时的报告。
func serving() api.LoadBalancerHostStatus {
	return api.LoadBalancerHostStatus{
		Ready: true,
		Vips:  []api.HostVIP{{Address: netip.MustParseAddr("10.62.0.1"), Announced: true}},
		LoadBalancers: []api.HostLoadBalancer{{Project: team, Name: web, UID: uuid.New(),
			Digest: api.NewOptString("sha256:abc"), Present: true, Reload: api.HostLoadBalancerReloadSucceeded,
			Servers: []api.HostServer{{Port: 443, Address: endpointIP, EndpointPort: 8443, State: "UP",
				CheckStatus: api.NewOptString("L4OK")}}}},
	}
}

func purged() api.LoadBalancerHostStatus {
	return api.LoadBalancerHostStatus{Ready: true, Purged: api.NewOptBool(true)}
}

func countRecords(records []api.AuditRecord, subject, operation string, decision api.AuditRecordDecision) int {
	return len(slices.DeleteFunc(slices.Clone(records), func(r api.AuditRecord) bool {
		return r.Subject != subject || r.Operation != operation || r.Decision != decision
	}))
}

func TestAgentRegistersItsOwnHost(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	grant(t, c, "", adminRole, "user:ed")
	if _, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: adminRole, Subject: platformAdmin}); err != nil {
		t.Fatal(err)
	}
	pat := c.as(t, "pat")

	host := registerHost(t, c, lb1, lb1Agent)
	if host.Spec.Agent != lb1Agent || host.Status.Ready || host.Agent.Connected || host.Agent.LastSeen.Set {
		t.Fatalf("registered host: %+v", host)
	}
	// agent 每次启动都注册：已是它的主机时原样返回，不写入。
	again := registerHost(t, c, lb1, lb1Agent)
	if again.Metadata.UID != host.Metadata.UID || again.Metadata.Revision != host.Metadata.Revision {
		t.Fatalf("registering again changed the host: %+v -> %+v", host.Metadata, again.Metadata)
	}
	list, err := pat.ListLoadBalancerHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Metadata.UID != host.Metadata.UID {
		t.Fatalf("list: %+v", list.Items)
	}

	// 只有 SPIFFE ID 符合模板的 agent 能注册，且只能注册自己的主机；管理员也不能代为注册。
	for name, caller := range map[string]*testServer{
		"another host's agent": c.asWorkload(t, lb1Agent),
		"other workload":       c.asWorkload(t, "spiffe://lab.example.test/node/lb-2/other"),
		"deployment admin":     c,
		"pat (platform admin)": pat,
		"ed (project admin)":   c.as(t, "ed"),
	} {
		if _, err := register(caller, t, lb2); !isStatus(err, http.StatusForbidden) {
			t.Errorf("%s registers %s: %v", name, lb2, err)
		}
	}
	for name, caller := range map[string]*testServer{"project admin": c.as(t, "ed"), "agent": c.asWorkload(t, lb1Agent)} {
		if _, err = caller.ListLoadBalancerHosts(ctx); !isStatus(err, http.StatusForbidden) {
			t.Errorf("%s lists hosts: %v", name, err)
		}
	}

	records := platformLog(t, c)
	allowed := slices.DeleteFunc(slices.Clone(records), func(r api.AuditRecord) bool {
		return r.Operation != registerOp || r.Decision != api.AuditRecordDecisionAllowed
	})
	if len(allowed) != 1 || allowed[0].Subject != lb1Agent || allowed[0].Target != "loadbalancerhosts/"+lb1 ||
		allowed[0].GrantedBy.Value != api.AuditRecordGrantedByAgentIdentity || allowed[0].Status.Value != http.StatusOK {
		t.Fatalf("audit of the registration: %+v", allowed)
	}
	if n := countRecords(records, platformAdmin, registerOp, api.AuditRecordDecisionDenied); n != 1 {
		t.Fatalf("%d denied registrations by %s in %v", n, platformAdmin, operations(records))
	}
}

// 删除中的主机仍要由它的 agent 清空本机配置：重启的 agent 注册时拿回它，而不是被拒绝；移除后再注册是新的主机。
func TestRegisteringAHostBeingDeletedReturnsIt(t *testing.T) {
	c := start(t, broker.Options{})
	agent := c.asWorkload(t, lb1Agent)
	host := registerHost(t, c, lb1, lb1Agent)
	if _, err := c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lb1}); err != nil {
		t.Fatal(err)
	}

	deleting := registerHost(t, c, lb1, lb1Agent)
	if deleting.Metadata.UID != host.Metadata.UID || !deleting.Metadata.DeletionRequestedAt.Set {
		t.Fatalf("registering a host being deleted: %+v", deleting.Metadata)
	}
	if _, err := report(agent, t, lb1, purged()); err != nil {
		t.Fatal(err)
	}
	if _, err := getHost(c, t, lb1); !isStatus(err, http.StatusNotFound) {
		t.Fatalf("host after purged: %v", err)
	}
	if again := registerHost(t, c, lb1, lb1Agent); again.Metadata.UID == host.Metadata.UID {
		t.Fatalf("registering after removal returned the old host %s", host.Metadata.UID)
	}
}

func TestNoHostRegistersWithoutAnAgentIDTemplate(t *testing.T) {
	c := start(t, broker.Options{}, func(o *server.Options) { o.HostAgents = server.HostAgents{} })
	if _, err := register(c.asWorkload(t, lb1Agent), t, lb1); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("register without a template: %v", err)
	}
}

// 名字或 SPIFFE ID 已属于另一台主机只在模板改过后出现，API 无法构造，在存储上验证。
func TestHostAndAgentBelongToOneAnother(t *testing.T) {
	c := start(t, broker.Options{})
	registerHost(t, c, lb1, lb1Agent)
	ctx := resource.ControlPlane(t.Context(), "test", "")
	if _, err := c.loadBalancers.RegisterLoadBalancerHost(ctx, lb1, loadbalancer.LoadBalancerHostSpec{Agent: lb2Agent}); !errors.Is(err, resource.ErrAlreadyExists) {
		t.Fatalf("another agent registers %s: %v", lb1, err)
	}
	if _, err := c.loadBalancers.RegisterLoadBalancerHost(ctx, lb2, loadbalancer.LoadBalancerHostSpec{Agent: lb1Agent}); !errors.Is(err, resource.ErrAlreadyExists) {
		t.Fatalf("%s registers a second host: %v", lb1Agent, err)
	}
}

func TestAgentReportsOnlyItsOwnHost(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	host := registerHost(t, c, lb1, lb1Agent)
	registerHost(t, c, lb2, lb2Agent)
	if _, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: adminRole, Subject: platformAdmin}); err != nil {
		t.Fatal(err)
	}
	agent := c.asWorkload(t, lb1Agent)

	got, err := getHost(agent, t, lb1)
	if err != nil {
		t.Fatal("agent reads its host:", err)
	}
	if got.Metadata.UID != host.Metadata.UID {
		t.Fatalf("agent read %+v", got.Metadata)
	}
	updated, err := report(agent, t, lb1, serving())
	if err != nil {
		t.Fatal("agent reports:", err)
	}
	if updated.Metadata.Revision == host.Metadata.Revision || !updated.Status.Ready ||
		len(updated.Status.LoadBalancers) != 1 || updated.Status.LoadBalancers[0].Servers[0].State != "UP" ||
		!updated.Status.Vips[0].Announced {
		t.Fatalf("reported: %+v", updated)
	}
	got, err = getHost(c, t, lb1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata.Revision != updated.Metadata.Revision || got.Status.LoadBalancers[0].Digest.Value != "sha256:abc" {
		t.Fatalf("read after report: %+v", got)
	}

	// 与当前相同的报告不写入：周期性的报告不产生 revision 与审计记录。
	status := updated.Status
	again, err := report(agent, t, lb1, status)
	if err != nil {
		t.Fatal(err)
	}
	if again.Metadata.Revision != updated.Metadata.Revision {
		t.Fatalf("unchanged report moved the revision: %s → %s", updated.Metadata.Revision, again.Metadata.Revision)
	}
	if n := countRecords(platformLog(t, c), lb1Agent, reportOp, api.AuditRecordDecisionAllowed); n != 1 {
		t.Fatalf("report audit records = %d, want 1", n)
	}

	// 其他主机、其他 workload 与平台 admin 都不能代替 agent 报告。
	_, err = getHost(agent, t, lb2)
	wantStatus(t, err, http.StatusForbidden)
	_, err = report(agent, t, lb2, serving())
	wantStatus(t, err, http.StatusForbidden)
	wantStatus(t, beat(agent, t, lb2), http.StatusForbidden)
	_, err = getHost(c.asWorkload(t, cloudProvider), t, lb1)
	wantStatus(t, err, http.StatusForbidden)
	pat := c.as(t, "pat")
	if _, err := getHost(pat, t, lb1); err != nil {
		t.Fatal("platform admin reads a host:", err)
	}
	_, err = report(pat, t, lb1, serving())
	wantStatus(t, err, http.StatusForbidden)
	wantStatus(t, beat(pat, t, lb1), http.StatusForbidden)
	if n := countRecords(platformLog(t, c), lb1Agent, reportOp, api.AuditRecordDecisionDenied); n != 1 {
		t.Fatalf("denied report records = %d, want 1", n)
	}
}

// age 把主机最近一次心跳推到 d 之前，代替等待。
func (c *testServer) age(t *testing.T, name string, d time.Duration) {
	t.Helper()
	err := c.db.Unversioned(t.Context(), func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `UPDATE load_balancer_hosts SET last_seen = last_seen - make_interval(secs => $2)
			WHERE name = $1`, name, d.Seconds())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHeartbeatShowsTheAgentConnected(t *testing.T) {
	c := start(t, broker.Options{})
	host := registerHost(t, c, lb1, lb1Agent)
	agent := c.asWorkload(t, lb1Agent)

	before := time.Now()
	if err := beat(agent, t, lb1); err != nil {
		t.Fatal("heartbeat:", err)
	}
	got, err := getHost(c, t, lb1)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Agent.Connected || !got.Agent.LastSeen.Set || got.Agent.LastSeen.Value.Before(before.Add(-time.Second)) {
		t.Fatalf("after heartbeat: %+v", got.Agent)
	}
	// 心跳不是对象的写入：没有 revision，也没有审计记录。
	if got.Metadata.Revision != host.Metadata.Revision {
		t.Fatalf("heartbeat moved the revision: %s → %s", host.Metadata.Revision, got.Metadata.Revision)
	}
	if slices.Contains(operations(platformLog(t, c)), heartbeat) {
		t.Fatal("heartbeat was audited")
	}

	c.age(t, lb1, 61*time.Second)
	got, err = getHost(agent, t, lb1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Agent.Connected || !got.Agent.LastSeen.Set {
		t.Fatalf("after 61s without heartbeat: %+v", got.Agent)
	}
	if err := beat(agent, t, lb1); err != nil {
		t.Fatal(err)
	}
	if got, err = getHost(agent, t, lb1); err != nil || !got.Agent.Connected {
		t.Fatalf("heartbeat again: %+v, %v", got, err)
	}

	wantStatus(t, beat(c, t, "lb-9"), http.StatusNotFound)
}

func TestHostIsRemovedOnceItsAgentReportsPurged(t *testing.T) {
	c := start(t, broker.Options{})
	registerHost(t, c, lb1, lb1Agent)
	agent := c.asWorkload(t, lb1Agent)

	// purged 只对删除中的主机有意义。
	_, err := report(agent, t, lb1, purged())
	wantStatus(t, err, http.StatusUnprocessableEntity)

	deleting, err := c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lb1})
	if err != nil {
		t.Fatal(err)
	}
	if !deleting.Metadata.DeletionRequestedAt.Set {
		t.Fatalf("deleting: %+v", deleting.Metadata)
	}
	// 清理期间 agent 仍能读取主机并报告进度。
	got, err := getHost(agent, t, lb1)
	if err != nil || !got.Metadata.DeletionRequestedAt.Set {
		t.Fatalf("agent reads its deleting host: %+v, %v", got, err)
	}
	if _, err := report(agent, t, lb1, serving()); err != nil {
		t.Fatal("report while purging:", err)
	}
	final, err := report(agent, t, lb1, purged())
	if err != nil {
		t.Fatal("report purged:", err)
	}
	if !final.Status.Purged.Value {
		t.Fatalf("final state: %+v", final.Status)
	}
	_, err = getHost(c, t, lb1)
	wantStatus(t, err, http.StatusNotFound)
	if kind, typ, _ := changedObject(t, find(t, platformLog(t, c), reportOp)); kind != "LoadBalancerHost" || typ != "DELETED" {
		t.Fatalf("purged report recorded %s %s", kind, typ)
	}

	// agent 的权限随主机收回。
	_, err = getHost(agent, t, lb1)
	wantStatus(t, err, http.StatusForbidden)
	wantStatus(t, beat(agent, t, lb1), http.StatusForbidden)

	// 同名主机与同一 agent 可以重新声明，agent 的权限随之恢复。
	again := registerHost(t, c, lb1, lb1Agent)
	if got, err := getHost(agent, t, lb1); err != nil || got.Metadata.UID != again.Metadata.UID {
		t.Fatalf("agent reads the re-registered host: %+v, %v", got, err)
	}
}

func TestForceDeleteRemovesAnUnreachableHost(t *testing.T) {
	c := start(t, broker.Options{})
	registerHost(t, c, lb1, lb1Agent)
	registerHost(t, c, lb2, lb2Agent)
	agent := c.asWorkload(t, lb1Agent)

	removed, err := c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lb1, Force: api.NewOptBool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if !removed.Metadata.DeletionRequestedAt.Set {
		t.Fatalf("removed: %+v", removed.Metadata)
	}
	_, err = getHost(c, t, lb1)
	wantStatus(t, err, http.StatusNotFound)
	_, err = getHost(agent, t, lb1)
	wantStatus(t, err, http.StatusForbidden)

	// 已在删除中的主机也可以强制移除。审计中强制移除是管理员的删除，普通删除只是开始删除。
	if _, err := c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lb2}); err != nil {
		t.Fatal(err)
	}
	if _, typ, _ := changedObject(t, find(t, platformLog(t, c), deleteHost)); typ != "MODIFIED" {
		t.Fatalf("delete recorded %s", typ)
	}
	if _, err := c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lb2, Force: api.NewOptBool(true)}); err != nil {
		t.Fatal(err)
	}
	if _, typ, _ := changedObject(t, find(t, platformLog(t, c), deleteHost)); typ != "DELETED" {
		t.Fatalf("force delete recorded %s", typ)
	}
	_, err = c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lb2, Force: api.NewOptBool(true)})
	wantStatus(t, err, http.StatusNotFound)
}

func TestVIPReportGivesAReasonExactlyWhenNotAnnounced(t *testing.T) {
	c := start(t, broker.Options{})
	registerHost(t, c, lb1, lb1Agent)
	agent := c.asWorkload(t, lb1Agent)
	addr := netip.MustParseAddr("10.62.0.1")
	for _, vip := range []api.HostVIP{
		{Address: addr},
		{Address: addr, Announced: true, Reason: api.NewOptHostVIPReason(api.HostVIPReasonNotAdvertised)},
	} {
		_, err := report(agent, t, lb1, api.LoadBalancerHostStatus{Ready: true, Vips: []api.HostVIP{vip}})
		wantStatus(t, err, http.StatusUnprocessableEntity)
	}
	if _, err := report(agent, t, lb1, api.LoadBalancerHostStatus{Ready: true, Vips: []api.HostVIP{
		{Address: addr, Reason: api.NewOptHostVIPReason(api.HostVIPReasonNotAdvertised)}}}); err != nil {
		t.Fatal("report:", err)
	}
}
