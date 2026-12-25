package datapath

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"net"
	"net/netip"
	"sync"
	"syscall"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -target bpfel -cflags "-O2 -g -Wall -Wno-missing-declarations -mcpu=v3 -I/usr/include -D__TARGET_ARCH_x86" xdpLb ../../bpf/xdp.c

const maxBackends = 64

type Manager struct {
	objs      xdpLbObjects
	link      link.Link
	closeOnce sync.Once
	resolver  Resolver
}

type Resolver interface {
	Run(ctx context.Context)
	UpsertService(domain.Service)
	DeleteService(domain.Service)
}

func New(ctx context.Context, iface string, resolver Resolver, mode string) (*Manager, error) {
	bpfMode, err := getBPFMode(mode)
	if err != nil {
		return nil, err
	}

	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("failed to remove mem lock: %w", err)
	}

	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("failed to get interface %q: %w", iface, err)
	}

	var objs xdpLbObjects
	if err := loadXdpLbObjects(&objs, nil); err != nil {
		return nil, fmt.Errorf("failed to load objects in memory: %w", err)
	}

	tp, err := attachXDP(iface, link.XDPOptions{
		Program:   objs.XdpLb,
		Interface: ifi.Index,
		Flags:     bpfMode,
	})

	if err != nil {
		if errObjs := objs.Close(); errObjs != nil {
			err = errors.Join(err, errObjs)
		}
		return nil, err
	}
	slog.InfoContext(ctx, "attached XDP", "iface", iface, "mode", mode)

	m := &Manager{
		objs:     objs,
		link:     tp,
		resolver: resolver,
	}
	go m.resolver.Run(ctx)

	return m, nil
}

func (m *Manager) UpsertService(s domain.Service) error {
	if !s.VIP.Is4() {
		return fmt.Errorf("only IPv4 VIPs are supported, got %s", s.VIP)
	}
	if s.Protocol != domain.ProtoTCP && s.Protocol != domain.ProtoUDP {
		return fmt.Errorf("unsupported protocol %d", s.Protocol)
	}
	if len(s.Backends) == 0 || len(s.Backends) > maxBackends {
		return fmt.Errorf("backend count %d outside [1,%d]", len(s.Backends), maxBackends)
	}

	key := xdpLbLbKey{
		Vip:   ip4ToKey(s.VIP),
		Dport: bpfHtons(s.Port),
		Proto: s.Protocol,
	}

	val := xdpLbLbService{Count: uint32(len(s.Backends))} //nolint:gosec // len is bounded by maxBackends above
	for i, b := range s.Backends {
		if !b.IP.Is4() {
			return fmt.Errorf("backend %d: IP must be v4, got %s", i, b.IP.String())
		}
		val.Backends[i].Ip = ip4ToKey(b.IP)
		val.Backends[i].Port = bpfHtons(b.Port)
	}

	if err := m.objs.LbServices.Put(&key, &val); err != nil {
		return err
	}
	m.resolver.UpsertService(s)

	return nil
}

func (m *Manager) DeleteService(s domain.Service) error {
	key := xdpLbLbKey{
		Vip:   ip4ToKey(s.VIP),
		Dport: bpfHtons(s.Port),
		Proto: s.Protocol,
	}

	if err := m.objs.LbServices.Delete(&key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return err
	}
	m.resolver.DeleteService(s)
	return nil
}

func (m *Manager) SetConfig(snatIP netip.Addr, portMin, portMax uint16) error {
	if portMin == 0 {
		return errors.New("portMin can't be zero")
	}
	if portMin >= portMax {
		return errors.New("portMax must be greater than portMin")
	}
	if !snatIP.Is4() {
		return fmt.Errorf("%s snatIp is not v4", snatIP.String())
	}

	cfg := xdpLbLbConfig{
		SnatIp:  ip4ToKey(snatIP),
		PortMin: bpfHtons(portMin),
		PortMax: bpfHtons(portMax),
	}

	return m.objs.LbCfg.Put(uint32(0), &cfg)
}

func (m *Manager) Stats() (domain.DataPlaneStats, error) {
	var perCPU []xdpLbLbStats
	if err := m.objs.LbStats.Lookup(uint32(0), &perCPU); err != nil {
		return domain.DataPlaneStats{}, fmt.Errorf("failed to read stats: %w", err)
	}

	var s domain.DataPlaneStats
	for _, v := range perCPU {
		s.Rx += v.Rx
		s.CtHit += v.CtHit
		s.NewFlow += v.NewFlow
		s.Tx += v.Tx
		s.NoSvc += v.NoSvc
		s.SnatFail += v.SnatFail
		s.Frag += v.Frag
		s.FibFail += v.FibFail
		s.LocalPass += v.LocalPass
	}
	return s, nil
}

func (m *Manager) Close() error {
	var err error

	m.closeOnce.Do(func() {
		if m.link != nil {
			if lErr := m.link.Close(); lErr != nil {
				err = errors.Join(err, fmt.Errorf("close tracepoint: %w", lErr))
			}
		}
		if oErr := m.objs.Close(); oErr != nil {
			err = errors.Join(err, fmt.Errorf("close bpf objects: %w", oErr))
		}
	})

	return err
}

func (m *Manager) Health(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := m.link.Info(); err != nil {
		return fmt.Errorf("failed to check xdp link: %w", err)
	}
	if _, err := m.Stats(); err != nil {
		return fmt.Errorf("failed to check bpf maps: %w", err)
	}
	return nil
}

func attachXDP(iface string, opts link.XDPOptions) (link.Link, error) {
	tp, err := link.AttachXDP(opts)
	if err == nil {
		return tp, nil
	}
	if opts.Flags == link.XDPGenericMode || !isUnsupportedAttachErr(err) {
		return nil, fmt.Errorf("failed to attach XDP: %w", err)
	}
	slog.Warn("native XDP attach unsupported, falling back to generic",
		"iface", iface, "err", err)
	opts.Flags = link.XDPGenericMode
	tp, err = link.AttachXDP(opts)
	if err != nil {
		return nil, fmt.Errorf("failed to attach XDP: %w", err)
	}
	return tp, nil
}

func isUnsupportedAttachErr(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EINVAL)
}

func bpfHtons(v uint16) uint16 {
	return bits.ReverseBytes16(v)
}

func ip4ToKey(a netip.Addr) uint32 {
	b := a.As4()
	return binary.LittleEndian.Uint32(b[:])
}

func getBPFMode(mode string) (link.XDPAttachFlags, error) {
	switch mode {
	case "native":
		return link.XDPDriverMode, nil
	case "generic":
		return link.XDPGenericMode, nil
	default:
		return 0, fmt.Errorf("unknown bpf attach mode %q", mode)
	}
}
