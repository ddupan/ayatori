package ayatoriclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
)

// ErrNoMachineIdentity：这台机器上没有可用的机器身份。
var ErrNoMachineIdentity = errors.New("no machine identity")

// defaultSPIFFESocket 是 homelab 节点上 spire-agent 的 Workload API；SPIFFE_ENDPOINT_SOCKET 优先。
const defaultSPIFFESocket = "/run/spire/agent-sockets/spire-agent.sock"

// MachineToken 是没有人参与时的凭据，audience 是环境的 clientID（ADR-0027）：
//  1. SPIFFE Workload API 的 JWT-SVID（节点、自动化、workload 集群中的组件）；
//  2. 实例元数据服务代领的 JWT-SVID（ADR-0016），在其身份端点实现后加在这里。
func MachineToken(ctx context.Context, p Profile) (string, error) {
	return SPIFFEToken(ctx, p)
}

// SPIFFEToken 从 Workload API 取 audience 为环境 clientID 的 JWT-SVID。
func SPIFFEToken(ctx context.Context, p Profile) (string, error) {
	addr := spiffeSocket()
	if addr == "" {
		return "", fmt.Errorf("%w: set SPIFFE_ENDPOINT_SOCKET or run spire-agent at %s", ErrNoMachineIdentity, defaultSPIFFESocket)
	}
	svid, err := workloadapi.FetchJWTSVID(ctx, jwtsvid.Params{Audience: p.ClientID}, workloadapi.WithAddr(addr))
	if err != nil {
		return "", fmt.Errorf("fetch JWT-SVID from %s: %w", addr, err)
	}
	return svid.Marshal(), nil
}

// SPIFFEEndpoint 是本机 Workload API 的地址：SPIFFE_ENDPOINT_SOCKET，否则是默认 socket。
func SPIFFEEndpoint() string {
	if addr := os.Getenv("SPIFFE_ENDPOINT_SOCKET"); addr != "" {
		return addr
	}
	return "unix://" + defaultSPIFFESocket
}

// spiffeSocket 返回 Workload API 地址：SPIFFE_ENDPOINT_SOCKET，或存在的默认 socket；都没有时为空。
func spiffeSocket() string {
	if os.Getenv("SPIFFE_ENDPOINT_SOCKET") == "" {
		if _, err := os.Stat(defaultSPIFFESocket); err != nil {
			return ""
		}
	}
	return SPIFFEEndpoint()
}

// MachineConfig 是无人值守调用方的连接：只信任部署方给出的 CA（pinned，PEM）读取 server 的发现信息，
// 以机器身份认证。
func MachineConfig(ctx context.Context, server string, pinned []byte) (*rest.Config, error) {
	trust, err := TrustCA(pinned)
	if err != nil {
		return nil, err
	}
	profile, err := Discover(ctx, server, trust)
	if err != nil {
		return nil, err
	}
	return RESTConfig(ctx, profile, waitForIdentity(func(ctx context.Context) (string, error) { return MachineToken(ctx, profile) }))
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
