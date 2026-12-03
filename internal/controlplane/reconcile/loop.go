// Package reconcile 是主进程中的收敛循环（ADR-0029「收敛」）：level-triggered，沿用 Kubernetes
// controller 的模式。启动时全量 list 入队，之后从 list 的 revision 订阅变更，并周期 resync；队列只在
// 内存中，按 key 去重、退避，丢失由下一次 list 补齐。
package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"

	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// Reconciler 让一类对象收敛。Keys 与变更记录中的 Key 同形。
type Reconciler interface {
	// Keys 返回全部对象的 key 与读取时的 revision。
	Keys(ctx context.Context) ([]string, store.Revision, error)
	// Reconcile 观察并推进一个对象；对象不存在时应返回 nil。requeueAfter 大于零时到期再处理一次。
	Reconcile(ctx context.Context, key string) (requeueAfter time.Duration, err error)
}

type Options struct {
	// Resync 是全量重新入队的间隔，默认 10 分钟。后端漂移没有事件，靠它与 requeueAfter 发现。
	Resync time.Duration
	// Workers 默认 2。
	Workers int
	Logger  *slog.Logger
}

type Loop struct {
	kind       string
	changes    *broker.Broker
	reconciler Reconciler
	options    Options
	queue      workqueue.TypedRateLimitingInterface[string]
}

func New(kind string, changes *broker.Broker, reconciler Reconciler, options Options) *Loop {
	if options.Resync <= 0 {
		options.Resync = 10 * time.Minute
	}
	if options.Workers <= 0 {
		options.Workers = 2
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	options.Logger = options.Logger.With("kind", kind)
	return &Loop{
		kind: kind, changes: changes, reconciler: reconciler, options: options,
		queue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
	}
}

// Run 处理到 ctx 结束；正在处理的 key 完成后返回。
func (l *Loop) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for range l.options.Workers {
		wg.Go(func() {
			for l.next(ctx) {
			}
		})
	}
	l.feed(ctx)
	l.queue.ShutDown()
	wg.Wait()
	return ctx.Err()
}

// feed 先 list 再从同一 revision 订阅；订阅结束（跟不上或起点过期）就重新 list。
func (l *Loop) feed(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := l.follow(ctx)
		if ctx.Err() != nil {
			return
		}
		l.options.Logger.Warn("reconcile loop lost its change subscription; listing again", "error", err)
		if !errors.Is(err, broker.ErrFellBehind) && !errors.Is(err, broker.ErrRevisionTooOld) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 30*time.Second)
		}
	}
}

func (l *Loop) follow(ctx context.Context) error {
	revision, err := l.enqueueAll(ctx)
	if err != nil {
		return err
	}
	sub, err := l.changes.Subscribe(ctx, l.kind, revision)
	if err != nil {
		return err
	}
	defer sub.Close()

	events := make(chan store.Event)
	errs := make(chan error, 1)
	go func() {
		for {
			event, err := sub.Next(ctx)
			if err != nil {
				errs <- err
				return
			}
			select {
			case events <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	resync := time.NewTicker(l.options.Resync)
	defer resync.Stop()
	for {
		select {
		case event := <-events:
			l.queue.Add(event.Key)
		case err := <-errs:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-resync.C:
			if _, err := l.enqueueAll(ctx); err != nil {
				l.options.Logger.Error("resync failed", "error", err)
			}
		}
	}
}

func (l *Loop) enqueueAll(ctx context.Context) (store.Revision, error) {
	keys, revision, err := l.reconciler.Keys(ctx)
	if err != nil {
		return 0, err
	}
	for _, key := range keys {
		l.queue.Add(key)
	}
	return revision, nil
}

func (l *Loop) next(ctx context.Context) bool {
	key, shutdown := l.queue.Get()
	if shutdown {
		return false
	}
	defer l.queue.Done(key)
	requeueAfter, err := l.reconciler.Reconcile(ctx, key)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			l.options.Logger.Error("reconcile failed", "key", key, "error", err)
			l.queue.AddRateLimited(key)
		}
	case requeueAfter > 0:
		l.queue.Forget(key)
		l.queue.AddAfter(key, requeueAfter)
	default:
		l.queue.Forget(key)
	}
	return true
}
