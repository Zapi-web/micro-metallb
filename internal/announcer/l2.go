package announcer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"

	"github.com/vishvananda/netlink"
)

const managedLabel = "micro-lb"

type L2Announcer struct {
	iface   netlink.Link
	nl      netlinkClient
	metrics Metrics
	mu      sync.Mutex
	held    map[netip.Addr]struct{}
}

func NewL2(iface string, metrics Metrics) (*L2Announcer, error) {
	return newL2(iface, realNetlink{}, metrics)
}

func newL2(iface string, nl netlinkClient, metrics Metrics) (*L2Announcer, error) {
	ifi, err := nl.LinkByName(iface)
	if err != nil {
		return nil, fmt.Errorf("failed to get interface %q: %w", iface, err)
	}

	a := &L2Announcer{
		iface:   ifi,
		nl:      nl,
		metrics: metrics,
		held:    make(map[netip.Addr]struct{}),
	}

	if err := a.cleanupStale(); err != nil {
		return nil, err
	}

	return a, nil
}

func (a *L2Announcer) Run(_ context.Context) error {
	return nil
}

func (a *L2Announcer) Stop() error {
	if err := a.withdrawAll(); err != nil {
		return fmt.Errorf("failed to withdraw all vips: %w", err)
	}

	return nil
}

func (a *L2Announcer) Ready() error {
	return nil
}

func (a *L2Announcer) Announce(vip netip.Addr) error {
	if !vip.Is4() {
		return fmt.Errorf("vip %s must be IPv4", vip)
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	_, ok := a.held[vip]
	if ok {
		return nil
	}
	if err := a.nl.AddrAdd(a.iface, toNetlinkAddr(vip)); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("failed to add vip: %w", err)
	}
	a.held[vip] = struct{}{}
	a.metrics.SetAnnouncedVIPs(len(a.held))

	return nil
}

func (a *L2Announcer) Withdraw(vip netip.Addr) error {
	if !vip.Is4() {
		return fmt.Errorf("vip %s must be IPv4", vip)
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	_, ok := a.held[vip]
	if !ok {
		return nil
	}
	if err := a.nl.AddrDel(a.iface, toNetlinkAddr(vip)); err != nil && !isAddrNotFound(err) {
		return fmt.Errorf("failed to delete vip: %w", err)
	}
	delete(a.held, vip)
	a.metrics.SetAnnouncedVIPs(len(a.held))

	return nil
}

func (a *L2Announcer) cleanupStale() error {
	addrs, err := a.nl.AddrList(a.iface, netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("failed to list addresses: %w", err)
	}

	var errs []error
	for i := range addrs {
		addr := addrs[i]
		if !isManagedVIP(addr) {
			continue
		}
		if err := a.nl.AddrDel(a.iface, &addr); err != nil && !isAddrNotFound(err) {
			errs = append(errs, fmt.Errorf("failed to delete stale vip %s: %w", addr.IP, err))
		}
	}

	if len(errs) != 0 {
		return fmt.Errorf("failed to cleanup stale vips: %w", errors.Join(errs...))
	}

	return nil
}

func isManagedVIP(addr netlink.Addr) bool {
	if addr.IPNet == nil || addr.Label != managedLabel {
		return false
	}
	ones, bits := addr.Mask.Size()
	return bits == 32 && ones == vipBits
}

func (a *L2Announcer) withdrawAll() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	errs := make([]error, 0)
	for ip := range a.held {
		if err := a.nl.AddrDel(a.iface, toNetlinkAddr(ip)); err != nil && !isAddrNotFound(err) {
			errs = append(errs, err)
			continue
		}
		delete(a.held, ip)
	}
	a.metrics.SetAnnouncedVIPs(len(a.held))

	if len(errs) != 0 {
		return fmt.Errorf("failed to delete vips: %w", errors.Join(errs...))
	}

	return nil
}

func isAddrNotFound(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.EADDRNOTAVAIL)
}

func toNetlinkAddr(ip netip.Addr) *netlink.Addr {
	return &netlink.Addr{
		IPNet: &net.IPNet{
			IP:   net.IP(ip.AsSlice()),
			Mask: net.CIDRMask(vipBits, 32),
		},
		Label: managedLabel,
	}
}
