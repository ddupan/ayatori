package resource

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

const KindRoleBinding = "RoleBinding"

// Scope 是角色绑定的范围：平台、项目或单个对象。
type Scope struct {
	kind    scopeKind
	project string
	name    string
}

type scopeKind string

const (
	platformScope     scopeKind = "platform"
	projectScope      scopeKind = "project"
	loadBalancerScope scopeKind = "loadbalancer"
)

const (
	adminRole   = "admin"
	editRole    = "edit"
	viewRole    = "view"
	serviceRole = "service"
)

// 各范围上可授予的预定义角色。service 只能授予 workload。
var grantableRoles = map[scopeKind][]string{
	platformScope:     {adminRole},
	projectScope:      {adminRole, editRole, viewRole, serviceRole},
	loadBalancerScope: {adminRole, editRole, viewRole},
}

func PlatformScope() Scope              { return Scope{kind: platformScope} }
func ProjectScope(project string) Scope { return Scope{kind: projectScope, project: project} }
func LoadBalancerScope(project, name string) Scope {
	return Scope{kind: loadBalancerScope, project: project, name: name}
}

// String 与授权引擎中的对象 id 相同。
func (s Scope) String() string {
	switch s.kind {
	case platformScope:
		return "platform:ayatori"
	case projectScope:
		return "project:" + s.project
	default:
		return "loadbalancer:" + s.project + "/" + s.name
	}
}

// exists 确认范围对象存在；writing 时删除中的 LoadBalancer 返回 ErrDeleting。
func (s Scope) exists(ctx context.Context, tx pgx.Tx, writing bool) error {
	switch s.kind {
	case platformScope:
		return nil
	case projectScope:
		var found bool
		err := tx.QueryRow(ctx, `SELECT true FROM projects WHERE name = $1`, s.project).Scan(&found)
		return notFound(err, fmt.Sprintf("project %q", s.project))
	default:
		var deleting bool
		err := tx.QueryRow(ctx, `SELECT deletion_requested_at IS NOT NULL FROM load_balancers
			WHERE project = $1 AND name = $2`, s.project, s.name).Scan(&deleting)
		if err != nil {
			return notFound(err, loadBalancerName(s.project, s.name))
		}
		if writing && deleting {
			return fmt.Errorf("%s: %w", loadBalancerName(s.project, s.name), ErrDeleting)
		}
		return nil
	}
}

func notFound(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return err
}

// RoleBinding 把一个预定义角色授予一个主体。不可修改：换角色即删除后重建。
type RoleBinding struct {
	ID        uuid.UUID      `json:"id"`
	Scope     string         `json:"scope"`
	Role      string         `json:"role"`
	Subject   string         `json:"subject"`
	Revision  store.Revision `json:"revision"`
	CreatedAt time.Time      `json:"createdAt"`
}

func (s Scope) validate(role, subject string) error {
	var p problems
	if !slices.Contains(grantableRoles[s.kind], role) {
		p.addf("role %q cannot be granted on %s; grantable: %s", role, s.kind, strings.Join(grantableRoles[s.kind], ", "))
	}
	workload, err := parseSubject(subject)
	switch {
	case err != nil:
		p.addf("subject %q: %v", subject, err)
	case role == serviceRole && !workload:
		p.addf("subject %q: role service can only be granted to workloads", subject)
	}
	return p.err()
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

const roleBindingColumns = `id, scope, role, subject, revision, created_at`

func scanRoleBinding(row pgx.CollectableRow) (RoleBinding, error) {
	var b RoleBinding
	err := row.Scan(&b.ID, &b.Scope, &b.Role, &b.Subject, &b.Revision, &b.CreatedAt)
	return b, err
}

func roleBindingName(s Scope, id uuid.UUID) string {
	return fmt.Sprintf("role binding %s on %s", id, s)
}

func (s *Store) CreateRoleBinding(ctx context.Context, scope Scope, role, subject string) (RoleBinding, error) {
	if err := scope.validate(role, subject); err != nil {
		return RoleBinding{}, err
	}
	var b RoleBinding
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
		if err := scope.exists(ctx, tx, true); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `INSERT INTO role_bindings (scope, role, subject, revision) VALUES ($1, $2, $3, $4)
			RETURNING `+roleBindingColumns, scope.String(), role, subject, tx.Revision())
		if err != nil {
			return err
		}
		if b, err = pgx.CollectExactlyOneRow(rows, scanRoleBinding); err != nil {
			return err
		}
		return record(tx, KindRoleBinding, store.Added, b.ID.String(), b)
	})
	if constraint(err, uniqueViolation) == "role_bindings_scope_role_subject_key" {
		return b, fmt.Errorf("%s already has role %s on %s: %w", subject, role, scope, ErrAlreadyExists)
	}
	return b, err
}

func (s *Store) GetRoleBinding(ctx context.Context, scope Scope, id uuid.UUID) (RoleBinding, error) {
	var b RoleBinding
	err := s.db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		if err := scope.exists(ctx, tx, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+roleBindingColumns+` FROM role_bindings WHERE scope = $1 AND id = $2`, scope.String(), id)
		if err != nil {
			return err
		}
		b, err = pgx.CollectExactlyOneRow(rows, scanRoleBinding)
		return notFound(err, roleBindingName(scope, id))
	})
	return b, err
}

func (s *Store) ListRoleBindings(ctx context.Context, scope Scope) ([]RoleBinding, store.Revision, error) {
	var items []RoleBinding
	var revision store.Revision
	err := s.db.Read(ctx, func(tx pgx.Tx, current store.Revision) error {
		if err := scope.exists(ctx, tx, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+roleBindingColumns+` FROM role_bindings WHERE scope = $1
			ORDER BY role, subject`, scope.String())
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, scanRoleBinding)
		revision = current
		return err
	})
	return items, revision, err
}

// DeleteRoleBinding 删除绑定；删除中的 LoadBalancer 上同样允许，收回权限不必等对象删完。
func (s *Store) DeleteRoleBinding(ctx context.Context, scope Scope, id uuid.UUID) error {
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
		if err := scope.exists(ctx, tx, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `DELETE FROM role_bindings WHERE scope = $1 AND id = $2 RETURNING `+roleBindingColumns,
			scope.String(), id)
		if err != nil {
			return err
		}
		b, err := pgx.CollectExactlyOneRow(rows, scanRoleBinding)
		if err != nil {
			return notFound(err, roleBindingName(scope, id))
		}
		return record(tx, KindRoleBinding, store.Deleted, b.ID.String(), b)
	})
	return err
}

// dropRoleBindings 在删除范围对象的事务中删除它的全部绑定。
func dropRoleBindings(ctx context.Context, tx *store.Tx, scope Scope) error {
	rows, err := tx.Query(ctx, `DELETE FROM role_bindings WHERE scope = $1 RETURNING `+roleBindingColumns, scope.String())
	if err != nil {
		return err
	}
	dropped, err := pgx.CollectRows(rows, scanRoleBinding)
	if err != nil {
		return err
	}
	for _, b := range dropped {
		if err := record(tx, KindRoleBinding, store.Deleted, b.ID.String(), b); err != nil {
			return err
		}
	}
	return nil
}
