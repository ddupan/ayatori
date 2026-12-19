//go:build integration

package server_test

import (
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/server"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

const (
	endpoint2 = "10.0.0.2"
	endpoint3 = "10.0.0.3"
)

// hostServing 是 agent 按分配 a 收敛了本机配置、宣告了 VIP 时的报告。
func hostServing(a api.Assignment, servers ...api.HostServer) api.LoadBalancerHostStatus {
	return api.LoadBalancerHostStatus{
		Ready: true,
		Vips:  []api.HostVIP{{Address: a.Address, Announced: true}},
		LoadBalancers: []api.HostLoadBalancer{{Project: a.Project, Name: a.Name, UID: a.UID,
			Digest: api.NewOptString(a.Digest), Present: true, Reload: api.HostLoadBalancerReloadSucceeded, Servers: servers}},
	}
}

func hostServer(address, state string) api.HostServer {
	return api.HostServer{Port: 443, Address: address, EndpointPort: 8443, State: state, CheckStatus: api.NewOptString("L4OK")}
}

// serve 让主机 host 的 agent 按它读到的分配报告 team/web 已落地。
func serve(t *testing.T, c *testServer, host, agent string, servers ...api.HostServer) {
	t.Helper()
	a := c.asWorkload(t, agent)
	assignment, ok := byKey(mustAssignments(t, a, host))[team+"/"+web]
	if !ok {
		t.Fatalf("%s is not assigned team/web", host)
	}
	if err := beat(a, t, host); err != nil {
		t.Fatal("heartbeat:", err)
	}
	if _, err := report(a, t, host, hostServing(assignment, servers...)); err != nil {
		t.Fatal("report:", err)
	}
}

func getLB(t *testing.T, c *testServer) *api.LoadBalancer {
	t.Helper()
	lb, err := c.GetLoadBalancer(t.Context(), api.GetLoadBalancerParams{Project: team, Name: web})
	if err != nil {
		t.Fatal("get loadbalancer:", err)
	}
	return lb
}

type condition struct {
	status  bool
	reason  string
	message string
}

func conditions(lb *api.LoadBalancer) map[api.LoadBalancerConditionType]condition {
	out := map[api.LoadBalancerConditionType]condition{}
	for _, c := range lb.Status.Conditions {
		out[c.Type] = condition{status: c.Status, reason: c.Reason, message: c.Message.Value}
	}
	return out
}

func checkCondition(t *testing.T, lb *api.LoadBalancer, typ api.LoadBalancerConditionType, want condition) {
	t.Helper()
	got, ok := conditions(lb)[typ]
	if !ok {
		t.Fatalf("no %s condition in %+v", typ, lb.Status.Conditions)
	}
	if got.status != want.status || got.reason != want.reason || want.message != "" && got.message != want.message {
		t.Errorf("%s = %+v, want %+v", typ, got, want)
	}
}

func checkPort(t *testing.T, lb *api.LoadBalancer, endpoints, ready int32) {
	t.Helper()
	want := []api.LoadBalancerPortStatus{{Port: 443, Endpoints: endpoints, ReadyEndpoints: ready}}
	if len(lb.Status.Ports) != 1 || lb.Status.Ports[0] != want[0] {
		t.Errorf("ports = %+v, want %+v", lb.Status.Ports, want)
	}
}

func setUpServedLB(t *testing.T, c *testServer, endpoints ...string) {
	t.Helper()
	mustCreateProject(t, c, team)
	mustCreateBackend(t, c, team, web, backendSpec(endpoints...))
	mustCreateLB(t, c, team, web, "")
}

func TestStatusIsJudgedFromTheHostReports(t *testing.T) {
	c := start(t, broker.Options{})
	setUpServedLB(t, c, endpointIP, endpoint2)

	lb := getLB(t, c)
	checkCondition(t, lb, api.LoadBalancerConditionTypeProgrammed, condition{reason: loadbalancer.ReasonDataPlanePending})
	checkCondition(t, lb, api.LoadBalancerConditionTypeResolvedRefs, condition{status: true, reason: loadbalancer.ReasonResolvedRefs})
	checkCondition(t, lb, api.LoadBalancerConditionTypeEndpointsReady, condition{reason: loadbalancer.ReasonNoReadyEndpoints})
	checkCondition(t, lb, api.LoadBalancerConditionTypeDegraded, condition{reason: loadbalancer.ReasonAllHostsReady})
	checkPort(t, lb, 2, 0)

	registerHost(t, c, lb1, lb1Agent)
	registerHost(t, c, lb2, lb2Agent)
	checkCondition(t, getLB(t, c), api.LoadBalancerConditionTypeDegraded,
		condition{status: true, reason: loadbalancer.ReasonHostsDegraded, message: "未就绪的主机：lb-1, lb-2"})

	serve(t, c, lb1, lb1Agent, hostServer(endpointIP, "UP"), hostServer(endpoint2, "DOWN"))
	lb = getLB(t, c)
	checkCondition(t, lb, api.LoadBalancerConditionTypeProgrammed, condition{status: true, reason: loadbalancer.ReasonProgrammed})
	checkCondition(t, lb, api.LoadBalancerConditionTypeEndpointsReady, condition{status: true, reason: loadbalancer.ReasonEndpointsReady})
	checkCondition(t, lb, api.LoadBalancerConditionTypeDegraded,
		condition{status: true, reason: loadbalancer.ReasonHostsDegraded, message: "未就绪的主机：lb-2"})
	checkPort(t, lb, 2, 1)

	serve(t, c, lb2, lb2Agent, hostServer(endpointIP, "UP"), hostServer(endpoint2, "UP"))
	lb = getLB(t, c)
	checkCondition(t, lb, api.LoadBalancerConditionTypeDegraded, condition{reason: loadbalancer.ReasonAllHostsReady})
	checkPort(t, lb, 2, 2)

	// 期望配置变了，主机上的配置在 agent 收敛之前不再算数。
	mustReplaceBackend(t, c, backendSpec(endpointIP, endpoint2, endpoint3))
	lb = getLB(t, c)
	checkCondition(t, lb, api.LoadBalancerConditionTypeProgrammed, condition{reason: loadbalancer.ReasonDataPlanePending})
	checkCondition(t, lb, api.LoadBalancerConditionTypeDegraded,
		condition{status: true, reason: loadbalancer.ReasonHostsDegraded, message: "未就绪的主机：lb-1, lb-2"})
	checkPort(t, lb, 3, 2)
}

// 配置已生效但 agent 未宣告 VIP 的主机不算落地。
func TestUnannouncedAddressIsNotProgrammed(t *testing.T) {
	c := start(t, broker.Options{})
	setUpServedLB(t, c, endpointIP)
	registerHost(t, c, lb1, lb1Agent)
	agent := c.asWorkload(t, lb1Agent)
	assignment := byKey(mustAssignments(t, agent, lb1))[team+"/"+web]
	status := hostServing(assignment, hostServer(endpointIP, "UP"))
	status.Vips[0] = api.HostVIP{Address: assignment.Address, Reason: api.NewOptHostVIPReason(api.HostVIPReasonNotAdvertised)}
	if err := beat(agent, t, lb1); err != nil {
		t.Fatal("heartbeat:", err)
	}
	if _, err := report(agent, t, lb1, status); err != nil {
		t.Fatal("report:", err)
	}
	lb := getLB(t, c)
	checkCondition(t, lb, api.LoadBalancerConditionTypeProgrammed, condition{reason: loadbalancer.ReasonDataPlanePending})
	checkCondition(t, lb, api.LoadBalancerConditionTypeDegraded,
		condition{status: true, reason: loadbalancer.ReasonHostsDegraded, message: "未就绪的主机：lb-1"})
}

func TestMissingBackendIsReportedAsUnresolved(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	mustCreateLB(t, c, team, web, "")
	lb := getLB(t, c)
	checkCondition(t, lb, api.LoadBalancerConditionTypeResolvedRefs, condition{reason: loadbalancer.ReasonBackendNotFound})
	checkPort(t, lb, 0, 0)
}

func TestDisconnectedAgentDegradesTheLoadBalancer(t *testing.T) {
	c := start(t, broker.Options{})
	setUpServedLB(t, c, endpointIP)
	registerHost(t, c, lb1, lb1Agent)
	registerHost(t, c, lb2, lb2Agent)
	serve(t, c, lb1, lb1Agent, hostServer(endpointIP, "UP"))
	serve(t, c, lb2, lb2Agent, hostServer(endpointIP, "UP"))

	c.age(t, lb2, 2*time.Minute)
	lb := getLB(t, c)
	checkCondition(t, lb, api.LoadBalancerConditionTypeProgrammed, condition{status: true, reason: loadbalancer.ReasonProgrammed})
	checkCondition(t, lb, api.LoadBalancerConditionTypeDegraded,
		condition{status: true, reason: loadbalancer.ReasonHostsDegraded, message: "未就绪的主机：lb-2"})
}

func expectStatus(t *testing.T, s *stream, typ api.LoadBalancerEventEvent, name string, programmed bool) api.LoadBalancerEvent {
	t.Helper()
	event := next(t, s)
	if event.Event != typ || string(event.Data.Metadata.Name) != name {
		t.Fatalf("got %s %s, want %s %s", event.Event, event.Data.Metadata.Name, typ, name)
	}
	if got := conditions(&event.Data)[api.LoadBalancerConditionTypeProgrammed].status; got != programmed {
		t.Fatalf("%s %s: programmed = %v, want %v", typ, name, got, programmed)
	}
	return event
}

// quiet 让 watch 只因变更重新判定 status。
func quiet(o *server.Options) { o.StatusResync = time.Hour }

func TestWatchFollowsHostReportsAndBackends(t *testing.T) {
	c := start(t, broker.Options{}, quiet)
	setUpServedLB(t, c, endpointIP)
	registerHost(t, c, lb1, lb1Agent)
	s := watch(t, c, api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString(listRevision(t, c))})

	serve(t, c, lb1, lb1Agent, hostServer(endpointIP, "UP"))
	if event := expectStatus(t, s, api.LoadBalancerEventEventMODIFIED, web, true); event.ID == "" {
		t.Error("the only event of the report has no id")
	}
	// 不影响 status 的报告变化不推送。
	serve(t, c, lb1, lb1Agent, api.HostServer{Port: 443, Address: endpointIP, EndpointPort: 8443, State: "UP",
		CheckStatus: api.NewOptString("L7OK"), CheckCode: api.NewOptInt32(200)})
	expectNothingMore(t, s)

	mustReplaceBackend(t, c, backendSpec(endpointIP, endpoint2))
	expectStatus(t, s, api.LoadBalancerEventEventMODIFIED, web, false)

	// 对象自己的变更带着当时判定的 status。
	if _, err := createLB(t.Context(), c, team, apiLB, ""); err != nil {
		t.Fatal("create loadbalancer:", err)
	}
	expectStatus(t, s, api.LoadBalancerEventEventADDED, apiLB, false)
	expectNothingMore(t, s)
}

func TestStatusChangesReachOnlyThoseWhoSeeTheLoadBalancer(t *testing.T) {
	c := start(t, broker.Options{}, quiet)
	setUpServedLB(t, c, endpointIP)
	mustCreateLB(t, c, team, apiLB, "")
	grant(t, c, webTarget, viewRole, "user:lb-viewer")
	viewer := c.as(t, "lb-viewer")
	s := watch(t, viewer, api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString(listRevision(t, viewer))})

	// 两个对象的端口都引用这个 LoadBalancerBackend。
	mustReplaceBackend(t, c, backendSpec(endpointIP, endpoint2))
	expectStatus(t, s, api.LoadBalancerEventEventMODIFIED, web, false)
	expectNothingMore(t, s)
}

func TestWatchRejudgesWhenAnAgentGoesQuiet(t *testing.T) {
	c := start(t, broker.Options{}, func(o *server.Options) { o.StatusResync = 200 * time.Millisecond })
	setUpServedLB(t, c, endpointIP)
	registerHost(t, c, lb1, lb1Agent)
	s := watch(t, c, api.WatchLoadBalancersParams{Project: team, Revision: api.NewOptString(listRevision(t, c))})

	// 流不知道 list 给出过什么：第一次判定推送一次未在流上送出过的对象。
	expectStatus(t, s, api.LoadBalancerEventEventMODIFIED, web, false)
	expectNothingMore(t, s)
	serve(t, c, lb1, lb1Agent, hostServer(endpointIP, "UP"))
	expectStatus(t, s, api.LoadBalancerEventEventMODIFIED, web, true)

	// 心跳超时没有变更，按 StatusResync 重新判定。
	c.age(t, lb1, 2*time.Minute)
	expectStatus(t, s, api.LoadBalancerEventEventMODIFIED, web, false)
	expectNothingMore(t, s)
}
