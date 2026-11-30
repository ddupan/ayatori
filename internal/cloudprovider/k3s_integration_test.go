//go:build integration

package cloudprovider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	networkv1alpha1 "go.ddupan.top/ayatori/api/network/v1alpha1"
	"go.ddupan.top/ayatori/internal/ayatoriclient"
	"go.ddupan.top/ayatori/internal/ayatoriclient/ayatoriclienttest"
	"go.ddupan.top/ayatori/internal/cloudprovider"
	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/powerdns"
	"go.ddupan.top/ayatori/internal/loadbalancer/agent"
	lbcontroller "go.ddupan.top/ayatori/internal/loadbalancer/controller"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	// Ayatori 中代表 workload 集群的 namespace，及集群内 cloud-provider 的 SPIFFE ID（与 homelab-infra 的
	// ClusterSPIFFEID 同样形状）。
	clusterNamespace = "sandbox"
	providerID       = "spiffe://test.example/sandbox/ns/ayatori-cloud-provider/sa/ayatori-cloud-provider"
	audience         = "ayatori-test"
	vipPool          = "10.62.9.0/24"
	lbHost           = "lb-it"
	// 与 hack/integration-test.sh 的 pdns、haproxy 服务相同的测试凭据。
	pdnsAPIKey        = "AYATORI-TEST-ONLY"
	zoneName          = "lb-it.example.test"
	dataPlaneUser     = "admin"
	dataPlanePassword = "AYATORI-TEST-ONLY"
	// workload 集群中的测试应用；agnhost 是 Kubernetes e2e 的测试镜像。pod 固定在 agent 节点。
	appNamespace = "lb-it"
	appNode      = "agent"
	app          = "web"
	webImage     = "registry.k8s.io/e2e-test-images/agnhost@sha256:99c6b4bb4a1e1df3f0b3752168c89358794d02258ebebc26bf21c29399011a85"
	// 与 k3s 服务同一镜像，只用其中的 ip 在 HAProxy 容器的网络 namespace 里绑定 VIP。
	ipImage = "rancher/k3s@sha256:edad48e12bf81c3a09ac1c05c0c0ffaaa22145980b989d6fae84543a76b83657"
	// k3s servicelb 为它处理的 Service 建的 DaemonSet 带此 label。
	svclbLabel = "svccontroller.k3s.cattle.io/svcname"
)

// TestServiceThroughAyatori 走一遍 ADR-0028 的链路：两节点 k3s（servicelb 开启）中选用 class 的 Service，
// 经 cloud-provider 以 JWT-SVID 写入 Ayatori，由真实的 LoadBalancer 控制面、LB agent、HAProxy 与 PowerDNS
// 落地。只有 BGP 对端在进程内；lo 由测试代 agent 绑定（agent 的 Loopback 与宣告由 agent 包的测试验证）。
func TestServiceThroughAyatori(t *testing.T) {
	ctrl.SetLogger(logr.Discard())
	ctx := t.Context()
	workload, workloadConfig, nodeIPs := k3s(t)
	spire := ayatoriclienttest.NewSPIRE(t, providerID)
	ayatori, admin := startAyatori(t, spire)
	zone := startZone(t)
	haproxyID := startLoadBalancerControlPlane(t, admin, zone)
	t.Cleanup(func() {
		if t.Failed() {
			dump(t, ayatori, &networkv1alpha1.LoadBalancerList{}, &networkv1alpha1.BackendList{}, &networkv1alpha1.LoadBalancerHostList{})
			dump(t, workload, &corev1.ServiceList{}, &corev1.PodList{})
		}
	})

	// cloud-provider 与 cmd/cloud-provider 同样组装：只拿到 Ayatori 地址与 CA，经发现与 Workload API 认证。
	t.Setenv("SPIFFE_ENDPOINT_SOCKET", spire.WorkloadAPI(t))
	provider, err := ayatoriclient.MachineConfig(ctx, admin.Host, admin.CAData)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := cloudprovider.NewManager(workloadConfig, provider, clusterNamespace, managerOptions())
	if err != nil {
		t.Fatal(err)
	}
	run(t, manager)

	create(t, workload, &corev1.Namespace{Name: appNamespace})
	create(t, workload, &corev1.Pod{Namespace: appNamespace, Name: app, Labels: map[string]string{"app": app},
		Spec: corev1.PodSpec{NodeName: appNode, Containers: []corev1.Container{{Name: app, Image: webImage,
			Args: []string{"netexec", "--http-port=8080"}}}}})
	class := cloudprovider.LoadBalancerClass
	web := loadBalancerService(app, &class, corev1.ServiceExternalTrafficPolicyLocal, 80)
	plain := loadBalancerService("plain", nil, corev1.ServiceExternalTrafficPolicyCluster, 8081)
	create(t, workload, web)
	create(t, workload, plain)

	lbName := appNamespace + "-" + app
	hostname := lbName + "." + clusterNamespace + "." + zoneName
	var vip string
	waitFor(t, "Service 得到 Ayatori 的 VIP 与主机名", func() bool {
		if err := workload.Get(ctx, client.ObjectKeyFromObject(web), web); err != nil {
			return false
		}
		ingress := web.Status.LoadBalancer.Ingress
		if len(ingress) != 1 || ingress[0].Hostname != hostname {
			return false
		}
		vip = ingress[0].IP
		return netip.MustParsePrefix(vipPool).Contains(netip.MustParseAddr(vip))
	})

	t.Run("servicelb 只处理不带 class 的 Service", func(t *testing.T) {
		waitFor(t, "不带 class 的 Service 由 servicelb 处理", func() bool { return len(svclb(t, workload, plain.Name)) > 0 })
		if got := svclb(t, workload, web.Name); len(got) != 0 {
			t.Fatalf("servicelb 处理了带 class 的 Service：%v", got)
		}
	})

	t.Run("以 JWT-SVID 认证，只能写本集群的 namespace", func(t *testing.T) {
		clientset, err := kubernetes.NewForConfig(provider)
		if err != nil {
			t.Fatal(err)
		}
		review, err := clientset.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		if err != nil || review.Status.UserInfo.Username != providerID {
			t.Fatalf("cloud-provider 在 Ayatori 中的身份 = %v %v，want %s", review, err, providerID)
		}
		other, err := client.New(provider, client.Options{Scheme: ayatori.Scheme()})
		if err != nil {
			t.Fatal(err)
		}
		lb := &networkv1alpha1.LoadBalancer{Namespace: metav1.NamespaceDefault, Name: "intruder",
			Spec: networkv1alpha1.LoadBalancerSpec{Ports: []networkv1alpha1.LoadBalancerPort{
				{Port: 80, BackendRef: networkv1alpha1.BackendRef{Name: "x"}}}}}
		if err := other.Create(ctx, lb); !apierrors.IsForbidden(err) {
			t.Fatalf("写其他 namespace = %v，want Forbidden", err)
		}
	})

	t.Run("Local：只有带 endpoint 的节点 UP，经 VIP 可达", func(t *testing.T) {
		want := map[string]string{nodeIPs[appNode]: "UP", nodeIPs["server"]: "DOWN"}
		waitFor(t, "HAProxy 对两个节点的检查结论", func() bool {
			backends := &networkv1alpha1.BackendList{}
			if err := ayatori.List(ctx, backends, client.InNamespace(clusterNamespace)); err != nil || len(backends.Items) != 1 {
				return false
			}
			got := map[string]string{}
			for _, o := range backends.Items[0].Status.Observations {
				if o.Host == lbHost {
					got[o.Address] = o.State
				}
			}
			return len(got) == len(want) && got[nodeIPs[appNode]] == want[nodeIPs[appNode]] &&
				got[nodeIPs["server"]] == want[nodeIPs["server"]]
		})
		bindVIP(t, haproxyID, vip)
		waitFor(t, "经 VIP 访问应用", func() bool {
			out, err := exec.CommandContext(ctx, "docker", "exec", haproxyID, "curl", "-s", "-m", "3", "-o", "/dev/null",
				"-w", "%{http_code}", "http://"+vip+"/hostname").Output()
			return err == nil && string(out) == "200"
		})
	})

	t.Run("删除 Service 后释放 VIP 与 DNS 记录", func(t *testing.T) {
		if record, err := zone.Record(ctx, hostname); err != nil || !slices.Equal(record, []netip.Addr{netip.MustParseAddr(vip)}) {
			t.Fatalf("删除前记录 = %v %v", record, err)
		}
		if err := workload.Delete(ctx, web); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "Service 的 finalizer 放行", func() bool {
			return apierrors.IsNotFound(workload.Get(ctx, client.ObjectKeyFromObject(web), &corev1.Service{}))
		})
		waitFor(t, "LoadBalancer、Backend 与 VIP 占用都已删除", func() bool {
			lbs, backends := &networkv1alpha1.LoadBalancerList{}, &networkv1alpha1.BackendList{}
			if ayatori.List(ctx, lbs, client.InNamespace(clusterNamespace)) != nil ||
				ayatori.List(ctx, backends, client.InNamespace(clusterNamespace)) != nil {
				return false
			}
			return len(lbs.Items) == 0 && len(backends.Items) == 0 &&
				apierrors.IsNotFound(ayatori.Get(ctx, client.ObjectKey{Name: vip}, &networkingv1.IPAddress{}))
		})
		if record, err := zone.Record(ctx, hostname); err != nil || len(record) != 0 {
			t.Fatalf("删除后记录 = %v %v", record, err)
		}
	})
}

// k3s 返回 hack/integration-test.sh 启动的两节点 k3s 的客户端，等两个节点 Ready，并给出节点地址。
func k3s(t *testing.T) (client.Client, *rest.Config, map[string]string) {
	t.Helper()
	id, port := testenv.Container(t, "k3s", 6443)
	var kubeconfig []byte
	waitFor(t, "k3s 写出 kubeconfig", func() bool {
		var err error
		kubeconfig, err = exec.CommandContext(t.Context(), "docker", "exec", id, "cat", "/etc/rancher/k3s/k3s.yaml").Output()
		return err == nil && len(kubeconfig) > 0
	})
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host = "https://127.0.0.1:" + strconv.Itoa(port)
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ips := map[string]string{}
	waitFor(t, "两个 k3s 节点 Ready", func() bool {
		nodes := &corev1.NodeList{}
		if err := c.List(t.Context(), nodes); err != nil {
			return false
		}
		for _, node := range nodes.Items {
			for _, condition := range node.Status.Conditions {
				if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
					for _, a := range node.Status.Addresses {
						if a.Type == corev1.NodeInternalIP {
							ips[node.Name] = a.Address
						}
					}
				}
			}
		}
		return len(ips) == 2
	})
	return c, cfg, ips
}

// startAyatori 启动与 homelab_ayatori 同样认证的 Ayatori apiserver：接受 spire 签发的 JWT-SVID，匿名可读
// 发现信息；按部署方的做法给 cloud-provider 授权（随 release 的 ClusterRole + 本集群 namespace 的 RoleBinding）。
func startAyatori(t *testing.T, spire *ayatoriclienttest.SPIRE) (client.Client, *rest.Config) {
	t.Helper()
	root := filepath.Join("..", "..")
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(root, "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	admin := ayatoriclienttest.StartAPIServer(t, env, spire.Authenticator(audience))
	clientset, err := kubernetes.NewForConfig(admin)
	if err != nil {
		t.Fatal(err)
	}
	ayatoriclienttest.PublishDiscovery(t, clientset, spire.URL, audience, admin.CAData)
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, networkv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(admin, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	testenv.ApplyManifest(t, admin, filepath.Join(root, "deploy", "flux", "loadbalancer", "cloud-provider-rbac.yaml"))
	create(t, c, &corev1.Namespace{Name: clusterNamespace})
	create(t, c, &rbacv1.RoleBinding{Namespace: clusterNamespace, Name: "cloud-provider",
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "ayatori:cloud-provider"},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: providerID}}})
	return c, admin
}

// startZone 连接 hack/integration-test.sh 启动的 PowerDNS，重建本测试独占的 zone（zone 由部署方创建）。
func startZone(t *testing.T) *powerdns.Zone {
	t.Helper()
	_, port := testenv.Container(t, "pdns", 8081)
	zone := powerdns.New("http://127.0.0.1:"+strconv.Itoa(port), pdnsAPIKey, zoneName, http.DefaultClient)
	_ = zone.Client.Zones.Delete(t.Context(), zoneName+".")
	var err error
	waitFor(t, "创建 zone", func() bool {
		_, err = zone.Client.Zones.AddNative(t.Context(), zoneName+".", false, "", false, "", "", true, []string{"ns." + zoneName + "."})
		return err == nil
	})
	return zone
}

// startLoadBalancerControlPlane 以管理员身份运行 manager 中的 LoadBalancer controllers（与
// internal/bootstrap 同样组装），以及经 HAProxy fixture 收敛的 LB agent；返回 HAProxy 容器 ID。
func startLoadBalancerControlPlane(t *testing.T, admin *rest.Config, zone *powerdns.Zone) string {
	t.Helper()
	options := managerOptions()
	options.Scheme = runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, networkv1alpha1.AddToScheme} {
		if err := add(options.Scheme); err != nil {
			t.Fatal(err)
		}
	}
	manager, err := ctrl.NewManager(admin, options)
	if err != nil {
		t.Fatal(err)
	}
	c := manager.GetClient()
	for _, setup := range []func(ctrl.Manager) error{
		(&lbcontroller.LoadBalancerHostReconciler{Client: c, AgentStaleAfter: time.Minute}).SetupWithManager,
		(&lbcontroller.LoadBalancerReconciler{Client: c, Pool: address.Pool{Prefix: netip.MustParsePrefix(vipPool)},
			DNS: zone, DNSZone: zoneName}).SetupWithManager,
		(&lbcontroller.AddressReconciler{Client: c}).SetupWithManager,
		(&lbcontroller.BackendReconciler{Client: c}).SetupWithManager,
	} {
		if err := setup(manager); err != nil {
			t.Fatal(err)
		}
	}
	run(t, manager)

	id, dataPlanePort := testenv.Container(t, "haproxy", 5555)
	if out, err := exec.CommandContext(t.Context(), "docker", "exec", id, "/fixture/reset.sh").CombinedOutput(); err != nil {
		t.Fatalf("cannot reset HAProxy fixture: %v: %s", err, out)
	}
	// runtime API 的 socket 在 hack/integration-test.sh 挂载给 fixture 的目录里。
	mount, err := exec.CommandContext(t.Context(), "docker", "inspect", "-f",
		`{{range .Mounts}}{{if eq .Destination "/run/haproxy-it"}}{{.Source}}{{end}}{{end}}`, id).Output()
	if err != nil || len(bytes.TrimSpace(mount)) == 0 {
		t.Fatalf("cannot find the HAProxy runtime socket: %v", err)
	}
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"c": {Server: admin.Host, CertificateAuthorityData: admin.CAData}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"admin": {ClientCertificateData: admin.CertData, ClientKeyData: admin.KeyData}},
		Contexts:       map[string]*clientcmdapi.Context{"c": {Cluster: "c", AuthInfo: "admin"}},
		CurrentContext: "c",
	}, kubeconfig); err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(dir, "password")
	if err := os.WriteFile(password, []byte(dataPlanePassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	routerPort := testenv.FreePort(t)
	testenv.StartRouter(t, routerPort)
	a, err := agent.New(t.Context(), agent.Config{
		ASN: 65100, RouterID: "10.60.0.30", VIPPool: vipPool, HAProxySocket: filepath.Join(string(bytes.TrimSpace(mount)), "admin.sock"),
		Neighbors: []agent.Neighbor{{Address: testenv.Loopback, ASN: 65002, Port: uint32(routerPort)}},
		Interval:  metav1.Duration{Duration: 200 * time.Millisecond},
		NodeName:  lbHost, Kubeconfig: kubeconfig,
		DataPlane: &agent.DataPlane{URL: "http://127.0.0.1:" + strconv.Itoa(dataPlanePort), Username: dataPlaneUser,
			PasswordFile: password, ConnectTimeout: metav1.Duration{Duration: 5 * time.Second}},
	}, testenv.NewFakeVIPs(), prometheus.NewRegistry(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	go a.Run(t.Context())
	return id
}

// bindVIP 代 agent 把 VIP 绑到 HAProxy 所在网络 namespace 的 lo（fixture 容器没有 CAP_NET_ADMIN，
// 借用同一 namespace 的临时容器）。
func bindVIP(t *testing.T, haproxyID, vip string) {
	t.Helper()
	ip := func(action string) ([]byte, error) {
		return exec.Command("docker", "run", "--rm", "--net", "container:"+haproxyID, "--cap-add", "NET_ADMIN",
			"--entrypoint", "ip", ipImage, "addr", action, vip+"/32", "dev", "lo").CombinedOutput()
	}
	if out, err := ip("add"); err != nil {
		t.Fatalf("cannot bind VIP: %v: %s", err, out)
	}
	t.Cleanup(func() { _, _ = ip("del") })
}

func loadBalancerService(name string, class *string, policy corev1.ServiceExternalTrafficPolicy, port int32) *corev1.Service {
	return &corev1.Service{Namespace: appNamespace, Name: name,
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: class, ExternalTrafficPolicy: policy,
			Selector: map[string]string{"app": app},
			Ports:    []corev1.ServicePort{{Name: "http", Port: port, TargetPort: intstr.FromInt32(8080)}}}}
}

// svclb 返回 servicelb 为 service 建的 DaemonSet。
func svclb(t *testing.T, c client.Client, service string) []string {
	t.Helper()
	list := &appsv1.DaemonSetList{}
	if err := c.List(t.Context(), list, client.InNamespace(metav1.NamespaceSystem), client.MatchingLabels{svclbLabel: service}); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(list.Items))
	for _, ds := range list.Items {
		names = append(names, ds.Name)
	}
	return names
}

// managerOptions 关闭端口与选主；同一测试进程中有多个同名 controller。
func managerOptions() ctrl.Options {
	return ctrl.Options{Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: new(true)}}
}

// run 在后台运行 manager，测试结束时停止。
func run(t *testing.T, manager ctrl.Manager) {
	t.Helper()
	go func() {
		if err := manager.Start(t.Context()); err != nil && !strings.Contains(err.Error(), "context canceled") {
			t.Error(err)
		}
	}()
}

func create(t *testing.T, c client.Client, object client.Object) {
	t.Helper()
	if err := c.Create(t.Context(), object); err != nil {
		t.Fatal(err)
	}
}

// waitFor 等待 condition 成立；拉镜像、健康检查阈值与 agent 收敛都在这里等。
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		if condition() {
			return
		}
	}
	t.Fatalf("%s：3 分钟内未满足", what)
}

// dump 在失败时输出对象的 spec 与 status，供排查。
func dump(t *testing.T, c client.Client, lists ...client.ObjectList) {
	for _, list := range lists {
		if err := c.List(context.Background(), list); err != nil {
			t.Logf("list %T: %v", list, err)
			continue
		}
		out, _ := json.MarshalIndent(list, "", "  ")
		t.Logf("%T:\n%s", list, out)
	}
}
