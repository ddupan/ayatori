package sdk

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"go.ddupan.top/ayatori/api/controlplane"
)

// CA 是服务端在发现信息中声明的 CA，在调用方确认之前不可信。
type CA struct {
	PEM []byte
	// Fingerprint 是 sha256:<SubjectPublicKeyInfo 的十六进制摘要>，与 kubeadm 的 CA 指纹相同。
	Fingerprint string
	Subject     string
}

// Trust 决定是否信任服务端声明的 CA：与部署方给出的 CA 比对（TrustCA），或请用户确认指纹。
type Trust func(CA) error

// TrustCA 只信任部署方给出的 CA（PEM）：无人值守的调用方不首次信任（TOFU）。
func TrustCA(pinned []byte) (Trust, error) {
	want, err := ParseCA(pinned)
	if err != nil {
		return nil, err
	}
	return func(ca CA) error {
		if ca.Fingerprint != want.Fingerprint {
			return fmt.Errorf("server CA %s is not the configured CA %s", ca.Fingerprint, want.Fingerprint)
		}
		return nil
	}, nil
}

// ParseCA 读取 PEM 中的第一张证书。
func ParseCA(data []byte) (CA, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return CA{}, errors.New("no PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return CA{}, err
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return CA{PEM: pem.EncodeToMemory(block), Fingerprint: "sha256:" + hex.EncodeToString(sum[:]),
		Subject: cert.Subject.String()}, nil
}

// discoveryTimeout 限制每次读取发现信息。
const discoveryTimeout = 30 * time.Second

// Discover 读取 endpoint 的发现信息（GET /v1/discovery）。第一次读取不校验证书，只用来取得服务端声明的 CA；
// trust 接受它之后以它校验证书再读一次，结果以第二次为准。没有声明 CA 时以系统根证书校验，不调用 trust。
func Discover(ctx context.Context, endpoint string, trust Trust) (Environment, error) {
	if u, err := url.Parse(endpoint); err != nil || u.Scheme != "https" || u.Host == "" {
		return Environment{}, fmt.Errorf("endpoint %q: want https://host[:port]", endpoint)
	}
	claimed, err := discover(ctx, endpoint, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // 只取 CA，信任由 trust 决定
	if err != nil {
		return Environment{}, err
	}
	verify := &tls.Config{MinVersion: tls.VersionTLS12}
	var ca []byte
	if pemCA, ok := claimed.CertificateAuthority.Get(); ok {
		c, err := ParseCA([]byte(pemCA))
		if err != nil {
			return Environment{}, fmt.Errorf("server published an invalid CA: %w", err)
		}
		if err := trust(c); err != nil {
			return Environment{}, err
		}
		ca = c.PEM
		verify.RootCAs = x509.NewCertPool()
		verify.RootCAs.AppendCertsFromPEM(ca)
	}
	verified, err := discover(ctx, endpoint, verify)
	if err != nil {
		return Environment{}, fmt.Errorf("server certificate is not trusted: %w", err)
	}
	return Environment{Endpoint: endpoint, CA: ca, Issuer: verified.Issuer.Or(""), ClientID: verified.ClientID}, nil
}

func discover(ctx context.Context, endpoint string, config *tls.Config) (*controlplane.Discovery, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = config
	defer transport.CloseIdleConnections()
	// getDiscovery 不需要认证，生成的客户端不会调用 SecuritySource。
	client, err := controlplane.NewClient(endpoint, nil,
		controlplane.WithClient(&http.Client{Transport: transport, Timeout: discoveryTimeout}))
	if err != nil {
		return nil, err
	}
	d, err := client.GetDiscovery(ctx)
	if err != nil {
		return nil, fmt.Errorf("read %s/v1/discovery: %w", endpoint, err)
	}
	return d, nil
}
