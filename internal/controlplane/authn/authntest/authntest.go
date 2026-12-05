// Package authntest 是 token 签发方的测试替身：Issuer 以 OIDC discovery 与 JWKS 公布密钥，代替 iam-login；
// SPIRE 以 Workload API 公布 JWT bundle，代替本机的 SPIRE agent。二者都按测试给出的 claims 签发 token。
package authntest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
)

type Issuer struct {
	*httptest.Server
	signer jose.Signer
	down   atomic.Bool
}

// Claims 是签发的 token 的内容。Expiry 为零时 5 分钟后过期。
type Claims struct {
	Subject  string
	Audience string
	Groups   []string
	Expiry   time.Time
}

func NewIssuer(t *testing.T) *Issuer {
	t.Helper()
	i := &Issuer{}
	key := newKey(t)
	i.signer = keySigner(t, key, "k1")
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		if i.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{"issuer": i.URL, "jwks_uri": i.URL + "/jwks", "response_types_supported": []string{"id_token"},
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, jwks) })
	i.Server = httptest.NewTLSServer(mux)
	t.Cleanup(i.Close)
	return i
}

// Config 是信任该签发方的配置。
func (i *Issuer) Config() *authn.Issuer {
	return &authn.Issuer{URL: i.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.Certificate().Raw})}
}

// SetDown 让 discovery 返回 503，模拟签发方不可达。
func (i *Issuer) SetDown(down bool) { i.down.Store(down) }

func (i *Issuer) Token(t *testing.T, c Claims) string {
	t.Helper()
	return sign(t, i.signer, i.URL, c)
}

// Forge 以另一把密钥签发声称来自该签发方的 token。
func (i *Issuer) Forge(t *testing.T, c Claims) string {
	t.Helper()
	return sign(t, keySigner(t, newKey(t), "k1"), i.URL, c)
}

func sign(t *testing.T, s jose.Signer, issuer string, c Claims) string {
	t.Helper()
	token, err := signClaims(s, issuer, c)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func signClaims(s jose.Signer, issuer string, c Claims) (string, error) {
	if c.Expiry.IsZero() {
		c.Expiry = time.Now().Add(5 * time.Minute)
	}
	claims := jwt.Claims{Issuer: issuer, Subject: c.Subject, Audience: jwt.Audience{c.Audience},
		IssuedAt: jwt.NewNumericDate(time.Now()), Expiry: jwt.NewNumericDate(c.Expiry)}
	builder := jwt.Signed(s).Claims(claims)
	if c.Groups != nil {
		builder = builder.Claims(map[string]any{"groups": c.Groups})
	}
	return builder.Serialize()
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func keySigner(t *testing.T, key *rsa.PrivateKey, keyID string) jose.Signer {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: keyID}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Bearer 以固定的 token 作为生成的控制面客户端的凭据。
type Bearer string

func (b Bearer) Bearer(context.Context, api.OperationName) (api.Bearer, error) {
	return api.Bearer{Token: string(b)}, nil
}
