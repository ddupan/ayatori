package sdk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"

	"go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/bearer"
)

// Credentials 给出 env 的 bearer token（JWT，audience 是 env.ClientID）。Client 缓存 token，实现不必缓存。
type Credentials interface {
	Token(ctx context.Context, env Environment) (string, error)
}

// ErrNoMachineIdentity：这台机器上没有可用的机器身份。
var ErrNoMachineIdentity = errors.New("no machine identity")

// defaultSPIFFESocket 是 homelab 节点上 spire-agent 的 Workload API；SPIFFE_ENDPOINT_SOCKET 优先。
const defaultSPIFFESocket = "/run/spire/agent-sockets/spire-agent.sock"

// Token 是固定的 token，例如 CI 注入的 JWT-SVID。
func Token(jwt string) Credentials { return staticToken(jwt) }

type staticToken string

func (t staticToken) Token(context.Context, Environment) (string, error) { return string(t), nil }

// SPIFFE 从 Workload API 取 JWT-SVID。socket 为空时是 SPIFFE_ENDPOINT_SOCKET，或存在的 spire-agent 默认 socket，
// 都没有时返回 ErrNoMachineIdentity。
func SPIFFE(socket string) Credentials { return spiffe(socket) }

type spiffe string

func (s spiffe) Token(ctx context.Context, env Environment) (string, error) {
	addr := string(s)
	if addr == "" {
		addr = spiffeSocket()
	}
	if addr == "" {
		return "", fmt.Errorf("%w: set SPIFFE_ENDPOINT_SOCKET or run spire-agent at %s",
			ErrNoMachineIdentity, defaultSPIFFESocket)
	}
	svid, err := workloadapi.FetchJWTSVID(ctx, jwtsvid.Params{Audience: env.ClientID}, workloadapi.WithAddr(addr))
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

// Profile 是 ayatori CLI 的 profile name（为空时是当前 profile）的凭据，与 CLI 的选择相同：profile 指定了
// 认证方法就只用它；否则用已保存的登录，没有登录时用机器身份（SPIFFE）。profile 的 clientID 必须是 env 的。
func (s Store) Profile(name string) Credentials { return profile{store: s, name: name} }

type profile struct {
	store Store
	name  string
}

func (c profile) Token(ctx context.Context, env Environment) (string, error) {
	config, err := c.store.Load()
	if err != nil {
		return "", err
	}
	name, p, err := config.Profile(c.name)
	if err != nil {
		return "", err
	}
	if p.ClientID != env.ClientID {
		return "", fmt.Errorf("environment %s has clientID %q, the client is for %q", name, p.ClientID, env.ClientID)
	}
	switch p.Auth {
	case AuthOIDC:
		return c.store.IDToken(ctx, name, p)
	case AuthSPIFFE:
		return SPIFFE("").Token(ctx, env)
	case "":
	default:
		return "", fmt.Errorf("environment %s: unknown auth method %q", name, p.Auth)
	}
	if c.store.LoggedIn(name) {
		return c.store.IDToken(ctx, name, p)
	}
	token, err := SPIFFE("").Token(ctx, env)
	if errors.Is(err, ErrNoMachineIdentity) {
		return "", fmt.Errorf("%w to %s: no saved login and no machine identity; run `ayatori login`", ErrNotLoggedIn, name)
	}
	return token, err
}

// defaultCredentials 是 New 的默认顺序：只在来源不存在时看下一个。
func defaultCredentials() (Credentials, error) {
	if token := os.Getenv("AYATORI_TOKEN"); token != "" {
		return Token(token), nil
	}
	if c, err := defaultProfile(); c != nil || err != nil {
		return c, err
	}
	if spiffeSocket() != "" {
		return SPIFFE(""), nil
	}
	return nil, errors.New("no credentials: set AYATORI_TOKEN, run `ayatori login`, " +
		"or run where a SPIFFE Workload API is available")
}

// defaultProfile 是 AYATORI_PROFILE 指定的 profile，否则是当前 profile；都没有时为 nil。
func defaultProfile() (Credentials, error) {
	name := os.Getenv("AYATORI_PROFILE")
	store, err := DefaultStore()
	if err != nil {
		if name != "" {
			return nil, err
		}
		return nil, nil
	}
	config, err := store.Load()
	if err != nil {
		return nil, err
	}
	if name == "" && config.Current == "" {
		return nil, nil
	}
	if _, _, err := config.Profile(name); err != nil {
		return nil, err
	}
	return store.Profile(name), nil
}

// refreshBefore：token 剩余有效期不足它时换新的，请求在途中不会过期。
const refreshBefore = time.Minute

// tokenCache 缓存 Credentials 给出的 token；同时只有一个调用去取。它是生成的客户端的 SecuritySource。
type tokenCache struct {
	credentials Credentials
	env         Environment
	// lock 是容量为 1 的信号量：等待取 token 的调用可以因 ctx 结束而放弃。
	lock  chan struct{}
	token string
}

func (c *tokenCache) Bearer(ctx context.Context, _ controlplane.OperationName) (controlplane.Bearer, error) {
	token, err := c.get(ctx, "")
	return controlplane.Bearer{Token: token}, err
}

// get 返回缓存的 token；它快过期，或正是被服务端拒绝的 rejected 时取新的。
func (c *tokenCache) get(ctx context.Context, rejected string) (string, error) {
	select {
	case c.lock <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-c.lock }()
	if c.token != "" && c.token != rejected && time.Until(bearer.Expiry(c.token)) > refreshBefore {
		return c.token, nil
	}
	token, err := c.credentials.Token(ctx, c.env)
	if err != nil {
		return "", err
	}
	c.token = token
	return token, nil
}
