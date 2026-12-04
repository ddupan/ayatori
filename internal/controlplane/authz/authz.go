// Package authz 是 ADR-0029 的授权引擎：嵌入 OpenFGA 求值。绑定由 Ayatori 记录并投射为 tuples；
// 对象的结构关系（属于哪个项目）在检查时作为 contextual tuples 传入，组成员关系来自 token，同样按次传入。
package authz

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	openfgav1 "github.com/openfga/api/proto/openfga/v1"
	"github.com/openfga/language/pkg/go/transformer"
	"github.com/openfga/openfga/assets"
	"github.com/openfga/openfga/pkg/logger"
	"github.com/openfga/openfga/pkg/server"
	serverconfig "github.com/openfga/openfga/pkg/server/config"
	"github.com/openfga/openfga/pkg/storage/postgres"
	"github.com/openfga/openfga/pkg/storage/sqlcommon"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

//go:embed model.fga
var modelDSL string

// schema 隔离 OpenFGA 的表与 goose 版本表，避免与控制面自己的迁移共用 public.goose_db_version。
const schema = "openfga"

const (
	storeName = "ayatori"
	// batchSize 是 OpenFGA BatchCheck 与 Write 的默认单次上限（50 与 100），取较小者。
	batchSize = 50
	// readPageSize 是 Read 的单页上限。
	readPageSize = 100
	// ignore 让 Write 忽略重复写入与删除不存在的 tuple。
	ignore = "ignore"
)

type Tuple struct {
	User     string
	Relation string
	Object   string
}

// Principal 是已认证的调用者。Groups 来自 OIDC token，检查时作为 contextual tuples 传入，不投射。
type Principal struct {
	Subject string
	Groups  []string
}

// APISubject 是主体在 API 上的写法：user:<sub> 或 SPIFFE ID。
func (p Principal) APISubject() string {
	if w, ok := strings.CutPrefix(p.Subject, "workload:"); ok {
		return "spiffe://" + w
	}
	return p.Subject
}

func User(sub string, groups ...string) Principal {
	return Principal{Subject: "user:" + sub, Groups: groups}
}

// Workload 把 SPIFFE ID 映射为 workload:<trust domain><path>；OpenFGA 的对象 id 不允许含 ':'。
func Workload(id string) (Principal, error) {
	parsed, err := spiffeid.FromString(id)
	if err != nil {
		return Principal{}, err
	}
	return Principal{Subject: "workload:" + parsed.TrustDomain().Name() + parsed.Path()}, nil
}

type Engine struct {
	server *server.Server
	close  func()
	store  string
	model  string
}

// ErrIncomplete 表示列表结果可能被截断：调用方必须按失败处理，不能当作完整结果。OpenFGA 在达到结果上限
// （默认 1000）或截止时间（默认 3s）时静默返回截断的结果。API 只在项目内列出对象，有项目级权限的调用方
// 不经过 ListObjects，因此只有凭对象级绑定看到上千个对象的主体会遇到它。
var ErrIncomplete = errors.New("authz: list result may be truncated")

// Open 在 dsn 指向的数据库中准备 openfga schema、执行 OpenFGA 的迁移、确保 store 存在并写入当前模型。
func Open(ctx context.Context, dsn string) (*Engine, error) {
	uri, err := inSchema(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, uri); err != nil {
		return nil, fmt.Errorf("openfga migrations: %w", err)
	}
	datastore, err := postgres.New(uri, sqlcommon.NewConfig(sqlcommon.WithLogger(logger.NewNoopLogger())))
	if err != nil {
		return nil, err
	}
	srv, err := server.NewServerWithOpts(server.WithDatastore(datastore), server.WithLogger(logger.NewNoopLogger()))
	if err != nil {
		datastore.Close()
		return nil, err
	}
	engine := &Engine{server: srv, close: func() { srv.Close(); datastore.Close() }}
	if err := engine.prepare(ctx); err != nil {
		engine.Close()
		return nil, err
	}
	return engine, nil
}

// migrate 用 goose provider 执行 OpenFGA 随版本发布的 PostgreSQL 迁移。不用 OpenFGA 的 migrate 包：
// 它同时链接 MySQL 与 SQLite 驱动。
func migrate(ctx context.Context, uri string) error {
	files, err := fs.Sub(assets.EmbedMigrations, assets.PostgresMigrationDir)
	if err != nil {
		return err
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files, goose.WithSessionLocker(locker))
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)
	return err
}

func inSchema(ctx context.Context, dsn string) (string, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+schema); err != nil {
		return "", err
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (e *Engine) prepare(ctx context.Context) error {
	stores, err := e.server.ListStores(ctx, &openfgav1.ListStoresRequest{Name: storeName})
	if err != nil {
		return err
	}
	if len(stores.GetStores()) > 0 {
		e.store = stores.GetStores()[0].GetId()
	} else {
		created, err := e.server.CreateStore(ctx, &openfgav1.CreateStoreRequest{Name: storeName})
		if err != nil {
			return err
		}
		e.store = created.GetId()
	}
	model, err := transformer.TransformDSLToProto(modelDSL)
	if err != nil {
		return err
	}
	written, err := e.server.WriteAuthorizationModel(ctx, &openfgav1.WriteAuthorizationModelRequest{
		StoreId: e.store, TypeDefinitions: model.GetTypeDefinitions(), SchemaVersion: model.GetSchemaVersion(),
	})
	if err != nil {
		return err
	}
	e.model = written.GetAuthorizationModelId()
	return nil
}

func (e *Engine) Close() { e.close() }

// Write 写入与删除 tuples，按 OpenFGA 的单次上限分批；各批之间不是原子的。
// Write 写入与删除 tuples。幂等：已存在的写入与不存在的删除被忽略，重放同一批变更不会失败。
func (e *Engine) Write(ctx context.Context, writes, deletes []Tuple) error {
	for len(writes) > 0 || len(deletes) > 0 {
		req := &openfgav1.WriteRequest{StoreId: e.store, AuthorizationModelId: e.model}
		if n := min(len(writes), batchSize); n > 0 {
			req.Writes = &openfgav1.WriteRequestWrites{TupleKeys: keys(writes[:n]), OnDuplicate: ignore}
			writes = writes[n:]
		}
		if n := min(len(deletes), batchSize); n > 0 {
			req.Deletes = &openfgav1.WriteRequestDeletes{TupleKeys: deleteKeys(deletes[:n]), OnMissing: ignore}
			deletes = deletes[n:]
		}
		if _, err := e.server.Write(ctx, req); err != nil {
			return err
		}
	}
	return nil
}

// Tuples 读取已存储的全部 tuples，供投射与期望状态比对。
func (e *Engine) Tuples(ctx context.Context) ([]Tuple, error) {
	var out []Tuple
	req := &openfgav1.ReadRequest{StoreId: e.store, PageSize: wrapperspb.Int32(readPageSize)}
	for {
		resp, err := e.server.Read(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, t := range resp.GetTuples() {
			k := t.GetKey()
			out = append(out, Tuple{User: k.GetUser(), Relation: k.GetRelation(), Object: k.GetObject()})
		}
		if resp.GetContinuationToken() == "" {
			return out, nil
		}
		req.ContinuationToken = resp.GetContinuationToken()
	}
}

func (e *Engine) Check(ctx context.Context, p Principal, relation, object string, structure []Tuple) (bool, error) {
	resp, err := e.server.Check(ctx, &openfgav1.CheckRequest{
		StoreId: e.store, AuthorizationModelId: e.model,
		TupleKey:         &openfgav1.CheckRequestTupleKey{User: p.Subject, Relation: relation, Object: object},
		ContextualTuples: &openfgav1.ContextualTupleKeys{TupleKeys: keys(p.contextual(structure))},
	})
	if err != nil {
		return false, err
	}
	return resp.GetAllowed(), nil
}

// Object 是待过滤的对象及其结构关系。
type Object struct {
	ID        string
	Structure []Tuple
}

// Filter 用 BatchCheck 逐对象检查，返回允许的对象 id，保持输入顺序。任一检查出错即整体失败（fail closed）。
func (e *Engine) Filter(ctx context.Context, p Principal, relation string, objects []Object) ([]string, error) {
	var allowed []string
	for start := 0; start < len(objects); start += batchSize {
		chunk := objects[start:min(start+batchSize, len(objects))]
		req := &openfgav1.BatchCheckRequest{StoreId: e.store, AuthorizationModelId: e.model}
		for i, object := range chunk {
			req.Checks = append(req.Checks, &openfgav1.BatchCheckItem{
				TupleKey:         &openfgav1.CheckRequestTupleKey{User: p.Subject, Relation: relation, Object: object.ID},
				ContextualTuples: &openfgav1.ContextualTupleKeys{TupleKeys: keys(p.contextual(object.Structure))},
				CorrelationId:    fmt.Sprint(i),
			})
		}
		resp, err := e.server.BatchCheck(ctx, req)
		if err != nil {
			return nil, err
		}
		for i, object := range chunk {
			result, ok := resp.GetResult()[fmt.Sprint(i)]
			if !ok {
				return nil, fmt.Errorf("batch check: no result for %s", object.ID)
			}
			if result.GetError() != nil {
				return nil, fmt.Errorf("batch check %s: %s", object.ID, result.GetError().GetMessage())
			}
			if result.GetAllowed() {
				allowed = append(allowed, object.ID)
			}
		}
	}
	return allowed, nil
}

// ListObjects 只读取已投射的结构关系，尚未投射的新对象不在结果中。可能被截断时返回 ErrIncomplete。
func (e *Engine) ListObjects(ctx context.Context, p Principal, typ, relation string) ([]string, error) {
	began := time.Now()
	resp, err := e.server.ListObjects(ctx, &openfgav1.ListObjectsRequest{
		StoreId: e.store, AuthorizationModelId: e.model, Type: typ, Relation: relation, User: p.Subject,
		ContextualTuples: &openfgav1.ContextualTupleKeys{TupleKeys: keys(p.contextual(nil))},
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetObjects()) >= serverconfig.DefaultListObjectsMaxResults || time.Since(began) >= serverconfig.DefaultListObjectsDeadline {
		return nil, ErrIncomplete
	}
	return resp.GetObjects(), nil
}

// ListUsers 返回对 object 有 relation 的主体，组以 group:<name>#member 表示。
func (e *Engine) ListUsers(ctx context.Context, object, relation string) ([]string, error) {
	typ, id, ok := strings.Cut(object, ":")
	if !ok {
		return nil, errors.New("object must be type:id")
	}
	var users []string
	// 每次请求只接受一个类型过滤。
	for _, filter := range []*openfgav1.UserTypeFilter{{Type: "user"}, {Type: "workload"}, {Type: "group", Relation: "member"}} {
		began := time.Now()
		resp, err := e.server.ListUsers(ctx, &openfgav1.ListUsersRequest{
			StoreId: e.store, AuthorizationModelId: e.model, Object: &openfgav1.Object{Type: typ, Id: id}, Relation: relation,
			UserFilters: []*openfgav1.UserTypeFilter{filter},
		})
		if err != nil {
			return nil, err
		}
		if len(resp.GetUsers()) >= serverconfig.DefaultListUsersMaxResults || time.Since(began) >= serverconfig.DefaultListUsersDeadline {
			return nil, ErrIncomplete
		}
		for _, u := range resp.GetUsers() {
			switch {
			case u.GetObject() != nil:
				users = append(users, u.GetObject().GetType()+":"+u.GetObject().GetId())
			case u.GetUserset() != nil:
				s := u.GetUserset()
				users = append(users, s.GetType()+":"+s.GetId()+"#"+s.GetRelation())
			}
		}
	}
	return users, nil
}

func (p Principal) contextual(structure []Tuple) []Tuple {
	tuples := make([]Tuple, 0, len(p.Groups)+len(structure))
	for _, g := range p.Groups {
		tuples = append(tuples, Tuple{User: p.Subject, Relation: "member", Object: "group:" + g})
	}
	return append(tuples, structure...)
}

func keys(tuples []Tuple) []*openfgav1.TupleKey {
	out := make([]*openfgav1.TupleKey, len(tuples))
	for i, t := range tuples {
		out[i] = &openfgav1.TupleKey{User: t.User, Relation: t.Relation, Object: t.Object}
	}
	return out
}

func deleteKeys(tuples []Tuple) []*openfgav1.TupleKeyWithoutCondition {
	out := make([]*openfgav1.TupleKeyWithoutCondition, len(tuples))
	for i, t := range tuples {
		out[i] = &openfgav1.TupleKeyWithoutCondition{User: t.User, Relation: t.Relation, Object: t.Object}
	}
	return out
}
