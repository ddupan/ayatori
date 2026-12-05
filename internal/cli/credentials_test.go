package cli

import (
	"context"
	"testing"

	"go.ddupan.top/ayatori/internal/ayatoriclient/ayatoriclienttest"
	"go.ddupan.top/ayatori/sdk"
)

// humanUser 是测试 issuer 登录的人在 apiserver 看来的用户名；nodeID 是测试 Workload API 发给调用方的 SPIFFE ID。
const humanUser, nodeID = "oidc:alice", "spiffe://test.example/node/a"

// assertWorkloadIdentity：没有保存的登录时用 SPIFFE 身份；有登录时人的登录优先；profile 指定 spiffe 时
// 只用 SPIFFE。logged 是已登录的 store。
func assertWorkloadIdentity(t *testing.T, ctx context.Context, logged Store, p sdk.Profile, spire *ayatoriclienttest.SPIRE) {
	t.Setenv("SPIFFE_ENDPOINT_SOCKET", spire.WorkloadAPI(t))
	whoami := func(t *testing.T, s Store, p sdk.Profile) string {
		t.Helper()
		config, err := s.RESTConfig(ctx, "test", p)
		if err != nil {
			t.Fatal(err)
		}
		user, err := WhoAmI(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		return user.Username
	}
	if got := whoami(t, Store{sdk.Store{Dir: t.TempDir()}}, p); got != nodeID {
		t.Errorf("without a saved login: user %q, want %q", got, nodeID)
	}
	if got := whoami(t, logged, p); got != humanUser {
		t.Errorf("with a saved login: user %q, want oidc:alice", got)
	}
	pinned := p
	pinned.Auth = sdk.AuthSPIFFE
	if got := whoami(t, logged, pinned); got != nodeID {
		t.Errorf("auth pinned to spiffe: user %q, want %q", got, nodeID)
	}
}
