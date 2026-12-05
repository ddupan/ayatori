//go:build integration

package controlplanetest_test

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"testing"

	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/controlplanetest"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/testenv"
)

// TestClientsAuthenticateAsUsersAndWorkloads：只信任 CA 的客户端可以用签发方的 ID token 或经 Workload API
// 取得的 JWT-SVID 调用 API，与外部客户端（如 Terraform provider）的用法相同。
func TestClientsAuthenticateAsUsersAndWorkloads(t *testing.T) {
	const workload = "spiffe://lab.example.test/ci"
	c := controlplanetest.Start(t, controlplanetest.Options{DSN: testenv.PostgreSQLDatabase(t),
		Admins: []string{"user:alice", workload}})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(c.CA) {
		t.Fatal("CA is not PEM")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	httpClient := &http.Client{Transport: transport}

	user, err := api.NewClient(c.URL, authntest.Bearer(c.UserToken(t, "alice")), api.WithClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := user.CreateProject(t.Context(), &api.CreateProject{Name: "team"}); err != nil {
		t.Fatal("user creates a project:", err)
	}

	c.Attest(workload)
	svid, err := workloadapi.FetchJWTSVID(t.Context(), jwtsvid.Params{Audience: controlplanetest.Audience},
		workloadapi.WithAddr(c.SPIFFESocket()))
	if err != nil {
		t.Fatal("fetch JWT-SVID:", err)
	}
	ci, err := api.NewClient(c.URL, authntest.Bearer(svid.Marshal()), api.WithClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ci.GetProject(t.Context(), api.GetProjectParams{Project: "team"}); err != nil {
		t.Fatal("workload reads the project:", err)
	}
}
