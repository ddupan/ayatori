//go:build integration

package server_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

const (
	other = "other"
	apiLB = "api"
)

func assignments(c *testServer, t *testing.T, host string) (*api.HostAssignments, error) {
	return c.ListLoadBalancerHostAssignments(t.Context(), api.ListLoadBalancerHostAssignmentsParams{Name: api.Name(host)})
}

func mustAssignments(t *testing.T, c *testServer, host string) *api.HostAssignments {
	t.Helper()
	a, err := assignments(c, t, host)
	if err != nil {
		t.Fatal("list assignments:", err)
	}
	return a
}

// byKey 以 project/name 索引分配。
func byKey(a *api.HostAssignments) map[string]api.Assignment {
	items := make(map[string]api.Assignment, len(a.Items))
	for _, item := range a.Items {
		items[string(item.Project)+"/"+string(item.Name)] = item
	}
	return items
}

func backendSpec(endpoints ...string) api.LoadBalancerBackendSpec {
	spec := api.LoadBalancerBackendSpec{}
	for _, address := range endpoints {
		spec.Endpoints = append(spec.Endpoints, api.Endpoint{Address: address, Port: 8443})
	}
	return spec
}

func mustCreateBackend(t *testing.T, c *testServer, project, name string, spec api.LoadBalancerBackendSpec) {
	t.Helper()
	if _, err := c.CreateLoadBalancerBackend(t.Context(), &api.CreateLoadBalancerBackend{Name: api.Name(name), Spec: spec},
		api.CreateLoadBalancerBackendParams{Project: api.Name(project)}); err != nil {
		t.Fatal("create backend:", err)
	}
}

func mustReplaceBackend(t *testing.T, c *testServer, spec api.LoadBalancerBackendSpec) {
	t.Helper()
	if _, err := c.ReplaceLoadBalancerBackend(t.Context(), &api.ReplaceLoadBalancerBackend{Spec: spec},
		api.ReplaceLoadBalancerBackendParams{Project: team, Name: web}); err != nil {
		t.Fatal("replace backend:", err)
	}
}

func mustDeleteLB(t *testing.T, c *testServer, project, name string) {
	t.Helper()
	if _, err := c.DeleteLoadBalancer(t.Context(), api.DeleteLoadBalancerParams{Project: api.Name(project), Name: api.Name(name)}); err != nil {
		t.Fatal("delete loadbalancer:", err)
	}
}

// assignmentStream 在后台读取 assignments 事件，与 stream 相同。
type assignmentStream struct {
	events chan api.WatchLoadBalancerHostAssignmentsOKEvent
	errs   chan error
}

// watchAssignments 从 revision 开始 watch lb-1 的分配。
func watchAssignments(t *testing.T, c *testServer, revision string) *assignmentStream {
	t.Helper()
	s, err := startAssignments(t, c, lb1, revision)
	if err != nil {
		t.Fatal("watch assignments:", err)
	}
	return s
}

func startAssignments(t *testing.T, c *testServer, host, revision string) (*assignmentStream, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	params := api.WatchLoadBalancerHostAssignmentsParams{Name: api.Name(host)}
	if revision != "" {
		params.Revision = api.NewOptString(revision)
	}
	// 生成的客户端默认无限重连，4xx 也重试；只重连一次，流结束即可观察。
	client, err := api.NewClient(c.url, authntest.Bearer(c.token), api.WithClient(c.http),
		api.WithSSEClientOptions(api.WithSSEMaxRetries(1), api.WithSSERetry(10*time.Millisecond)))
	if err != nil {
		cancel()
		t.Fatal("client:", err)
	}
	resp, err := client.WatchLoadBalancerHostAssignments(ctx, params)
	if err != nil {
		cancel()
		return nil, err
	}
	s := &assignmentStream{events: make(chan api.WatchLoadBalancerHostAssignmentsOKEvent), errs: make(chan error, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			event, err := resp.Next(ctx)
			if err != nil {
				s.errs <- err
				return
			}
			select {
			case s.events <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = resp.Close()
		<-done
	})
	return s, nil
}

func nextAssignment(t *testing.T, s *assignmentStream) api.WatchLoadBalancerHostAssignmentsOKEvent {
	t.Helper()
	select {
	case event := <-s.events:
		return event
	case err := <-s.errs:
		t.Fatal("next event:", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no event within 10s")
	}
	panic("unreachable")
}

// expectAssignment 读出下一个事件，它必须是 typ 类型、关于 team/name 的分配事件。
func expectAssignment(t *testing.T, s *assignmentStream, typ api.AssignmentEventEvent, name string) api.AssignmentEvent {
	t.Helper()
	event := nextAssignment(t, s)
	got := event.AssignmentEvent
	if !event.IsAssignmentEvent() || got.Event != typ || got.Data.Project != team || got.Data.Name != api.Name(name) {
		t.Fatalf("got %s %+v, want %s team/%s", event.Type, event, typ, name)
	}
	return got
}

func expectNoAssignment(t *testing.T, s *assignmentStream) {
	t.Helper()
	select {
	case event := <-s.events:
		t.Fatalf("unexpected event %s %+v", event.Type, event)
	case err := <-s.errs:
		t.Fatal("stream ended:", err)
	case <-time.After(300 * time.Millisecond):
	}
}

func expectEnded(t *testing.T, s *assignmentStream) {
	t.Helper()
	select {
	case event := <-s.events:
		t.Fatalf("unexpected event %s %+v", event.Type, event)
	case err := <-s.errs:
		t.Log("stream ended:", err)
	case <-time.After(10 * time.Second):
		t.Fatal("stream did not end within 10s")
	}
}

// servedSpec 是 team/web 引用的 LoadBalancerBackend：各项都不取默认值，HTTP 检查省略期望的状态码。
func servedSpec() api.LoadBalancerBackendSpec {
	spec := backendSpec(endpointIP, "app.example.test")
	spec.ProxyProtocol = api.NewOptLoadBalancerBackendSpecProxyProtocol(api.LoadBalancerBackendSpecProxyProtocolV2)
	spec.DrainTimeout = api.NewOptDuration(10 * time.Second)
	spec.HealthCheck = api.NewOptHealthCheck(api.HealthCheck{Type: api.NewOptHealthCheckType(api.HealthCheckTypeHTTP),
		Path: api.NewOptString("/healthz")})
	return spec
}

func checkServedPort(t *testing.T, port api.AssignedPort) {
	t.Helper()
	if port.Port != 443 || port.Backend != web || len(port.Endpoints) != 2 || port.Endpoints[1].Address != "app.example.test" ||
		port.ProxyProtocol != api.AssignedPortProxyProtocolV2 || time.Duration(port.DrainTimeout) != 10*time.Second ||
		time.Duration(port.IdleTimeout) != time.Hour {
		t.Fatalf("team/web port: %+v", port)
	}
	// 默认值都已给出，agent 不依赖契约中的默认值。
	check, ok := port.HealthCheck.Get()
	if !ok || check.Type.Value != api.HealthCheckTypeHTTP || check.Path.Value != "/healthz" ||
		len(check.ExpectedStatuses) != 1 || check.ExpectedStatuses[0] != http.StatusOK || !check.Interval.Set ||
		!check.Timeout.Set || !check.HealthyThreshold.Set || !check.UnhealthyThreshold.Set {
		t.Fatalf("team/web health check: %+v", check)
	}
}

func TestAssignmentsExpandBackendsOfEveryProject(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateProject(t, c, other)
	registerHost(t, c, lb1, lb1Agent)
	mustCreateBackend(t, c, team, web, servedSpec())
	lb := mustCreateLB(t, c, team, web, "")
	// other 项目中没有名为 web 的 LoadBalancerBackend：端口拒绝连接。
	missing := mustCreateLB(t, c, other, web, "")

	got := mustAssignments(t, c.asWorkload(t, lb1Agent), lb1)
	items := byKey(got)
	if got.Purge || len(got.Items) != 2 {
		t.Fatalf("assignments: %+v", got)
	}
	served := items[team+"/"+web]
	if served.UID != lb.Metadata.UID || served.Address != lb.Status.Address || served.Digest == "" || len(served.Ports) != 1 {
		t.Fatalf("team/web assignment: %+v", served)
	}
	checkServedPort(t, served.Ports[0])
	refused := items[other+"/"+web]
	if refused.UID != missing.Metadata.UID || len(refused.Ports) != 1 {
		t.Fatalf("other/web assignment: %+v", refused)
	}
	if p := refused.Ports[0]; p.Backend != web || len(p.Endpoints) != 0 || p.HealthCheck.Set {
		t.Fatalf("port of a missing backend: %+v", p)
	}
}

func TestDigestFollowsTheDesiredConfig(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateProject(t, c, other)
	registerHost(t, c, lb1, lb1Agent)
	registerHost(t, c, lb2, lb2Agent)
	mustCreateBackend(t, c, team, web, servedSpec())
	mustCreateLB(t, c, team, web, "")
	mustCreateLB(t, c, other, web, "")
	agent := c.asWorkload(t, lb1Agent)
	before := byKey(mustAssignments(t, agent, lb1))

	// 每台主机落地同一份期望配置。
	if again := byKey(mustAssignments(t, c.asWorkload(t, lb2Agent), lb2))[team+"/"+web]; again.Digest != before[team+"/"+web].Digest {
		t.Fatalf("digest differs between hosts: %s, %s", again.Digest, before[team+"/"+web].Digest)
	}

	// LoadBalancerBackend 变化或缺失的 LoadBalancerBackend 出现时，digest 随之变化。
	mustReplaceBackend(t, c, backendSpec(endpointIP))
	mustCreateBackend(t, c, other, web, backendSpec(endpointIP))
	after := byKey(mustAssignments(t, agent, lb1))
	for _, key := range []string{team + "/" + web, other + "/" + web} {
		if a := after[key]; a.Digest == before[key].Digest || len(a.Ports[0].Endpoints) != 1 || !a.Ports[0].HealthCheck.Set {
			t.Fatalf("%s after its backend changed: %+v", key, a)
		}
	}

	// 删除中的 LoadBalancer 不再分配。
	mustDeleteLB(t, c, team, web)
	remaining := mustAssignments(t, agent, lb1)
	if _, ok := byKey(remaining)[team+"/"+web]; ok || len(remaining.Items) != 1 {
		t.Fatalf("after deleting team/web: %+v", remaining)
	}
}

func TestOnlyTheHostsAgentAndPlatformAdminsReadAssignments(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	registerHost(t, c, lb1, lb1Agent)
	registerHost(t, c, lb2, lb2Agent)
	grant(t, c, "", adminRole, "user:ed")
	if _, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: adminRole, Subject: platformAdmin}); err != nil {
		t.Fatal(err)
	}
	readers := map[string]*testServer{"own agent": c.asWorkload(t, lb1Agent), "platform admin": c.as(t, "pat"), "root": c}
	for who, reader := range readers {
		t.Run(who, func(t *testing.T) {
			if _, err := assignments(reader, t, lb1); err != nil {
				t.Error("list:", err)
			}
			if _, err := startAssignments(t, reader, lb1, ""); err != nil {
				t.Error("watch:", err)
			}
		})
	}
	denied := map[string]*testServer{
		"another host's agent": c.asWorkload(t, lb2Agent),
		"another workload":     c.asWorkload(t, "spiffe://lab.example.test/ns/apps/sa/web"),
		"admin of a project":   c.as(t, "ed"),
	}
	for who, reader := range denied {
		t.Run(who, func(t *testing.T) {
			_, err := assignments(reader, t, lb1)
			wantStatus(t, err, http.StatusForbidden)
			_, err = startAssignments(t, reader, lb1, "")
			wantStatus(t, err, http.StatusForbidden)
		})
	}
	_, err := assignments(c, t, "lb-9")
	wantStatus(t, err, http.StatusNotFound)
	_, err = startAssignments(t, c, "lb-9", "")
	wantStatus(t, err, http.StatusNotFound)
}

func TestWatchFollowsLoadBalancersAndTheirBackends(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	registerHost(t, c, lb1, lb1Agent)
	mustCreateBackend(t, c, team, web, backendSpec(endpointIP))
	mustCreateLB(t, c, team, web, "")
	agent := c.asWorkload(t, lb1Agent)
	listed := mustAssignments(t, agent, lb1)
	s := watchAssignments(t, agent, listed.Revision)

	if _, err := c.CreateLoadBalancer(t.Context(), &api.CreateLoadBalancer{Name: apiLB, Spec: lbSpec("", 6443)},
		api.CreateLoadBalancerParams{Project: team}); err != nil {
		t.Fatal(err)
	}
	added := expectAssignment(t, s, api.AssignmentEventEventADDED, apiLB)
	if added.ID == "" || len(added.Data.Ports[0].Endpoints) != 1 {
		t.Fatalf("added: %+v", added)
	}

	// 一次 LoadBalancerBackend 变化改变两个分配：只有最后一个事件带 id，从它重连不会跳过另一个。
	mustReplaceBackend(t, c, backendSpec(endpointIP, "10.0.0.2"))
	first := expectAssignment(t, s, api.AssignmentEventEventMODIFIED, apiLB)
	last := expectAssignment(t, s, api.AssignmentEventEventMODIFIED, web)
	if first.ID != "" || last.ID == "" || len(first.Data.Ports[0].Endpoints) != 2 || first.Data.Digest == added.Data.Digest {
		t.Fatalf("modified: %+v, %+v", first, last)
	}

	// 没有被引用的 LoadBalancerBackend、不改变期望配置的写入（控制面写 status）都不推送。
	mustCreateBackend(t, c, team, "unused", backendSpec(endpointIP))
	lb, err := c.GetLoadBalancer(t.Context(), api.GetLoadBalancerParams{Project: team, Name: web})
	if err != nil {
		t.Fatal(err)
	}
	revision, _ := strconv.ParseInt(lb.Metadata.Revision, 10, 64)
	if err := c.loadBalancers.UpdateLoadBalancerStatus(resource.ControlPlane(t.Context(), "updateLoadBalancerStatus", team),
		team, web, store.Revision(revision), loadbalancer.LoadBalancerStatus{Hostname: "web.team.lb.example.test"}); err != nil {
		t.Fatal(err)
	}
	expectNoAssignment(t, s)

	// 删除开始时不再分配；对象随后移除时不再重复推送。
	mustDeleteLB(t, c, team, apiLB)
	deleted := expectAssignment(t, s, api.AssignmentEventEventDELETED, apiLB)
	if deleted.ID == "" || deleted.Data.Digest != first.Data.Digest {
		t.Fatalf("deleted: %+v", deleted)
	}
	if err := c.loadBalancers.RemoveLoadBalancer(resource.ControlPlane(t.Context(), "removeLoadBalancer", team), team, apiLB,
		deleted.Data.UID); err != nil {
		t.Fatal(err)
	}
	expectNoAssignment(t, s)

	// 从最后一个 id 重连：之后的变化照常送达，此前的不再重复。新的连接不知道客户端已有的状态，status 的写入
	// 让 team/web 的分配再推送一次，内容不变。
	resumed := watchAssignments(t, agent, last.ID)
	if again := expectAssignment(t, resumed, api.AssignmentEventEventMODIFIED, web); again.Data.Digest != last.Data.Digest {
		t.Fatalf("team/web after resuming: %+v", again)
	}
	if again := expectAssignment(t, resumed, api.AssignmentEventEventDELETED, apiLB); again.Data.Digest != first.Data.Digest {
		t.Fatalf("deleted after resuming: %+v", again)
	}
	expectNoAssignment(t, resumed)
}

func TestHostDeletionPurgesAndEndsTheWatch(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	registerHost(t, c, lb1, lb1Agent)
	mustCreateLB(t, c, team, web, "")
	agent := c.asWorkload(t, lb1Agent)
	s := watchAssignments(t, agent, mustAssignments(t, agent, lb1).Revision)

	if _, err := c.DeleteLoadBalancerHost(t.Context(), api.DeleteLoadBalancerHostParams{Name: lb1}); err != nil {
		t.Fatal(err)
	}
	event := nextAssignment(t, s)
	if !event.IsPurgeEvent() || event.PurgeEvent.Data.Host != lb1 || event.PurgeEvent.ID == "" {
		t.Fatalf("got %+v, want PURGE", event)
	}
	// 清理中不再推送分配。
	mustCreateLB(t, c, team, apiLB, "")
	expectNoAssignment(t, s)
	listed := mustAssignments(t, agent, lb1)
	if !listed.Purge || len(listed.Items) != 0 {
		t.Fatalf("assignments of a host being deleted: %+v", listed)
	}
	// 在删除开始之后才开始的 watch 先收到 PURGE。
	late := watchAssignments(t, agent, listed.Revision)
	if event := nextAssignment(t, late); !event.IsPurgeEvent() {
		t.Fatalf("got %+v, want PURGE", event)
	}

	if _, err := report(agent, t, lb1, purged()); err != nil {
		t.Fatal("report purged:", err)
	}
	expectEnded(t, s)
	expectEnded(t, late)

	// 重新声明的主机是新的集合：旧主机的 revision 不能作为起点，否则漏掉新主机已有的分配。
	registerHost(t, c, lb1, lb1Agent)
	_, err := startAssignments(t, c, lb1, listed.Revision)
	wantStatus(t, err, http.StatusGone)
	relisted := mustAssignments(t, c, lb1)
	if relisted.Purge || len(relisted.Items) != 2 {
		t.Fatalf("assignments of the registered host: %+v", relisted)
	}
	watchAssignments(t, c, relisted.Revision)
}

func TestRevokedAdminStopsReceivingAssignments(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	registerHost(t, c, lb1, lb1Agent)
	binding, err := c.CreatePlatformRoleBinding(ctx, &api.CreatePlatformRoleBinding{Role: adminRole, Subject: platformAdmin})
	if err != nil {
		t.Fatal(err)
	}
	pat := c.as(t, "pat")
	s := watchAssignments(t, pat, mustAssignments(t, pat, lb1).Revision)
	mustCreateLB(t, c, team, web, "")
	expectAssignment(t, s, api.AssignmentEventEventADDED, web)

	if err := c.DeletePlatformRoleBinding(ctx, api.DeletePlatformRoleBindingParams{Binding: binding.ID}); err != nil {
		t.Fatal(err)
	}
	mustCreateLB(t, c, team, apiLB, "")
	expectEnded(t, s)
}
