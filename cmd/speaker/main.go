package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"syscall"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/zapi-web/micro-metallb/internal/announcer"
	"github.com/zapi-web/micro-metallb/internal/config"
	"github.com/zapi-web/micro-metallb/internal/datapath"
	"github.com/zapi-web/micro-metallb/internal/health"
	"github.com/zapi-web/micro-metallb/internal/kube"
	"github.com/zapi-web/micro-metallb/internal/logger"
	"github.com/zapi-web/micro-metallb/internal/metrics"
	"github.com/zapi-web/micro-metallb/internal/readiness"
	"github.com/zapi-web/micro-metallb/internal/resolver"
	"github.com/zapi-web/micro-metallb/internal/server"
	"github.com/zapi-web/micro-metallb/internal/speaker"
)

type VIPAnnouncer interface {
	Run(ctx context.Context) error
	Stop() error
	Ready() error
	Announce(vip netip.Addr) error
	Withdraw(vip netip.Addr) error
}

func main() {
	os.Exit(run())
}

func run() int {
	cfg, err := config.NewSpeakerConfig()

	if err != nil {
		slog.Error("failed to initialize config", "err", err)
		return 1
	}

	slog.SetDefault(logger.New(cfg.LogLevel))

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	kubeCfg, err := kube.NewKubeClient()
	if err != nil {
		slog.Error("failed to get kube config", "err", err)
		return 1
	}

	reg := prometheus.NewRegistry()
	cpMetrics := metrics.NewControlPlaneMetrics(reg)

	checker := health.New(cfg.CheckerWorkerCount, cfg.CheckerCheckInterval, cpMetrics)

	res, err := resolver.New(cfg.PingInterval)
	if err != nil {
		slog.Error("failed to create MAC resolver", "err", err)
		return 1
	}

	dataMan, err := datapath.New(ctx, cfg.LbIface, res, cfg.BPFMode)
	if err != nil {
		slog.Error("failed to create bpf data plane", "err", err)
		return 1
	}
	defer func() {
		if err := dataMan.Close(); err != nil {
			slog.Error("failed to close bpf data plane", "err", err)
		}
	}()
	dpMetrics := metrics.NewDataPlaneCollector(dataMan)
	reg.MustRegister(dpMetrics)

	snatIP, err := cfg.SnatAddr()
	if err != nil {
		slog.Error("failed to parse SNAT_IP", "err", err)
		return 1
	}
	if err := dataMan.SetConfig(snatIP, cfg.PortMin, cfg.PortMax); err != nil {
		slog.Error("failed to configure bpf data plane", "err", err)
		return 1
	}

	ann, err := getAnnouncer(cfg, cpMetrics)
	if err != nil {
		slog.Error("failed to create announcer", "err", err)
		return 1
	}

	probe := readiness.New(cfg.ReadinessCheckInterval,
		readiness.Check{
			Name:          "datapath",
			CheckFunction: dataMan.Health,
		},
		readiness.Check{
			Name: "announcer",
			CheckFunction: func(context.Context) error {
				return ann.Ready()
			},
		},
	)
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

	err = ann.Run(ctx)
	if err != nil {
		slog.Error("failed to run announcer", "err", err)
		return 1
	}
	defer func() {
		if err := ann.Stop(); err != nil {
			slog.Error("failed to stop announcer gracefully", "err", err)
		}
	}()

	speak := speaker.New(kubeCfg, dataMan, ann, checker, cpMetrics, cfg.WorkerCount)
	checker.SetOnChange(speak.OnBackendStatusChanged)
	checker.Run(ctx)
	defer checker.Stop()

	err = speak.Start(ctx)
	if err != nil {
		slog.Error("failed to start speaker", "err", err)
		return 1
	}
	defer speak.Stop()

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

func getAnnouncer(cfg *config.SpeakerConfig, m announcer.Metrics) (VIPAnnouncer, error) {
	switch cfg.AnnouncerMode {
	case "bgp":
		peers, err := peersToArr(cfg.BGPPeers, cfg.BGPPeerASN)
		if err != nil {
			return nil, fmt.Errorf("failed to parse peers: %w", err)
		}

		rID, err := cfg.RouterID()

		if err != nil {
			return nil, fmt.Errorf("failed to get route id: %w", err)
		}

		nextHop, err := cfg.NextHop()

		if err != nil {
			return nil, fmt.Errorf("failed to get next-hop: %w", err)
		}

		return announcer.New(announcer.Config{
			LocalASN:   cfg.BGPLocalASN,
			RouterID:   rID,
			ListenPort: cfg.BGPListenPort,
			Peers:      peers,
		}, nextHop, cfg.AnnouncerShutdownTimeout, m)
	case "l2":
		return announcer.NewL2(cfg.LbIface, m)
	default:
		return nil, fmt.Errorf("unknown announcer mode %q", cfg.AnnouncerMode)
	}
}

func peersToArr(peers []string, asn uint32) ([]announcer.Peer, error) {
	arr := make([]announcer.Peer, 0, len(peers))
	for _, v := range peers {
		ip, err := netip.ParseAddr(v)
		if err != nil {
			return []announcer.Peer{}, fmt.Errorf("failed to parse %s in peers: %w", v, err)
		}

		arr = append(arr, announcer.Peer{Address: ip, ASN: asn})
	}

	return arr, nil
}
