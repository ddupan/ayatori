package resource

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

const KindRoleBinding = "RoleBinding"

const (
	adminRole   = "admin"
	editRole    = "edit"
	viewRole    = "view"
	serviceRole = "service"
)

var (
	platformRoles = []string{adminRole}
	projectRoles  = []string{adminRole, editRole, viewRole, serviceRole}
	objectRoles   = []string{adminRole, editRole, viewRole}
)

// collection 是可以单独授权的一类项目内对象。
type collection struct {
	// authzType 是该类对象在授权引擎中的类型名。
	authzType string
	exists    func(ctx context.Context, tx pgx.Tx, project, name string, writing bool) error
}

const (
	loadBalancersPath     = "loadbalancers"
	loadBalancerHostsPath = "loadbalancerhosts"
)

var collections = map[string]collection{
	loadBalancersPath: {authzType: "loadbalancer", exists: loadBalancerExists},
}

// Scope 是授权的范围：平台、平台中的一个对象（LB 主机）、项目或项目中的一个对象。角色绑定只授予在平台、项目
// 与项目中的对象上；LB 主机上的权限来自它声明的 agent。
type Scope struct {
	project string
	target  string
}

func PlatformScope() Scope { return Scope{} }

func LoadBalancerHostScope(name string) Scope {
	return Scope{target: loadBalancerHostsPath + "/" + name}
}

func (s Scope) platform() bool { return s.project == "" && s.target == "" }

func ProjectScope(project string) Scope { return Scope{project: project} }

// ObjectScope 是项目中的一个对象，target 写作 <collection>/<name>。
func ObjectScope(project, target string) (Scope, error) {
	s := Scope{project: project, target: target}
	if _, _, ok := s.object(); !ok {
		var p Problems
		p.Addf("target %q: unknown collection; grantable: %s", target, strings.Join(slices.Sorted(maps.Keys(collections)), ", "))
		return Scope{}, p.Err()
	}
	return s, nil
}

func LoadBalancerScope(project, name string) Scope {
	return Scope{project: project, target: loadBalancersPath + "/" + name}
}

// Parent 是包含该范围的范围：对象属于项目，项目属于平台；平台没有。
func (s Scope) Parent() (Scope, bool) {
	switch {
	case s.platform():
		return Scope{}, false
	case s.project == "", s.target == "":
		return PlatformScope(), true
	default:
		return ProjectScope(s.project), true
	}
}

func (s Scope) object() (collection, string, bool) {
	kind, name, _ := strings.Cut(s.target, "/")
	c, ok := collections[kind]
	return c, name, ok
}

// String 与授权引擎中的对象 id 相同。
func (s Scope) String() string {
	switch {
	case s.platform():
		return "platform:ayatori"
	case s.project == "":
		_, name, _ := strings.Cut(s.target, "/")
		return "loadbalancerhost:" + name
	case s.target == "":
		return "project:" + s.project
	default:
		c, name, _ := s.object()
		return c.authzType + ":" + s.project + "/" + name
	}
}

func (s Scope) grantable() []string {
	switch {
	case s.platform():
		return platformRoles
	case s.project == "":
		return nil
	case s.target == "":
		return projectRoles
	default:
		return objectRoles
	}
}

// exists 确认范围对象存在；writing 时删除中的对象返回 ErrDeleting。
func (s Scope) exists(ctx context.Context, tx pgx.Tx, writing bool) error {
	switch {
	case s.platform():
		return nil
	case s.project == "":
		_, name, _ := strings.Cut(s.target, "/")
		return hostExists(ctx, tx, name)
	case s.target == "":
		var found bool
		err := tx.QueryRow(ctx, `SELECT true FROM projects WHERE name = $1`, s.project).Scan(&found)
		return NotFound(err, fmt.Sprintf("project %q", s.project))
	default:
		c, name, _ := s.object()
		return c.exists(ctx, tx, s.project, name, writing)
	}
}

func loadBalancerExists(ctx context.Context, tx pgx.Tx, project, name string, writing bool) error {
	var deleting bool
	err := tx.QueryRow(ctx, `SELECT deletion_requested_at IS NOT NULL FROM load_balancers
		WHERE project = $1 AND name = $2`, project, name).Scan(&deleting)
	what := fmt.Sprintf("loadbalancer %s/%s", project, name)
	if err != nil {
		return NotFound(err, what)
	}
	if writing && deleting {
		return fmt.Errorf("%s: %w", what, ErrDeleting)
	}
	return nil
}

// within 是匹配范围内全部绑定的 SQL 条件与参数：平台只含平台级绑定，项目含其中对象的绑定。
func (s Scope) within() (string, []any) {
	return `project IS NOT DISTINCT FROM $1 AND ($2::text IS NULL OR target = $2)`, []any{nullable(s.project), nullable(s.target)}
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// RoleBinding 把一个预定义角色授予一个主体。不可修改：换角色即删除后重建。
type RoleBinding struct {
	ID        uuid.UUID      `json:"id"`
	Project   string         `json:"project,omitempty"`
	Target    string         `json:"target,omitempty"`
	Role      string         `json:"role"`
	Subject   string         `json:"subject"`
	Revision  store.Revision `json:"revision"`
	CreatedAt time.Time      `json:"createdAt"`
}

// Scope 是绑定的范围。
func (b RoleBinding) Scope() Scope { return Scope{project: b.Project, target: b.Target} }

func (s Scope) validate(role, subject string) error {
	var p Problems
	if grantable := s.grantable(); !slices.Contains(grantable, role) {
		p.Addf("role %q cannot be granted on %s; grantable: %s", role, s, strings.Join(grantable, ", "))
	}
	workload, err := parseSubject(subject)
	switch {
	case err != nil:
		p.Addf("subject %q: %v", subject, err)
	case role == serviceRole && !workload:
		p.Addf("subject %q: role service can only be granted to workloads", subject)
	}
	return p.Err()
}

var errSubjectForm = errors.New("must be user:<sub>, group:<name> or a SPIFFE ID")

// parseSubject 校验主体，报告它是否为 workload。
func parseSubject(subject string) (workload bool, err error) {
	if strings.HasPrefix(subject, "spiffe://") {
		if _, err := spiffeid.FromString(subject); err != nil {
			return false, err
		}
		return true, nil
	}
	prefix, id, ok := strings.Cut(subject, ":")
	if !ok || (prefix != "user" && prefix != "group") || id == "" || strings.ContainsAny(id, ":# \t\n") {
		return false, errSubjectForm
	}
	return false, nil
}

const roleBindingColumns = `id, coalesce(project, ''), coalesce(target, ''), role, subject, revision, created_at`

func scanRoleBinding(row pgx.CollectableRow) (RoleBinding, error) {
	var b RoleBinding
	err := row.Scan(&b.ID, &b.Project, &b.Target, &b.Role, &b.Subject, &b.Revision, &b.CreatedAt)
	return b, err
}

func roleBindingName(s Scope, id uuid.UUID) string {
	return fmt.Sprintf("role binding %s in %s", id, s)
}

func (s *Store) CreateRoleBinding(ctx context.Context, scope Scope, role, subject string) (RoleBinding, error) {
	if err := scope.validate(role, subject); err != nil {
		return RoleBinding{}, err
	}
	var b RoleBinding
	err := Write(ctx, s.db, func(tx *store.Tx) error {
		if err := scope.exists(ctx, tx, true); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `INSERT INTO role_bindings (project, target, role, subject, revision)
			VALUES ($1, $2, $3, $4, $5) RETURNING `+roleBindingColumns,
			nullable(scope.project), nullable(scope.target), role, subject, tx.Revision())
		if err != nil {
			return err
		}
		if b, err = pgx.CollectExactlyOneRow(rows, scanRoleBinding); err != nil {
			return err
		}
		return Record(tx, KindRoleBinding, store.Added, b.ID.String(), b)
	})
	if Constraint(err, UniqueViolation) == "role_bindings_scope_role_subject_key" {
		return b, fmt.Errorf("%s already has role %s on %s: %w", subject, role, scope, ErrAlreadyExists)
	}
	return b, err
}

// GetRoleBinding 读取 scope 范围内的绑定；项目范围包括授予其中对象的绑定。
func (s *Store) GetRoleBinding(ctx context.Context, scope Scope, id uuid.UUID) (RoleBinding, error) {
	var b RoleBinding
	err := s.db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		if err := scope.exists(ctx, tx, false); err != nil {
			return err
		}
		cond, args := scope.within()
		rows, err := tx.Query(ctx, `SELECT `+roleBindingColumns+` FROM role_bindings WHERE `+cond+` AND id = $3`,
			append(args, id)...)
		if err != nil {
			return err
		}
		b, err = pgx.CollectExactlyOneRow(rows, scanRoleBinding)
		return NotFound(err, roleBindingName(scope, id))
	})
	return b, err
}

// ListRoleBindings 列出 scope 范围内的绑定；项目范围包括授予其中对象的绑定。
func (s *Store) ListRoleBindings(ctx context.Context, scope Scope) ([]RoleBinding, store.Revision, error) {
	var items []RoleBinding
	var revision store.Revision
	err := s.db.Read(ctx, func(tx pgx.Tx, current store.Revision) error {
		if err := scope.exists(ctx, tx, false); err != nil {
			return err
		}
		cond, args := scope.within()
		rows, err := tx.Query(ctx, `SELECT `+roleBindingColumns+` FROM role_bindings WHERE `+cond+`
			ORDER BY target NULLS FIRST, role, subject`, args...)
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, scanRoleBinding)
		revision = current
		return err
	})
	return items, revision, err
}

// DeleteRoleBinding 删除 scope 范围内的绑定；对象删除中同样允许，收回权限不必等对象删完。
func (s *Store) DeleteRoleBinding(ctx context.Context, scope Scope, id uuid.UUID) error {
	err := Write(ctx, s.db, func(tx *store.Tx) error {
		if err := scope.exists(ctx, tx, false); err != nil {
			return err
		}
		cond, args := scope.within()
		rows, err := tx.Query(ctx, `DELETE FROM role_bindings WHERE `+cond+` AND id = $3 RETURNING `+roleBindingColumns,
			append(args, id)...)
		if err != nil {
			return err
		}
		b, err := pgx.CollectExactlyOneRow(rows, scanRoleBinding)
		if err != nil {
			return NotFound(err, roleBindingName(scope, id))
		}
		return Record(tx, KindRoleBinding, store.Deleted, b.ID.String(), b)
	})
	return err
}

// dropRoleBindings 在删除范围对象的事务中删除范围内的全部绑定。
func DropRoleBindings(ctx context.Context, tx *store.Tx, scope Scope) error {
	cond, args := scope.within()
	rows, err := tx.Query(ctx, `DELETE FROM role_bindings WHERE `+cond+` RETURNING `+roleBindingColumns, args...)
	if err != nil {
		return err
	}
	dropped, err := pgx.CollectRows(rows, scanRoleBinding)
	if err != nil {
		return err
	}
	for _, b := range dropped {
		if err := Record(tx, KindRoleBinding, store.Deleted, b.ID.String(), b); err != nil {
			return err
		}
	}
	return nil
}

// AuthorizationFacts 是一个快照中授权所依据的事实：对象的结构（项目与其中的对象、LB 主机）、角色绑定与各 LB
// 主机的 agent。
type AuthorizationFacts struct {
	Objects      []Scope
	RoleBindings []RoleBinding
	// Agents 是 LB 主机名到 agent 的 SPIFFE ID。
	Agents map[string]string
}

// AuthorizationFacts 在一致快照中读取全部事实，并给出快照的 revision。
func (s *Store) AuthorizationFacts(ctx context.Context) (AuthorizationFacts, store.Revision, error) {
	var facts AuthorizationFacts
	var revision store.Revision
	err := s.db.Read(ctx, func(tx pgx.Tx, current store.Revision) error {
		rows, err := tx.Query(ctx, `SELECT name, '' FROM projects UNION ALL SELECT project, name FROM load_balancers`)
		if err != nil {
			return err
		}
		facts.Objects, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Scope, error) {
			var project, name string
			if err := row.Scan(&project, &name); err != nil {
				return Scope{}, err
			}
			if name == "" {
				return ProjectScope(project), nil
			}
			return LoadBalancerScope(project, name), nil
		})
		if err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT `+roleBindingColumns+` FROM role_bindings`)
		if err != nil {
			return err
		}
		if facts.RoleBindings, err = pgx.CollectRows(rows, scanRoleBinding); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, `SELECT name, agent FROM load_balancer_hosts`); err != nil {
			return err
		}
		var name, agent string
		facts.Agents = map[string]string{}
		_, err = pgx.ForEachRow(rows, []any{&name, &agent}, func() error {
			facts.Objects = append(facts.Objects, LoadBalancerHostScope(name))
			facts.Agents[name] = agent
			return nil
		})
		revision = current
		return err
	})
	return facts, revision, err
}

// HACK: 可授权集合的存在性检查直接读 LB 的表；iam 模块成形后改由 loadbalancer 模块注册集合（ADR-0030）。
func hostExists(ctx context.Context, tx pgx.Tx, name string) error {
	var found bool
	err := tx.QueryRow(ctx, `SELECT true FROM load_balancer_hosts WHERE name = $1`, name).Scan(&found)
	return NotFound(err, fmt.Sprintf("loadbalancerhost %q", name))
}
