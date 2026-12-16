package sdk

import (
	"context"
	"math/rand/v2"
	"net/http"
	"time"

	"go.ddupan.top/ayatori/api/controlplane"
)

const (
	// pollInterval、maxPollInterval：WaitFor 第 n 次读取后等待 [d/2, d)，d 从 pollInterval 起翻倍，不超过 maxPollInterval。
	pollInterval    = 250 * time.Millisecond
	maxPollInterval = 5 * time.Second
	// conflictAttempts、conflictDelay 与 client-go 的 retry.DefaultRetry 相同：最多 5 次，间隔约 10ms。
	conflictAttempts = 5
	conflictDelay    = 10 * time.Millisecond
)

// WaitFor 反复调用 get，直到 done 对读到的对象为真，返回该对象。get 出错时立即返回错误；ctx 结束时返回最后读到的
// 对象与 ctx 的错误。等多久由 ctx 决定。
func WaitFor[T any](ctx context.Context, get func(context.Context) (T, error), done func(T) bool) (T, error) {
	delay := pollInterval
	var last T
	for {
		v, err := get(ctx)
		if ctx.Err() != nil {
			return last, ctx.Err()
		}
		if err != nil {
			return v, err
		}
		if done(v) {
			return v, nil
		}
		last = v
		if !sleep(ctx, delay/2+rand.N(delay/2)) { //nolint:gosec // 轮询抖动不需要密码学随机数
			return last, ctx.Err()
		}
		delay = min(2*delay, maxPollInterval)
	}
}

// WaitForDeleted 等到 get 返回 404：删除是异步的（202），对象在后端清理完成后才消失。
func WaitForDeleted[T any](ctx context.Context, get func(context.Context) (T, error)) error {
	_, err := WaitFor(ctx, func(ctx context.Context) (bool, error) {
		_, err := get(ctx)
		if IsNotFound(err) {
			return true, nil
		}
		return false, err
	}, func(gone bool) bool { return gone })
	return err
}

// WaitForActive 等到角色绑定生效（Active）：授权是最终一致的，创建后它授予的权限可能还没有生效。
func WaitForActive(ctx context.Context, get func(context.Context) (*controlplane.RoleBinding, error)) (
	*controlplane.RoleBinding, error) {
	return WaitFor(ctx, get, func(b *controlplane.RoleBinding) bool {
		return b.State == controlplane.RoleBindingStateActive
	})
}

// RetryOnConflict 执行读-改-写的 update；写入时 If-Match 给出的 revision 已不是最新（412）时重新执行，最多 5 次，
// 返回最后的错误。409 不重试：对象已存在、地址已被占用等冲突不会因重新读取而消失。
func RetryOnConflict(ctx context.Context, update func() error) error {
	for attempt := 1; ; attempt++ {
		err := update()
		if status(err) != http.StatusPreconditionFailed || attempt == conflictAttempts {
			return err
		}
		if !sleep(ctx, conflictDelay+rand.N(conflictDelay/10)) { //nolint:gosec // 重试抖动不需要密码学随机数
			return err
		}
	}
}

// sleep 等待 d；ctx 先结束时返回 false。
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
