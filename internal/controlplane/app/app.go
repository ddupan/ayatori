// Package app 组装控制面主进程（ADR-0029「进程模型」）：存储、变更 broker、授权引擎与投射、HTTP API 与各收敛循环。
package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/lb"
	"go.ddupan.top/ayatori/internal/controlplane/loadbalancer"
	"go.ddupan.top/ayatori/internal/controlplane/projection"
	"go.ddupan.top/ayatori/internal/controlplane/reconcile"
	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/server"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
)

type Config struct {
	// DSN 是控制面自己的 PostgreSQL（不由 Ayatori 管理）。
	DSN string
	// Pool 是 LoadBalancer 的 VIP 地址池。
	Pool         address.Pool
	LoadBalancer lb.Options
	Broker       broker.Options
	Reconcile    reconcile.Options
	Projection   projection.Options
	// Authentication 是受信任的 token 签发方与环境的 audience。
	Authentication authn.Config
	// Admins 是始终拥有全部权限的主体（如 group:ayatori-admins），见 server.Options。
	Admins []string
	// HostAgents 决定哪个 agent 可以注册哪台 LB 主机，见 server.Options。
	HostAgents server.HostAgents
	// DiscoveryCA 是发现信息中公布的服务端证书 CA（PEM）；服务端证书由系统信任的 CA 签发时为空。
	DiscoveryCA []byte
	// AuditRetention 是审计记录的保留期，默认 400 天（同 GCP 的 Admin Activity 审计日志）。
	AuditRetention time.Duration
	Logger         *slog.Logger
}

const (
	defaultAuditRetention = 400 * 24 * time.Hour
	auditPruneInterval    = time.Hour
)

type App struct {
	// Handler 是 HTTP API；Run 返回前其 watch 不会收到变更。
	Handler   http.Handler
	db        *store.DB
	engine    *authz.Engine
	changes   *broker.Broker
	loops     []*reconcile.Loop
	projector *projection.Projector
	resources *resource.Store
	// authenticator 在 Run 中从本机 SPIRE agent 取得验证 JWT-SVID 的 bundle。
	authenticator *authn.Authenticator
	retention     time.Duration
	logger        *slog.Logger
}

// New 连接数据库并迁移 schema；Run 之前不处理任何变更。
func New(ctx context.Context, config Config) (*App, error) {
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	config.Broker.Logger = config.Logger
	config.Reconcile.Logger = config.Logger
	config.Projection.Logger = config.Logger
	if config.Authentication.Logger == nil {
		config.Authentication.Logger = config.Logger
	}
	authenticator, err := authn.New(config.Authentication)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, config.DSN)
	if err != nil {
		return nil, err
	}
	engine, err := authz.Open(ctx, config.DSN)
	if err != nil {
		db.Close()
		return nil, err
	}
	if config.AuditRetention == 0 {
		config.AuditRetention = defaultAuditRetention
	}
	resources := resource.New(db)
	loadBalancers := loadbalancer.New(db, config.Pool)
	a := &App{db: db, engine: engine, resources: resources, authenticator: authenticator, retention: config.AuditRetention,
		logger: config.Logger}
	a.changes = broker.New(db, config.Broker)
	if a.projector, err = projection.New(db, resources, engine, config.Projection); err != nil {
		a.Close()
		return nil, err
	}
	discovery := server.Discovery{ClientID: config.Authentication.Audience, CA: config.DiscoveryCA}
	if config.Authentication.Users != nil {
		discovery.Issuer = config.Authentication.Users.URL
	}
	if a.Handler, err = server.New(resources, loadBalancers, a.changes, server.Options{
		Authenticator: authenticator, Authorizer: engine, Projection: a.projector, Admins: config.Admins, HostAgents: config.HostAgents,
		Discovery: discovery, Logger: config.Logger,
	}); err != nil {
		a.Close()
		return nil, err
	}
	a.loops = []*reconcile.Loop{
		reconcile.New(loadbalancer.KindLoadBalancer, a.changes, lb.New(loadBalancers, config.LoadBalancer), config.Reconcile),
	}
	return a, nil
}

// Run 运行 broker、收敛循环、workload 的 bundle 获取与审计记录的清理，直到 ctx 结束。
func (a *App) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() { a.pruneAudit(ctx) })
	wg.Go(func() { _ = a.authenticator.Run(ctx) })
	wg.Go(func() { _ = a.changes.Run(ctx) })
	wg.Go(func() { _ = a.projector.Run(ctx) })
	for _, loop := range a.loops {
		wg.Go(func() { _ = loop.Run(ctx) })
	}
	wg.Wait()
	return ctx.Err()
}

// pruneAudit 启动时与此后每小时删除过了保留期的审计记录；失败时记录日志，下次重试。
func (a *App) pruneAudit(ctx context.Context) {
	ticker := time.NewTicker(auditPruneInterval)
	defer ticker.Stop()
	for {
		pruned, err := a.resources.PruneAudit(ctx, time.Now().Add(-a.retention))
		if err != nil && ctx.Err() == nil {
			a.logger.ErrorContext(ctx, "cannot prune audit records", "error", err)
		} else if pruned > 0 {
			a.logger.InfoContext(ctx, "pruned audit records", "count", pruned, "retention", a.retention)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) Close() {
	a.engine.Close()
	a.db.Close()
}
