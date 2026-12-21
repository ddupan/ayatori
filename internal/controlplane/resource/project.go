package resource

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// Project 是资源的归属范围，也是之后授权的锚点。项目中仍有资源时不能删除。
type Project struct {
	Meta Meta `json:"metadata"`
}

func (p Project) Metadata() Meta { return p.Meta }

var projects = Table[Project]{
	Kind: KindProject, Name: "projects", Columns: `name, uid, revision, created_at`, Keys: ByName,
	Scan: func(row pgx.CollectableRow) (Project, error) {
		var p Project
		err := row.Scan(&p.Meta.Name, &p.Meta.UID, &p.Meta.Revision, &p.Meta.CreatedAt)
		return p, err
	},
	Describe: func(key ...any) string { return fmt.Sprintf("project %q", key[0]) },
}

func (s *Store) CreateProject(ctx context.Context, name string) (Project, error) {
	var p Project
	err := Write(ctx, s.db, func(tx *store.Tx) (err error) {
		p, err = projects.Insert(ctx, tx, `name, revision`, name, tx.Revision())
		return err
	})
	return p, err
}

func (s *Store) GetProject(ctx context.Context, name string) (Project, error) {
	return projects.Get(ctx, s.db, name)
}

func (s *Store) ListProjects(ctx context.Context) ([]Project, store.Revision, error) {
	return projects.List(ctx, s.db, "", NameColumn)
}

// DeleteProject 删除项目与其范围内的角色绑定；项目中仍有资源时返回 ErrProjectNotEmpty。
func (s *Store) DeleteProject(ctx context.Context, name string, ifMatch *store.Revision) error {
	err := Write(ctx, s.db, func(tx *store.Tx) error {
		p, err := projects.Lock(ctx, tx, name)
		if err != nil {
			return err
		}
		if err := CheckRevision(ifMatch, p.Meta.Revision); err != nil {
			return err
		}
		if err := DropRoleBindings(ctx, tx, ProjectScope(name)); err != nil {
			return err
		}
		return projects.Remove(ctx, tx, p)
	})
	if Constraint(err, foreignKeyViolation) != "" {
		return fmt.Errorf("project %q: %w", name, ErrProjectNotEmpty)
	}
	return err
}

// projectMissing 把插入时项目外键不成立的错误翻译为项目不存在。
func ProjectMissing(err error, project string) error {
	if Constraint(err, foreignKeyViolation) != "" {
		return fmt.Errorf("project %q: %w", project, ErrNotFound)
	}
	return err
}
