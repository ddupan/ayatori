package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// Decision 是授权的结果。
type Decision string

const (
	Allowed Decision = "allowed"
	Denied  Decision = "denied"
)

// Grant 是允许的依据。
type Grant string

const (
	GrantedByDeploymentAdmin Grant = "deploymentAdmin"
	GrantedByRoleBinding     Grant = "roleBinding"
	// GrantedByAgentIdentity：调用方的 SPIFFE ID 符合部署方的模板，agent 注册自己的 LB 主机。
	GrantedByAgentIdentity Grant = "agentIdentity"
)

// ControlPlaneSubject 是控制面自己的写入（如收敛循环写 status）在审计中的主体。
const ControlPlaneSubject = "system:control-plane"

// Audit 是一次请求在审计中的身份与意图。每个写操作都要求 ctx 中带有它（WithAudit 或 ControlPlane），
// 审计记录与写入在同一事务中提交；没有它的写入被拒绝。
type Audit struct {
	// Project 为空是平台范围。
	Project    string
	Subject    string
	Groups     []string
	Operation  string
	Target     string
	GrantedBy  Grant
	Permission string
	// Status 是写入提交时请求的 HTTP 状态码；控制面自己的写入为 0。
	Status int
}

type auditKey struct{}

func WithAudit(ctx context.Context, a *Audit) context.Context {
	return context.WithValue(ctx, auditKey{}, a)
}

// AuditFrom 取出 ctx 中的审计上下文。
func AuditFrom(ctx context.Context) (*Audit, bool) {
	a, ok := ctx.Value(auditKey{}).(*Audit)
	return a, ok
}

// ControlPlane 标记控制面自己的写入；记录的 target 是写入的第一个对象。
func ControlPlane(ctx context.Context, operation, project string) context.Context {
	return WithAudit(ctx, &Audit{Project: project, Subject: ControlPlaneSubject, Operation: operation})
}

var errUnaudited = errors.New("write without an audit context")

// write 在一个事务中执行 fn，并在同一事务中写入审计记录。没有改变任何对象的写入（如 status 未变）不记录：
// 收敛循环每次重试都会这样写。
func (s *Store) write(ctx context.Context, fn func(*store.Tx) error) error {
	a, ok := AuditFrom(ctx)
	if !ok {
		return errUnaudited
	}
	_, err := s.db.Write(ctx, func(tx *store.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if len(tx.Changes()) == 0 {
			return nil
		}
		revision := tx.Revision()
		return insertAudit(ctx, tx, a, Allowed, a.Status, &revision, tx.Changes())
	})
	return err
}

// RecordAudit 记录没有提交写入的请求：授权拒绝，或通过授权但失败的写入。
func (s *Store) RecordAudit(ctx context.Context, a *Audit, decision Decision, status int) error {
	return s.db.Unversioned(ctx, func(tx pgx.Tx) error {
		return insertAudit(ctx, tx, a, decision, status, nil, nil)
	})
}

// AuditChange 是写入的一个对象；删除时 Object 是删除前的最后状态。
type AuditChange struct {
	Kind   string          `json:"kind"`
	Type   store.EventType `json:"type"`
	Object json.RawMessage `json:"object"`
}

func insertAudit(ctx context.Context, tx pgx.Tx, a *Audit, decision Decision, status int, revision *store.Revision,
	changes []store.Change) error {
	touched := make([]string, 0, len(changes))
	recorded := make([]AuditChange, 0, len(changes))
	for _, c := range changes {
		path, err := objectPath(c)
		if err != nil {
			return err
		}
		touched = append(touched, path)
		recorded = append(recorded, AuditChange{Kind: c.Kind, Type: c.Type, Object: c.Object})
	}
	var changesJSON []byte
	if revision != nil {
		var err error
		if changesJSON, err = json.Marshal(recorded); err != nil {
			return err
		}
	}
	var statusValue *int
	if status != 0 {
		statusValue = &status
	}
	groups := a.Groups
	if groups == nil {
		groups = []string{}
	}
	target := a.Target
	if target == "" && len(touched) > 0 {
		target = touched[0]
	}
	_, err := tx.Exec(ctx, `INSERT INTO audit_records (project, subject, groups, operation, target, decision,
		granted_by, permission, status, revision, changes, touched) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		nullable(a.Project), a.Subject, groups, a.Operation, target, string(decision), nullable(string(a.GrantedBy)),
		nullable(a.Permission), statusValue, revision, changesJSON, touched)
	if err != nil {
		return fmt.Errorf("record audit: %w", err)
	}
	return nil
}

// objectPath 是变更的对象在其范围内的路径，与 API 的路径相同。
func objectPath(c store.Change) (string, error) {
	_, name, _ := SplitKey(c.Key)
	switch c.Kind {
	case KindProject:
		return "projects/" + name, nil
	case KindLoadBalancerBackend:
		return "loadbalancerbackends/" + name, nil
	case KindLoadBalancer:
		return loadBalancersPath + "/" + name, nil
	case KindRoleBinding:
		return "rolebindings/" + c.Key, nil
	case KindLoadBalancerHost:
		return loadBalancerHostsPath + "/" + name, nil
	}
	return "", fmt.Errorf("audit: no path for %s changes", c.Kind)
}

// AuditRecord 是一条审计记录。Status 与 Revision 为 0 表示没有。
type AuditRecord struct {
	ID       int64
	Time     time.Time
	Decision Decision
	Revision store.Revision
	Changes  []AuditChange
	Audit
}

// AuditQuery 选择一个范围中的审计记录，从新到旧。零值的条件不限制。
type AuditQuery struct {
	// Project 为空是平台范围。
	Project string
	Subject string
	// Target 匹配请求指向的对象，或写入的对象之一。
	Target string
	// Since 包含该时刻，Until 不包含。
	Since, Until time.Time
	// Before 只取 id 小于它的记录，用于翻页。
	Before int64
	Limit  int
}

// ListAudit 返回不超过 Limit 条记录；more 表示还有更早的记录。
func (s *Store) ListAudit(ctx context.Context, q AuditQuery) (records []AuditRecord, more bool, err error) {
	optional := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	err = s.db.Read(ctx, func(tx pgx.Tx, _ store.Revision) error {
		rows, err := tx.Query(ctx, `SELECT id, time, coalesce(project, ''), subject, groups, operation, target, decision,
			coalesce(granted_by, ''), coalesce(permission, ''), coalesce(status, 0), coalesce(revision, 0), changes
			FROM audit_records
			WHERE coalesce(project, '') = $1
				AND ($2 = '' OR subject = $2)
				AND ($3 = '' OR target = $3 OR $3 = ANY (touched))
				AND ($4::timestamptz IS NULL OR time >= $4)
				AND ($5::timestamptz IS NULL OR time < $5)
				AND ($6 = 0 OR id < $6)
			ORDER BY coalesce(project, ''), id DESC
			LIMIT $7`,
			q.Project, q.Subject, q.Target, optional(q.Since), optional(q.Until), q.Before, q.Limit+1)
		if err != nil {
			return err
		}
		records, err = pgx.CollectRows(rows, scanAuditRecord)
		return err
	})
	if len(records) > q.Limit {
		return records[:q.Limit], true, err
	}
	return records, false, err
}

func scanAuditRecord(row pgx.CollectableRow) (AuditRecord, error) {
	var r AuditRecord
	var decision, grantedBy string
	var changes []byte
	err := row.Scan(&r.ID, &r.Time, &r.Project, &r.Subject, &r.Groups, &r.Operation, &r.Target, &decision,
		&grantedBy, &r.Permission, &r.Status, &r.Revision, &changes)
	if err != nil {
		return r, err
	}
	r.Decision, r.GrantedBy = Decision(decision), Grant(grantedBy)
	if changes != nil {
		err = json.Unmarshal(changes, &r.Changes)
	}
	return r, err
}

// PruneAudit 删除早于 before 的审计记录，返回删除的条数。
func (s *Store) PruneAudit(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := s.db.Unversioned(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM audit_records WHERE time < $1`, before)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}
