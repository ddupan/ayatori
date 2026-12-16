package ayatoriclient

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"

	"go.ddupan.top/ayatori/sdk"
)

// MachineConfig 是无人值守调用方的连接：只信任部署方给出的 CA（pinned，PEM）读取 server 的发现信息，
// 以机器身份认证。
func MachineConfig(ctx context.Context, server string, pinned []byte) (*rest.Config, error) {
	trust, err := sdk.TrustCA(pinned)
	if err != nil {
		return nil, err
	}
	profile, err := Discover(ctx, server, trust)
	if err != nil {
		return nil, err
	}
	return RESTConfig(ctx, profile, waitForIdentity(func(ctx context.Context) (string, error) {
		return sdk.SPIFFE("").Token(ctx, sdk.Environment{ClientID: profile.ClientID})
	}))
}

// identityBackoff 约 7.5 秒：新 Pod 启动时 SPIRE 往往还没为它签发身份，Workload API 回 PermissionDenied
// （"no identity issued"）。等得更久的情况交给重启。
var identityBackoff = wait.Backoff{Steps: 5, Duration: 500 * time.Millisecond, Factor: 2}

// waitForIdentity 在 Workload API 尚未签发身份时短暂重试 token。
func waitForIdentity(token TokenFunc) TokenFunc {
	return func(ctx context.Context) (string, error) {
		var jwt string
		err := retry.OnError(identityBackoff, func(err error) bool { return status.Code(err) == codes.PermissionDenied },
			func() (err error) {
				jwt, err = token(ctx)
				return err
			})
		return jwt, err
	}
}
