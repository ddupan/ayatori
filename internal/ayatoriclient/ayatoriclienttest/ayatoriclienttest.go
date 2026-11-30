// Package ayatoriclienttest 是连接 Ayatori 的测试替身：代替 SPIRE 的 issuer 与 Workload API，以及与
// homelab_ayatori 同样认证配置的 envtest apiserver。供 CLI 与 cloud-provider 等调用方的测试共用。
package ayatoriclienttest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spiffe/go-spiffe/v2/proto/spiffe/workload"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.ddupan.top/ayatori/internal/ayatoriclient"
)

// DiscoveryName 是 kube-public 中发现信息 ConfigMap 的名称（ayatoriclient.DiscoveryPath）。
const DiscoveryName = "ayatori-login"

// SPIRE 代替 SPIRE：OIDC discovery 与 JWKS 供 apiserver 验证 JWT-SVID；Workload API 只实现 FetchJWTSVID，
// 把 ID 发给调用方。
type SPIRE struct {
	*httptest.Server
	CAPEM  []byte
	ID     string
	signer jose.Signer
}

// NewSPIRE 启动以 id 为调用方 SPIFFE ID 的 SPIRE 替身。
func NewSPIRE(t *testing.T, id string) *SPIRE {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &SPIRE{ID: id, signer: signer}
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"issuer": s.URL, "jwks_uri": s.URL + "/jwks", "response_types_supported": []string{"id_token"},
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, jwks) })
	s.Server = httptest.NewTLSServer(mux)
	t.Cleanup(s.Close)
	s.CAPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	return s
}

// Authenticator 是 AuthenticationConfiguration 中接受 s 签发、audience 为 audience 的 JWT-SVID 的一项，
// 用户名即 SPIFFE ID（与 homelab_ayatori 相同）。
func (s *SPIRE) Authenticator(audience string) string {
	return fmt.Sprintf(`- issuer:
    url: %q
    audiences: [%s]
    certificateAuthority: %q
  claimMappings:
    username: {claim: sub, prefix: ""}
`, s.URL, audience, s.CAPEM)
}

// WorkloadAPI 在 unix socket 上运行 Workload API，返回 SPIFFE_ENDPOINT_SOCKET 的值。
func (s *SPIRE) WorkloadAPI(t *testing.T) string {
	t.Helper()
	// t.TempDir 的绝对路径可能超过 unix socket 的长度上限。
	dir, err := os.MkdirTemp("", "spire")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "agent.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	workload.RegisterSpiffeWorkloadAPIServer(server, workloadAPI{s: s})
	go func() { _ = server.Serve(l) }()
	t.Cleanup(server.Stop)
	return "unix://" + path
}

type workloadAPI struct {
	workload.UnimplementedSpiffeWorkloadAPIServer
	s *SPIRE
}

func (w workloadAPI) FetchJWTSVID(ctx context.Context, req *workload.JWTSVIDRequest) (*workload.JWTSVIDResponse, error) {
	if md, _ := metadata.FromIncomingContext(ctx); len(md.Get("workload.spiffe.io")) == 0 {
		return nil, status.Error(codes.InvalidArgument, "missing security header")
	}
	token, err := jwt.Signed(w.s.signer).Claims(jwt.Claims{Issuer: w.s.URL, Subject: w.s.ID,
		Audience: req.Audience, Expiry: jwt.NewNumericDate(time.Now().Add(5 * time.Minute))}).Serialize()
	if err != nil {
		return nil, err
	}
	return &workload.JWTSVIDResponse{Svids: []*workload.JWTSVID{{SpiffeId: w.s.ID, Svid: token}}}, nil
}

// StartAPIServer 以 authenticators（Authenticator 的输出）组成与 homelab_ayatori 的 authentication.yaml
// 同样形状的认证配置启动 env；匿名只允许读发现信息，/healthz 是 envtest 不带凭据的就绪检查。
func StartAPIServer(t *testing.T, env *envtest.Environment, authenticators ...string) *rest.Config {
	t.Helper()
	config := "apiVersion: apiserver.config.k8s.io/v1\nkind: AuthenticationConfiguration\njwt:\n" +
		strings.Join(authenticators, "") +
		fmt.Sprintf("anonymous:\n  enabled: true\n  conditions:\n  - path: %s\n  - path: /healthz\n", ayatoriclient.DiscoveryPath)
	path := filepath.Join(t.TempDir(), "authentication.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	env.ControlPlane.GetAPIServer().Configure().Set("authentication-config", path)
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	return cfg
}

// PublishDiscovery 写入 homelab_ayatori bootstrap.yaml 中的同样对象：发现信息与匿名读取它的权限。
func PublishDiscovery(t *testing.T, admin kubernetes.Interface, issuer, clientID string, ca []byte) {
	t.Helper()
	ctx := t.Context()
	meta := metav1.ObjectMeta{Name: DiscoveryName, Namespace: metav1.NamespacePublic}
	// kube-public 由 apiserver 启动后创建，可能稍晚出现。
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := admin.CoreV1().ConfigMaps(metav1.NamespacePublic).Create(ctx, &corev1.ConfigMap{ObjectMeta: meta,
			Data: map[string]string{"issuer": issuer, "clientID": clientID, "ca.crt": string(ca)}}, metav1.CreateOptions{})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, err := admin.RbacV1().Roles(metav1.NamespacePublic).Create(ctx, &rbacv1.Role{ObjectMeta: meta, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{DiscoveryName}, Verbs: []string{"get"},
	}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RbacV1().RoleBindings(metav1.NamespacePublic).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: meta,
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: DiscoveryName},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "system:unauthenticated"}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
