// Package controlplanetest 在测试进程中运行真实的原生控制面（ADR-0029），供本仓库以外的客户端（如
// terraform-provider-homelab）在真实 PostgreSQL 上测试：认证方是假的 OIDC 签发方与假的 SPIRE agent，其余与
// ayatori-controlplane 相同。不用于生产。
package controlplanetest

import (
	"context"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/app"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/lb"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
)

const (
	// Audience 是这个环境的 clientID：token 的 audience 必须是它。
	Audience = "ayatori-test"
	// TrustDomain 是接受的 JWT-SVID 的信任域。
	TrustDomain = "lab.example.test"
	// VIPPool 是 LoadBalancer 的地址池。
	VIPPool = "10.62.0.0/24"
)

type Options struct {
	// DSN 是一个空的 PostgreSQL 数据库，由调用方创建并独占。
	DSN string
	// Admins 是始终拥有全部权限的主体，如 user:alice 或 spiffe://lab.example.test/ci。
	Admins []string
}

// ControlPlane 是一个运行中的控制面，测试结束时停止。
type ControlPlane struct {
	// URL 是 HTTPS API 的地址。
	URL string
	// CA 是服务端证书的 PEM，客户端只需信任它；发现信息公布的也是它。
	CA []byte
	// Issuer 是签发 UserToken 的 OIDC issuer。
	Issuer string
	users  *authntest.Issuer
	spire  *authntest.SPIRE
}

// Start 迁移 DSN 中的数据库并启动控制面。
func Start(t *testing.T, o Options) *ControlPlane {
	t.Helper()
	users, spire := authntest.NewIssuer(t), authntest.NewSPIRE(t, TrustDomain)
	spire.Serve(t)
	// 发现信息公布服务端证书，它要在 app 之前存在：先启动 TLS 服务端，app 建好后再接上 handler。
	var handler atomic.Pointer[http.Handler]
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*handler.Load()).ServeHTTP(w, r)
	}))
	server.StartTLS()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	a, err := app.New(t.Context(), app.Config{DSN: o.DSN, DiscoveryCA: ca,
		Pool:           address.Pool{Prefix: netip.MustParsePrefix(VIPPool)},
		LoadBalancer:   lb.Options{Retry: 100 * time.Millisecond, Observe: time.Second},
		Authentication: authn.Config{Audience: Audience, Users: users.Config(), Workloads: spire.Config()},
		Admins:         o.Admins,
		Logger:         slog.New(slog.DiscardHandler)})
	if err != nil {
		server.Close()
		t.Fatal("controlplanetest:", err)
	}
	handler.Store(&a.Handler)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Run(ctx)
	}()
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		cancel()
		<-done
		a.Close()
	})
	return &ControlPlane{URL: server.URL, CA: ca, Issuer: users.URL, users: users, spire: spire}
}

// SPIFFESocket 是假 SPIRE agent 的 Workload API 地址（SPIFFE_ENDPOINT_SOCKET 的值）。
func (c *ControlPlane) SPIFFESocket() string { return c.spire.Socket() }

// Attest 让经 Workload API 取 JWT-SVID 的调用方得到 id 这个 SPIFFE ID。
func (c *ControlPlane) Attest(id string) { c.spire.Attest(id) }

// UserToken 是签发方给 subject 签发的 ID token，一小时内有效，audience 是 Audience。
func (c *ControlPlane) UserToken(t *testing.T, subject string, groups ...string) string {
	t.Helper()
	return c.UserTokenUntil(t, time.Now().Add(time.Hour), subject, groups...)
}

// UserTokenUntil 与 UserToken 相同，但在 expiry 过期。
func (c *ControlPlane) UserTokenUntil(t *testing.T, expiry time.Time, subject string, groups ...string) string {
	t.Helper()
	return c.users.Token(t, authntest.Claims{Subject: subject, Audience: Audience, Groups: groups, Expiry: expiry})
}
