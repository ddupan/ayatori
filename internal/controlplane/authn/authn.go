// Package authn 认证控制面 API 的调用方（ADR-0029「认证、授权与审计」，凭据形态见 ADR-0027）：人以
// iam-login 签发的 ID token，workload 以 SPIFFE JWT-SVID，二者都以 bearer token 出示，audience 都是环境的
// clientID。
package authn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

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

type Config struct {
	// Audience 是环境的 clientID：两类 token 的 audience 都必须包含它。
	Audience string
	// Users 签发人的 ID token（iam-login）：主体是 sub，组来自 groups claim。
	Users *Issuer
	// Workloads 签发 JWT-SVID（SPIRE 的 OIDC discovery）：sub 是 SPIFFE ID，没有组。
	Workloads *Issuer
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
	issuers map[string]*issuer
}

// New 不访问签发方：discovery 在第一次验证该签发方的 token 时进行，签发方不可达不阻塞启动。
func New(config Config) (*Authenticator, error) {
	if config.Audience == "" {
		return nil, errors.New("authn: audience is required")
	}
	a := &Authenticator{issuers: map[string]*issuer{}}
	for _, i := range []struct {
		config    *Issuer
		principal func(*oidc.IDToken) (authz.Principal, error)
	}{{config.Users, user}, {config.Workloads, workload}} {
		if i.config == nil {
			continue
		}
		if !strings.HasPrefix(i.config.URL, "https://") {
			return nil, fmt.Errorf("authn: issuer %q must be an https:// URL", i.config.URL)
		}
		if _, dup := a.issuers[i.config.URL]; dup {
			return nil, fmt.Errorf("authn: issuer %s is configured for both users and workloads", i.config.URL)
		}
		client, err := httpClient(i.config.CA)
		if err != nil {
			return nil, fmt.Errorf("authn: issuer %s: %w", i.config.URL, err)
		}
		a.issuers[i.config.URL] = &issuer{url: i.config.URL, audience: config.Audience, principal: i.principal,
			ctx: oidc.ClientContext(context.Background(), client)}
	}
	if len(a.issuers) == 0 {
		return nil, errors.New("authn: no issuer configured")
	}
	return a, nil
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

// Authenticate 验证 bearer token，返回调用方。
func (a *Authenticator) Authenticate(ctx context.Context, token string) (authz.Principal, error) {
	parsed, err := jwt.ParseSigned(token, signingAlgorithms)
	if err != nil {
		return authz.Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	var claims jwt.Claims
	if err := parsed.UnsafeClaimsWithoutVerification(&claims); err != nil {
		return authz.Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	i, ok := a.issuers[claims.Issuer]
	if !ok {
		return authz.Principal{}, fmt.Errorf("%w: untrusted issuer %q", ErrUnauthenticated, claims.Issuer)
	}
	verifier, err := i.verifier()
	if err != nil {
		return authz.Principal{}, err
	}
	verified, err := verifier.Verify(ctx, token)
	if err != nil {
		return authz.Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	p, err := i.principal(verified)
	if err != nil {
		return authz.Principal{}, fmt.Errorf("%w: issuer %s: %w", ErrUnauthenticated, i.url, err)
	}
	return p, nil
}

type issuer struct {
	url       string
	audience  string
	principal func(*oidc.IDToken) (authz.Principal, error)
	// ctx 带着访问签发方的 HTTP client；go-oidc 用它做 discovery 与之后的密钥刷新。
	ctx context.Context

	mu       sync.Mutex
	verified *oidc.IDTokenVerifier
	failed   error
	retryAt  time.Time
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

func workload(t *oidc.IDToken) (authz.Principal, error) {
	return authz.Workload(t.Subject)
}

// name 校验 sub 与组名能作为授权引擎中的 id，与 API 上主体的格式（user:<sub>、group:<名字>）一致。
func name(s string) error {
	if s == "" || strings.ContainsAny(s, ":#") || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return fmt.Errorf("%q is empty or contains ':', '#' or whitespace", s)
	}
	return nil
}
