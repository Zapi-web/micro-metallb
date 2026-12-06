package datapath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net"
	"net/netip"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -target bpfel -cflags "-O2 -g -Wall -Wno-missing-declarations -mcpu=v3 -I/usr/include -D__TARGET_ARCH_x86" xdpLb ../../bpf/xdp.c

const maxBackends = 64

type Manager struct {
	objs      xdpLbObjects
	link      link.Link
	closeOnce sync.Once
}

func New(iface string) (*Manager, error) {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("failed to get interface %q: %w", iface, err)
	}

	var objs xdpLbObjects
	if err := loadXdpLbObjects(&objs, nil); err != nil {
		return nil, fmt.Errorf("failed to load objects in memory: %w", err)
	}

	tp, err := link.AttachXDP(link.XDPOptions{
		Program:   objs.XdpLb,
		Interface: ifi.Index,
	})

	if err != nil {
		if errObjs := objs.Close(); errObjs != nil {
			err = errors.Join(err, errObjs)
		}
		return nil, fmt.Errorf("failed to attach XDP: %w", err)
	}

	return &Manager{
		objs: objs,
		link: tp,
	}, nil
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

	val := xdpLbLbService{Count: uint32(len(s.Backends))}
	for i, b := range s.Backends {
		if !b.IP.Is4() {
			return fmt.Errorf("backend %d: IP must be v4, got %s", i, b.IP.String())
		}
		val.Backends[i].Ip = ip4ToKey(b.IP)
		val.Backends[i].Port = bpfHtons(b.Port)
	}

	return m.objs.LbServices.Put(&key, &val)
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

func bpfHtons(v uint16) uint16 {
	return bits.ReverseBytes16(v)
}

func ip4ToKey(a netip.Addr) uint32 {
	b := a.As4()
	return binary.LittleEndian.Uint32(b[:])
}
