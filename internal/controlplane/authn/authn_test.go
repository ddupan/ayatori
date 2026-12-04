package authn_test

import (
	"errors"
	"testing"
	"time"

	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/authz"
)

const (
	audience = "ayatori-dev"
	alice    = "0f6c1d2e-alice"
	workload = "spiffe://lab.example.test/ns/ayatori/sa/cloud-provider"
)

func setUp(t *testing.T) (a *authn.Authenticator, users, workloads *authntest.Issuer) {
	t.Helper()
	users, workloads = authntest.NewIssuer(t), authntest.NewIssuer(t)
	a, err := authn.New(authn.Config{Audience: audience, Users: users.Config(), Workloads: workloads.Config()})
	if err != nil {
		t.Fatal(err)
	}
	return a, users, workloads
}

func TestTokensIdentifyTheirSubject(t *testing.T) {
	a, users, workloads := setUp(t)
	for _, tc := range []struct {
		name  string
		token string
		want  authz.Principal
	}{
		{"user with groups", users.Token(t, authntest.Claims{Subject: alice, Audience: audience, Groups: []string{"ops", "/nested/team"}}),
			authz.User(alice, "ops", "/nested/team")},
		{"user without groups", users.Token(t, authntest.Claims{Subject: alice, Audience: audience}), authz.User(alice)},
		{"workload", workloads.Token(t, authntest.Claims{Subject: workload, Audience: audience}),
			authz.Principal{Subject: "workload:lab.example.test/ns/ayatori/sa/cloud-provider"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := a.Authenticate(t.Context(), tc.token)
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
	a, users, workloads := setUp(t)
	stranger := authntest.NewIssuer(t)
	valid := authntest.Claims{Subject: alice, Audience: audience}
	with := func(change func(*authntest.Claims)) authntest.Claims {
		c := valid
		change(&c)
		return c
	}
	// 合法 token 本身被接受，下面每一项只改变其中一处。
	if _, err := a.Authenticate(t.Context(), users.Token(t, valid)); err != nil {
		t.Fatal("valid token:", err)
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
		{"workload issuer with a non-SPIFFE subject", workloads.Token(t, valid)},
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

func TestConfigurationIsChecked(t *testing.T) {
	users := authntest.NewIssuer(t)
	for _, tc := range []struct {
		name   string
		config authn.Config
	}{
		{"no audience", authn.Config{Users: users.Config()}},
		{"no issuer", authn.Config{Audience: audience}},
		{"plain http issuer", authn.Config{Audience: audience, Users: &authn.Issuer{URL: "http://iam.example.test"}}},
		{"same issuer for users and workloads", authn.Config{Audience: audience, Users: users.Config(), Workloads: users.Config()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := authn.New(tc.config); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
