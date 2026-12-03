//go:build integration

package authz_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/testenv"
)

var homelab = size{projects: 8, lbsPerProject: 25, users: 30, groups: 6, workloads: 8}

var tenfold = size{projects: 50, lbsPerProject: 100, users: 100, groups: 15, workloads: 30}

const team = "project:team"

func open(t *testing.T, options authz.Options) *authz.Engine {
	t.Helper()
	engine, err := authz.Open(t.Context(), testenv.PostgreSQLDatabase(t), options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	return engine
}

func load(t *testing.T, engine *authz.Engine, w *world) {
	t.Helper()
	tuples := w.tuples()
	began := time.Now()
	if err := engine.Write(t.Context(), tuples, nil); err != nil {
		t.Fatal(err)
	}
	t.Logf("projected %d tuples for %d objects in %s", len(tuples), w.objectCount(), time.Since(began))
}

func TestEngineAgreesWithDesignedSemantics(t *testing.T) {
	engine := open(t, authz.Options{})
	w := generate(1, homelab)
	load(t, engine, w)
	ctx := t.Context()

	var checked, mismatches int
	batches := make(timings, 0, (len(projectRelations)+len(lbRelations)*len(w.projects))*len(w.principals()))
	report := func(p authz.Principal, relation, object string, want bool) {
		mismatches++
		if mismatches <= 10 {
			t.Errorf("%s %s %s: want %v", p.Subject, relation, object, want)
		}
	}
	for _, p := range w.principals() {
		for _, relation := range projectRelations {
			objects := make([]authz.Object, len(w.projects))
			for i, project := range w.projects {
				objects[i] = authz.Object{ID: "project:" + project, Structure: projectStructure(project)}
			}
			began := time.Now()
			allowed, err := engine.Filter(ctx, p, relation, objects)
			if err != nil {
				t.Fatal(err)
			}
			batches = append(batches, time.Since(began))
			for _, project := range w.projects {
				checked++
				if want := w.expectProject(p, relation, project); want != slices.Contains(allowed, "project:"+project) {
					report(p, relation, "project:"+project, want)
				}
			}
		}
		for _, project := range w.projects {
			for _, relation := range lbRelations {
				objects := make([]authz.Object, 0, len(w.lbs[project]))
				for _, n := range w.lbs[project] {
					objects = append(objects, authz.Object{ID: lbObject(project, n), Structure: lbStructure(project, n)})
				}
				began := time.Now()
				allowed, err := engine.Filter(ctx, p, relation, objects)
				if err != nil {
					t.Fatal(err)
				}
				batches = append(batches, time.Since(began))
				for _, n := range w.lbs[project] {
					checked++
					if want := w.expectLB(p, relation, project, n); want != slices.Contains(allowed, lbObject(project, n)) {
						report(p, relation, lbObject(project, n), want)
					}
				}
			}
		}
	}
	t.Logf("checked %d (principal, relation, object) triples, %d mismatches; batch check per project: %s", checked, mismatches, batches)
}

// 列出项目内 LB：先检查项目级 list 权限；没有则用 ListObjects 找出可见对象，再按项目取交集。
func TestListingFiltersPerObject(t *testing.T) {
	engine := open(t, authz.Options{})
	w := generate(2, homelab)
	load(t, engine, w)
	ctx := t.Context()

	var fast, slow timings
	for _, p := range w.principals() {
		for _, project := range w.projects {
			began := time.Now()
			got, all, err := list(ctx, engine, p, w, project)
			if err != nil {
				t.Fatal(err)
			}
			if all {
				fast = append(fast, time.Since(began))
			} else {
				slow = append(slow, time.Since(began))
			}
			if want := w.visible(p, project); !slices.Equal(got, want) {
				t.Errorf("%s lists %s: got %d objects, want %d", p.Subject, project, len(got), len(want))
			}
		}
	}
	t.Logf("list one project of %d LBs: with project-level access %s; object-level only %s", homelab.lbsPerProject, fast, slow)
}

// list 返回项目内可见的 LB，all 表示走了项目级权限的快速路径。
func list(ctx context.Context, engine *authz.Engine, p authz.Principal, w *world, project string) (visible []string, all bool, err error) {
	all, err = engine.Check(ctx, p, "can_list_loadbalancers", "project:"+project, projectStructure(project))
	if err != nil {
		return nil, false, err
	}
	if all {
		for _, n := range w.lbs[project] {
			visible = append(visible, lbObject(project, n))
		}
		return visible, true, nil
	}
	objects, err := engine.ListObjects(ctx, p, "loadbalancer", canGet)
	if err != nil {
		return nil, false, err
	}
	for _, n := range w.lbs[project] {
		if slices.Contains(objects, lbObject(project, n)) {
			visible = append(visible, lbObject(project, n))
		}
	}
	return visible, false, nil
}

// 十倍规模：OpenFGA 的默认上限会悄悄截断，Engine 把它报告为 ErrIncomplete；放宽上限后结果完整。
func TestTenfoldScale(t *testing.T) {
	w := generate(3, tenfold)
	platformAdmin := authz.User(w.users[0], w.tokenGroups[w.users[0]]...)
	total := w.objectCount() - len(w.projects)

	t.Run("OpenFGA default limit", func(t *testing.T) {
		engine := open(t, authz.Options{ListObjectsMaxResults: 1000})
		load(t, engine, w)
		if _, err := engine.ListObjects(t.Context(), platformAdmin, "loadbalancer", canGet); !errors.Is(err, authz.ErrIncomplete) {
			t.Fatalf("got %v, want ErrIncomplete", err)
		}
	})

	engine := open(t, authz.Options{})
	load(t, engine, w)
	runs := make(timings, 0, 3)
	for range 3 {
		began := time.Now()
		got, err := engine.ListObjects(t.Context(), platformAdmin, "loadbalancer", canGet)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, time.Since(began))
		if len(got) != total {
			t.Fatalf("platform admin sees %d of %d load balancers", len(got), total)
		}
	}
	t.Logf("platform admin ListObjects of all %d load balancers: %s", total, runs)

	var slow timings
	for _, p := range w.principals()[1:] {
		for _, project := range w.projects[:10] {
			began := time.Now()
			got, all, err := list(t.Context(), engine, p, w, project)
			if err != nil {
				t.Fatal(err)
			}
			if !all {
				slow = append(slow, time.Since(began))
			}
			if want := w.visible(p, project); !slices.Equal(got, want) {
				t.Errorf("%s lists %s: got %d objects, want %d", p.Subject, project, len(got), len(want))
			}
		}
	}
	t.Logf("list one project of %d LBs with object-level access only: %s", tenfold.lbsPerProject, slow)

	batches := make(timings, 0, 5)
	p := authz.User(w.users[1], w.tokenGroups[w.users[1]]...)
	project := w.projects[0]
	objects := make([]authz.Object, 0, len(w.lbs[project]))
	for _, n := range w.lbs[project] {
		objects = append(objects, authz.Object{ID: lbObject(project, n), Structure: lbStructure(project, n)})
	}
	for range 5 {
		began := time.Now()
		if _, err := engine.Filter(t.Context(), p, canGet, objects); err != nil {
			t.Fatal(err)
		}
		batches = append(batches, time.Since(began))
	}
	t.Logf("BatchCheck of %d LBs, for comparison: %s", len(objects), batches)

	users, err := engine.ListUsers(t.Context(), lbObject(project, w.lbs[project][0]), canGet)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, m := range w.platformAdmins {
		want[m] = true
	}
	for _, b := range w.projectBinds[project] {
		want[b.member] = true
	}
	for _, b := range w.lbBinds[project+"/"+w.lbs[project][0]] {
		want[b.member] = true
	}
	for _, s := range w.services[project] {
		want[s] = true
	}
	for _, u := range users {
		if !want[u] {
			t.Errorf("ListUsers returned unexpected %s", u)
		}
		delete(want, u)
	}
	if len(want) > 0 {
		t.Errorf("ListUsers missed %v", want)
	}
}

func TestRevocationTakesEffectOnNextCheck(t *testing.T) {
	engine := open(t, authz.Options{})
	ctx := t.Context()
	alice := authz.User("alice")
	grant := authz.Tuple{User: alice.Subject, Relation: "reader", Object: team}
	if err := engine.Write(ctx, []authz.Tuple{grant}, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := engine.Check(ctx, alice, canGet, team, projectStructure("team")); err != nil || !ok {
		t.Fatalf("after grant: %v %v", ok, err)
	}
	if err := engine.Write(ctx, nil, []authz.Tuple{grant}); err != nil {
		t.Fatal(err)
	}
	if ok, err := engine.Check(ctx, alice, canGet, team, projectStructure("team")); err != nil || ok {
		t.Fatalf("after revocation: %v %v", ok, err)
	}
}

// 新对象的结构关系尚未投射时，靠 contextual tuples 让项目成员立刻读到。
func TestStructureTravelsWithTheCheck(t *testing.T) {
	engine := open(t, authz.Options{})
	ctx := t.Context()
	bob := authz.User("bob", "web-team")
	if err := engine.Write(ctx, []authz.Tuple{{User: "group:web-team#member", Relation: "member", Object: team}}, nil); err != nil {
		t.Fatal(err)
	}
	fresh := lbObject("team", "just-created")
	if ok, err := engine.Check(ctx, bob, "can_update", fresh, nil); err != nil || ok {
		t.Fatalf("without structure: %v %v", ok, err)
	}
	if ok, err := engine.Check(ctx, bob, "can_update", fresh, lbStructure("team", "just-created")); err != nil || !ok {
		t.Fatalf("with structure: %v %v", ok, err)
	}
	if ok, err := engine.Check(ctx, authz.User("bob"), "can_update", fresh, lbStructure("team", "just-created")); err != nil || ok {
		t.Fatalf("without the group from the token: %v %v", ok, err)
	}
}

func TestWorkloadIdentity(t *testing.T) {
	engine := open(t, authz.Options{})
	ctx := t.Context()
	provider, err := authz.Workload("spiffe://lab.example.test/ns/ayatori/sa/cloud-provider")
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Write(ctx, []authz.Tuple{{User: provider.Subject, Relation: service, Object: team}}, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := engine.Check(ctx, provider, "can_update_status", lbObject("team", "web"), lbStructure("team", "web")); err != nil || !ok {
		t.Fatalf("service workload: %v %v", ok, err)
	}
	if ok, err := engine.Check(ctx, provider, "can_delete", lbObject("team", "web"), lbStructure("team", "web")); err != nil || ok {
		t.Fatalf("service workload deleting: %v %v", ok, err)
	}
	raw := authz.Tuple{User: "workload:spiffe://lab.example.test/ns/ayatori/sa/cloud-provider", Relation: service, Object: team}
	if err := engine.Write(ctx, []authz.Tuple{raw}, nil); err == nil {
		t.Fatal("a raw SPIFFE ID was accepted as an OpenFGA user id")
	}
}

// OpenFGA 与控制面共用数据库：各自的迁移互不干扰，重复 Open 复用同一 store。
func TestSharesDatabaseWithControlPlane(t *testing.T) {
	dsn := testenv.PostgreSQLDatabase(t)
	ctx := t.Context()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 2 {
		engine, err := authz.Open(ctx, dsn, authz.Options{})
		if err != nil {
			t.Fatal(err)
		}
		engine.Close()
	}
	again, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal("control plane migrations after OpenFGA:", err)
	}
	again.Close()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var stores, tables int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM openfga.store").Scan(&stores); err != nil || stores != 1 {
		t.Fatalf("stores: %d %v", stores, err)
	}
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name IN ('tuple', 'store', 'authorization_model')").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("OpenFGA tables leaked into public: %d %v", tables, err)
	}
}
