//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
)

const (
	editor    = "user:ed"
	stranger  = "user:eve"
	opCreate  = "createLoadBalancer"
	opDelete  = "deleteLoadBalancer"
	rolesPath = "rolebindings"
	opGrant   = "createProjectRoleBinding"
)

// projectLog 以部署方声明的管理员读取项目 team 的全部审计记录，最新的在前。
func projectLog(t *testing.T, c *testServer, params api.ListProjectAuditRecordsParams) []api.AuditRecord {
	t.Helper()
	params.Project = team
	var all []api.AuditRecord
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatal("pages of the audit log do not end")
		}
		page, err := c.ListProjectAuditRecords(t.Context(), params)
		if err != nil {
			t.Fatal("read project audit log:", err)
		}
		all = append(all, page.Items...)
		if !page.NextPageToken.Set {
			return all
		}
		params.PageToken = api.NewOptString(page.NextPageToken.Value)
	}
}

func platformLog(t *testing.T, c *testServer) []api.AuditRecord {
	t.Helper()
	page, err := c.ListPlatformAuditRecords(t.Context(), api.ListPlatformAuditRecordsParams{})
	if err != nil {
		t.Fatal("read platform audit log:", err)
	}
	return page.Items
}

func operations(records []api.AuditRecord) []string {
	out := make([]string, 0, len(records))
	for _, r := range records {
		out = append(out, r.Operation)
	}
	return out
}

func find(t *testing.T, records []api.AuditRecord, operation string) api.AuditRecord {
	t.Helper()
	for _, r := range records {
		if r.Operation == operation {
			return r
		}
	}
	t.Fatalf("no %s record in %v", operation, operations(records))
	return api.AuditRecord{}
}

func changedObject(t *testing.T, r api.AuditRecord) (kind, typ string, object map[string]any) {
	t.Helper()
	if len(r.Changes) != 1 {
		t.Fatalf("%s changes = %d, want 1", r.Operation, len(r.Changes))
	}
	c := r.Changes[0]
	object = map[string]any{}
	for k, v := range c.Object {
		var value any
		if err := json.Unmarshal(v, &value); err != nil {
			t.Fatal(err)
		}
		object[k] = value
	}
	return c.Kind, string(c.Type), object
}

func TestWritesAreAuditedWithWhoAndWhat(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	binding := grant(t, c, "", adminRole, editor)
	ed := c.as(t, "ed", "devs")
	lb := mustCreateLB(t, ed, team, web, "")
	if _, err := ed.DeleteLoadBalancer(ctx, api.DeleteLoadBalancerParams{Project: team, Name: web}); err != nil {
		t.Fatal(err)
	}

	records := projectLog(t, c, api.ListProjectAuditRecordsParams{})
	if got, want := operations(records), []string{opDelete, opCreate, opGrant}; !slices.Equal(got, want) {
		t.Fatalf("project log = %v, want %v (newest first)", got, want)
	}
	created := find(t, records, opCreate)
	if created.Subject != editor || !slices.Equal(created.Groups, []string{"devs"}) || created.Target != webTarget ||
		created.Decision != api.AuditRecordDecisionAllowed || created.GrantedBy.Value != api.AuditRecordGrantedByRoleBinding ||
		created.Permission.Value != "can_create_loadbalancer" || created.Status.Value != http.StatusCreated ||
		created.Revision.Value != lb.Metadata.Revision {
		t.Errorf("create record = %+v", created)
	}
	if kind, typ, object := changedObject(t, created); kind != "LoadBalancer" || typ != "ADDED" ||
		object["metadata"].(map[string]any)["name"] != web {
		t.Errorf("create record changed %s %s %v", kind, typ, object)
	}
	deleted := find(t, records, opDelete)
	if deleted.Status.Value != http.StatusAccepted || deleted.Target != webTarget {
		t.Errorf("delete record = %+v", deleted)
	}

	granted := find(t, records, opGrant)
	if granted.Subject != "user:"+root || granted.GrantedBy.Value != api.AuditRecordGrantedByDeploymentAdmin ||
		granted.Target != rolesPath {
		t.Errorf("grant record = %+v", granted)
	}
	if _, _, object := changedObject(t, granted); object["id"] != binding.ID.String() || object["subject"] != editor {
		t.Errorf("grant record changed %v, want binding %s", object, binding.ID)
	}
	// 绑定的 id 在创建后才有：按它过滤找到创建它的记录。
	byBinding := projectLog(t, c, api.ListProjectAuditRecordsParams{Target: api.NewOptString(rolesPath + "/" + binding.ID.String())})
	if got := operations(byBinding); !slices.Equal(got, []string{opGrant}) {
		t.Errorf("records of the binding = %v", got)
	}

	// 项目本身的写入在平台日志中，项目中的写入不在。
	platform := platformLog(t, c)
	if got := operations(platform); !slices.Equal(got, []string{"createProject"}) {
		t.Errorf("platform log = %v", got)
	}
	if r := platform[0]; r.Target != "projects/"+team {
		t.Errorf("create project target = %q", r.Target)
	}
}

func TestDenialsAndFailedWritesAreAuditedButReadsAreNot(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	grant(t, c, "", editRole, editor)
	ed := c.as(t, "ed")
	mustCreateLB(t, ed, team, web, "")
	before := len(projectLog(t, c, api.ListProjectAuditRecordsParams{}))

	eve := c.as(t, "eve")
	_, err := eve.DeleteLoadBalancer(ctx, api.DeleteLoadBalancerParams{Project: team, Name: web})
	wantStatus(t, err, http.StatusForbidden)
	_, err = eve.ListLoadBalancers(ctx, api.ListLoadBalancersParams{Project: team})
	wantStatus(t, err, http.StatusForbidden)
	_, err = createLB(ctx, ed, team, web, "")
	wantStatus(t, err, http.StatusConflict)
	// 成功的读取与未认证的请求不记录。
	if _, err := ed.GetLoadBalancer(ctx, api.GetLoadBalancerParams{Project: team, Name: web}); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.url+"/v1/projects/team/loadbalancers/web", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a token: %d", resp.StatusCode)
	}

	records := projectLog(t, c, api.ListProjectAuditRecordsParams{})
	if got, want := operations(records[:len(records)-before]), []string{opCreate, "listLoadBalancers", opDelete}; !slices.Equal(got, want) {
		t.Fatalf("new records = %v, want %v", got, want)
	}
	denied := records[2]
	if denied.Subject != stranger || denied.Decision != api.AuditRecordDecisionDenied || denied.Status.Value != http.StatusForbidden ||
		denied.Permission.Value != "can_delete" || denied.Target != webTarget || denied.GrantedBy.Set || denied.Revision.Set ||
		len(denied.Changes) != 0 {
		t.Errorf("denied delete = %+v", denied)
	}
	if listed := records[1]; listed.Decision != api.AuditRecordDecisionDenied || listed.Target != "loadbalancers" {
		t.Errorf("denied list = %+v", listed)
	}
	failed := records[0]
	if failed.Subject != editor || failed.Decision != api.AuditRecordDecisionAllowed || failed.Status.Value != http.StatusConflict ||
		failed.GrantedBy.Value != api.AuditRecordGrantedByRoleBinding || failed.Revision.Set || len(failed.Changes) != 0 {
		t.Errorf("failed create = %+v", failed)
	}
}

func TestAuditLogOutlivesItsProject(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	grant(t, c, "", adminRole, "user:pa")
	pa := c.as(t, "pa")
	if _, err := pa.ListProjectAuditRecords(ctx, api.ListProjectAuditRecordsParams{Project: team}); err != nil {
		t.Fatal("project admin reads the project log:", err)
	}
	if err := c.DeleteProject(ctx, api.DeleteProjectParams{Project: team}); err != nil {
		t.Fatal(err)
	}
	if got := operations(projectLog(t, c, api.ListProjectAuditRecordsParams{})); !slices.Equal(got, []string{opGrant}) {
		t.Errorf("log of the deleted project = %v", got)
	}
	if got := operations(platformLog(t, c)); !slices.Equal(got, []string{"deleteProject", "createProject"}) {
		t.Errorf("platform log = %v", got)
	}
	_, err := pa.ListProjectAuditRecords(ctx, api.ListProjectAuditRecordsParams{Project: team})
	wantStatus(t, err, http.StatusForbidden)
}

func TestAuditLogPagesAndFilters(t *testing.T) {
	c := start(t, broker.Options{})
	ctx := t.Context()
	mustCreateProject(t, c, team)
	grant(t, c, "", editRole, editor)
	ed := c.as(t, "ed")
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		if _, err := ed.CreateLoadBalancerBackend(ctx, &api.CreateLoadBalancerBackend{Name: api.Name(name)}, api.CreateLoadBalancerBackendParams{Project: team}); err != nil {
			t.Fatal(err)
		}
	}
	all := projectLog(t, c, api.ListProjectAuditRecordsParams{})
	if len(all) != 6 {
		t.Fatalf("records = %v", operations(all))
	}
	paged := projectLog(t, c, api.ListProjectAuditRecordsParams{PageSize: api.NewOptInt(2)})
	ids := func(records []api.AuditRecord) []string {
		out := make([]string, 0, len(records))
		for _, r := range records {
			out = append(out, r.ID)
		}
		return out
	}
	if !slices.Equal(ids(paged), ids(all)) {
		t.Errorf("pages of 2 = %v, want %v", ids(paged), ids(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].Time.After(all[i-1].Time) {
			t.Errorf("record %d is newer than record %d", i, i-1)
		}
	}

	bySubject := projectLog(t, c, api.ListProjectAuditRecordsParams{Subject: api.NewOptString(editor)})
	if len(bySubject) != 5 {
		t.Errorf("records of %s = %d, want 5", editor, len(bySubject))
	}
	byTarget := projectLog(t, c, api.ListProjectAuditRecordsParams{Target: api.NewOptString("loadbalancerbackends/c")})
	if len(byTarget) != 1 || byTarget[0].Target != "loadbalancerbackends/c" {
		t.Errorf("records of loadbalancerbackends/c = %v", byTarget)
	}
	// since 包含该时刻，until 不包含。
	window := projectLog(t, c, api.ListProjectAuditRecordsParams{Since: api.NewOptDateTime(all[3].Time),
		Until: api.NewOptDateTime(all[1].Time)})
	if !slices.Equal(ids(window), ids(all[2:4])) {
		t.Errorf("window = %v, want %v", ids(window), ids(all[2:4]))
	}

	_, err := c.ListProjectAuditRecords(ctx, api.ListProjectAuditRecordsParams{Project: team, PageToken: api.NewOptString("not-a-token")})
	wantStatus(t, err, http.StatusBadRequest)
}

func TestExpiredAuditRecordsArePruned(t *testing.T) {
	c := start(t, broker.Options{})
	mustCreateProject(t, c, team)
	grant(t, c, "", editRole, editor)
	if n, err := c.resources.PruneAudit(t.Context(), time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("pruned %d records older than an hour: %v", n, err)
	}
	if n, err := c.resources.PruneAudit(t.Context(), time.Now().Add(time.Second)); err != nil || n != 2 {
		t.Fatalf("pruned %d records, want 2: %v", n, err)
	}
	if got := projectLog(t, c, api.ListProjectAuditRecordsParams{}); len(got) != 0 {
		t.Errorf("project log after pruning = %v", operations(got))
	}
}

// 每个写入都要有审计上下文：直接调用资源层而不说明身份的写入被拒绝，什么也不提交。
func TestWritesWithoutAnAuditContextAreRejected(t *testing.T) {
	c := start(t, broker.Options{})
	if _, err := c.resources.CreateProject(t.Context(), team); err == nil {
		t.Fatal("write without an audit context was accepted")
	}
	if _, err := c.GetProject(t.Context(), api.GetProjectParams{Project: team}); !isStatus(err, http.StatusNotFound) {
		t.Errorf("get project after the rejected write: %v", err)
	}
}
