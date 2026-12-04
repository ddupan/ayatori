// Package authn 认证控制面 API 的调用方（ADR-0029「认证、授权与审计」，凭据形态见 ADR-0027）：人以
// iam-login 签发的 ID token，workload 与 Agent 以 SPIFFE JWT-SVID，二者都以 bearer token 出示，audience 都是
// 环境的 clientID。JWT-SVID 用本机 SPIRE agent 经 Workload API 公布的 bundle 验证，不经网络访问 SPIRE 的
// OIDC discovery（ADR-0021 的循环依赖）。
package authn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spiffe/go-spiffe/v2/bundle/jwtbundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.ddupan.top/ayatori/internal/controlplane/authz"
)

var (
	// ErrUnauthenticated 表示 token 不能证明调用方的身份：格式错误、签发方不受信任、签名或 claims 无效。
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrIssuerUnavailable 表示暂时无法取得签发方的 discovery 或密钥，token 无法验证。
	ErrIssuerUnavailable = errors.New("token issuer unavailable")
)

// Issuer 是受信任的 token 签发方。
type Issuer struct {
	// URL 是 OIDC discovery 的 issuer，与 token 的 iss 逐字相同。
	URL string
	// CA 是校验签发方 TLS 证书的 PEM；为空时用系统根证书。
	CA []byte
}

// Workloads 是验证 JWT-SVID 的本机 SPIRE agent：sub 是 SPIFFE ID，没有组。
type Workloads struct {
	// Socket 是 Workload API 的地址，如 unix:///run/spire/agent/public/api.sock。
	Socket string
	// TrustDomain 是接受的 SPIFFE ID 的信任域；其他信任域的 JWT-SVID 被拒绝。
	TrustDomain string
}

type Config struct {
	// Audience 是环境的 clientID：两类 token 的 audience 都必须包含它。
	Audience string
	// Users 签发人的 ID token（iam-login）：主体是 sub，组来自 groups claim。
	Users     *Issuer
	Workloads *Workloads
	Logger    *slog.Logger
}

const (
	httpTimeout = 10 * time.Second
	// retryAfter 是 discovery 失败后的冷却时间：期间的请求直接失败，不逐个访问签发方。
	retryAfter = 5 * time.Second
)

// signingAlgorithms 是接受的签名算法；只为读出 iss 而解析，验证由 go-oidc 按签发方公布的算法进行。
var signingAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512, jose.ES256, jose.ES384, jose.ES512, jose.PS256, jose.PS384, jose.PS512, jose.EdDSA,
}

type Authenticator struct {
	users     *issuer
	workloads *workloads
}

// New 不访问签发方：iam-login 的 discovery 在第一次验证它的 token 时进行，SPIRE agent 的 bundle 由 Run
// 在后台取得；二者不可达都不阻塞启动。
func New(config Config) (*Authenticator, error) {
	if config.Audience == "" {
		return nil, errors.New("authn: audience is required")
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	a := &Authenticator{}
	if u := config.Users; u != nil {
		if !strings.HasPrefix(u.URL, "https://") {
			return nil, fmt.Errorf("authn: issuer %q must be an https:// URL", u.URL)
		}
		client, err := httpClient(u.CA)
		if err != nil {
			return nil, fmt.Errorf("authn: issuer %s: %w", u.URL, err)
		}
		a.users = &issuer{url: u.URL, audience: config.Audience, ctx: oidc.ClientContext(context.Background(), client)}
	}
	if w := config.Workloads; w != nil {
		if w.Socket == "" {
			return nil, errors.New("authn: workloads need the SPIRE agent's Workload API socket")
		}
		td, err := spiffeid.TrustDomainFromString(w.TrustDomain)
		if err != nil {
			return nil, fmt.Errorf("authn: workloads trust domain: %w", err)
		}
		a.workloads = &workloads{socket: w.Socket, trustDomain: td, audience: config.Audience, logger: config.Logger}
	}
	if a.users == nil && a.workloads == nil {
		return nil, errors.New("authn: neither users nor workloads are configured")
	}
	return a, nil
}

// Run 从本机 SPIRE agent 持续取得 JWT bundle，直到 ctx 结束；agent 不可达时由 Workload API 客户端退避重连。
// 第一次取得之前，JWT-SVID 无法验证（ErrIssuerUnavailable）。
func (a *Authenticator) Run(ctx context.Context) error {
	if a.workloads == nil {
		<-ctx.Done()
		return nil
	}
	return a.workloads.run(ctx)
}

func httpClient(ca []byte) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if len(ca) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, errors.New("CA contains no PEM certificate")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport, Timeout: httpTimeout}, nil
}

// Authenticate 验证 bearer token，返回调用方。iss 是 iam-login 的按人的 ID token 验证，sub 是 SPIFFE ID 的
// 按 JWT-SVID 验证；验证之前读出的 claims 只用来选择验证方式。
func (a *Authenticator) Authenticate(ctx context.Context, token string) (authz.Principal, error) {
	parsed, err := jwt.ParseSigned(token, signingAlgorithms)
	if err != nil {
		return authz.Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	var claims jwt.Claims
	if err := parsed.UnsafeClaimsWithoutVerification(&claims); err != nil {
		return authz.Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	switch {
	case a.users != nil && claims.Issuer == a.users.url:
		return a.users.authenticate(ctx, token)
	case a.workloads != nil && strings.HasPrefix(claims.Subject, "spiffe://"):
		return a.workloads.authenticate(token)
	}
	return authz.Principal{}, fmt.Errorf("%w: untrusted issuer %q", ErrUnauthenticated, claims.Issuer)
}

type issuer struct {
	url      string
	audience string
	// ctx 带着访问签发方的 HTTP client；go-oidc 用它做 discovery 与之后的密钥刷新。
	ctx context.Context

	mu       sync.Mutex
	verified *oidc.IDTokenVerifier
	failed   error
	retryAt  time.Time
}

func (i *issuer) authenticate(ctx context.Context, token string) (authz.Principal, error) {
	verifier, err := i.verifier()
	if err != nil {
		return authz.Principal{}, err
	}
	verified, err := verifier.Verify(ctx, token)
	if err != nil {
		return authz.Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	p, err := user(verified)
	if err != nil {
		return authz.Principal{}, fmt.Errorf("%w: issuer %s: %w", ErrUnauthenticated, i.url, err)
	}
	return p, nil
}

func (i *issuer) verifier() (*oidc.IDTokenVerifier, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.verified != nil {
		return i.verified, nil
	}
	if time.Now().Before(i.retryAt) {
		return nil, i.failed
	}
	provider, err := oidc.NewProvider(i.ctx, i.url)
	if err != nil {
		i.failed = fmt.Errorf("%w: %s: %w", ErrIssuerUnavailable, i.url, err)
		i.retryAt = time.Now().Add(retryAfter)
		return nil, i.failed
	}
	i.verified = provider.Verifier(&oidc.Config{ClientID: i.audience})
	return i.verified, nil
}

func user(t *oidc.IDToken) (authz.Principal, error) {
	var claims struct {
		Groups []string `json:"groups"`
	}
	if err := t.Claims(&claims); err != nil {
		return authz.Principal{}, err
	}
	if err := name(t.Subject); err != nil {
		return authz.Principal{}, fmt.Errorf("subject: %w", err)
	}
	for _, g := range claims.Groups {
		if err := name(g); err != nil {
			return authz.Principal{}, fmt.Errorf("group: %w", err)
		}
	}
	return authz.User(t.Subject, claims.Groups...), nil
}

type workloads struct {
	socket      string
	trustDomain spiffeid.TrustDomain
	audience    string
	logger      *slog.Logger
	bundles     atomic.Pointer[jwtbundle.Set]
}

func (w *workloads) run(ctx context.Context) error {
	client, err := workloadapi.New(ctx, workloadapi.WithAddr(w.socket))
	if err != nil {
		return fmt.Errorf("authn: Workload API client: %w", err)
	}
	defer func() { _ = client.Close() }()
	err = client.WatchJWTBundles(ctx, w)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (w *workloads) OnJWTBundlesUpdate(set *jwtbundle.Set) { w.bundles.Store(set) }

func (w *workloads) OnJWTBundlesWatchError(err error) {
	if status.Code(err) == codes.Canceled {
		return
	}
	if w.bundles.Load() == nil {
		w.logger.Error("cannot fetch JWT bundles from the SPIRE agent; workload tokens cannot be verified",
			"socket", w.socket, "error", err)
		return
	}
	w.logger.Warn("lost the SPIRE agent; verifying workload tokens with the last JWT bundles", "socket", w.socket, "error", err)
}

func (w *workloads) authenticate(token string) (authz.Principal, error) {
	bundles := w.bundles.Load()
	if bundles == nil {
		return authz.Principal{}, fmt.Errorf("%w: no JWT bundles from the SPIRE agent at %s yet", ErrIssuerUnavailable, w.socket)
	}
	svid, err := jwtsvid.ParseAndValidate(token, bundles, []string{w.audience})
	if err != nil {
		return authz.Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	if svid.ID.TrustDomain() != w.trustDomain {
		return authz.Principal{}, fmt.Errorf("%w: %s is not in trust domain %s", ErrUnauthenticated, svid.ID, w.trustDomain)
	}
	return authz.Workload(svid.ID.String())
}

// name 校验 sub 与组名能作为授权引擎中的 id，与 API 上主体的格式（user:<sub>、group:<名字>）一致。
func name(s string) error {
	if s == "" || strings.ContainsAny(s, ":#") || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return fmt.Errorf("%q is empty or contains ':', '#' or whitespace", s)
	}
	return nil
}
