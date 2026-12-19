package loadbalancer

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/resource"
	"go.ddupan.top/ayatori/internal/controlplane/store"
)

// LoadBalancerBackend 是一组后端成员及与它们说话的方式，被同项目 LoadBalancer 的端口按名称引用（ADR-0018）。
type LoadBalancerBackend struct {
	Meta resource.Meta           `json:"metadata"`
	Spec LoadBalancerBackendSpec `json:"spec"`
}

type LoadBalancerBackendSpec struct {
	Endpoints     []Endpoint    `json:"endpoints"`
	ProxyProtocol ProxyProtocol `json:"proxyProtocol"`
	DrainTimeout  time.Duration `json:"drainTimeout"`
	HealthCheck   HealthCheck   `json:"healthCheck"`
}

// Endpoint 的 Address 是 IP 地址或 DNS 名称。
type Endpoint struct {
	Address string `json:"address"`
	Port    int32  `json:"port"`
}

type ProxyProtocol string

const (
	ProxyProtocolNone ProxyProtocol = "None"
	ProxyProtocolV1   ProxyProtocol = "V1"
	ProxyProtocolV2   ProxyProtocol = "V2"
)

type HealthCheckType string

const (
	HealthCheckTCP  HealthCheckType = "TCP"
	HealthCheckHTTP HealthCheckType = "HTTP"
)

// HealthCheck 的 Port 为零时探测各 endpoint 自身端口；ExpectedStatuses 为空时期望 200。
type HealthCheck struct {
	Type               HealthCheckType `json:"type"`
	Port               int32           `json:"port,omitempty"`
	Path               string          `json:"path,omitempty"`
	ExpectedStatuses   []int32         `json:"expectedStatuses,omitempty"`
	Interval           time.Duration   `json:"interval"`
	Timeout            time.Duration   `json:"timeout"`
	HealthyThreshold   int32           `json:"healthyThreshold"`
	UnhealthyThreshold int32           `json:"unhealthyThreshold"`
}

var dnsName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

func (spec LoadBalancerBackendSpec) validate() error {
	var p resource.Problems
	seen := map[Endpoint]bool{}
	for _, e := range spec.Endpoints {
		if _, err := netip.ParseAddr(e.Address); err != nil && !dnsName.MatchString(e.Address) {
			p.Addf("endpoint address %q must be an IP address or a DNS name", e.Address)
		}
		if seen[e] {
			p.Addf("endpoint %s:%d is listed more than once", e.Address, e.Port)
		}
		seen[e] = true
	}
	if spec.DrainTimeout < 0 {
		p.Addf("drainTimeout must not be negative")
	}
	hc := spec.HealthCheck
	switch {
	case hc.Type == HealthCheckHTTP && hc.Path == "":
		p.Addf("healthCheck.path is required for HTTP checks")
	case hc.Type == HealthCheckTCP && (hc.Path != "" || len(hc.ExpectedStatuses) > 0):
		p.Addf("healthCheck.path and expectedStatuses are only allowed for HTTP checks")
	}
	if hc.Interval < time.Second || hc.Timeout < time.Second {
		p.Addf("healthCheck.interval and timeout must be at least 1s")
	}
	if hc.Timeout > hc.Interval {
		p.Addf("healthCheck.timeout must not exceed interval")
	}
	return p.Err()
}

func (b LoadBalancerBackend) Metadata() resource.Meta { return b.Meta }

var loadBalancerBackends = resource.Table[LoadBalancerBackend]{
	Kind: KindLoadBalancerBackend, Name: "load_balancer_backends",
	Columns: `project, name, uid, revision, generation, created_at, spec`, Keys: resource.ByProjectName,
	Scan: func(row pgx.CollectableRow) (LoadBalancerBackend, error) {
		var b LoadBalancerBackend
		err := row.Scan(&b.Meta.Project, &b.Meta.Name, &b.Meta.UID, &b.Meta.Revision, &b.Meta.Generation,
			&b.Meta.CreatedAt, &b.Spec)
		return b, err
	},
	Describe: func(key ...any) string { return fmt.Sprintf("loadbalancerbackend %s/%s", key...) },
}

func (s *Operations) CreateLoadBalancerBackend(ctx context.Context, project, name string, spec LoadBalancerBackendSpec) (LoadBalancerBackend, error) {
	if err := spec.validate(); err != nil {
		return LoadBalancerBackend{}, err
	}
	var b LoadBalancerBackend
	err := resource.Write(ctx, s.db, func(tx *store.Tx) (err error) {
		b, err = loadBalancerBackends.Insert(ctx, tx, `project, name, revision, spec`, project, name, tx.Revision(), spec)
		return err
	})
	return b, resource.ProjectMissing(err, project)
}

func (s *Operations) GetLoadBalancerBackend(ctx context.Context, project, name string) (LoadBalancerBackend, error) {
	return loadBalancerBackends.Get(ctx, s.db, project, name)
}

func (s *Operations) ListLoadBalancerBackends(ctx context.Context, project string) ([]LoadBalancerBackend, store.Revision, error) {
	return loadBalancerBackends.List(ctx, s.db, `project = $1`, resource.NameColumn, project)
}

// ReplaceLoadBalancerBackend 整体替换 spec。spec 不变时不写入，revision 与 generation 保持不变。
func (s *Operations) ReplaceLoadBalancerBackend(ctx context.Context, project, name string, spec LoadBalancerBackendSpec,
	ifMatch *store.Revision) (LoadBalancerBackend, error) {
	if err := spec.validate(); err != nil {
		return LoadBalancerBackend{}, err
	}
	var b LoadBalancerBackend
	err := resource.Write(ctx, s.db, func(tx *store.Tx) error {
		current, err := loadBalancerBackends.Writable(ctx, tx, ifMatch, project, name)
		if err != nil {
			return err
		}
		b, err = loadBalancerBackends.ReplaceSpec(ctx, tx, current, current.Spec, spec)
		return err
	})
	return b, err
}

// DeleteLoadBalancerBackend 立即删除：LoadBalancerBackend 没有外部占用，引用它的端口随后拒绝连接。
func (s *Operations) DeleteLoadBalancerBackend(ctx context.Context, project, name string, ifMatch *store.Revision) error {
	return resource.Write(ctx, s.db, func(tx *store.Tx) error {
		_, err := loadBalancerBackends.Delete(ctx, tx, ifMatch, project, name)
		return err
	})
}

// sameJSON 按持久化的编码比较 spec：与 jsonb 中存的是同一份数据。
