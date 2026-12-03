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

const projectColumns = `name, uid, revision, created_at`

func scanProject(row pgx.CollectableRow) (Project, error) {
	var p Project
	err := row.Scan(&p.Meta.Name, &p.Meta.UID, &p.Meta.Revision, &p.Meta.CreatedAt)
	return p, err
}

func (s *Store) CreateProject(ctx context.Context, name string) (Project, error) {
	var p Project
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query(ctx, `INSERT INTO projects (name, revision) VALUES ($1, $2)
			RETURNING `+projectColumns, name, tx.Revision())
		if err != nil {
			return err
		}
		if p, err = pgx.CollectExactlyOneRow(rows, scanProject); err != nil {
			return err
		}
		return record(tx, KindProject, store.Added, p.Meta.key(), p)
	})
	if constraint(err, uniqueViolation) == "projects_pkey" {
		return p, fmt.Errorf("project %q: %w", name, ErrAlreadyExists)
	}
	return p, err
}

func (s *Store) GetProject(ctx context.Context, name string) (Project, error) {
	return get(ctx, s.db, scanProject, fmt.Sprintf("project %q", name),
		`SELECT `+projectColumns+` FROM projects WHERE name = $1`, name)
}

func (s *Store) ListProjects(ctx context.Context) ([]Project, store.Revision, error) {
	return list(ctx, s.db, scanProject, `SELECT `+projectColumns+` FROM projects ORDER BY name`)
}

func (s *Store) DeleteProject(ctx context.Context, name string, ifMatch *store.Revision) error {
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
		p, err := lock(ctx, tx, scanProject, fmt.Sprintf("project %q", name),
			`SELECT `+projectColumns+` FROM projects WHERE name = $1`, name)
		if err != nil {
			return err
		}
		if err := checkRevision(ifMatch, p.Meta.Revision); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE name = $1`, name); err != nil {
			return err
		}
		if err := dropRoleBindings(ctx, tx, ProjectScope(name)); err != nil {
			return err
		}
		return record(tx, KindProject, store.Deleted, p.Meta.key(), p)
	})
	if constraint(err, foreignKeyViolation) != "" {
		return fmt.Errorf("project %q: %w", name, ErrProjectNotEmpty)
	}
	return err
}

// projectMissing 把插入时项目外键不成立的错误翻译为项目不存在。
func projectMissing(err error, project string) error {
	if constraint(err, foreignKeyViolation) != "" {
		return fmt.Errorf("project %q: %w", project, ErrNotFound)
	}
	return err
}
