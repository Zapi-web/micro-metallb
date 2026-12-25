package announcer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const (
	vipBits                = 32
	defaultShutdownTimeout = 3 * time.Second
)

var ErrAnnouncerIsNotStarted = errors.New("announcer is not started")

type Announcer struct {
	cfg             Config
	nextHop         netip.Addr
	speaker         speaker
	metrics         Metrics
	shutdownTimeout time.Duration
	startMu         sync.Mutex // serializes Run/Stop transitions
	opMu            sync.Mutex // guards held and serializes check→gobgp→mutate
	held            map[netip.Addr]struct{}
	started         atomic.Bool
}

type Peer struct {
	Address netip.Addr
	ASN     uint32
}

type Config struct {
	LocalASN   uint32
	RouterID   netip.Addr
	ListenPort int
	Peers      []Peer
}

func New(
	cfg Config,
	nextHop netip.Addr,
	shutdownTimeout time.Duration,
	metrics Metrics,
) (*Announcer, error) {
	if !nextHop.Is4() {
		return nil, fmt.Errorf("next-hop must be IPv4, got %s", nextHop.String())
	}
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownTimeout
	}

	return &Announcer{
		cfg:             cfg,
		nextHop:         nextHop,
		shutdownTimeout: shutdownTimeout,
		speaker:         newGobgpSpeaker(),
		metrics:         metrics,
		held:            make(map[netip.Addr]struct{}),
	}, nil
}

func (a *Announcer) Run(ctx context.Context) error {
	a.startMu.Lock()
	defer a.startMu.Unlock()

	if a.started.Load() {
		return errors.New("already started")
	}

	if err := a.speaker.startBgp(ctx, a.cfg); err != nil {
		return fmt.Errorf("failed to start bgp: %w", err)
	}

	if err := a.speaker.watchPeerState(ctx, a.onPeerState); err != nil {
		_ = a.speaker.stop(context.Background())
		return fmt.Errorf("failed to watch peer state: %w", err)
	}

	for _, p := range a.cfg.Peers {
		if err := a.speaker.addPeer(ctx, p); err != nil {
			_ = a.speaker.stop(context.Background())
			return fmt.Errorf("failed to add pear %s: %w", p.Address, err)
		}
		a.metrics.SetBGPSessionUp(p.Address.String(), p.ASN, false)
	}

	a.started.Store(true)

	return nil
}

func (a *Announcer) Stop() error {
	a.startMu.Lock()
	defer a.startMu.Unlock()

	if old := a.started.Swap(false); !old {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), a.shutdownTimeout)
	defer cancel()

	errWithdraw := a.withdrawAll()
	errStop := a.speaker.stop(ctx)

	for _, p := range a.cfg.Peers {
		a.metrics.SetBGPSessionUp(p.Address.String(), p.ASN, false)
	}

	var errs []error
	if errWithdraw != nil {
		errs = append(errs, fmt.Errorf("withdraw: %w", errWithdraw))
	}
	if errStop != nil {
		errs = append(errs, fmt.Errorf("stop speaker: %w", errStop))
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to cleanup announcer: %w", errors.Join(errs...))
	}

	return nil
}

func (a *Announcer) Announce(vip netip.Addr) error {
	if !vip.Is4() {
		return fmt.Errorf("vip %s must be IPv4", vip)
	}

	a.opMu.Lock()
	defer a.opMu.Unlock()

	if !a.started.Load() {
		return ErrAnnouncerIsNotStarted
	}
	if a.isAnnounced(vip) {
		return nil
	}

	if err := a.speaker.addPath(prefix(vip), a.nextHop); err != nil {
		return fmt.Errorf("failed to add bgp path: %w", err)
	}

	slog.Debug("announced vip", "vip", vip.String(), "next_hop", a.nextHop.String())
	a.held[vip] = struct{}{}
	a.metrics.SetAnnouncedVIPs(len(a.held))

	return nil
}

func (a *Announcer) Withdraw(vip netip.Addr) error {
	if !vip.Is4() {
		return fmt.Errorf("vip %s must be IPv4", vip)
	}

	a.opMu.Lock()
	defer a.opMu.Unlock()

	if !a.started.Load() {
		return ErrAnnouncerIsNotStarted
	}
	if !a.isAnnounced(vip) {
		return nil
	}

	if err := a.speaker.deletePath(prefix(vip), a.nextHop); err != nil {
		return fmt.Errorf("failed to delete bgp path: %w", err)
	}

	slog.Debug("withdrew vip", "vip", vip.String(), "next_hop", a.nextHop.String())
	delete(a.held, vip)
	a.metrics.SetAnnouncedVIPs(len(a.held))

	return nil
}

func (a *Announcer) withdrawAll() error {
	a.opMu.Lock()
	defer a.opMu.Unlock()

	vips := make([]netip.Addr, 0, len(a.held))
	for vip := range a.held {
		vips = append(vips, vip)
	}
	a.held = make(map[netip.Addr]struct{})
	a.metrics.SetAnnouncedVIPs(0)

	errs := make([]error, 0)
	for _, vip := range vips {
		if err := a.speaker.deletePath(prefix(vip), a.nextHop); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) != 0 {
		return fmt.Errorf("failed to delete paths: %w", errors.Join(errs...))
	}

	return nil
}

func (a *Announcer) onPeerState(peer Peer, up bool) {
	a.metrics.SetBGPSessionUp(peer.Address.String(), peer.ASN, up)
	if up {
		a.onSessionUp()
	}
}

func (a *Announcer) Ready() error {
	if !a.started.Load() {
		return errors.New("announcer is not started")
	}
	return nil
}

func (a *Announcer) onSessionUp() {
	a.opMu.Lock()
	defer a.opMu.Unlock()

	vips := make([]netip.Addr, 0, len(a.held))
	for vip := range a.held {
		vips = append(vips, vip)
	}

	for _, vip := range vips {
		if err := a.speaker.addPath(prefix(vip), a.nextHop); err != nil {
			slog.Warn("failed to re-announce vip", "vip", vip, "err", err)
			continue
		}
		slog.Debug("re-announced vip", "vip", vip.String(), "next_hop", a.nextHop.String())
	}
}

func (a *Announcer) isAnnounced(vip netip.Addr) bool {
	_, ok := a.held[vip]
	return ok
}

func prefix(vip netip.Addr) netip.Prefix { return netip.PrefixFrom(vip, vipBits) }
