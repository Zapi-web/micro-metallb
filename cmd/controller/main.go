package main

import (
	"context"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"syscall"

	"github.com/zapi-web/micro-metallb/internal/config"
	"github.com/zapi-web/micro-metallb/internal/controller"
	"github.com/zapi-web/micro-metallb/internal/ipam"
	"github.com/zapi-web/micro-metallb/internal/kube"
	"github.com/zapi-web/micro-metallb/internal/logger"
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

	ctrl := controller.New(kubecfg, ctrlIPAM, cfg.WorkerCount)
	err = ctrl.Start(ctx)
	if err != nil {
		slog.Error("failed to start controller", "err", err)
		return 1
	}
	defer ctrl.Stop()

	<-ctx.Done()

	return 0
}
