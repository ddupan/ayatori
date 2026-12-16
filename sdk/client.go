package sdk

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime/debug"

	"go.ddupan.top/ayatori/api/controlplane"
)

// Environment 是一个 Ayatori 环境的连接信息。
type Environment struct {
	// Endpoint 是 ayatori-controlplane 的 HTTPS 地址。
	Endpoint string
	// CA 是信任的服务端 CA（PEM）；为空时用系统根证书。
	CA []byte
	// Issuer 是人登录的 OIDC issuer；为空表示环境不接受人的登录。
	Issuer string
	// ClientID 是环境的 clientID，也是 token 的 audience。
	ClientID string
}

// Client 是原生控制面 API（ADR-0029）的客户端：操作与类型是从 OpenAPI 契约生成的 controlplane.Client。
// 请求携带 Credentials 给出的 token，token 缓存到过期前一分钟；被拒绝（401）时换一次 token 重试。
// 幂等请求遇到 429、502、503、504 或连接错误时退避重试，POST 只在 429 时重试。
type Client struct {
	*controlplane.Client
}

// Option 修改 New 的默认设置。
type Option func(*settings)

type settings struct {
	credentials Credentials
	application string
	attempts    int
}

// WithCredentials 指定凭据，不再按默认顺序查找（见 New）。
func WithCredentials(c Credentials) Option {
	return func(s *settings) { s.credentials = c }
}

// WithUserAgent 在 User-Agent 中写入调用方，如 terraform-provider-homelab/1.2.3。
func WithUserAgent(application string) Option {
	return func(s *settings) { s.application = application }
}

// WithRetry 设置一个请求最多发送的次数，默认 3；1 表示不重试。
func WithRetry(attempts int) Option {
	return func(s *settings) { s.attempts = attempts }
}

const defaultAttempts = 3

// New 返回连接 env 的客户端。没有 WithCredentials 时按顺序选用第一个存在的凭据来源：
//  1. 环境变量 AYATORI_TOKEN；
//  2. ayatori CLI 的 profile：AYATORI_PROFILE，否则是当前 profile（~/.ayatori）；
//  3. SPIFFE Workload API：SPIFFE_ENDPOINT_SOCKET，或存在的 spire-agent 默认 socket。
//
// 来源存在但不可用（指定的 profile 不存在、登录过期、Workload API 不可达）是错误，不会换用下一个来源。
func New(env Environment, opts ...Option) (*Client, error) {
	s := settings{attempts: defaultAttempts}
	for _, opt := range opts {
		opt(&s)
	}
	endpoint, err := url.Parse(env.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("endpoint: %w", err)
	}
	if endpoint.Scheme != "https" || endpoint.Host == "" {
		return nil, fmt.Errorf("endpoint %q: want https://host[:port]", env.Endpoint)
	}
	if env.ClientID == "" {
		return nil, errors.New("environment has no clientID")
	}
	if s.attempts < 1 {
		return nil, fmt.Errorf("retry attempts %d: want at least 1", s.attempts)
	}
	if s.credentials == nil {
		if s.credentials, err = defaultCredentials(); err != nil {
			return nil, err
		}
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	if env.CA != nil {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(env.CA) {
			return nil, errors.New("environment CA has no PEM certificate")
		}
		base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	tokens := &tokenCache{credentials: s.credentials, env: env, lock: make(chan struct{}, 1)}
	userAgent := "ayatori-sdk-go/" + version()
	if s.application != "" {
		userAgent = s.application + " " + userAgent
	}
	client, err := controlplane.NewClient(env.Endpoint, tokens,
		controlplane.WithClient(&http.Client{Transport: &transport{base: base, tokens: tokens, userAgent: userAgent,
			attempts: s.attempts}}),
		// 生成的客户端默认无限重连 watch，4xx 也重连：只重连一次，之后由调用方重新 list。
		controlplane.WithSSEClientOptions(controlplane.WithSSEMaxRetries(1)))
	if err != nil {
		return nil, err
	}
	return &Client{client}, nil
}

const module = "go.ddupan.top/ayatori"

// version 是调用方构建时依赖的本模块版本。
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if info.Main.Path == module {
		return info.Main.Version
	}
	for _, dep := range info.Deps {
		if dep.Path == module {
			return dep.Version
		}
	}
	return "unknown"
}
