// Package dnsplugin 是 powerdns reconciler 子进程及其在主进程中的客户端（ADR-0029「进程模型」）。
// 通信复用 hashicorp/go-plugin：Unix socket 上的 gRPC，握手、健康检查与 mTLS 由它提供。子进程不继承
// 主进程的环境变量，PowerDNS 的凭据只经 Configure 交付。
package dnsplugin

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sync/atomic"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.ddupan.top/ayatori/internal/controlplane/dnsplugin/dnspb"
	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/powerdns"
)

const pluginName = "dns"

// handshake 防止子命令被误当作普通程序运行；ProtocolVersion 在契约不兼容时递增。
var handshake = plugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "AYATORI_RECONCILER",
	MagicCookieValue: "powerdns",
}

type grpcPlugin struct {
	plugin.NetRPCUnsupportedPlugin
	server dnspb.DNSServer
}

func (p *grpcPlugin) GRPCServer(_ *plugin.GRPCBroker, s *grpc.Server) error {
	dnspb.RegisterDNSServer(s, p.server)
	return nil
}

func (p *grpcPlugin) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, conn *grpc.ClientConn) (any, error) {
	return dnspb.NewDNSClient(conn), nil
}

// Serve 运行子进程，直到主进程断开。只应由主进程以子命令启动。
func Serve() {
	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: handshake,
		Plugins:         plugin.PluginSet{pluginName: &grpcPlugin{server: &server{}}},
		GRPCServer:      plugin.DefaultGRPCServer,
	})
}

// server 只做 I/O：把调用翻译为 PowerDNS API 请求，返回观察到的事实。超时由调用方的 deadline 决定。
type server struct {
	dnspb.UnimplementedDNSServer
	zone atomic.Pointer[powerdns.Zone]
}

var errNotConfigured = status.Error(codes.FailedPrecondition, "not configured")

func (s *server) Configure(_ context.Context, req *dnspb.ConfigureRequest) (*dnspb.ConfigureResponse, error) {
	s.zone.Store(powerdns.New(req.GetUrl(), req.GetApiKey(), req.GetZone(), &http.Client{}))
	return &dnspb.ConfigureResponse{}, nil
}

func (s *server) Record(ctx context.Context, req *dnspb.RecordRequest) (*dnspb.RecordResponse, error) {
	zone := s.zone.Load()
	if zone == nil {
		return nil, errNotConfigured
	}
	addrs, err := zone.Record(ctx, req.GetName())
	if err != nil {
		return nil, err
	}
	resp := &dnspb.RecordResponse{Addresses: make([]string, len(addrs))}
	for i, addr := range addrs {
		resp.Addresses[i] = addr.String()
	}
	return resp, nil
}

func (s *server) Publish(ctx context.Context, req *dnspb.PublishRequest) (*dnspb.PublishResponse, error) {
	zone := s.zone.Load()
	if zone == nil {
		return nil, errNotConfigured
	}
	addr, err := netip.ParseAddr(req.GetAddress())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &dnspb.PublishResponse{}, zone.Publish(ctx, req.GetName(), addr)
}

func (s *server) Remove(ctx context.Context, req *dnspb.RemoveRequest) (*dnspb.RemoveResponse, error) {
	zone := s.zone.Load()
	if zone == nil {
		return nil, errNotConfigured
	}
	return &dnspb.RemoveResponse{}, zone.Remove(ctx, req.GetName())
}

var errUnexpectedPlugin = errors.New("dispensed plugin does not implement the DNS contract")
