// Package broker 是控制面的变更分发点（ADR-0029「变更 broker 与 watch」）：从 store 按提交顺序读取
// 变更，保存在内存窗口中，分发给订阅方。先例是 kube-apiserver 的 watch cache。
//
// 契约：订阅方从某个 revision 开始，收到其后所订阅各类对象的全部变更，单对象有序，同一事务的变更按记录
// 顺序；revision 早于窗口时返回 ErrRevisionTooOld，积压超过上限时以 ErrFellBehind 结束，两者都
// 意味着订阅方应重新 list。
package broker

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/store"
)

var (
	ErrRevisionTooOld = errors.New("revision is older than the retained changes; list again")
	ErrFellBehind     = errors.New("subscriber fell behind; list again")
)

type Options struct {
	// Window 是内存中保留的最近变更数，默认 4096。
	Window int
	// Pending 是单个订阅方允许积压的变更数，默认 1024。
	Pending int
	// PollInterval 是没有收到通知时重新读取的间隔，默认 1s。通知只用来提前唤醒。
	PollInterval time.Duration
	Logger       *slog.Logger
}

type Broker struct {
	db      *store.DB
	options Options

	mu    sync.Mutex
	ready chan struct{}
	// window 恰好包含 (start, head] 之间的全部变更。
	window []store.Event
	start  store.Revision
	head   store.Revision
	subs   map[*Subscription]struct{}
}

func New(db *store.DB, options Options) *Broker {
	if options.Window <= 0 {
		options.Window = 4096
	}
	if options.Pending <= 0 {
		options.Pending = 1024
	}
	if options.PollInterval <= 0 {
		options.PollInterval = time.Second
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	return &Broker{db: db, options: options, ready: make(chan struct{}), subs: map[*Subscription]struct{}{}}
}

// Run 持续读取新变更，直到 ctx 结束。数据库不可用时按退避重试，已有订阅保持不变。
func (b *Broker) Run(ctx context.Context) error {
	defer func() { b.closeAll(ctx.Err()) }()
	backoff := b.options.PollInterval
	for ctx.Err() == nil {
		err := b.follow(ctx)
		if ctx.Err() != nil {
			break
		}
		b.options.Logger.Error("change broker lost the store; retrying", "error", err, "retryIn", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
	return ctx.Err()
}

func (b *Broker) follow(ctx context.Context) error {
	listener, err := b.db.Listen(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close(context.WithoutCancel(ctx)) }()
	for {
		if err := b.poll(ctx); err != nil {
			return err
		}
		waitCtx, cancel := context.WithTimeout(ctx, b.options.PollInterval)
		err := listener.Wait(waitCtx)
		timedOut := waitCtx.Err() != nil
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !timedOut {
			return err
		}
	}
}

func (b *Broker) poll(ctx context.Context) error {
	b.mu.Lock()
	head := b.head
	initialized := b.initialized()
	b.mu.Unlock()

	log, err := b.db.ChangesAfter(ctx, head)
	if err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !initialized || log.Compacted > head {
		// 首次加载，或落后到已被压缩的位置：窗口从数据库现存的变更重建，旧订阅无法续上。
		if initialized {
			b.options.Logger.Warn("change broker fell behind compaction; subscribers must list again",
				"head", head, "compacted", log.Compacted)
			for sub := range b.subs {
				sub.fail(ErrRevisionTooOld)
				delete(b.subs, sub)
			}
		}
		b.window = log.Events
		b.start = log.Compacted
		b.head = log.Current
		b.trim()
		if !initialized {
			close(b.ready)
		}
		return nil
	}
	for _, event := range log.Events {
		for sub := range b.subs {
			sub.offer(event)
		}
	}
	b.window = append(b.window, log.Events...)
	b.head = log.Current
	b.trim()
	return nil
}

func (b *Broker) initialized() bool {
	select {
	case <-b.ready:
		return true
	default:
		return false
	}
}

// trim 把窗口裁到上限以内，按整个 revision 丢弃，保证窗口中的 revision 都是完整的。
func (b *Broker) trim() {
	drop := 0
	for len(b.window)-drop > b.options.Window {
		revision := b.window[drop].Revision
		for drop < len(b.window) && b.window[drop].Revision == revision {
			drop++
		}
		b.start = revision
	}
	b.window = b.window[drop:]
}

// Subscribe 从 from 之后开始订阅 kinds 的变更，各类变更按提交顺序交错送达。from 可以晚于 broker 已读到的
// 位置（例如刚从数据库 list 得到），broker 读到后照常送达。
func (b *Broker) Subscribe(ctx context.Context, from store.Revision, kinds ...string) (*Subscription, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.ready:
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if from < b.start {
		return nil, ErrRevisionTooOld
	}
	sub := &Subscription{broker: b, kinds: kinds, after: from, wake: make(chan struct{}, 1)}
	for _, event := range b.window {
		if sub.wants(event) {
			sub.pending = append(sub.pending, event)
		}
	}
	// 回放的窗口不计入积压上限：上限只约束订阅之后跟不上的部分。
	sub.limit = len(sub.pending) + b.options.Pending
	b.subs[sub] = struct{}{}
	return sub, nil
}

func (b *Broker) closeAll(err error) {
	if err == nil {
		err = context.Canceled
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		sub.fail(err)
	}
}

func (b *Broker) remove(sub *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.subs, sub)
}

// Subscription 是一个订阅。Next 按顺序取出变更；订阅结束后返回结束原因。
type Subscription struct {
	broker *Broker
	kinds  []string
	after  store.Revision
	limit  int

	mu      sync.Mutex
	pending []store.Event
	err     error
	wake    chan struct{}
}

func (s *Subscription) Next(ctx context.Context) (store.Event, error) {
	for {
		s.mu.Lock()
		if s.err != nil {
			err := s.err
			s.mu.Unlock()
			return store.Event{}, err
		}
		if len(s.pending) > 0 {
			event := s.pending[0]
			s.pending = s.pending[1:]
			s.mu.Unlock()
			return event, nil
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return store.Event{}, ctx.Err()
		case <-s.wake:
		}
	}
}

func (s *Subscription) Close() {
	s.broker.remove(s)
	s.fail(context.Canceled)
}

// offer 由 broker 在持有 broker.mu 时调用。
func (s *Subscription) offer(event store.Event) {
	if !s.wants(event) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return
	}
	if len(s.pending) >= s.limit {
		s.pending = nil
		s.err = ErrFellBehind
	} else {
		s.pending = append(s.pending, event)
	}
	s.signal()
}

func (s *Subscription) wants(event store.Event) bool {
	return slices.Contains(s.kinds, event.Kind) && event.Revision > s.after
}

func (s *Subscription) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.pending = nil
		s.err = err
	}
	s.signal()
}

func (s *Subscription) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
