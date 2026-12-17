//go:build integration

package sdk_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	api "go.ddupan.top/ayatori/api/controlplane"
	"go.ddupan.top/ayatori/controlplanetest"
	"go.ddupan.top/ayatori/internal/controlplane/authn/authntest"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/testenv"
	"go.ddupan.top/ayatori/sdk"
)

const (
	workload = "spiffe://lab.example.test/ci"
	alice    = "user:alice"
	bob      = "user:bob"
	web      = "web"
)

func start(t *testing.T) *controlplanetest.ControlPlane {
	t.Helper()
	return controlplanetest.Start(t, controlplanetest.Options{DSN: testenv.PostgreSQLDatabase(t),
		Admins: []string{alice, bob, workload}})
}

func environment(c *controlplanetest.ControlPlane) sdk.Environment {
	return sdk.Environment{Endpoint: c.URL, CA: c.CA, ClientID: controlplanetest.Audience}
}

func newClient(t *testing.T, env sdk.Environment, opts ...sdk.Option) *sdk.Client {
	t.Helper()
	client, err := sdk.New(env, opts...)
	if err != nil {
		t.Fatal("sdk.New:", err)
	}
	return client
}

// creator 返回创建 project 的主体，取自审计记录。
func creator(t *testing.T, admin *sdk.Client, project string) string {
	t.Helper()
	records, err := admin.ListPlatformAuditRecords(t.Context(), api.ListPlatformAuditRecordsParams{
		Target: api.NewOptString("projects/" + project)})
	if err != nil {
		t.Fatal("list audit records:", err)
	}
	for _, r := range records.Items {
		if r.Operation == "createProject" && r.Decision == api.AuditRecordDecisionAllowed {
			return r.Subject
		}
	}
	t.Fatalf("no allowed createProject for %s in %+v", project, records.Items)
	return ""
}

// countingCredentials 依次返回 tokens 中的 token，最后一个重复使用，并记录调用次数。
type countingCredentials struct {
	mu     sync.Mutex
	tokens []string
	calls  int
}

func (c *countingCredentials) Token(context.Context, sdk.Environment) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.tokens[min(c.calls, len(c.tokens))-1], nil
}

func (c *countingCredentials) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestExplicitCredentials(t *testing.T) {
	c := start(t)
	c.Attest(workload)
	profiles := sdk.Store{Dir: t.TempDir()}
	writeLogin(t, profiles, "dev", sdk.Profile{ClientID: controlplanetest.Audience}, c.UserToken(t, "bob"))
	admin := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))))

	for _, tc := range []struct {
		project     string
		credentials sdk.Credentials
		subject     string
	}{
		{"token", sdk.Token(c.UserToken(t, "alice")), alice},
		{"profile", profiles.Profile("dev"), bob},
		{"spiffe", sdk.SPIFFE(c.SPIFFESocket()), workload},
	} {
		client := newClient(t, environment(c), sdk.WithCredentials(tc.credentials))
		if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: api.Name(tc.project)}); err != nil {
			t.Fatalf("%s: create project: %v", tc.project, err)
		}
		if got := creator(t, admin, tc.project); got != tc.subject {
			t.Errorf("%s: project created by %s, want %s", tc.project, got, tc.subject)
		}
	}

	// profile 的 clientID 是另一个环境的 audience：拒绝，不把这个环境的 token 发给别的环境。
	writeLogin(t, profiles, "prod", sdk.Profile{ClientID: "ayatori-prod"}, c.UserToken(t, "bob"))
	client := newClient(t, environment(c), sdk.WithCredentials(profiles.Profile("prod")))
	if _, err := client.ListProjects(t.Context()); err == nil ||
		!strings.Contains(err.Error(), "ayatori-prod") {
		t.Errorf("profile for another environment: got %v, want audience mismatch", err)
	}
}

// writeLogin 写入 name 这个 profile 与 `ayatori login` 保存的 ID token。
func writeLogin(t *testing.T, profiles sdk.Store, name string, p sdk.Profile, idToken string) {
	t.Helper()
	config, err := profiles.Load()
	if err != nil {
		t.Fatal(err)
	}
	if config.Profiles == nil {
		config.Profiles = map[string]sdk.Profile{}
	}
	config.Profiles[name] = p
	if config.Current == "" {
		config.Current = name
	}
	if err := profiles.Save(config); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{"idToken": idToken})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(profiles.Dir, "tokens"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles.Dir, "tokens", name+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestDefaultCredentials：AYATORI_TOKEN，然后 CLI 的 profile，然后 SPIFFE；只在来源不存在时才看下一个，
// 存在但不可用的来源是错误。
func TestDefaultCredentials(t *testing.T) {
	c := start(t)
	c.Attest(workload)
	admin := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))))
	_, defaultSocket := os.Stat("/run/spire/agent-sockets/spire-agent.sock")

	type setup struct {
		token, profile, socket string
		// login 在 HOME 下写入当前 profile dev（bob 登录）。
		login bool
	}
	for _, tc := range []struct {
		name    string
		setup   setup
		subject string
		// newErr、callErr 是 sdk.New 或第一次调用的错误应包含的文字。
		newErr, callErr string
	}{
		{name: "token first", setup: setup{token: c.UserToken(t, "alice"), login: true, socket: c.SPIFFESocket()},
			subject: alice},
		{name: "profile before spiffe", setup: setup{login: true, socket: c.SPIFFESocket()}, subject: bob},
		{name: "named profile", setup: setup{login: true, profile: "dev"}, subject: bob},
		{name: "spiffe", setup: setup{socket: c.SPIFFESocket()}, subject: workload},
		{name: "named profile missing", setup: setup{profile: "staging", socket: c.SPIFFESocket()},
			newErr: `unknown environment "staging"`},
		{name: "socket set but unreachable", setup: setup{socket: "unix://" + filepath.Join(t.TempDir(), "none.sock")},
			callErr: "JWT-SVID"},
		{name: "nothing", newErr: "no credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "nothing" && defaultSocket == nil {
				t.Skip("this host runs spire-agent at the default socket")
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("AYATORI_TOKEN", tc.setup.token)
			t.Setenv("AYATORI_PROFILE", tc.setup.profile)
			t.Setenv("SPIFFE_ENDPOINT_SOCKET", tc.setup.socket)
			if tc.setup.login {
				writeLogin(t, sdk.Store{Dir: filepath.Join(home, ".ayatori")}, "dev",
					sdk.Profile{ClientID: controlplanetest.Audience}, c.UserToken(t, "bob"))
			}

			client, err := sdk.New(environment(c))
			if tc.newErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.newErr) {
					t.Fatalf("sdk.New: got %v, want error containing %q", err, tc.newErr)
				}
				return
			}
			if err != nil {
				t.Fatal("sdk.New:", err)
			}
			project := strings.ReplaceAll(tc.name, " ", "-")
			_, err = client.CreateProject(t.Context(), &api.CreateProject{Name: api.Name(project)})
			if tc.callErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.callErr) {
					t.Fatalf("create project: got %v, want error containing %q", err, tc.callErr)
				}
				return
			}
			if err != nil {
				t.Fatal("create project:", err)
			}
			if got := creator(t, admin, project); got != tc.subject {
				t.Errorf("project created by %s, want %s", got, tc.subject)
			}
		})
	}
}

// TestCachesTokens：token 在过期前一分钟内不再复用；被拒绝（401）时换一次 token 重试。
func TestCachesTokens(t *testing.T) {
	c := start(t)
	call := func(client *sdk.Client) error {
		_, err := client.ListProjects(t.Context())
		return err
	}

	long := &countingCredentials{tokens: []string{c.UserToken(t, "alice")}}
	client := newClient(t, environment(c), sdk.WithCredentials(long))
	for range 3 {
		if err := call(client); err != nil {
			t.Fatal(err)
		}
	}
	if long.Calls() != 1 {
		t.Errorf("token valid for an hour: fetched %d times for 3 requests, want 1", long.Calls())
	}

	short := &countingCredentials{tokens: []string{c.UserTokenUntil(t, time.Now().Add(30*time.Second), "alice")}}
	client = newClient(t, environment(c), sdk.WithCredentials(short))
	for range 3 {
		if err := call(client); err != nil {
			t.Fatal(err)
		}
	}
	if short.Calls() != 3 {
		t.Errorf("token expiring in 30s: fetched %d times for 3 requests, want 3", short.Calls())
	}

	// 另一个签发方的 token：本地看来有效，服务端拒绝。
	stranger := authntest.NewIssuer(t).Token(t, authntest.Claims{Subject: "alice",
		Audience: controlplanetest.Audience, Expiry: time.Now().Add(time.Hour)})
	rejected := &countingCredentials{tokens: []string{stranger, c.UserToken(t, "alice")}}
	client = newClient(t, environment(c), sdk.WithCredentials(rejected))
	if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: "after-401"}); err != nil {
		t.Fatal("request retried with a new token:", err)
	}
	if rejected.Calls() != 2 {
		t.Errorf("rejected token: fetched %d times, want 2", rejected.Calls())
	}

	always := &countingCredentials{tokens: []string{stranger}}
	client = newClient(t, environment(c), sdk.WithCredentials(always))
	var problem *api.ProblemStatusCode
	if err := call(client); !errors.As(err, &problem) || problem.StatusCode != http.StatusUnauthorized {
		t.Fatalf("always rejected: got %v, want 401", err)
	}
	if always.Calls() != 2 {
		t.Errorf("always rejected: fetched %d times, want 2 (one retry)", always.Calls())
	}
}

// faults 是控制面前的反向代理：inject 为某个请求返回响应时，请求不到达控制面。
type faults struct {
	mu     sync.Mutex
	inject func(r *http.Request, hits int) (status int, retryAfter string)
	hits   map[string]int
	agents []string
}

func (f *faults) hitsFor(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[method+" "+path]
}

func proxy(t *testing.T, c *controlplanetest.ControlPlane, f *faults) sdk.Environment {
	t.Helper()
	target, err := url.Parse(c.URL)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(c.CA)
	upstream := httputil.NewSingleHostReverseProxy(target)
	upstream.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	f.hits = map[string]int{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		key := r.Method + " " + r.URL.Path
		f.hits[key]++
		hits := f.hits[key]
		f.agents = append(f.agents, r.UserAgent())
		inject := f.inject
		f.mu.Unlock()
		if inject != nil {
			if status, retryAfter := inject(r, hits); status != 0 {
				if retryAfter != "" {
					w.Header().Set("Retry-After", retryAfter)
				}
				http.Error(w, http.StatusText(status), status)
				return
			}
		}
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return sdk.Environment{Endpoint: server.URL, ClientID: controlplanetest.Audience,
		CA: certificatePEM(server.Certificate().Raw)}
}

func certificatePEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// TestRetries：幂等请求在 502/503/504 与 429 时重试，按 Retry-After 等待；POST 只在 429 时重试；冲突不重试。
func TestRetries(t *testing.T) {
	c := start(t)
	f := &faults{}
	env := proxy(t, c, f)
	client := newClient(t, env, sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))),
		sdk.WithUserAgent("terraform-provider-homelab/1.2.3"))
	set := func(inject func(*http.Request, int) (int, string)) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.inject = inject
	}

	set(func(r *http.Request, hits int) (int, string) {
		if r.Method == http.MethodGet && hits <= 2 {
			return http.StatusServiceUnavailable, "0"
		}
		return 0, ""
	})
	if _, err := client.ListProjects(t.Context()); err != nil {
		t.Fatal("GET after two 503s:", err)
	}
	if got := f.hitsFor(http.MethodGet, "/v1/projects"); got != 3 {
		t.Errorf("GET: %d attempts, want 3", got)
	}

	set(func(r *http.Request, hits int) (int, string) {
		if r.Method == http.MethodGet && hits <= 1 {
			return http.StatusBadGateway, "" // 没有 Retry-After：指数退避
		}
		return 0, ""
	})
	if _, err := client.GetProject(t.Context(), api.GetProjectParams{Project: "missing"}); !sdk.IsNotFound(err) {
		t.Fatalf("GET after a 502: got %v, want 404 from the control plane", err)
	}

	set(func(r *http.Request, _ int) (int, string) {
		if r.Method == http.MethodPost {
			return http.StatusServiceUnavailable, "0"
		}
		return 0, ""
	})
	if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: web}); err == nil {
		t.Fatal("POST answered 503: got nil error")
	}
	if got := f.hitsFor(http.MethodPost, "/v1/projects"); got != 1 {
		t.Errorf("POST answered 503: %d attempts, want 1 (the request may have been applied)", got)
	}

	set(func(r *http.Request, hits int) (int, string) {
		if r.Method == http.MethodPost && hits <= 2 {
			return http.StatusTooManyRequests, "0"
		}
		return 0, ""
	})
	if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: web}); err != nil {
		t.Fatal("POST after a 429: request body must be resent:", err)
	}
	if _, err := client.GetProject(t.Context(), api.GetProjectParams{Project: web}); err != nil {
		t.Fatal("project created by the retried POST:", err)
	}

	set(nil)
	before := f.hitsFor(http.MethodPost, "/v1/projects")
	if _, err := client.CreateProject(t.Context(), &api.CreateProject{Name: web}); !sdk.IsConflict(err) {
		t.Fatalf("create existing project: got %v, want conflict", err)
	}
	if got := f.hitsFor(http.MethodPost, "/v1/projects") - before; got != 1 {
		t.Errorf("conflict: %d attempts, want 1", got)
	}

	set(func(r *http.Request, _ int) (int, string) {
		if r.Method == http.MethodGet {
			return http.StatusServiceUnavailable, "3600"
		}
		return 0, ""
	})
	started := time.Now()
	if _, err := client.GetProject(t.Context(), api.GetProjectParams{Project: web}); err == nil {
		t.Fatal("Retry-After an hour: got nil error")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("Retry-After an hour: waited %s, want the 503 returned at once", elapsed)
	}

	set(func(r *http.Request, _ int) (int, string) {
		if r.Method == http.MethodDelete {
			return http.StatusServiceUnavailable, "0"
		}
		return 0, ""
	})
	once := newClient(t, env, sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))), sdk.WithRetry(1))
	if err := once.DeleteProject(t.Context(), api.DeleteProjectParams{Project: web}); err == nil {
		t.Fatal("WithRetry(1): got nil error")
	}
	if got := f.hitsFor(http.MethodDelete, "/v1/projects/web"); got != 1 {
		t.Errorf("WithRetry(1): %d attempts, want 1", got)
	}

	f.mu.Lock()
	agents := f.agents
	f.mu.Unlock()
	if ua := agents[0]; !strings.HasPrefix(ua, "terraform-provider-homelab/1.2.3 ayatori-sdk-go/") {
		t.Errorf("User-Agent %q, want the application followed by ayatori-sdk-go/<version>", ua)
	}
}

// TestErrors：调用方按状态判断错误，不解析消息。
func TestErrors(t *testing.T) {
	dsn := testenv.PostgreSQLDatabase(t)
	c := controlplanetest.Start(t, controlplanetest.Options{DSN: dsn, Admins: []string{alice}})
	admin := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "alice"))))
	carol := newClient(t, environment(c), sdk.WithCredentials(sdk.Token(c.UserToken(t, "carol"))))

	_, err := admin.GetProject(t.Context(), api.GetProjectParams{Project: "missing"})
	if !sdk.IsNotFound(err) || sdk.IsConflict(err) || sdk.IsForbidden(err) || sdk.IsGone(err) {
		t.Errorf("missing project: %v", err)
	}
	if _, err := carol.CreateProject(t.Context(), &api.CreateProject{Name: web}); !sdk.IsForbidden(err) {
		t.Errorf("non-admin creates a project: got %v, want forbidden", err)
	}
	project, err := admin.CreateProject(t.Context(), &api.CreateProject{Name: web})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.DeleteProject(t.Context(), api.DeleteProjectParams{Project: web,
		IfMatch: api.NewOptString(project.Metadata.Revision + "0")}); !sdk.IsConflict(err) {
		t.Errorf("delete with a stale If-Match: got %v, want conflict (412)", err)
	}
	// 压缩掉上面的变更后启动的实例只保留压缩点之后的变更。
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Compact(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	restarted := controlplanetest.Start(t, controlplanetest.Options{DSN: dsn, Admins: []string{alice}})
	admin = newClient(t, environment(restarted), sdk.WithCredentials(sdk.Token(restarted.UserToken(t, "alice"))))
	_, err = admin.WatchLoadBalancers(t.Context(), api.WatchLoadBalancersParams{Project: web,
		Revision: api.NewOptString("0")})
	if !sdk.IsGone(err) {
		t.Errorf("watch from a revision before the retained changes: got %v, want gone", err)
	}
	if sdk.IsNotFound(errors.New("not found")) || sdk.IsNotFound(nil) {
		t.Error("IsNotFound matched an error that is not an API error")
	}
}
