package sdk

import (
	"context"
	"iter"
	"math/rand/v2"
	"time"

	"go.ddupan.top/ayatori/api/controlplane"
)

// EventType 是 Follow 给出的变化。
type EventType string

const (
	// Replaced：list 的结果，Objects 是集合的全部对象。第一次与每次重新 list 时给出，此前收到的对象以它为准。
	Replaced EventType = "REPLACED"
	// Added、Modified、Deleted：watch 的事件，Object 是对象（删除时是删除前的最后状态）。事件是幂等的，
	// 重连后可能再次收到已经收到的状态。
	Added    EventType = "ADDED"
	Modified EventType = "MODIFIED"
	Deleted  EventType = "DELETED"
	// Purged：LoadBalancer 主机开始删除，集合清空且之后不再有分配。只出现在 FollowLoadBalancerHostAssignments 中，
	// 在 list 时代替 Replaced。
	Purged EventType = "PURGE"
)

// Event 是被跟随集合的一个变化。
type Event[T any] struct {
	Type    EventType
	Object  T
	Objects []T
}

const (
	// followBackoff、followMaxBackoff、followResetAfter 与 client-go 的 reflector 相同：失败后等待
	// [d, 2d)，d 从 800ms 起翻倍，不超过 30s；两分钟内没有失败时 d 回到 800ms。
	followBackoff    = 800 * time.Millisecond
	followMaxBackoff = 30 * time.Second
	followResetAfter = 2 * time.Minute
	listTimeout      = 30 * time.Second
)

// FollowLoadBalancers 跟随项目中的 LoadBalancer，见 follow。
func (c *Client) FollowLoadBalancers(ctx context.Context, project string) iter.Seq2[Event[controlplane.LoadBalancer],
	error] {
	name := controlplane.Name(project)
	return follow(ctx, collection[controlplane.LoadBalancer]{
		list: func(ctx context.Context) (Event[controlplane.LoadBalancer], string, error) {
			list, err := c.ListLoadBalancers(ctx, controlplane.ListLoadBalancersParams{Project: name})
			if err != nil {
				return Event[controlplane.LoadBalancer]{}, "", err
			}
			return Event[controlplane.LoadBalancer]{Type: Replaced, Objects: list.Items}, list.Revision, nil
		},
		watch: func(ctx context.Context, revision string) (stream[controlplane.LoadBalancer], error) {
			s, err := c.WatchLoadBalancers(ctx, controlplane.WatchLoadBalancersParams{Project: name,
				Revision: controlplane.NewOptString(revision)})
			if err != nil {
				return stream[controlplane.LoadBalancer]{}, err
			}
			return stream[controlplane.LoadBalancer]{close: s.Close, next: func(ctx context.Context) (
				Event[controlplane.LoadBalancer], string, error) {
				e, err := s.Next(ctx)
				return Event[controlplane.LoadBalancer]{Type: EventType(e.Event), Object: e.Data}, e.ID, err
			}}, nil
		},
	})
}

// FollowLoadBalancerHostAssignments 跟随 LoadBalancer 主机的分配，见 follow。主机开始删除时给出 Purged。
func (c *Client) FollowLoadBalancerHostAssignments(ctx context.Context, host string) iter.Seq2[
	Event[controlplane.Assignment], error] {
	name := controlplane.Name(host)
	return follow(ctx, collection[controlplane.Assignment]{
		list: func(ctx context.Context) (Event[controlplane.Assignment], string, error) {
			list, err := c.ListLoadBalancerHostAssignments(ctx, controlplane.ListLoadBalancerHostAssignmentsParams{Name: name})
			if err != nil {
				return Event[controlplane.Assignment]{}, "", err
			}
			if list.Purge {
				return Event[controlplane.Assignment]{Type: Purged}, list.Revision, nil
			}
			return Event[controlplane.Assignment]{Type: Replaced, Objects: list.Items}, list.Revision, nil
		},
		watch: func(ctx context.Context, revision string) (stream[controlplane.Assignment], error) {
			s, err := c.WatchLoadBalancerHostAssignments(ctx, controlplane.WatchLoadBalancerHostAssignmentsParams{
				Name: name, Revision: controlplane.NewOptString(revision)})
			if err != nil {
				return stream[controlplane.Assignment]{}, err
			}
			return stream[controlplane.Assignment]{close: s.Close, next: func(ctx context.Context) (
				Event[controlplane.Assignment], string, error) {
				e, err := s.Next(ctx)
				if e.IsPurgeEvent() {
					return Event[controlplane.Assignment]{Type: Purged}, e.PurgeEvent.ID, err
				}
				a := e.AssignmentEvent
				return Event[controlplane.Assignment]{Type: EventType(a.Event), Object: a.Data}, a.ID, err
			}}, nil
		},
	})
}

type collection[T any] struct {
	// list 返回 Replaced（或 Purged）事件与它的 revision。
	list  func(ctx context.Context) (Event[T], string, error)
	watch func(ctx context.Context, revision string) (stream[T], error)
}

type stream[T any] struct {
	// next 返回下一个事件与它的 id；同一 revision 的事件只有最后一个带 id。
	next  func(ctx context.Context) (Event[T], string, error)
	close func() error
}

// follow 以 reflector 的方式跟随集合：list 后给出 Replaced，从 list 的 revision watch 并给出事件。watch 中断后从
// 最后收到的 revision 继续；起点已不在保留范围内（410）时重新 list。每次失败给出错误后退避重试，直到 ctx 结束或
// 调用方结束遍历；ctx 结束时直接返回，不给出错误。
func follow[T any](ctx context.Context, c collection[T]) iter.Seq2[Event[T], error] {
	return func(yield func(Event[T], error) bool) {
		var b backoff
		// failed 给出错误并退避；返回 false 时结束。
		failed := func(err error) bool {
			if ctx.Err() != nil || !yield(Event[T]{}, err) {
				return false
			}
			return b.wait(ctx)
		}
		revision := ""
		for {
			if revision == "" {
				listCtx, cancel := context.WithTimeout(ctx, listTimeout)
				event, listed, err := c.list(listCtx)
				cancel()
				if err != nil {
					if !failed(err) {
						return
					}
					continue
				}
				if !yield(event, nil) {
					return
				}
				revision = listed
			}
			var stop bool
			var err error
			revision, stop, err = watch(ctx, c, revision, yield)
			if stop {
				return
			}
			if IsGone(err) {
				revision = ""
			}
			if !failed(err) {
				return
			}
		}
	}
}

// watch 从 revision 之后给出事件直到流中断，返回最后收到的 revision；stop 表示调用方结束了遍历。
func watch[T any](ctx context.Context, c collection[T], revision string, yield func(Event[T], error) bool) (
	last string, stop bool, err error) {
	s, err := c.watch(ctx, revision)
	if err != nil {
		return revision, false, err
	}
	defer func() { _ = s.close() }()
	for {
		event, id, err := s.next(ctx)
		if err != nil {
			return revision, false, err
		}
		if id != "" {
			revision = id
		}
		if !yield(event, nil) {
			return revision, true, nil
		}
	}
}

type backoff struct {
	next time.Duration
	last time.Time
}

// wait 等待退避时间；ctx 结束时返回 false。
func (b *backoff) wait(ctx context.Context) bool {
	if b.next == 0 || time.Since(b.last) > followResetAfter {
		b.next = followBackoff
	}
	delay := min(b.next+rand.N(b.next), followMaxBackoff) //nolint:gosec // 退避抖动不需要密码学随机数
	b.next = min(2*b.next, followMaxBackoff)
	b.last = time.Now()
	return sleep(ctx, delay)
}
