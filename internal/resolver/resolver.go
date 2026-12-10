package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

const pingPort = 59999

type serviceKey struct {
	vip      netip.Addr
	protocol uint8
	port     uint16
}

type Resolver struct {
	services map[serviceKey][]netip.Addr
	interval time.Duration
	mu       sync.RWMutex
	ping     func(net.IP) error
}

func New(interval time.Duration) (*Resolver, error) {
	if interval <= 0 {
		return nil, errors.New("interval should not be less or equal to zero")
	}

	return &Resolver{
		services: make(map[serviceKey][]netip.Addr),
		interval: interval,
		ping:     ping,
	}, nil
}

func (r *Resolver) UpsertService(s domain.Service) {
	key := serviceKey{vip: s.VIP, protocol: s.Protocol, port: s.Port}

	seen := make(map[netip.Addr]struct{}, len(s.Backends))
	ips := make([]netip.Addr, 0, len(s.Backends))
	for _, b := range s.Backends {
		if _, ok := seen[b.IP]; ok {
			continue
		}
		seen[b.IP] = struct{}{}
		ips = append(ips, b.IP)
	}

	r.mu.Lock()
	r.services[key] = ips
	r.mu.Unlock()
}

func (r *Resolver) DeleteService(s domain.Service) {
	key := serviceKey{vip: s.VIP, protocol: s.Protocol, port: s.Port}

	r.mu.Lock()
	delete(r.services, key)
	r.mu.Unlock()
}

func (r *Resolver) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.resolveAll()
		}
	}
}

func (r *Resolver) resolveAll() {
	r.mu.RLock()
	seen := make(map[netip.Addr]struct{})
	for _, ips := range r.services {
		for _, ip := range ips {
			seen[ip] = struct{}{}
		}
	}
	r.mu.RUnlock()

	for ip := range seen {
		if err := r.ping(ip.AsSlice()); err != nil {
			slog.Warn("neighbor", "ip", ip, "err", err)
		}
	}
}

func ping(ip net.IP) error {
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{
		IP:   ip,
		Port: pingPort,
	})
	if err != nil {
		return fmt.Errorf("failed to create connection: %w", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Warn("failed to close connection", "ip", ip.String(), "port", pingPort, "err", err)
		}
	}()
	_, err = conn.Write([]byte("neighbor-probe"))
	if err != nil {
		return fmt.Errorf("failed to resolve neighbors: %w", err)
	}
	return nil
}
