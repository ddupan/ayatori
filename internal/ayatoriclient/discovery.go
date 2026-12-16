package ayatoriclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"go.ddupan.top/ayatori/sdk"
)

// DiscoveryPath 是 apiserver 唯一允许匿名读取的路径（homelab_ayatori 写入 authentication.yaml）。
const DiscoveryPath = "/api/v1/namespaces/kube-public/configmaps/ayatori-login"

// Discover 读取发现信息并固定 CA：第一次请求不校验证书（此时没有可信的 CA），只用来取得 CA；
// trust 通过后以该 CA 校验证书再读一次，issuer 与 client 以第二次的结果为准。
func Discover(ctx context.Context, server string, trust sdk.Trust) (Profile, error) {
	server = strings.TrimRight(server, "/")
	if !strings.HasPrefix(server, "https://") {
		return Profile{}, fmt.Errorf("server must be an https:// URL, got %q", server)
	}
	claimed, err := fetchLogin(ctx, server, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // 只取 CA，信任由 trust 决定
	if err != nil {
		return Profile{}, err
	}
	ca, err := sdk.ParseCA([]byte(claimed.Data["ca.crt"]))
	if err != nil {
		return Profile{}, fmt.Errorf("server published no CA certificate: %w", err)
	}
	if err := trust(ca); err != nil {
		return Profile{}, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.PEM)
	verified, err := fetchLogin(ctx, server, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
	if err != nil {
		return Profile{}, fmt.Errorf("server certificate is not signed by the trusted CA: %w", err)
	}
	p := Profile{Server: server, CertificateAuthority: string(ca.PEM),
		Issuer: verified.Data["issuer"], ClientID: verified.Data["clientID"]}
	if p.Issuer == "" || p.ClientID == "" {
		return Profile{}, errors.New("server published no issuer or clientID: is OIDC enabled for this environment?")
	}
	return p, nil
}

func fetchLogin(ctx context.Context, server string, tlsConfig *tls.Config) (*corev1.ConfigMap, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+DiscoveryPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read %s: %s (does this environment publish Ayatori login discovery?)", DiscoveryPath, resp.Status)
	}
	var cm corev1.ConfigMap
	return &cm, json.NewDecoder(resp.Body).Decode(&cm)
}
