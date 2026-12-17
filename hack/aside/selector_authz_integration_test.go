//go:build integration

// Package aside_test 是 ADR-0029 的 A 侧对照：在 envtest 的 kube-apiserver 上用 webhook authorizer 与按 selector
// 授权（KEP-4601）实现对象级授权，看它与 native 判定标准 2（可见性）相比能做到什么程度。webhook 只是一张内存
// 授权表，不移植 Ayatori 的授权模型。
package aside_test

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	group   = "network.ayatori.ddupan.top"
	project = "team"
	alice   = "alice"
)

var loadBalancers = schema.GroupVersionResource{Group: group, Version: "v1alpha1", Resource: "loadbalancers"}

// grants 是 alice 在 project 中能读的 LoadBalancer 名字；webhook 每次检查时读取，撤销即时生效。
type grants struct {
	mu     sync.Mutex
	names  []string
	checks []authorizationv1.ResourceAttributes
}

func (g *grants) set(names ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.names = names
}

// allows 实现对象级读授权：get 看名字；list 与 watch 只有 field selector 把结果限定在已授权的名字内才允许。
func (g *grants) allows(user string, a *authorizationv1.ResourceAttributes) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.checks = append(g.checks, *a)
	if user != alice || a.Namespace != project || a.Resource != loadBalancers.Resource {
		return false
	}
	switch a.Verb {
	case "get":
		return slices.Contains(g.names, a.Name)
	case "list", "watch":
		if a.FieldSelector == nil {
			return false
		}
		for _, r := range a.FieldSelector.Requirements {
			if r.Key == "metadata.name" && r.Operator == metav1.FieldSelectorOpIn &&
				!slices.ContainsFunc(r.Values, func(v string) bool { return !slices.Contains(g.names, v) }) {
				return true
			}
		}
	}
	return false
}

func (g *grants) watchChecks() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.checks {
		if c.Verb == "watch" {
			n++
		}
	}
	return n
}

func (g *grants) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var review authorizationv1.SubjectAccessReview
	if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	attributes := review.Spec.ResourceAttributes
	review.Status = authorizationv1.SubjectAccessReviewStatus{
		Allowed: attributes != nil && g.allows(review.Spec.User, attributes),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

type fixture struct {
	grants *grants
	admin  dynamic.NamespaceableResourceInterface
	alice  dynamic.NamespaceableResourceInterface
}

// start 启动 kube-apiserver：先问 webhook（只管 LoadBalancer，不缓存决定，撤销不受 TTL 延迟），再问 RBAC。
func start(t *testing.T) *fixture {
	t.Helper()
	g := &grants{}
	webhook := httptest.NewTLSServer(g)
	t.Cleanup(webhook.Close)

	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: webhook.Certificate().Raw})
	kubeconfig := filepath.Join(dir, "webhook.kubeconfig")
	write(t, kubeconfig, `apiVersion: v1
kind: Config
clusters:
- name: webhook
  cluster: {server: `+webhook.URL+`, certificate-authority-data: `+encode(ca)+`}
users:
- name: apiserver
contexts:
- name: webhook
  context: {cluster: webhook, user: apiserver}
current-context: webhook
`)
	config := filepath.Join(dir, "authorization.yaml")
	write(t, config, `apiVersion: apiserver.config.k8s.io/v1
kind: AuthorizationConfiguration
authorizers:
- type: Webhook
  name: ayatori
  webhook:
    timeout: 3s
    authorizedTTL: 5m
    unauthorizedTTL: 30s
    cacheAuthorizedRequests: false
    cacheUnauthorizedRequests: false
    subjectAccessReviewVersion: v1
    matchConditionSubjectAccessReviewVersion: v1
    failurePolicy: Deny
    connectionInfo: {type: KubeConfigFile, kubeConfigFile: `+kubeconfig+`}
    matchConditions:
    - expression: has(request.resourceAttributes) && request.resourceAttributes.group == '`+group+`'
- type: RBAC
  name: rbac
`)

	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Disable("authorization-mode").Set("authorization-config", config)
	admin, err := env.Start()
	if err != nil {
		t.Fatal("envtest:", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	user, err := env.AddUser(envtest.User{Name: alice}, nil)
	if err != nil {
		t.Fatal("add user:", err)
	}

	core := kubernetes.NewForConfigOrDie(admin)
	namespace := &corev1.Namespace{Name: project}
	if _, err := core.CoreV1().Namespaces().Create(t.Context(), namespace, metav1.CreateOptions{}); err != nil {
		t.Fatal("namespace:", err)
	}
	return &fixture{grants: g, admin: resource(t, admin), alice: resource(t, user.Config())}
}

func resource(t *testing.T, config *rest.Config) dynamic.NamespaceableResourceInterface {
	t.Helper()
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	return client.Resource(loadBalancers)
}

func (f *fixture) create(t *testing.T, name, address string) {
	t.Helper()
	lb := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": group + "/v1alpha1", "kind": "LoadBalancer",
		"metadata": map[string]any{"name": name, "namespace": project},
		"spec": map[string]any{"address": address, "ports": []any{
			map[string]any{"port": int64(443), "backendRef": map[string]any{"name": name}},
		}},
	}}
	if _, err := f.admin.Namespace(project).Create(t.Context(), lb, metav1.CreateOptions{}); err != nil {
		t.Fatal("create:", err)
	}
}

func (f *fixture) list(t *testing.T, fieldSelector string) ([]string, error) {
	t.Helper()
	list, err := f.alice.Namespace(project).List(t.Context(), metav1.ListOptions{FieldSelector: fieldSelector})
	if err != nil {
		return nil, err
	}
	var names []string
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	return names, nil
}

func TestSelectorAuthorization(t *testing.T) {
	f := start(t)
	f.create(t, "web", "10.62.0.5")
	f.create(t, "api", "10.62.0.6")
	f.create(t, "db", "10.62.0.7")

	t.Run("对象级授权不能过滤 list，只能拒绝整个请求", func(t *testing.T) {
		f.grants.set("web", "api")
		if _, err := f.list(t, ""); !apierrors.IsForbidden(err) {
			t.Fatalf("list without selector = %v, want Forbidden", err)
		}
	})

	t.Run("field selector 按名字一次只能选一个对象", func(t *testing.T) {
		f.grants.set("web", "api")
		if got, err := f.list(t, "metadata.name=web"); err != nil || !slices.Equal(got, []string{"web"}) {
			t.Fatalf("list metadata.name=web = %v, %v", got, err)
		}
		// field selector 没有集合运算：in 无法解析，webhook 收不到 selector，按无限定的 list 拒绝。
		if got, err := f.list(t, "metadata.name in (web,api)"); !apierrors.IsForbidden(err) {
			t.Fatalf("list metadata.name in (web,api) = %v, %v; want Forbidden", got, err)
		}
		// 逗号是"且"：两个名字同时成立的对象不存在。
		if got, err := f.list(t, "metadata.name=web,metadata.name=api"); err != nil || len(got) != 0 {
			t.Fatalf("list metadata.name=web,metadata.name=api = %v, %v; want nothing", got, err)
		}
		if _, err := f.list(t, "metadata.name!=db"); !apierrors.IsForbidden(err) {
			t.Fatalf("list metadata.name!=db = %v, want Forbidden", err)
		}
	})

	t.Run("撤销后已建立的 watch 继续送达事件，新的 watch 被拒绝", func(t *testing.T) {
		f.grants.set("web")
		w, err := f.alice.Namespace(project).Watch(t.Context(), metav1.ListOptions{FieldSelector: "metadata.name=web"})
		if err != nil {
			t.Fatal("watch:", err)
		}
		defer w.Stop()
		checks := f.grants.watchChecks()

		f.grants.set()
		lb, err := f.admin.Namespace(project).Get(t.Context(), "web", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		lb.SetLabels(map[string]string{"revoked": "true"})
		if _, err := f.admin.Namespace(project).Update(t.Context(), lb, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if !receivesModified(w, "revoked") {
			t.Fatal("the existing watch did not deliver the change made after revocation")
		}
		if got := f.grants.watchChecks(); got != checks {
			t.Fatalf("the apiserver checked the open watch again (%d → %d checks)", checks, got)
		}
		_, err = f.alice.Namespace(project).Watch(t.Context(), metav1.ListOptions{FieldSelector: "metadata.name=web"})
		if !apierrors.IsForbidden(err) {
			t.Fatalf("new watch after revocation = %v, want Forbidden", err)
		}
	})
}

func receivesModified(w watch.Interface, label string) bool {
	timeout := time.After(10 * time.Second)
	for {
		select {
		case event, ok := <-w.ResultChan():
			if !ok {
				return false
			}
			lb, isLB := event.Object.(*unstructured.Unstructured)
			if event.Type == watch.Modified && isLB && lb.GetLabels()[label] != "" {
				return true
			}
		case <-timeout:
			return false
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func encode(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}
