// Package store 是控制面在 PostgreSQL 上的存储（ADR-0029）：业务写入与变更记录在同一事务中提交，
// 每个写事务取得一个 revision，变更按提交顺序可读，供 broker 分发。
package store

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// Revision 是一个写事务提交后的全局位置。对 API 客户端不透明；控制面内部按大小比较。
type Revision int64

type EventType string

const (
	Added    EventType = "ADDED"
	Modified EventType = "MODIFIED"
	Deleted  EventType = "DELETED"
)

// Change 是写事务记录的一个对象变更；Object 为变更后的对象（删除时为删除前的最后状态）。
type Change struct {
	Kind   string
	Key    string
	Type   EventType
	Object json.RawMessage
}

// Event 是已提交的变更。同一事务的变更共享 Revision，按记录顺序排列。
type Event struct {
	Revision Revision
	Change
}

const notifyChannel = "ayatori_changes"

//go:embed migrations/*.sql
var migrations embed.FS

type DB struct {
	pool *pgxpool.Pool
}

// Open 连接数据库并把 schema 迁移到当前版本。多个实例同时启动时由 advisory lock 串行化迁移。
func Open(ctx context.Context, dsn string) (*DB, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{pool: pool}, nil
}

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return err
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files, goose.WithSessionLocker(locker))
	if err != nil {
		return err
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

func (db *DB) Close() { db.pool.Close() }

// Tx 是一个写事务。Record 的变更在提交时与业务写入一起落库。
type Tx struct {
	pgx.Tx
	revision Revision
	changes  []Change
}

// Revision 是本事务提交后的 revision，可写入对象的版本列。
func (tx *Tx) Revision() Revision { return tx.revision }

func (tx *Tx) Record(change Change) { tx.changes = append(tx.changes, change) }

// Changes 是本事务到目前为止记录的变更。
func (tx *Tx) Changes() []Change { return tx.changes }

// Write 在一个事务中执行 fn。fn 返回错误则回滚，不产生变更，也不占用 revision。
func (db *DB) Write(ctx context.Context, fn func(*Tx) error) (Revision, error) {
	var revision Revision
	err := pgx.BeginFunc(ctx, db.pool, func(t pgx.Tx) error {
		if err := t.QueryRow(ctx, `UPDATE revision SET current = current + 1 RETURNING current`).Scan(&revision); err != nil {
			return fmt.Errorf("allocate revision: %w", err)
		}
		tx := &Tx{Tx: t, revision: revision}
		if err := fn(tx); err != nil {
			return err
		}
		if len(tx.changes) == 0 {
			return nil
		}
		rows := make([][]any, len(tx.changes))
		for i, c := range tx.changes {
			rows[i] = []any{revision, i, c.Kind, c.Key, string(c.Type), c.Object}
		}
		if _, err := t.CopyFrom(ctx, pgx.Identifier{"changes"},
			[]string{"revision", "seq", "kind", "key", "type", "object"}, pgx.CopyFromRows(rows)); err != nil {
			return fmt.Errorf("record changes: %w", err)
		}
		if _, err := t.Exec(ctx, `SELECT pg_notify($1, '')`, notifyChannel); err != nil {
			return fmt.Errorf("notify: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}

// Unversioned 在一个事务中读写不属于资源的记录（如审计）：不占用 revision，不产生变更。
func (db *DB) Unversioned(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, db.pool, fn)
}

// Read 在只读的一致快照中执行 fn，并给出该快照对应的 revision：快照中可见的恰好是 revision 及之前
// 提交的写入。从这个 revision 开始订阅，不会漏掉之后的变更。
func (db *DB) Read(ctx context.Context, fn func(pgx.Tx, Revision) error) error {
	return pgx.BeginTxFunc(ctx, db.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(t pgx.Tx) error {
			var current Revision
			if err := t.QueryRow(ctx, `SELECT current FROM revision`).Scan(&current); err != nil {
				return err
			}
			return fn(t, current)
		})
}

// Compact 删除最近 keep 个 revision 之前的变更。
func (db *DB) Compact(ctx context.Context, keep int64) error {
	return pgx.BeginFunc(ctx, db.pool, func(t pgx.Tx) error {
		var compacted Revision
		if err := t.QueryRow(ctx, `UPDATE revision SET compacted = greatest(compacted, current - $1)
			RETURNING compacted`, keep).Scan(&compacted); err != nil {
			return err
		}
		_, err := t.Exec(ctx, `DELETE FROM changes WHERE revision <= $1`, compacted)
		return err
	})
}

// Log 是变更表在一个快照中的状态：Events 为 after 之后已提交的全部变更。
type Log struct {
	Current   Revision
	Compacted Revision
	Events    []Event
}

// ChangesAfter 读取 after 之后已提交的变更。after 早于 Compacted 时 Events 不完整，调用方应据此
// 判断过期。
func (db *DB) ChangesAfter(ctx context.Context, after Revision) (Log, error) {
	var log Log
	err := pgx.BeginTxFunc(ctx, db.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(t pgx.Tx) error {
			if err := t.QueryRow(ctx, `SELECT current, compacted FROM revision`).Scan(&log.Current, &log.Compacted); err != nil {
				return err
			}
			rows, err := t.Query(ctx, `SELECT revision, kind, key, type, object FROM changes
				WHERE revision > $1 ORDER BY revision, seq`, after)
			if err != nil {
				return err
			}
			log.Events, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
				var e Event
				err := row.Scan(&e.Revision, &e.Kind, &e.Key, &e.Type, &e.Object)
				return e, err
			})
			return err
		})
	return log, err
}

// Listener 在有新变更提交时唤醒等待方。只用于唤醒：通知可能丢失或合并，正确性以 ChangesAfter 为准。
type Listener struct {
	conn *pgx.Conn
}

func (db *DB) Listen(ctx context.Context) (*Listener, error) {
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	// 独占连接：LISTEN 状态不能随连接回到池里。
	raw := conn.Hijack()
	if _, err := raw.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
		_ = raw.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return &Listener{conn: raw}, nil
}

// Wait 等到下一个通知或 ctx 结束。因 ctx 结束返回时连接仍可继续使用。
func (l *Listener) Wait(ctx context.Context) error {
	if _, err := l.conn.WaitForNotification(ctx); err != nil {
		return fmt.Errorf("wait for notification: %w", err)
	}
	return nil
}

func (l *Listener) Close(ctx context.Context) error { return l.conn.Close(ctx) }
