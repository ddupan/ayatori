package cli

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/client-go/rest"

	"go.ddupan.top/ayatori/internal/ayatoriclient"
	"go.ddupan.top/ayatori/sdk"
)

// Store 是 CLI 的配置目录（sdk.Store），加上 ADR-0029 迁移完成前连接 kube-apiserver 的凭据与 rest.Config。
type Store struct{ sdk.Store }

// DefaultStore 是 ~/.ayatori。
func DefaultStore() (Store, error) {
	s, err := sdk.DefaultStore()
	return Store{s}, err
}

// Environment 是 profile 中 kube-apiserver 的连接信息。
func Environment(p sdk.Profile) ayatoriclient.Profile {
	return ayatoriclient.Profile{Server: p.Server, CertificateAuthority: p.CertificateAuthority, Issuer: p.Issuer, ClientID: p.ClientID}
}

// NewProfile 是 `ayatori config add` 写入的 profile：发现得到的环境与固定的认证方法。
func NewProfile(e ayatoriclient.Profile, auth string) sdk.Profile {
	return sdk.Profile{Server: e.Server, CertificateAuthority: e.CertificateAuthority, Issuer: e.Issuer, ClientID: e.ClientID, Auth: auth}
}

// Token 返回连接 apiserver 用的 bearer token。profile 指定了方法就只用它；否则依次：
//  1. 已保存的登录（人显式 `ayatori login`，优先于机器的环境身份；过期时报错而不换身份）；
//  2. 机器身份（sdk.SPIFFE）。
//
// 与 sdk.Store.Profile 的选择相同，但用调用方给出的 p 而不读配置文件；CLI 改用原生 API（ADR-0029 迁移
// 第 5 步）后由后者取代。
//
// audience 都是环境的 audience（发现信息里的 clientID），apiserver 对每个 issuer 只认它。
func (s Store) Token(ctx context.Context, name string, p sdk.Profile) (string, error) {
	switch p.Auth {
	case sdk.AuthOIDC:
		return s.IDToken(ctx, name, p)
	case sdk.AuthSPIFFE:
		return sdk.SPIFFE("").Token(ctx, sdk.Environment{ClientID: p.ClientID})
	case "":
	default:
		return "", fmt.Errorf("environment %s: unknown auth method %q", name, p.Auth)
	}
	if s.LoggedIn(name) {
		return s.IDToken(ctx, name, p)
	}
	token, err := sdk.SPIFFE("").Token(ctx, sdk.Environment{ClientID: p.ClientID})
	if errors.Is(err, sdk.ErrNoMachineIdentity) {
		return "", fmt.Errorf("%w to %s: no saved login and no machine identity; run `ayatori login`", sdk.ErrNotLoggedIn, name)
	}
	return token, err
}

// RESTConfig 以 Token 选出的凭据连接 profile 的 apiserver。
func (s Store) RESTConfig(ctx context.Context, name string, p sdk.Profile) (*rest.Config, error) {
	return ayatoriclient.RESTConfig(ctx, Environment(p), func(ctx context.Context) (string, error) {
		return s.Token(ctx, name, p)
	})
}
