//go:build integration

package main_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/powerdns"
	"go.ddupan.top/ayatori/internal/testenv"
	"go.ddupan.top/ayatori/sdk"
)

const (
	audience    = "ayatori-test"
	admin       = "alice"
	trustDomain = "lab.example.test"
	agent       = "spiffe://lab.example.test/node/lb-1/ayatori-lb-agent"
	zone        = "lb.example.test"
	project     = "team"
	web         = "web"
	vip         = "10.62.0.5"
	host        = "lb-1"
)

// binary 是 TestMain 构建的 ayatori-controlplane：测试启动的是发布的同一个程序。
var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ayatori-controlplane")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binary = filepath.Join(dir, "ayatori-controlplane")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "go build: %v\n%s", err, out)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestServes 按启动参数与 AYATORI_* 环境变量启动主进程：TLS、PostgreSQL（密码只经 PGPASSWORD）、人与 workload
// 的认证、经 powerdns 子进程发布 Hostname、指标；SIGTERM 后主进程与子进程都退出。
func TestServes(t *testing.T) {
	users, spire := authntest.NewIssuer(t), authntest.NewSPIRE(t, trustDomain)
	spire.Serve(t)
	dsn, password := splitPassword(t, testenv.PostgreSQLDatabase(t))
	pdns := testenv.PowerDNSZone(t, zone)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "issuer-ca.pem"), users.Config().CA)
	write(t, filepath.Join(dir, "pdns-api-key"), []byte(testenv.PowerDNSAPIKey+"\n"))
	ca := newCA(t)
	ca.issue(t, dir)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})
	write(t, filepath.Join(dir, "ca.crt"), caPEM)
	port, metrics := testenv.FreePort(t), testenv.FreePort(t)
	process := start(t, []string{
		"--bind-address", "127.0.0.1", "--secure-port", strconv.Itoa(port),
		"--metrics-bind-address", "127.0.0.1:" + strconv.Itoa(metrics),
		"--tls-cert-file", filepath.Join(dir, "tls.crt"), "--tls-private-key-file", filepath.Join(dir, "tls.key"),
		"--discovery-ca-file", filepath.Join(dir, "ca.crt"),
		"--oidc-issuer-url", users.URL, "--oidc-ca-file", filepath.Join(dir, "issuer-ca.pem"),
		"--spiffe-trust-domain", trustDomain,
		"--loadbalancer-host-agent-id", "spiffe://lab.example.test/node/{host}/ayatori-lb-agent",
		"--admins", "user:" + admin,
		// 参数优先于环境变量：环境变量里的地址池不包含 vip，创建会失败。
		"--loadbalancer-vip-pool", "10.62.0.0/24",
		"--loadbalancer-dns-zone", zone,
		"--powerdns-url", pdns, "--powerdns-api-key-file", filepath.Join(dir, "pdns-api-key"),
	}, "PGPASSWORD="+password, "SPIFFE_ENDPOINT_SOCKET="+spire.Socket(),
		"AYATORI_DATABASE_URL="+dsn, "AYATORI_API_AUDIENCE="+audience, "AYATORI_LOADBALANCER_VIP_POOL=10.99.0.0/24")
	base := "https://127.0.0.1:" + strconv.Itoa(port)
	client := ca.client()
	waitServing(t, process, client, base)

	// 只知道地址与 CA 的客户端从发现信息得到 issuer 与 audience。
	trust, err := sdk.TrustCA(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	env, err := sdk.Discover(t.Context(), base, trust)
	if err != nil || env.Issuer != users.URL || env.ClientID != audience {
		t.Fatalf("discovered %+v (%v), want issuer %s and clientID %s", env, err, users.URL, audience)
	}

	token := authntest.Bearer(users.Token(t, claims(admin)))
	c, err := api.NewClient(base, token, api.WithClient(client))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateProject(t.Context(), &api.CreateProject{Name: project}); err != nil {
		t.Fatal("create project:", err)
	}
	if _, err := c.CreateLoadBalancer(t.Context(), &api.CreateLoadBalancer{Name: web, Spec: api.LoadBalancerSpec{
		Address: api.NewOptIPv4(netip.MustParseAddr(vip)),
		Ports:   []api.LoadBalancerPort{{Port: 443, BackendRef: api.BackendRef{Name: web}}},
	}}, api.CreateLoadBalancerParams{Project: project}); err != nil {
		t.Fatal("create loadbalancer:", err)
	}
	hostname := web + "." + project + "." + zone
	eventually(t, "the hostname is published", func() bool {
		lb, err := c.GetLoadBalancer(t.Context(), api.GetLoadBalancerParams{Project: project, Name: web})
		return err == nil && lb.Status.Hostname.Value == hostname
	})
	record, err := powerdns.New(pdns, testenv.PowerDNSAPIKey, zone, http.DefaultClient).Record(t.Context(), hostname)
	if err != nil || len(record) != 1 || record[0] != netip.MustParseAddr(vip) {
		t.Fatalf("zone has %v (%v) for %s, want %s", record, err, hostname, vip)
	}

	agentToken := authntest.Bearer(spire.Token(t, claims(agent)))
	agentClient, err := api.NewClient(base, agentToken, api.WithClient(client))
	if err != nil {
		t.Fatal(err)
	}
	_, err = agentClient.RegisterLoadBalancerHost(t.Context(), api.RegisterLoadBalancerHostParams{Name: host})
	if err != nil {
		t.Fatal("register host:", err)
	}
	eventually(t, "the agent's JWT-SVID is accepted", func() bool {
		return agentClient.HeartbeatLoadBalancerHost(t.Context(), api.HeartbeatLoadBalancerHostParams{Name: host}) == nil
	})

	body := get(t, http.DefaultClient, "http://127.0.0.1:"+strconv.Itoa(metrics)+"/metrics")
	if !strings.Contains(body, "ayatori_authz_projection_lag_revisions") {
		t.Fatalf("metrics lack the projection lag:\n%s", body)
	}

	children := childrenOf(t, process.Process.Pid)
	if len(children) == 0 {
		t.Fatal("no reconciler child process after publishing a hostname")
	}
	stop(t, process)
	for _, pid := range children {
		eventually(t, fmt.Sprintf("reconciler %d exits with the main process", pid), func() bool {
			return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		})
	}
}

// TestReloadsRotatedCertificate：替换证书文件后，新连接拿到新证书，进程不重启。
func TestReloadsRotatedCertificate(t *testing.T) {
	users := authntest.NewIssuer(t)
	dsn, password := splitPassword(t, testenv.PostgreSQLDatabase(t))
	dir := t.TempDir()
	write(t, filepath.Join(dir, "issuer-ca.pem"), users.Config().CA)
	ca := newCA(t)
	first := ca.issue(t, dir)
	port := testenv.FreePort(t)
	process := start(t, nil, "PGPASSWORD="+password,
		"AYATORI_BIND_ADDRESS=127.0.0.1", "AYATORI_SECURE_PORT="+strconv.Itoa(port),
		"AYATORI_TLS_CERT_FILE="+filepath.Join(dir, "tls.crt"), "AYATORI_TLS_PRIVATE_KEY_FILE="+filepath.Join(dir, "tls.key"),
		"AYATORI_DATABASE_URL="+dsn, "AYATORI_API_AUDIENCE="+audience,
		"AYATORI_OIDC_ISSUER_URL="+users.URL, "AYATORI_OIDC_CA_FILE="+filepath.Join(dir, "issuer-ca.pem"),
		"AYATORI_LOADBALANCER_VIP_POOL=10.62.0.0/24")
	addr := "127.0.0.1:" + strconv.Itoa(port)
	waitServing(t, process, ca.client(), "https://"+addr)
	if got := served(t, ca, addr); got.Cmp(first) != 0 {
		t.Fatalf("serves serial %v, want %v", got, first)
	}
	second := ca.issue(t, dir)
	eventually(t, "the rotated certificate is served", func() bool { return served(t, ca, addr).Cmp(second) == 0 })
}

// TestRejectsInvalidConfig：参数或环境变量错误时启动即失败并说明原因，不连接任何后端。
func TestRejectsInvalidConfig(t *testing.T) {
	valid := []string{"--tls-cert-file", "/nonexistent/tls.crt", "--tls-private-key-file", "/nonexistent/tls.key",
		"--database-url", "postgres://ayatori@127.0.0.1:1/ayatori", "--api-audience", "x",
		"--oidc-issuer-url", "https://issuer.example.test", "--loadbalancer-vip-pool", "10.62.0.0/24"}
	dir := t.TempDir()
	notPEM, leaf := filepath.Join(dir, "not-pem"), filepath.Join(dir, "tls.crt")
	write(t, notPEM, []byte("not a certificate"))
	newCA(t).issue(t, dir)
	without := func(flag string) []string {
		i := slices.Index(valid, flag)
		return slices.Delete(slices.Clone(valid), i, i+2)
	}
	for _, tc := range []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{"unknown flag", append(slices.Clone(valid), "--lisen", ":8443"), nil, "lisen"},
		{"unknown environment variable", valid, []string{"AYATORI_DATABSE_URL=postgres://x"}, "AYATORI_DATABSE_URL"},
		{"password in database url", append(without("--database-url"),
			"--database-url", "postgres://ayatori:secret@127.0.0.1:1/ayatori"), nil, "PGPASSFILE"},
		{"no certificate", without("--tls-cert-file"), nil, "tls-cert-file"},
		{"no audience", without("--api-audience"), nil, "api-audience"},
		{"no authentication", without("--oidc-issuer-url"), nil, "spiffe-trust-domain"},
		{"no pool", without("--loadbalancer-vip-pool"), nil, "loadbalancer-vip-pool"},
		{"discovery CA is not PEM", append(slices.Clone(valid), "--discovery-ca-file", notPEM), nil,
			"discovery-ca-file"},
		{"discovery CA is not a CA", append(slices.Clone(valid), "--discovery-ca-file", leaf), nil,
			"not a CA"},
		{"host agent ID without SPIFFE", append(slices.Clone(valid),
			"--loadbalancer-host-agent-id", "spiffe://lab.example.test/node/{host}/a"), nil, "needs --spiffe-trust-domain"},
		{"host agent ID in another trust domain", append(slices.Clone(valid), "--spiffe-trust-domain", "lab.example.test",
			"--loadbalancer-host-agent-id", "spiffe://other.example.test/node/{host}/a"), nil, "trust domain"},
		{"host is not a whole segment", append(slices.Clone(valid), "--spiffe-trust-domain", "lab.example.test",
			"--loadbalancer-host-agent-id", "spiffe://lab.example.test/node-{host}/a"), nil, "whole path segment"},
		{"dns without api key", append(slices.Clone(valid),
			"--loadbalancer-dns-zone", zone, "--powerdns-url", "http://127.0.0.1:1"), nil,
			"powerdns-api-key-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, tc.args...)
			cmd.Env = append([]string{}, tc.env...)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || ctx.Err() != nil {
				t.Fatalf("want a failed start, got %v: %s", err, out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("error does not mention %q:\n%s", tc.want, out)
			}
		})
	}
}

func claims(subject string) authntest.Claims {
	return authntest.Claims{Subject: subject, Audience: audience, Expiry: time.Now().Add(time.Hour)}
}

// splitPassword 把密码从连接串中取出：配置文件里不写密码。
func splitPassword(t *testing.T, dsn string) (string, string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	u.User = url.User(u.User.Username())
	return u.String(), password
}

// start 以 args 启动主进程，环境变量只有 env。
func start(t *testing.T, args []string, env ...string) *exec.Cmd {
	t.Helper()
	var log bytes.Buffer
	cmd := exec.Command(binary, args...)
	cmd.Env = append([]string{}, env...)
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if t.Failed() {
			t.Logf("ayatori-controlplane output:\n%s", log.String())
		}
	})
	return cmd
}

func stop(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("exit after SIGTERM:", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("still running 15s after SIGTERM")
	}
}

func waitServing(t *testing.T, cmd *exec.Cmd, client *http.Client, base string) {
	t.Helper()
	eventually(t, "the API serves over TLS", func() bool {
		if cmd.ProcessState != nil {
			t.Fatal("exited:", cmd.ProcessState)
		}
		resp, err := client.Get(base + "/")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return true
	})
}

func childrenOf(t *testing.T, pid int) []int {
	t.Helper()
	tasks, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", pid))
	if err != nil {
		t.Fatal(err)
	}
	var children []int
	for _, task := range tasks {
		data, err := os.ReadFile(task)
		if err != nil {
			continue
		}
		for field := range strings.FieldsSeq(string(data)) {
			child, err := strconv.Atoi(field)
			if err != nil {
				t.Fatal(err)
			}
			children = append(children, child)
		}
	}
	return children
}

func get(t *testing.T, client *http.Client, target string) string {
	t.Helper()
	resp, err := client.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !condition(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// ca 签发服务端证书；客户端只信任它。
type ca struct {
	key    *ecdsa.PrivateKey
	cert   *x509.Certificate
	serial int64
}

func newCA(t *testing.T) *ca {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &ca{key: key, cert: cert, serial: 1}
}

// issue 为 127.0.0.1 签发新证书，原子地替换 dir 中的 tls.crt 与 tls.key，返回序列号。
func (c *ca) issue(t *testing.T, dir string) *big.Int {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c.serial++
	serial := big.NewInt(c.serial)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: serial,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage: x509.KeyUsageDigitalSignature}, c.cert, key.Public(), c.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	replace(t, filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	replace(t, filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return serial
}

func replace(t *testing.T, path string, data []byte) {
	t.Helper()
	write(t, path+".tmp", data)
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func (c *ca) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(c.cert)
	return pool
}

func (c *ca) client() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: c.pool(), MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

// served 是一次新握手拿到的服务端证书序列号。
func served(t *testing.T, c *ca, addr string) *big.Int {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: c.pool(), MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber
}
