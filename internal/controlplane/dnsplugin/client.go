package dnsplugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.ddupan.top/ayatori/internal/controlplane/dnsplugin/dnspb"
)

type Config struct {
	// Command 返回启动子进程的命令（本二进制的 reconciler 子命令），每次启动调用一次。子进程不继承
	// 主进程的环境变量，需要的变量写进返回的 Cmd.Env。
	Command func() *exec.Cmd
	URL     string
	APIKey  string
	Zone    string
	// Timeout 是每次调用（含按需启动子进程）的上限，默认 10s。超时的调用结果不确定：子进程被杀掉，
	// 下一次调用重新启动，由调用方下一轮观察收敛。
	Timeout time.Duration
	Logger  *slog.Logger
}

// Client 在主进程中代表 powerdns 子进程，实现 lb.DNS。子进程按需启动，退出或卡住后由下一次调用重启。
type Client struct {
	config Config

	mu    sync.Mutex
	child *child
}

type child struct {
	process *plugin.Client
	dns     dnspb.DNSClient
}

func New(config Config) *Client {
	if config.Timeout <= 0 {
		config.Timeout = 10 * time.Second
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	config.Logger = config.Logger.With("reconciler", "powerdns")
	return &Client{config: config}
}

func (c *Client) Record(ctx context.Context, name string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	err := c.call(ctx, func(ctx context.Context, dns dnspb.DNSClient) error {
		resp, err := dns.Record(ctx, &dnspb.RecordRequest{Name: name})
		if err != nil {
			return err
		}
		for _, s := range resp.GetAddresses() {
			addr, err := netip.ParseAddr(s)
			if err != nil {
				return fmt.Errorf("record %s: %w", name, err)
			}
			addrs = append(addrs, addr)
		}
		return nil
	})
	return addrs, err
}

func (c *Client) Publish(ctx context.Context, name string, addr netip.Addr) error {
	return c.call(ctx, func(ctx context.Context, dns dnspb.DNSClient) error {
		_, err := dns.Publish(ctx, &dnspb.PublishRequest{Name: name, Address: addr.String()})
		return err
	})
}

func (c *Client) Remove(ctx context.Context, name string) error {
	return c.call(ctx, func(ctx context.Context, dns dnspb.DNSClient) error {
		_, err := dns.Remove(ctx, &dnspb.RemoveRequest{Name: name})
		return err
	})
}

// Close 结束子进程。
func (c *Client) Close() {
	c.mu.Lock()
	current := c.child
	c.child = nil
	c.mu.Unlock()
	if current != nil {
		current.process.Kill()
	}
}

func (c *Client) call(ctx context.Context, fn func(context.Context, dnspb.DNSClient) error) error {
	ctx, cancel := context.WithTimeout(ctx, c.config.Timeout)
	defer cancel()
	current, err := c.running(ctx)
	if err != nil {
		return fmt.Errorf("start powerdns reconciler: %w", err)
	}
	err = fn(ctx, current.dns)
	// 子进程按传给它的同一 deadline 计时，可能先于本地的 ctx 到期并以 DeadlineExceeded 结束调用。
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
		c.config.Logger.Warn("powerdns reconciler did not answer in time; restarting it", "timeout", c.config.Timeout)
		c.discard(current)
	}
	return err
}

// running 返回存活的子进程，必要时启动并交付配置。
func (c *Client) running(ctx context.Context) (*child, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.child != nil && !c.child.process.Exited() {
		return c.child, nil
	}
	if c.child != nil {
		c.config.Logger.Warn("powerdns reconciler exited; restarting it")
		c.child.process.Kill()
		c.child = nil
	}
	started, err := c.start(ctx)
	if err != nil {
		return nil, err
	}
	c.child = started
	return started, nil
}

func (c *Client) start(ctx context.Context) (*child, error) {
	cmd := c.config.Command()
	dieWithParent(cmd)
	process := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  handshake,
		Plugins:          plugin.PluginSet{pluginName: &grpcPlugin{}},
		Cmd:              cmd,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		SkipHostEnv:      true,
		AutoMTLS:         true,
		StartTimeout:     c.config.Timeout,
		Logger:           hclogTo(c.config.Logger),
	})
	dns, err := dispense(process)
	if err == nil {
		_, err = dns.Configure(ctx, &dnspb.ConfigureRequest{Url: c.config.URL, ApiKey: c.config.APIKey, Zone: c.config.Zone})
	}
	if err != nil {
		process.Kill()
		return nil, err
	}
	return &child{process: process, dns: dns}, nil
}

func dispense(process *plugin.Client) (dnspb.DNSClient, error) {
	protocol, err := process.Client()
	if err != nil {
		return nil, err
	}
	raw, err := protocol.Dispense(pluginName)
	if err != nil {
		return nil, err
	}
	dns, ok := raw.(dnspb.DNSClient)
	if !ok {
		return nil, errUnexpectedPlugin
	}
	return dns, nil
}

// discard 杀掉卡住的子进程；它已被替换时什么也不做。
func (c *Client) discard(stuck *child) {
	c.mu.Lock()
	if c.child != stuck {
		c.mu.Unlock()
		return
	}
	c.child = nil
	c.mu.Unlock()
	stuck.process.Kill()
}

// hclogTo 把 go-plugin 与子进程 stderr 的日志转到 slog。
func hclogTo(logger *slog.Logger) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{
		Name:   "plugin",
		Level:  hclog.Info,
		Output: slogWriter{logger},
	})
}

type slogWriter struct{ logger *slog.Logger }

func (w slogWriter) Write(p []byte) (int, error) {
	w.logger.Info(strings.TrimSpace(string(p)))
	return len(p), nil
}
