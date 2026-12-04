package authn_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
)

const (
	audience    = "ayatori-dev"
	alice       = "0f6c1d2e-alice"
	trustDomain = "lab.example.test"
	workload    = "spiffe://lab.example.test/ns/ayatori/sa/cloud-provider"
)

func setUp(t *testing.T) (a *authn.Authenticator, users *authntest.Issuer, spire *authntest.SPIRE) {
	t.Helper()
	users, spire = authntest.NewIssuer(t), authntest.NewSPIRE(t, trustDomain)
	spire.Serve(t)
	return run(t, authn.Config{Audience: audience, Users: users.Config(), Workloads: spire.Config()}), users, spire
}

// run 创建 Authenticator 并在后台取得 workload 的 bundle，直到测试结束。
func run(t *testing.T, config authn.Config) *authn.Authenticator {
	t.Helper()
	a, err := authn.New(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return a
}

// eventually 重试到 token 被接受：bundle 由后台取得，Run 刚开始时可能还没有。
func eventually(t *testing.T, a *authn.Authenticator, token string) (authz.Principal, error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		p, err := a.Authenticate(t.Context(), token)
		if !errors.Is(err, authn.ErrIssuerUnavailable) || time.Now().After(deadline) {
			return p, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTokensIdentifyTheirSubject(t *testing.T) {
	a, users, spire := setUp(t)
	for _, tc := range []struct {
		name  string
		token string
		want  authz.Principal
	}{
		{"user with groups", users.Token(t, authntest.Claims{Subject: alice, Audience: audience, Groups: []string{"ops", "/nested/team"}}),
			authz.User(alice, "ops", "/nested/team")},
		{"user without groups", users.Token(t, authntest.Claims{Subject: alice, Audience: audience}), authz.User(alice)},
		{"workload", spire.Token(t, authntest.Claims{Subject: workload, Audience: audience}),
			authz.Principal{Subject: "workload:lab.example.test/ns/ayatori/sa/cloud-provider"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := eventually(t, a, tc.token)
			if err != nil {
				t.Fatal(err)
			}
			if got.Subject != tc.want.Subject || len(got.Groups) != len(tc.want.Groups) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
			for i := range got.Groups {
				if got.Groups[i] != tc.want.Groups[i] {
					t.Fatalf("got %+v, want %+v", got, tc.want)
				}
			}
		})
	}
}

func TestInvalidTokensAreRejected(t *testing.T) {
	users, spire, otherDomain := authntest.NewIssuer(t), authntest.NewSPIRE(t, trustDomain), authntest.NewSPIRE(t, "other.example.test")
	// 联邦的信任域有 bundle，签名能验证，但不是配置接受的信任域。
	spire.Federate(otherDomain)
	spire.Serve(t)
	a := run(t, authn.Config{Audience: audience, Users: users.Config(), Workloads: spire.Config()})
	stranger := authntest.NewIssuer(t)
	valid := authntest.Claims{Subject: alice, Audience: audience}
	with := func(change func(*authntest.Claims)) authntest.Claims {
		c := valid
		change(&c)
		return c
	}
	validWorkload := authntest.Claims{Subject: workload, Audience: audience}
	withWorkload := func(change func(*authntest.Claims)) authntest.Claims {
		c := validWorkload
		change(&c)
		return c
	}
	// 合法 token 本身被接受，下面每一项只改变其中一处。
	if _, err := a.Authenticate(t.Context(), users.Token(t, valid)); err != nil {
		t.Fatal("valid token:", err)
	}
	if _, err := eventually(t, a, spire.Token(t, validWorkload)); err != nil {
		t.Fatal("valid workload token:", err)
	}
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"not a JWT", "not-a-jwt"},
		{"untrusted issuer", stranger.Token(t, valid)},
		{"forged signature", users.Forge(t, valid)},
		{"other audience", users.Token(t, with(func(c *authntest.Claims) { c.Audience = "ayatori-prod" }))},
		{"expired", users.Token(t, with(func(c *authntest.Claims) { c.Expiry = time.Now().Add(-time.Minute) }))},
		{"subject with a colon", users.Token(t, with(func(c *authntest.Claims) { c.Subject = "a:b" }))},
		{"group with whitespace", users.Token(t, with(func(c *authntest.Claims) { c.Groups = []string{"a b"} }))},
		{"JWT-SVID without a SPIFFE subject", spire.Token(t, valid)},
		{"forged JWT-SVID", spire.Forge(t, validWorkload)},
		{"JWT-SVID for another audience", spire.Token(t, withWorkload(func(c *authntest.Claims) { c.Audience = "ayatori-prod" }))},
		{"expired JWT-SVID", spire.Token(t, withWorkload(func(c *authntest.Claims) { c.Expiry = time.Now().Add(-time.Minute) }))},
		{"JWT-SVID of a federated trust domain", otherDomain.Token(t, withWorkload(func(c *authntest.Claims) {
			c.Subject = "spiffe://other.example.test/ns/ayatori/sa/cloud-provider"
		}))},
		{"SPIFFE subject in a user token", users.Token(t, with(func(c *authntest.Claims) { c.Subject = workload }))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := a.Authenticate(t.Context(), tc.token); !errors.Is(err, authn.ErrUnauthenticated) {
				t.Fatalf("got %v, want ErrUnauthenticated", err)
			}
		})
	}
}

func TestIssuerUnreachableAtFirstIsRetriedLater(t *testing.T) {
	users := authntest.NewIssuer(t)
	users.SetDown(true)
	a, err := authn.New(authn.Config{Audience: audience, Users: users.Config()})
	if err != nil {
		t.Fatal("an unreachable issuer must not block startup:", err)
	}
	token := users.Token(t, authntest.Claims{Subject: alice, Audience: audience})
	if _, err := a.Authenticate(t.Context(), token); !errors.Is(err, authn.ErrIssuerUnavailable) {
		t.Fatalf("got %v, want ErrIssuerUnavailable", err)
	}
	users.SetDown(false)
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, err := a.Authenticate(t.Context(), token)
		if err == nil {
			return
		}
		if !errors.Is(err, authn.ErrIssuerUnavailable) || time.Now().After(deadline) {
			t.Fatal("after the issuer recovered:", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// 本机的 SPIRE agent 没有运行时启动不受影响，workload 的 token 得到 503；agent 开始服务后自动恢复。
func TestSPIREAgentNotRunningAtFirstIsRetried(t *testing.T) {
	spire := authntest.NewSPIRE(t, trustDomain)
	a := run(t, authn.Config{Audience: audience, Workloads: spire.Config()})
	token := spire.Token(t, authntest.Claims{Subject: workload, Audience: audience})
	if _, err := a.Authenticate(t.Context(), token); !errors.Is(err, authn.ErrIssuerUnavailable) {
		t.Fatalf("got %v, want ErrIssuerUnavailable", err)
	}
	spire.Serve(t)
	if _, err := eventually(t, a, token); err != nil {
		t.Fatal("after the agent started:", err)
	}
}

func TestConfigurationIsChecked(t *testing.T) {
	users := authntest.NewIssuer(t)
	for _, tc := range []struct {
		name   string
		config authn.Config
	}{
		{"no audience", authn.Config{Users: users.Config()}},
		{"no issuer", authn.Config{Audience: audience}},
		{"plain http issuer", authn.Config{Audience: audience, Users: &authn.Issuer{URL: "http://iam.example.test"}}},
		{"workloads without a socket", authn.Config{Audience: audience, Workloads: &authn.Workloads{TrustDomain: trustDomain}}},
		{"workloads without a trust domain", authn.Config{Audience: audience, Workloads: &authn.Workloads{Socket: "unix:///run/spire.sock"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := authn.New(tc.config); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
