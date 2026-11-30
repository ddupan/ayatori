package cloudprovider

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	networkv1alpha1 "go.ddupan.top/ayatori/api/network/v1alpha1"
)

// NewManager 组装 cloud-provider：manager 连接本集群（workload），Ayatori 一侧只缓存 namespace。
func NewManager(workload, ayatori *rest.Config, namespace string, options ctrl.Options) (ctrl.Manager, error) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := networkv1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	options.Scheme = scheme
	manager, err := ctrl.NewManager(workload, options)
	if err != nil {
		return nil, err
	}
	remote, err := cluster.New(ayatori, func(o *cluster.Options) {
		o.Scheme = scheme
		o.Cache = cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}}
	})
	if err != nil {
		return nil, err
	}
	if err := manager.Add(remote); err != nil {
		return nil, err
	}
	reconciler := &ServiceReconciler{Client: manager.GetClient(), Ayatori: remote.GetClient(), Namespace: namespace}
	if err := reconciler.SetupWithManager(manager, remote); err != nil {
		return nil, err
	}
	return manager, nil
}
