//go:build integration

package sdk_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/controlplanetest"
	"go.ddupan.top/ayatori/sdk"
)

// TestDiscover：只知道地址与部署方给出的 CA 的客户端得到完整的 Environment，并以它调用 API。
func TestDiscover(t *testing.T) {
	c := start(t)
	trust, err := sdk.TrustCA(c.CA)
	if err != nil {
		t.Fatal(err)
	}
	env, err := sdk.Discover(t.Context(), c.URL, trust)
	if err != nil {
		t.Fatal("discover:", err)
	}
	if env.Endpoint != c.URL || env.Issuer != c.Issuer || env.ClientID != controlplanetest.Audience ||
		string(env.CA) != string(c.CA) {
		t.Fatalf("discovered %+v, want endpoint %s, issuer %s, clientID %s and the server CA",
			env, c.URL, c.Issuer, controlplanetest.Audience)
	}
	client := newClient(t, env, sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))))
	if _, err := client.ListProjects(t.Context()); err != nil {
		t.Fatal("call the API with the discovered environment:", err)
	}

	// 用户比对指纹：trust 看到的是服务端声明的 CA，拒绝时 Discover 失败。
	var seen sdk.CA
	refused := errors.New("fingerprint does not match")
	confirm := func(ca sdk.CA) error { seen = ca; return refused }
	if _, err := sdk.Discover(t.Context(), c.URL, confirm); !errors.Is(err, refused) {
		t.Fatalf("refused CA: got %v", err)
	}
	want, err := sdk.ParseCA(c.CA)
	if err != nil {
		t.Fatal(err)
	}
	if seen.Fingerprint != want.Fingerprint || !strings.HasPrefix(seen.Fingerprint, "sha256:") {
		t.Errorf("trust saw fingerprint %q, want %q", seen.Fingerprint, want.Fingerprint)
	}

	other, err := sdk.TrustCA(selfSignedCA(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sdk.Discover(t.Context(), c.URL, other); err == nil {
		t.Fatal("deployer pinned another CA: got nil error")
	}
	if _, err := sdk.Discover(t.Context(), "http"+strings.TrimPrefix(c.URL, "https"), trust); err == nil {
		t.Fatal("http endpoint: got nil error")
	}
}

// TestDiscoverVerifiesTheServer：服务端声明的 CA 被接受，但证书不是它签发的（中间人）——第二次读取失败；
// 没有声明 CA 时以系统根证书校验，不问 trust。
func TestDiscoverVerifiesTheServer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		discovery api.Discovery
	}{
		{"claims a CA that did not sign its certificate", api.Discovery{ClientID: controlplanetest.Audience,
			CertificateAuthority: api.NewOptString(string(selfSignedCA(t)))}},
		{"claims no CA", api.Discovery{ClientID: controlplanetest.Audience}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				body := map[string]string{"clientID": tc.discovery.ClientID}
				if ca, ok := tc.discovery.CertificateAuthority.Get(); ok {
					body["certificateAuthority"] = ca
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(body)
			}))
			defer server.Close()
			asked := false
			_, err := sdk.Discover(t.Context(), server.URL, func(sdk.CA) error { asked = true; return nil })
			if err == nil || !strings.Contains(err.Error(), "not trusted") {
				t.Fatalf("got %v, want the server certificate rejected", err)
			}
			if _, claimed := tc.discovery.CertificateAuthority.Get(); asked != claimed {
				t.Errorf("trust asked = %t, want %t", asked, claimed)
			}
		})
	}
}

func selfSignedCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other CA"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
