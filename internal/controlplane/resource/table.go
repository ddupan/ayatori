package resource

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// 主键：平台中的对象按名称，项目中的对象按项目与名称。
const (
	NameColumn    = "name"
	projectColumn = "project"
)

var (
	ByName        = []string{NameColumn}
	ByProjectName = []string{projectColumn, NameColumn}
)

// Object 是有 Meta 的资源。
type Object interface {
	Metadata() Meta
}

// Table 是一种资源的表：读、锁与写的生命周期在这里实现一次（锁行、If-Match、删除中拒绝、spec 未变不写、
// generation、变更记录），每种资源只给出表、列与扫描（参照 kube-apiserver 的 generic registry）。
type Table[T Object] struct {
	Kind string
	Name string
	// columns 是 RETURNING 与 SELECT 的列，与 scan 的顺序一致。
	Columns string
	// keys 是主键列，get、lock 与写入的 key 参数按它的顺序给出。
	Keys []string
	Scan func(pgx.CollectableRow) (T, error)
	// describe 是错误中的对象，参数为 key。
	Describe func(key ...any) string
}

func (t Table[T]) where(first int) string {
	conds := make([]string, len(t.Keys))
	for i, k := range t.Keys {
		conds[i] = fmt.Sprintf("%s = $%d", k, first+i)
	}
	return strings.Join(conds, " AND ")
}

func (t Table[T]) selectByKey() string {
	return `SELECT ` + t.Columns + ` FROM ` + t.Name + ` WHERE ` + t.where(1)
}

// Get 在只读快照中读出一个对象，不存在时返回 ErrNotFound。
func (t Table[T]) Get(ctx context.Context, db *store.DB, key ...any) (T, error) {
	return get(ctx, db, t.Scan, t.Describe(key...), t.selectByKey(), key...)
}

// List 在一个快照中读出满足 where 的对象，按 order 排序，并给出该快照的 revision。
func (t Table[T]) List(ctx context.Context, db *store.DB, where, order string, args ...any) ([]T, store.Revision, error) {
	query := `SELECT ` + t.Columns + ` FROM ` + t.Name
	if where != "" {
		query += ` WHERE ` + where
	}
	return List(ctx, db, t.Scan, query+` ORDER BY `+order, args...)
}

// Lock 在写事务中锁定一个对象，不存在时返回 ErrNotFound。
func (t Table[T]) Lock(ctx context.Context, tx *store.Tx, key ...any) (T, error) {
	return lock(ctx, tx, t.Scan, t.Describe(key...), t.selectByKey(), key...)
}

// Insert 插入一行并记录 ADDED。columns 以主键列开头，values 与之对应。主键冲突时返回 ErrAlreadyExists；其他约束
// 的冲突原样返回，由调用方翻译。
func (t Table[T]) Insert(ctx context.Context, tx *store.Tx, columns string, values ...any) (T, error) {
	placeholders := make([]string, len(values))
	for i := range values {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}
	var o T
	rows, err := tx.Query(ctx, `INSERT INTO `+t.Name+` (`+columns+`) VALUES (`+strings.Join(placeholders, ", ")+`)
		RETURNING `+t.Columns, values...)
	if err == nil {
		o, err = pgx.CollectExactlyOneRow(rows, t.Scan)
	}
	if Constraint(err, UniqueViolation) == t.Name+"_pkey" {
		return o, fmt.Errorf("%s: %w", t.Describe(values[:len(t.Keys)]...), ErrAlreadyExists)
	}
	if err != nil {
		return o, err
	}
	return o, Record(tx, t.Kind, store.Added, o.Metadata().Key(), o)
}

// Update 以 set 更新 current 并分配新的 revision，记录 MODIFIED。set 中的参数从 $1 开始。
func (t Table[T]) Update(ctx context.Context, tx *store.Tx, current T, set string, args ...any) (T, error) {
	key := t.keyOf(current.Metadata())
	revision := len(args) + 1
	query := `UPDATE ` + t.Name + ` SET ` + set + fmt.Sprintf(`, revision = $%d WHERE `, revision) + t.where(revision+1) +
		` RETURNING ` + t.Columns
	rows, err := tx.Query(ctx, query, append(append(args, tx.Revision()), key...)...)
	if err != nil {
		return current, err
	}
	o, err := pgx.CollectExactlyOneRow(rows, t.Scan)
	if err != nil {
		return current, err
	}
	return o, Record(tx, t.Kind, store.Modified, o.Metadata().Key(), o)
}

// Remove 删除 current 并记录 DELETED，变更中的对象是删除前的最后状态。
func (t Table[T]) Remove(ctx context.Context, tx *store.Tx, current T) error {
	if _, err := tx.Exec(ctx, `DELETE FROM `+t.Name+` WHERE `+t.where(1), t.keyOf(current.Metadata())...); err != nil {
		return err
	}
	return Record(tx, t.Kind, store.Deleted, current.Metadata().Key(), current)
}

func (t Table[T]) keyOf(m Meta) []any {
	if len(t.Keys) == 2 {
		return []any{m.Project, m.Name}
	}
	return []any{m.Name}
}

// Writable 锁定对象并检查 If-Match；删除中的对象不可修改。
func (t Table[T]) Writable(ctx context.Context, tx *store.Tx, ifMatch *store.Revision, key ...any) (T, error) {
	current, err := t.Lock(ctx, tx, key...)
	if err != nil {
		return current, err
	}
	if err := CheckRevision(ifMatch, current.Metadata().Revision); err != nil {
		return current, err
	}
	if current.Metadata().DeletionRequestedAt != nil {
		return current, fmt.Errorf("%s: %w", t.Describe(key...), ErrDeleting)
	}
	return current, nil
}

// ReplaceSpec 整体替换 current 的 spec：与当前相同时不写入，否则 generation 加一。
func (t Table[T]) ReplaceSpec(ctx context.Context, tx *store.Tx, current T, currentSpec, spec any) (T, error) {
	if same, err := SameJSON(currentSpec, spec); err != nil || same {
		return current, err
	}
	return t.Update(ctx, tx, current, `spec = $1, generation = generation + 1`, spec)
}

// RequestDeletion 锁定对象、检查 If-Match，让它进入删除流程；已在删除流程中时原样返回，不写入。
func (t Table[T]) RequestDeletion(ctx context.Context, tx *store.Tx, ifMatch *store.Revision, key ...any) (T, error) {
	current, err := t.Lock(ctx, tx, key...)
	if err != nil {
		return current, err
	}
	if err := CheckRevision(ifMatch, current.Metadata().Revision); err != nil {
		return current, err
	}
	if current.Metadata().DeletionRequestedAt != nil {
		return current, nil
	}
	return t.Update(ctx, tx, current, `deletion_requested_at = now()`)
}

// Delete 锁定对象、检查 If-Match 后立即删除，返回删除前的最后状态。
func (t Table[T]) Delete(ctx context.Context, tx *store.Tx, ifMatch *store.Revision, key ...any) (T, error) {
	current, err := t.Lock(ctx, tx, key...)
	if err != nil {
		return current, err
	}
	if err := CheckRevision(ifMatch, current.Metadata().Revision); err != nil {
		return current, err
	}
	return current, t.Remove(ctx, tx, current)
}
