// Package resource 是控制面资源的记录系统（ADR-0029）：对象模型与通用的读写生命周期，以及项目、角色绑定与审计的
// 持久化。每个写操作是一个事务，写入与它的变更记录一起提交；变更的 Object 是写入后的资源（删除时为
// 删除前的最后状态），按 JSON 编码。
package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// 变更记录中的 Kind。
const (
	KindProject = "Project"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
	// ErrPreconditionFailed 表示 If-Match 的 revision 与对象当前的不一致。
	ErrPreconditionFailed = errors.New("revision does not match")
	ErrProjectNotEmpty    = errors.New("project still has resources")
	ErrDeleting           = errors.New("object is being deleted")
)

// InvalidError 是 spec 违反了跨字段规则；单字段的格式与范围由 API 边界校验。
type InvalidError struct {
	Problems []string
}

func (e *InvalidError) Error() string { return strings.Join(e.Problems, "; ") }

// Problems 收集 spec 违反的规则，Err 在有违反时给出 InvalidError。
type Problems []string

func (p *Problems) Addf(format string, args ...any) { *p = append(*p, fmt.Sprintf(format, args...)) }

func (p Problems) Err() error {
	if len(p) == 0 {
		return nil
	}
	return &InvalidError{Problems: p}
}

type Meta struct {
	// Project 对项目本身为空。
	Project    string         `json:"project,omitempty"`
	Name       string         `json:"name"`
	UID        uuid.UUID      `json:"uid"`
	Revision   store.Revision `json:"revision"`
	Generation int64          `json:"generation,omitempty"`
	CreatedAt  time.Time      `json:"createdAt"`
	// DeletionRequestedAt 非空表示对象在删除流程中。
	DeletionRequestedAt *time.Time `json:"deletionRequestedAt,omitempty"`
}

// Key 是对象在变更记录中的 key。
func (m Meta) Key() string { return m.Project + "/" + m.Name }

// SplitKey 拆开变更记录与 LoadBalancerKeys 中的 key。
func SplitKey(key string) (project, name string, ok bool) {
	return strings.Cut(key, "/")
}

// Store 执行项目、角色绑定与审计的读写。
type Store struct {
	db *store.DB
}

func New(db *store.DB) *Store {
	return &Store{db: db}
}

// Revision 是当前已提交的 revision。
func (s *Store) Revision(ctx context.Context) (store.Revision, error) {
	var revision store.Revision
	err := s.db.Read(ctx, func(_ pgx.Tx, current store.Revision) error {
		revision = current
		return nil
	})
	return revision, err
}

// Record 把写入的对象记入变更；删除时 object 是删除前的最后状态。
func Record(tx *store.Tx, kind string, typ store.EventType, key string, object any) error {
	data, err := json.Marshal(object)
	if err != nil {
		return err
	}
	tx.Record(store.Change{Kind: kind, Key: key, Type: typ, Object: data})
	return nil
}

// CheckRevision 校验 If-Match；ifMatch 为 nil 表示无条件。
func CheckRevision(ifMatch *store.Revision, current store.Revision) error {
	if ifMatch != nil && *ifMatch != current {
		return ErrPreconditionFailed
	}
	return nil
}

// List 在一个快照中读出全部行，并给出该快照的 revision：从它开始 watch 不会漏掉之后的变更。
func List[T any](ctx context.Context, db *store.DB, scan func(pgx.CollectableRow) (T, error),
	query string, args ...any) ([]T, store.Revision, error) {
	var items []T
	var revision store.Revision
	err := db.Read(ctx, func(tx pgx.Tx, current store.Revision) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, scan)
		revision = current
		return err
	})
	return items, revision, err
}

func get[T any](ctx context.Context, db *store.DB, scan func(pgx.CollectableRow) (T, error), what string,
	query string, args ...any) (T, error) {
	var item T
	err := db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		item, err = pgx.CollectExactlyOneRow(rows, scan)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return item, fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return item, err
}

// lock 在写事务中锁定一行并扫描，不存在时返回 ErrNotFound。
func lock[T any](ctx context.Context, tx *store.Tx, scan func(pgx.CollectableRow) (T, error), what string,
	query string, args ...any) (T, error) {
	rows, err := tx.Query(ctx, query+" FOR UPDATE", args...)
	if err != nil {
		var zero T
		return zero, err
	}
	item, err := pgx.CollectExactlyOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return item, fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return item, err
}

// Constraint 返回违反的约束名；不是约束违反时为空。
func Constraint(err error, code string) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == code {
		return pgErr.ConstraintName
	}
	return ""
}

// PostgreSQL 的约束违反错误码。
const (
	UniqueViolation     = "23505"
	foreignKeyViolation = "23503"
)

// SameJSON 判断两个值编码后是否相同。
func SameJSON(a, b any) (bool, error) {
	x, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	y, err := json.Marshal(b)
	return string(x) == string(y), err
}

// NotFound 把查询没有结果翻译为 what 的 ErrNotFound。
func NotFound(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return err
}
