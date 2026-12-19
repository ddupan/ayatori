//go:build integration

package authz_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
)

// world 是按种子生成的假数据：项目、LB、用户与 token 中的组、workload、各级角色绑定。
// 期望值由 expect 直接按设计语义计算，与 OpenFGA 的结果逐项比对。
type world struct {
	users          []string
	tokenGroups    map[string][]string
	workloads      []string
	platformAdmins []string
	projects       []string
	lbs            map[string][]string
	projectBinds   map[string][]binding
	lbBinds        map[string][]binding
	services       map[string][]string
}

type role int

const (
	none role = iota
	view
	edit
	admin
)

var roleNames = [...]string{"", "view", "edit", "admin"}

type binding struct {
	role    role
	subject string
}

type size struct{ projects, lbsPerProject, users, groups, workloads int }

const (
	platformGroup = "platform-admins"
	canGet        = "can_get"
	canDelete     = "can_delete"
	canManage     = "can_manage_role_bindings"
	canReadAudit  = "can_read_audit"
	service       = "service"
)

func generate(seed uint64, s size) *world {
	rng := rand.New(rand.NewPCG(seed, seed))
	w := &world{
		tokenGroups:  map[string][]string{},
		lbs:          map[string][]string{},
		projectBinds: map[string][]binding{},
		lbBinds:      map[string][]binding{},
		services:     map[string][]string{},
	}
	groups := []string{platformGroup}
	for i := 1; i < s.groups; i++ {
		groups = append(groups, fmt.Sprintf("g%d", i))
	}
	for i := range s.users {
		sub := fmt.Sprintf("u%d", i)
		w.users = append(w.users, sub)
		if i == 0 {
			w.tokenGroups[sub] = []string{platformGroup}
			continue
		}
		for range rng.IntN(3) {
			g := groups[1+rng.IntN(len(groups)-1)]
			if !slices.Contains(w.tokenGroups[sub], g) {
				w.tokenGroups[sub] = append(w.tokenGroups[sub], g)
			}
		}
	}
	for i := range s.workloads {
		w.workloads = append(w.workloads, fmt.Sprintf("spiffe://lab.example.test/ns/apps/sa/w%d", i))
	}
	w.platformAdmins = []string{"group:" + platformGroup + "#member"}

	subject := func(withWorkloads bool) string {
		switch r := rng.IntN(10); {
		case r < 6:
			return "user:" + w.users[1+rng.IntN(len(w.users)-1)]
		case r < 9 || !withWorkloads:
			return "group:" + groups[1+rng.IntN(len(groups)-1)] + "#member"
		default:
			return workloadSubject(w.workloads[rng.IntN(len(w.workloads))])
		}
	}
	for p := range s.projects {
		project := fmt.Sprintf("p%d", p)
		w.projects = append(w.projects, project)
		for range 1 + rng.IntN(4) {
			w.projectBinds[project] = append(w.projectBinds[project], binding{role(1 + rng.IntN(3)), subject(true)})
		}
		if rng.IntN(2) == 0 {
			w.services[project] = append(w.services[project], workloadSubject(w.workloads[rng.IntN(len(w.workloads))]))
		}
		for n := range s.lbsPerProject {
			name := fmt.Sprintf("lb%d", n)
			w.lbs[project] = append(w.lbs[project], name)
			if rng.IntN(10) == 0 {
				r := role(1 + rng.IntN(3))
				w.lbBinds[project+"/"+name] = append(w.lbBinds[project+"/"+name], binding{r, subject(false)})
			}
		}
	}
	return w
}

func workloadSubject(id string) string {
	p, err := authn.Workload(id)
	if err != nil {
		panic(err)
	}
	return p.Subject
}

func (w *world) principals() []authn.Principal {
	out := make([]authn.Principal, 0, len(w.users)+len(w.workloads))
	for _, u := range w.users {
		out = append(out, authn.User(u, w.tokenGroups[u]...))
	}
	for _, id := range w.workloads {
		p, _ := authn.Workload(id)
		out = append(out, p)
	}
	return out
}

func lbObject(project, name string) string { return "loadbalancer:" + project + "/" + name }

func projectStructure(project string) []authz.Tuple {
	return []authz.Tuple{{User: "platform:ayatori", Relation: "platform", Object: "project:" + project}}
}

func lbStructure(project, name string) []authz.Tuple {
	return append(projectStructure(project),
		authz.Tuple{User: "project:" + project, Relation: "project", Object: lbObject(project, name)})
}

// tuples 是投射到 OpenFGA 的全部数据：绑定与结构关系。组成员关系不投射。
func (w *world) tuples() []authz.Tuple {
	var out []authz.Tuple
	for _, m := range w.platformAdmins {
		out = append(out, authz.Tuple{User: m, Relation: "grant_admin", Object: "platform:ayatori"})
	}
	for _, p := range w.projects {
		out = append(out, projectStructure(p)...)
		for _, b := range w.projectBinds[p] {
			out = append(out, authz.Tuple{User: b.subject, Relation: "grant_" + roleNames[b.role], Object: "project:" + p})
		}
		for _, s := range w.services[p] {
			out = append(out, authz.Tuple{User: s, Relation: service, Object: "project:" + p})
		}
		for _, n := range w.lbs[p] {
			out = append(out, authz.Tuple{User: "project:" + p, Relation: "project", Object: lbObject(p, n)})
			for _, b := range w.lbBinds[p+"/"+n] {
				out = append(out, authz.Tuple{User: b.subject, Relation: "grant_" + roleNames[b.role], Object: lbObject(p, n)})
			}
		}
	}
	return out
}

// 期望值：按设计语义直接计算。

func identities(p authn.Principal) []string {
	ids := make([]string, 0, 1+len(p.Groups))
	ids = append(ids, p.Subject)
	for _, g := range p.Groups {
		ids = append(ids, "group:"+g+"#member")
	}
	return ids
}

func strongest(ids []string, binds []binding) role {
	best := none
	for _, b := range binds {
		if slices.Contains(ids, b.subject) {
			best = max(best, b.role)
		}
	}
	return best
}

func (w *world) platformAdmin(ids []string) bool {
	for _, m := range w.platformAdmins {
		if slices.Contains(ids, m) {
			return true
		}
	}
	return false
}

func (w *world) projectRole(ids []string, project string) role {
	if w.platformAdmin(ids) {
		return admin
	}
	return strongest(ids, w.projectBinds[project])
}

func (w *world) lbRole(ids []string, project, name string) role {
	return max(w.projectRole(ids, project), strongest(ids, w.lbBinds[project+"/"+name]))
}

// platformRelations 都只属于平台 admin。
var platformRelations = []string{"can_list_projects", "can_create_project", canManage, canReadAudit}

var projectRelations = []string{canGet, canDelete, "can_list_loadbalancers", "can_create_loadbalancer",
	"can_read_loadbalancerbackends", "can_write_loadbalancerbackends", canManage, canReadAudit}

var lbRelations = []string{canGet, "can_update", canDelete, "can_update_status"}

func (w *world) expectProject(p authn.Principal, relation, project string) bool {
	r := w.projectRole(identities(p), project)
	isService := slices.Contains(w.services[project], p.Subject)
	switch relation {
	case canGet:
		return r >= view
	case canDelete:
		return w.platformAdmin(identities(p))
	case "can_list_loadbalancers", "can_read_loadbalancerbackends":
		return r >= view || isService
	case "can_create_loadbalancer", "can_write_loadbalancerbackends":
		return r >= edit
	case canManage, canReadAudit:
		return r >= admin
	}
	panic(relation)
}

func (w *world) expectLB(p authn.Principal, relation, project, name string) bool {
	r := w.lbRole(identities(p), project, name)
	isService := slices.Contains(w.services[project], p.Subject)
	switch relation {
	case canGet:
		return r >= view || isService
	case "can_update":
		return r >= edit
	case canDelete:
		return r >= admin
	case "can_update_status":
		return isService
	}
	panic(relation)
}

// visible 是"列出项目内 LB"的期望结果。
func (w *world) visible(p authn.Principal, project string) []string {
	var out []string
	for _, n := range w.lbs[project] {
		if w.expectProject(p, "can_list_loadbalancers", project) || w.expectLB(p, canGet, project, n) {
			out = append(out, lbObject(project, n))
		}
	}
	return out
}

func (w *world) objectCount() int {
	n := len(w.projects)
	for _, lbs := range w.lbs {
		n += len(lbs)
	}
	return n
}

type timings []time.Duration

func (t timings) String() string {
	if len(t) == 0 {
		return "n=0"
	}
	s := slices.Clone(t)
	slices.Sort(s)
	at := func(q float64) time.Duration { return s[min(len(s)-1, int(q*float64(len(s))))] }
	return fmt.Sprintf("n=%d p50=%s p95=%s max=%s", len(s), at(0.5), at(0.95), s[len(s)-1])
}
