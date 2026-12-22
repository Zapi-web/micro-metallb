package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"syscall"

	"github.com/zapi-web/micro-metallb/internal/announcer"
	"github.com/zapi-web/micro-metallb/internal/config"
	"github.com/zapi-web/micro-metallb/internal/datapath"
	"github.com/zapi-web/micro-metallb/internal/health"
	"github.com/zapi-web/micro-metallb/internal/kube"
	"github.com/zapi-web/micro-metallb/internal/logger"
	"github.com/zapi-web/micro-metallb/internal/resolver"
	"github.com/zapi-web/micro-metallb/internal/speaker"
)

type VIPAnnouncer interface {
	Run(ctx context.Context) error
	Stop() error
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

	checker := health.New(cfg.CheckerWorkerCount, cfg.CheckerCheckInterval)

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

	snatIP, err := cfg.SnatAddr()
	if err != nil {
		slog.Error("failed to parse SNAT_IP", "err", err)
		return 1
	}
	if err := dataMan.SetConfig(snatIP, cfg.PortMin, cfg.PortMax); err != nil {
		slog.Error("failed to configure bpf data plane", "err", err)
		return 1
	}

	ann, err := getAnnouncer(cfg)
	if err != nil {
		slog.Error("failed to create announcer", "err", err)
		return 1
	}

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

	speak := speaker.New(kubeCfg, dataMan, ann, checker, cfg.WorkerCount)
	checker.SetOnChange(speak.OnBackendStatusChanged)
	checker.Run(ctx)
	defer checker.Stop()

	err = speak.Start(ctx)
	if err != nil {
		slog.Error("failed to start speaker", "err", err)
		return 1
	}
	defer speak.Stop()

	<-ctx.Done()

	return 0
}

func getAnnouncer(cfg *config.SpeakerConfig) (VIPAnnouncer, error) {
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
		}, nextHop, cfg.AnnouncerShutdownTimeout)
	case "l2":
		return announcer.NewL2(cfg.LbIface)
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
