package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/go-faster/jx"
	"github.com/ogen-go/ogen/middleware"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
)

// newAudit 是请求在审计中的身份与意图。记录属于请求对象所在的范围：项目本身在平台中，项目里的对象在项目中。
// target 是范围内的路径；创建时请求体中的名称补在集合之后。written 是写入成功时的 HTTP 状态码，读取为 0。
func newAudit(req middleware.Request, p authz.Principal, written int) *resource.Audit {
	path := strings.TrimPrefix(req.Raw.URL.Path, "/v1/")
	// 自定义方法（如 loadbalancers:watch）作用于集合；名称不含 ':'。
	path, _, _ = strings.Cut(path, ":")
	a := &resource.Audit{Subject: p.APISubject(), Groups: p.Groups, Operation: req.OperationID, Target: path, Status: written}
	if target, ok := strings.CutPrefix(path, "platform/"); ok {
		a.Target = target
	} else if inProject, ok := strings.CutPrefix(path, "projects/"); ok {
		if project, target, ok := strings.Cut(inProject, "/"); ok {
			a.Project, a.Target = project, target
		}
	}
	if named, ok := req.Body.(interface{ GetName() api.Name }); ok {
		a.Target += "/" + string(named.GetName())
	}
	return a
}

const (
	defaultPageSize = 100
	maxPageSize     = 1000
)

var errBadPageToken = errors.New("pageToken is not one returned by this API")

func (h *handler) ListPlatformAuditRecords(ctx context.Context, params api.ListPlatformAuditRecordsParams) (*api.AuditRecordList, error) {
	return h.auditLog(ctx, "", params)
}

func (h *handler) ListProjectAuditRecords(ctx context.Context, params api.ListProjectAuditRecordsParams) (*api.AuditRecordList, error) {
	return h.auditLog(ctx, string(params.Project), api.ListPlatformAuditRecordsParams{Subject: params.Subject,
		Target: params.Target, Since: params.Since, Until: params.Until, PageSize: params.PageSize, PageToken: params.PageToken})
}

// auditLog 不检查项目是否存在：项目删除后它的审计记录仍可读取。
func (h *handler) auditLog(ctx context.Context, project string, params api.ListPlatformAuditRecordsParams) (*api.AuditRecordList, error) {
	q := resource.AuditQuery{Project: project, Subject: params.Subject.Value, Target: params.Target.Value,
		Since: params.Since.Value, Until: params.Until.Value, Limit: min(params.PageSize.Or(defaultPageSize), maxPageSize)}
	if params.PageToken.Set {
		before, err := parsePageToken(params.PageToken.Value)
		if err != nil {
			return nil, err
		}
		q.Before = before
	}
	records, more, err := h.resources.ListAudit(ctx, q)
	if err != nil {
		return nil, err
	}
	out := &api.AuditRecordList{Items: make([]api.AuditRecord, 0, len(records))}
	for _, r := range records {
		item, err := toAuditRecord(r)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, item)
	}
	if more {
		out.NextPageToken = api.NewOptString(pageToken(records[len(records)-1].ID))
	}
	return out, nil
}

func pageToken(before int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(before, 10)))
}

func parsePageToken(token string) (int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, errBadPageToken
	}
	before, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || before <= 0 {
		return 0, errBadPageToken
	}
	return before, nil
}

func toAuditRecord(r resource.AuditRecord) (api.AuditRecord, error) {
	out := api.AuditRecord{ID: strconv.FormatInt(r.ID, 10), Time: r.Time, Subject: r.Subject, Groups: r.Groups,
		Operation: r.Operation, Target: r.Target, Decision: api.AuditRecordDecision(r.Decision)}
	if r.GrantedBy != "" {
		out.GrantedBy = api.NewOptAuditRecordGrantedBy(api.AuditRecordGrantedBy(r.GrantedBy))
	}
	if r.Permission != "" {
		out.Permission = api.NewOptString(r.Permission)
	}
	if r.Status != 0 {
		out.Status = api.NewOptInt(r.Status)
	}
	if r.Revision != 0 {
		out.Revision = api.NewOptString(formatRevision(r.Revision))
	}
	for _, c := range r.Changes {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(c.Object, &fields); err != nil {
			return out, err
		}
		object := make(api.AuditChangeObject, len(fields))
		for k, v := range fields {
			object[k] = jx.Raw(v)
		}
		out.Changes = append(out.Changes, api.AuditChange{Kind: c.Kind, Type: api.AuditChangeType(c.Type), Object: object})
	}
	return out, nil
}
