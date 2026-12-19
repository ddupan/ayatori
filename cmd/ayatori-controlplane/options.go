package main

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/pflag"
	cliflag "k8s.io/component-base/cli/flag"

	"go.ddupan.top/ayatori/internal/controlplane/app"
	"go.ddupan.top/ayatori/internal/controlplane/authn"
	"go.ddupan.top/ayatori/internal/controlplane/dnsplugin"
	"go.ddupan.top/ayatori/internal/controlplane/server"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/sdk"
)

// envPrefix 前缀的环境变量对应同名参数：--database-url 即 AYATORI_DATABASE_URL。参数优先。
const envPrefix = "AYATORI_"

// options 是主进程的启动参数，按 kube-apiserver 的方式分组（cmd/kube-apiserver/app/options）：每组注册自己的参数并
// 校验自己。
type options struct {
	serving        servingOptions
	database       databaseOptions
	authentication authenticationOptions
	authorization  authorizationOptions
	audit          auditOptions
	loadBalancer   loadBalancerOptions
	metrics        metricsOptions
}

func newOptions() *options {
	return &options{
		serving: servingOptions{BindAddress: net.IPv4zero, SecurePort: 8443},
		audit:   auditOptions{Retention: 400 * 24 * time.Hour},
		metrics: metricsOptions{BindAddress: "0"},
	}
}

func (o *options) flags() cliflag.NamedFlagSets {
	var fss cliflag.NamedFlagSets
	o.serving.addFlags(fss.FlagSet("secure serving"))
	o.database.addFlags(fss.FlagSet("database"))
	o.authentication.addFlags(fss.FlagSet("authentication"))
	o.authorization.addFlags(fss.FlagSet("authorization"))
	o.audit.addFlags(fss.FlagSet("audit"))
	o.loadBalancer.addFlags(fss.FlagSet("loadbalancer"))
	o.metrics.addFlags(fss.FlagSet("metrics"))
	return fss
}

// fromEnv 为命令行没有给出的参数取 AYATORI_* 环境变量的值。没有对应参数的 AYATORI_* 变量是拼写错误，拒绝启动。
func fromEnv(fs *pflag.FlagSet, environ []string) error {
	var errs []error
	known := map[string]bool{}
	fs.VisitAll(func(f *pflag.Flag) {
		name := envName(f.Name)
		known[name] = true
		value, ok := os.LookupEnv(name)
		if !ok || f.Changed {
			return
		}
		if err := fs.Set(f.Name, value); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	})
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, envPrefix) && !known[name] {
			errs = append(errs, fmt.Errorf("%s does not name a flag", name))
		}
	}
	return errors.Join(errs...)
}

func envName(flag string) string {
	return envPrefix + strings.ToUpper(strings.ReplaceAll(flag, "-", "_"))
}

func (o *options) validate() error {
	return errors.Join(slices.Concat(o.serving.validate(), o.database.validate(), o.authentication.validate(),
		o.loadBalancer.validate(), o.hostAgentsErr())...)
}

// hostAgents 是 --loadbalancer-host-agent-id 的模板，须在 --spiffe-trust-domain 中：agent 以 JWT-SVID 认证。
func (o *options) hostAgents() (server.HostAgents, error) {
	if o.loadBalancer.HostAgentID == "" {
		return server.HostAgents{}, nil
	}
	if o.authentication.SPIFFETrustDomain == "" {
		return server.HostAgents{}, errors.New("--loadbalancer-host-agent-id needs --spiffe-trust-domain")
	}
	agents, err := server.ParseHostAgents(o.loadBalancer.HostAgentID, o.authentication.SPIFFETrustDomain)
	if err != nil {
		return server.HostAgents{}, fmt.Errorf("--loadbalancer-host-agent-id: %w", err)
	}
	return agents, nil
}

func (o *options) hostAgentsErr() []error {
	if _, err := o.hostAgents(); err != nil {
		return []error{err}
	}
	return nil
}

// config 读取参数引用的文件，组装控制面。
func (o *options) config(registry prometheus.Registerer, logger *slog.Logger) (app.Config, *dnsplugin.Client, error) {
	authentication, err := o.authentication.config()
	if err != nil {
		return app.Config{}, nil, err
	}
	discoveryCA, err := o.serving.discoveryCA()
	if err != nil {
		return app.Config{}, nil, err
	}
	hostAgents, err := o.hostAgents()
	if err != nil {
		return app.Config{}, nil, err
	}
	config := app.Config{DSN: o.database.URL, Pool: address.Pool{Prefix: o.loadBalancer.VIPPool.Prefix},
		Authentication: authentication, DiscoveryCA: discoveryCA, Admins: o.authorization.Admins, HostAgents: hostAgents,
		AuditRetention: o.audit.Retention, Logger: logger}
	config.Projection.Metrics = registry
	dns, err := o.loadBalancer.dns(logger)
	if err != nil {
		return app.Config{}, nil, err
	}
	if dns != nil {
		config.LoadBalancer.DNS, config.LoadBalancer.Zone = dns, o.loadBalancer.DNSZone
	}
	return config, dns, nil
}

type servingOptions struct {
	BindAddress net.IP
	SecurePort  int
	CertFile    string
	KeyFile     string
	// DiscoveryCAFile 是发现信息中公布的 CA。
	DiscoveryCAFile string
}

func (s *servingOptions) addFlags(fs *pflag.FlagSet) {
	fs.IPVar(&s.BindAddress, "bind-address", s.BindAddress, "监听 API 的地址")
	fs.IntVar(&s.SecurePort, "secure-port", s.SecurePort, "以 HTTPS 提供 API 的端口")
	fs.StringVar(&s.CertFile, "tls-cert-file", s.CertFile, "服务端证书（PEM，可含中间证书）；文件变化后新连接使用新证书")
	fs.StringVar(&s.KeyFile, "tls-private-key-file", s.KeyFile, "与 --tls-cert-file 对应的私钥（PEM）")
	fs.StringVar(&s.DiscoveryCAFile, "discovery-ca-file", s.DiscoveryCAFile,
		"在发现信息（GET /v1/discovery）中公布的服务端证书 CA（PEM），客户端确认其指纹后信任它；"+
			"服务端证书由系统信任的 CA 签发时不需要")
}

// discoveryCA 读取 --discovery-ca-file：只含 CA 证书的 PEM。
func (s *servingOptions) discoveryCA() ([]byte, error) {
	if s.DiscoveryCAFile == "" {
		return nil, nil
	}
	data, err := os.ReadFile(s.DiscoveryCAFile)
	if err != nil {
		return nil, fmt.Errorf("--discovery-ca-file: %w", err)
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("--discovery-ca-file %s: want one PEM certificate", s.DiscoveryCAFile)
	}
	if cert, err := x509.ParseCertificate(block.Bytes); err != nil || !cert.IsCA {
		return nil, fmt.Errorf("--discovery-ca-file %s: not a CA certificate", s.DiscoveryCAFile)
	}
	return data, nil
}

func (s *servingOptions) address() string {
	return net.JoinHostPort(s.BindAddress.String(), strconv.Itoa(s.SecurePort))
}

func (s *servingOptions) validate() []error {
	var errs []error
	if s.SecurePort < 1 || s.SecurePort > 65535 {
		errs = append(errs, errors.New("--secure-port must be between 1 and 65535"))
	}
	if s.CertFile == "" || s.KeyFile == "" {
		errs = append(errs, errors.New("--tls-cert-file and --tls-private-key-file are required"))
	}
	return errs
}

type databaseOptions struct {
	URL string
}

func (d *databaseOptions) addFlags(fs *pflag.FlagSet) {
	fs.StringVar(&d.URL, "database-url", d.URL,
		"控制面的 PostgreSQL（postgres:// URL）；不含密码，密码经 PGPASSFILE 或 PGPASSWORD 给出")
}

func (d *databaseOptions) validate() []error {
	u, err := url.Parse(d.URL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return []error{errors.New("--database-url must be a postgres:// URL")}
	}
	if _, set := u.User.Password(); set || u.Query().Has("password") {
		return []error{errors.New("--database-url must not contain the password: use PGPASSFILE or PGPASSWORD")}
	}
	return nil
}

type authenticationOptions struct {
	Audience          string
	OIDCIssuerURL     string
	OIDCCAFile        string
	SPIFFETrustDomain string
}

func (a *authenticationOptions) addFlags(fs *pflag.FlagSet) {
	fs.StringVar(&a.Audience, "api-audience", a.Audience,
		"环境的 clientID：人的 ID token 与 workload 的 JWT-SVID 的 audience 都必须包含它")
	fs.StringVar(&a.OIDCIssuerURL, "oidc-issuer-url", a.OIDCIssuerURL,
		"签发人的 ID token 的 OIDC issuer（iam-login），只接受 https://")
	fs.StringVar(&a.OIDCCAFile, "oidc-ca-file", a.OIDCCAFile, "校验 OIDC issuer TLS 证书的 CA（PEM）；为空时用系统根证书")
	fs.StringVar(&a.SPIFFETrustDomain, "spiffe-trust-domain", a.SPIFFETrustDomain,
		"接受这个信任域的 JWT-SVID；bundle 取自本机 SPIRE agent（SPIFFE_ENDPOINT_SOCKET）")
}

func (a *authenticationOptions) validate() []error {
	var errs []error
	if a.Audience == "" {
		errs = append(errs, errors.New("--api-audience is required"))
	}
	if a.OIDCIssuerURL == "" && a.SPIFFETrustDomain == "" {
		errs = append(errs, errors.New("at least one of --oidc-issuer-url and --spiffe-trust-domain is required"))
	}
	if a.OIDCIssuerURL == "" && a.OIDCCAFile != "" {
		errs = append(errs, errors.New("--oidc-ca-file needs --oidc-issuer-url"))
	}
	return errs
}

func (a *authenticationOptions) config() (authn.Config, error) {
	config := authn.Config{Audience: a.Audience}
	if a.OIDCIssuerURL != "" {
		config.Users = &authn.Issuer{URL: a.OIDCIssuerURL}
		if a.OIDCCAFile != "" {
			ca, err := os.ReadFile(a.OIDCCAFile)
			if err != nil {
				return authn.Config{}, fmt.Errorf("--oidc-ca-file: %w", err)
			}
			config.Users.CA = ca
		}
	}
	if a.SPIFFETrustDomain != "" {
		config.Workloads = &authn.Workloads{Socket: sdk.SPIFFEEndpoint(), TrustDomain: a.SPIFFETrustDomain}
	}
	return config, nil
}

type authorizationOptions struct {
	Admins []string
}

func (a *authorizationOptions) addFlags(fs *pflag.FlagSet) {
	fs.StringSliceVar(&a.Admins, "admins", a.Admins, "始终拥有全部权限的主体，如 group:ayatori-admins")
}

type auditOptions struct {
	Retention time.Duration
}

func (a *auditOptions) addFlags(fs *pflag.FlagSet) {
	fs.DurationVar(&a.Retention, "audit-retention", a.Retention, "审计记录的保留期")
}

type loadBalancerOptions struct {
	VIPPool         prefix
	DNSZone         string
	PowerDNSURL     string
	PowerDNSKeyFile string
	HostAgentID     string
}

func (l *loadBalancerOptions) addFlags(fs *pflag.FlagSet) {
	fs.Var(&l.VIPPool, "loadbalancer-vip-pool", "LoadBalancer 的 VIP 地址池（CIDR）")
	fs.StringVar(&l.DNSZone, "loadbalancer-dns-zone", l.DNSZone, "发布 Hostname 的 zone；为空时不维护 Hostname")
	fs.StringVar(&l.PowerDNSURL, "powerdns-url", l.PowerDNSURL, "管理 --loadbalancer-dns-zone 的 PowerDNS API")
	fs.StringVar(&l.PowerDNSKeyFile, "powerdns-api-key-file", l.PowerDNSKeyFile, "PowerDNS 的 API key 所在的文件")
	fs.StringVar(&l.HostAgentID, "loadbalancer-host-agent-id", l.HostAgentID,
		"LB 主机 agent 的 SPIFFE ID 模板，{host} 是主机名，如 spiffe://ddupan.top/node/{host}/ayatori-lb-agent；"+
			"SPIFFE ID 符合它的 agent 注册自己的主机。为空时没有主机能注册")
}

func (l *loadBalancerOptions) validate() []error {
	var errs []error
	if !l.VIPPool.IsValid() {
		errs = append(errs, errors.New("--loadbalancer-vip-pool is required"))
	}
	if l.DNSZone != "" && (l.PowerDNSURL == "" || l.PowerDNSKeyFile == "") {
		errs = append(errs, errors.New("--loadbalancer-dns-zone needs --powerdns-url and --powerdns-api-key-file"))
	}
	if l.DNSZone == "" && (l.PowerDNSURL != "" || l.PowerDNSKeyFile != "") {
		errs = append(errs, errors.New("--powerdns-url and --powerdns-api-key-file need --loadbalancer-dns-zone"))
	}
	return errs
}

// dns 是发布 Hostname 的 powerdns 子进程：本二进制的 reconciler 子命令，不继承主进程的环境变量。
func (l *loadBalancerOptions) dns(logger *slog.Logger) (*dnsplugin.Client, error) {
	if l.DNSZone == "" {
		return nil, nil
	}
	key, err := os.ReadFile(l.PowerDNSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("--powerdns-api-key-file: %w", err)
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return dnsplugin.New(dnsplugin.Config{
		Command: func() *exec.Cmd {
			cmd := exec.Command(self, reconcilerCommand, powerDNSCommand) //nolint:gosec // 本二进制自身
			cmd.Env = []string{}
			return cmd
		},
		URL:    l.PowerDNSURL,
		APIKey: strings.TrimSpace(string(key)),
		Zone:   strings.TrimSuffix(l.DNSZone, "."),
		Logger: logger,
	}), nil
}

type metricsOptions struct {
	BindAddress string
}

func (m *metricsOptions) addFlags(fs *pflag.FlagSet) {
	fs.StringVar(&m.BindAddress, "metrics-bind-address", m.BindAddress, "以 HTTP 提供 /metrics 的地址；0 关闭")
}

// prefix 是 netip.Prefix 的 pflag 值。
type prefix struct{ netip.Prefix }

func (p *prefix) Set(s string) (err error) {
	p.Prefix, err = netip.ParsePrefix(s)
	return err
}

func (p *prefix) Type() string { return "cidr" }

func (p *prefix) String() string {
	if !p.IsValid() {
		return ""
	}
	return p.Prefix.String()
}
