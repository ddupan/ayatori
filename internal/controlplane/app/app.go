// Package app 组装控制面主进程（ADR-0029「进程模型」）：存储、变更 broker、HTTP API 与各收敛循环。
package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync"

	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/lb"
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
	Logger       *slog.Logger
}

type App struct {
	// Handler 是 HTTP API；Run 返回前其 watch 不会收到变更。
	Handler http.Handler
	db      *store.DB
	changes *broker.Broker
	loops   []*reconcile.Loop
}

// New 连接数据库并迁移 schema；Run 之前不处理任何变更。
func New(ctx context.Context, config Config) (*App, error) {
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	config.Broker.Logger = config.Logger
	config.Reconcile.Logger = config.Logger
	db, err := store.Open(ctx, config.DSN)
	if err != nil {
		return nil, err
	}
	resources := resource.New(db, config.Pool)
	changes := broker.New(db, config.Broker)
	handler, err := server.New(resources, changes, config.Logger)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &App{
		Handler: handler,
		db:      db,
		changes: changes,
		loops: []*reconcile.Loop{
			reconcile.New(resource.KindLoadBalancer, changes, lb.New(resources, config.LoadBalancer), config.Reconcile),
		},
	}, nil
}

// Run 运行 broker 与收敛循环，直到 ctx 结束。
func (a *App) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() { _ = a.changes.Run(ctx) })
	for _, loop := range a.loops {
		wg.Go(func() { _ = loop.Run(ctx) })
	}
	wg.Wait()
	return ctx.Err()
}

func (a *App) Close() { a.db.Close() }
