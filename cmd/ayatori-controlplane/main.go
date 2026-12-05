// ayatori-controlplane 是原生控制面的主进程（ADR-0029）：API、认证、授权、审计与收敛循环。后端 I/O 在它启动的
// reconciler 子进程中，子进程是本二进制的隐藏子命令。
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	cliflag "k8s.io/component-base/cli/flag"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"go.ddupan.top/ayatori/internal/controlplane/app"
	"go.ddupan.top/ayatori/internal/controlplane/dnsplugin"
)

// version 由发布构建以 -ldflags "-X main.version=<tag>" 写入；本地构建是 dev。
var version = "dev"

const (
	reconcilerCommand = "reconciler"
	powerDNSCommand   = "powerdns"
	// shutdownGrace 是收到 SIGTERM 后等待进行中请求的时间；watch 流到时被断开，客户端重连到下一个实例。
	shutdownGrace = 5 * time.Second
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := command(logger).Execute(); err != nil {
		logger.Error("ayatori-controlplane exited", "error", err)
		os.Exit(1)
	}
}

func command(logger *slog.Logger) *cobra.Command {
	o := newOptions()
	cmd := &cobra.Command{
		Use:     "ayatori-controlplane",
		Short:   "Ayatori 原生控制面（ADR-0029）",
		Long:    "参数也可以由环境变量给出：--database-url 即 AYATORI_DATABASE_URL，命令行优先。",
		Version: version,
		Args:    cobra.NoArgs,
		// 错误由 main 记录一次；参数错误不打印用法，用法见 --help。
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := fromEnv(cmd.Flags(), os.Environ()); err != nil {
				return err
			}
			if err := o.validate(); err != nil {
				return err
			}
			return run(o, logger)
		},
	}
	fss := o.flags()
	for _, fs := range fss.FlagSets {
		cmd.Flags().AddFlagSet(fs)
	}
	cliflag.SetUsageAndHelpFunc(cmd, fss, 100)

	reconciler := &cobra.Command{Use: reconcilerCommand, Hidden: true}
	reconciler.AddCommand(&cobra.Command{Use: powerDNSCommand, Short: "powerdns reconciler 子进程，由主进程启动",
		Args: cobra.NoArgs, Run: func(*cobra.Command, []string) { dnsplugin.Serve() }})
	cmd.AddCommand(reconciler)
	return cmd
}

func run(o *options, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctrllog.SetLogger(logr.FromSlogHandler(logger.Handler()))
	certificate, err := certwatcher.New(o.serving.CertFile, o.serving.KeyFile)
	if err != nil {
		return err
	}
	registry := prometheus.NewRegistry()
	config, dns, err := o.config(registry, logger)
	if err != nil {
		return err
	}
	if dns != nil {
		defer dns.Close()
	}
	a, err := app.New(ctx, config)
	if err != nil {
		return err
	}
	defer a.Close()
	listener, err := net.Listen("tcp", o.serving.address())
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           a.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{GetCertificate: certificate.GetCertificate, MinVersion: tls.VersionTLS12},
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	// 先停止接受请求，再停止收敛循环：进行中的请求依赖 broker 与数据库。
	appCtx, stopApp := context.WithCancel(context.Background())
	defer stopApp()
	background := make(chan struct{})
	go func() {
		defer close(background)
		_ = a.Run(appCtx)
	}()
	go func() { _ = certificate.Start(appCtx) }()
	failed := make(chan error, 2)
	go func() { failed <- server.ServeTLS(listener, "", "") }()
	var metrics *http.Server
	if o.metrics.BindAddress != "0" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
		metrics = &http.Server{Addr: o.metrics.BindAddress, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() { failed <- metrics.ListenAndServe() }()
	}
	logger.Info("serving", "address", listener.Addr().String(), "version", version)

	select {
	case <-ctx.Done():
		err = nil
	case err = <-failed:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if server.Shutdown(shutdown) != nil {
		_ = server.Close()
	}
	if metrics != nil {
		_ = metrics.Close()
	}
	stopApp()
	<-background
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
