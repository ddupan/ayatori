package sdk

import (
	"errors"
	"net/http"

	"go.ddupan.top/ayatori/api/controlplane"
)

// 控制面以 RFC 9457 problem 回复错误，生成的客户端把它作为 *controlplane.ProblemStatusCode 返回，
// 用 errors.As 可以取得 title 与 detail。下面的函数按状态判断。

// IsNotFound：对象不存在。
func IsNotFound(err error) bool { return status(err) == http.StatusNotFound }

// IsConflict：与现有状态冲突（409），或 If-Match 给出的 revision 已不是最新（412）；重新读取后再决定。
func IsConflict(err error) bool {
	s := status(err)
	return s == http.StatusConflict || s == http.StatusPreconditionFailed
}

// IsGone：watch 的起点 revision 已早于控制面保留的变更，需要重新 list。
func IsGone(err error) bool { return status(err) == http.StatusGone }

// IsForbidden：调用方没有这个操作的权限。
func IsForbidden(err error) bool { return status(err) == http.StatusForbidden }

func status(err error) int {
	if problem, ok := errors.AsType[*controlplane.ProblemStatusCode](err); ok {
		return problem.StatusCode
	}
	return 0
}
