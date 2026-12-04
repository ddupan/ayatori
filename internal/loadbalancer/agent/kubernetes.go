package agent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkv1alpha1 "go.ddupan.top/ayatori/api/network/v1alpha1"
	"go.ddupan.top/ayatori/internal/infra/node"
	"go.ddupan.top/ayatori/internal/loadbalancer/controller"
)

// kubePlane 是 Kubernetes 控制面（ADR-0022）：agent 注册为 Node、续约 Lease，以 SSA 写 LoadBalancerHost
// 的 status，watch LoadBalancer、Backend 与自己的 LoadBalancerHost。
type kubePlane struct {
	config Config
	// restConfig 用证书身份时在证书签发之前返回错误。
	restConfig func() (*rest.Config, error)
	logger     *slog.Logger

	mu sync.Mutex
	// objects 在 informer 完成首次同步后设置。
	objects cache.Cache
}

// Run 等到能构造 API 配置（证书已签发）后注册 Node、续约 Lease，注册与 Node 同名的 LoadBalancerHost、
// 写它的 status，在本机收敛时 watch 期望配置，直到 ctx 结束。
func (p *kubePlane) Run(ctx context.Context, report func() hostReport, changed chan<- struct{}) {
	var config *rest.Config
	for {
		var err error
		if config, err = p.restConfig(); err == nil {
			break
		}
		p.logger.Debug("API credentials not ready", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		p.logger.Error("build scheme", "error", err)
		return
	}
	if err := networkv1alpha1.AddToScheme(scheme); err != nil {
		p.logger.Error("build scheme", "error", err)
		return
	}
	kube, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		p.logger.Error("build API client", "error", err)
		return
	}
	logf := func(msg string, err error) { p.logger.Debug(msg, "error", err) }
	go p.reportHost(ctx, kube, report, logf)
	if p.config.DataPlane != nil {
		go p.follow(ctx, config, scheme, changed)
	}
	r := &node.Registrar{Client: kube, Node: p.config.NodeName, Role: Role}
	r.Run(ctx, func() node.Status { return nodeStatus(report().status) }, logf)
}

// follow watch LoadBalancer、Backend 与自己的 LoadBalancerHost，首次同步后才提供期望配置。
func (p *kubePlane) follow(ctx context.Context, config *rest.Config, scheme *runtime.Scheme, changed chan<- struct{}) {
	// 自己的 LoadBalancerHost 只看同名的那个：删除它时清除本机全部配置。
	objects, err := cache.New(config, cache.Options{Scheme: scheme, ByObject: map[client.Object]cache.ByObject{
		&networkv1alpha1.LoadBalancerHost{}: {Field: fields.OneTermEqualSelector("metadata.name", p.config.NodeName)},
	}})
	if err != nil {
		p.logger.Error("build API cache", "error", err)
		return
	}
	for _, object := range []client.Object{&networkv1alpha1.LoadBalancer{}, &networkv1alpha1.Backend{}, &networkv1alpha1.LoadBalancerHost{}} {
		informer, err := objects.GetInformer(ctx, object)
		if err != nil {
			p.logger.Error("watch", "error", err)
			return
		}
		notify := func(any) { signal(changed) }
		if _, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			AddFunc: notify, DeleteFunc: notify, UpdateFunc: func(any, any) { signal(changed) },
		}); err != nil {
			p.logger.Error("watch", "error", err)
			return
		}
	}
	go func() { _ = objects.Start(ctx) }()
	if !objects.WaitForCacheSync(ctx) {
		return
	}
	p.mu.Lock()
	p.objects = objects
	p.mu.Unlock()
	signal(changed)
}

// Desired 从 informer 缓存读期望配置：自己的 LoadBalancerHost 删除中时清除全部配置；否则是全部
// LoadBalancer，期望配置与 controller 远程收敛时相同（controller.Desired）。
func (p *kubePlane) Desired(ctx context.Context) (desired, error) {
	p.mu.Lock()
	objects := p.objects
	p.mu.Unlock()
	if objects == nil {
		return desired{}, errNotSynced
	}
	self := &networkv1alpha1.LoadBalancerHost{}
	err := objects.Get(ctx, client.ObjectKey{Name: p.config.NodeName}, self)
	if client.IgnoreNotFound(err) != nil {
		return desired{}, err
	}
	if err == nil && !self.DeletionTimestamp.IsZero() {
		return desired{purge: true}, nil
	}
	list := &networkv1alpha1.LoadBalancerList{}
	if err := objects.List(ctx, list); err != nil {
		return desired{}, err
	}
	var out desired
	for i := range list.Items {
		object := &list.Items[i]
		snapshot, err := controller.Desired(ctx, objects, object)
		if err != nil {
			return desired{}, err
		}
		out.loadBalancers = append(out.loadBalancers, assigned{snapshot: snapshot, digest: snapshot.Digest(),
			deleting: !object.DeletionTimestamp.IsZero()})
	}
	return out, nil
}
