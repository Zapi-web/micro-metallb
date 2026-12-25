package main

import (
	"context"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/zapi-web/micro-metallb/internal/config"
	"github.com/zapi-web/micro-metallb/internal/controller"
	"github.com/zapi-web/micro-metallb/internal/ipam"
	"github.com/zapi-web/micro-metallb/internal/kube"
	"github.com/zapi-web/micro-metallb/internal/logger"
	"github.com/zapi-web/micro-metallb/internal/metrics"
	"github.com/zapi-web/micro-metallb/internal/readiness"
	"github.com/zapi-web/micro-metallb/internal/server"
)

func main() {
	os.Exit(run())
}

func run() int {
	cfg, err := config.NewAppConfig()

	if err != nil {
		slog.Error("failed to initialize config", "err", err)
		return 1
	}

	slog.SetDefault(logger.New(cfg.LogLevel))

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	ip, err := netip.ParsePrefix(cfg.IpamPrefixString)
	if err != nil {
		slog.Error("failed to parse ipams prefix", "err", err)
		return 1
	}
	ctrlIPAM, err := ipam.New(ip)

	if err != nil {
		slog.Error("failed to create ipam", "err", err)
		return 1
	}

	kubecfg, err := kube.NewKubeClient()
	if err != nil {
		slog.Error("failed to load kubecfg", "err", err)
		return 1
	}

	reg := prometheus.NewRegistry()
	cpMetrics := metrics.NewControllerIPAMMetrics(reg)

	probe := readiness.New(time.Second)
	srv := server.NewServer(
		cfg.Port,
		server.NewAPI(probe, metrics.NewHandler(reg)).Handler(),
		cfg.ReadTimeout,
		cfg.WriteTimeout,
	)
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.RunServer()
	}()
	ctrl := controller.New(kubecfg, ctrlIPAM, cpMetrics, cfg.WorkerCount)
	err = ctrl.Start(ctx)
	if err != nil {
		slog.Error("failed to start controller", "err", err)
		return 1
	}
	defer ctrl.Stop()

	probe.SetReady(true)

	select {
	case <-ctx.Done():
	case err := <-errCh:
		probe.SetReady(false)
		if err != nil {
			slog.Error("http server failed", "err", err)
		}
		return 1
	}

	probe.SetReady(false)

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancelShutdown()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("failed to shutdown http server", "err", err)
	}

	return 0
}
