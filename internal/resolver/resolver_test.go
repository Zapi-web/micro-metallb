package resolver

import (
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zapi-web/micro-metallb/internal/domain"
)

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	return netip.MustParseAddr(s)
}

func TestNew(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		wantErr  bool
	}{
		{
			name:     "Happy path",
			interval: 15 * time.Second,
		},
		{
			name:     "zero interval",
			interval: 0,
			wantErr:  true,
		},
		{
			name:     "negative interval",
			interval: -1,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := New(tt.interval)

			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, res)
				return
			}

			require.NoError(t, err)
			require.Empty(t, res.services)
			require.Equal(t, tt.interval, res.interval)
		})
	}
}

func TestResolver_Concurency(t *testing.T) {
	const gorutineCount = 100

}

func TestUpsertService(t *testing.T) {
	t.Run("stores backends under service key", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		svc := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{
				{IP: mustAddr(t, "10.0.0.1"), Port: 8080},
				{IP: mustAddr(t, "10.0.0.2"), Port: 8080},
			},
		}

		r.UpsertService(svc)

		wantKey := serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 80}
		want := []netip.Addr{mustAddr(t, "10.0.0.1"), mustAddr(t, "10.0.0.2")}
		assert.Equal(t, want, r.services[wantKey])
	})

	t.Run("deduplicates backend IPs preserving first-seen order", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		svc := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{
				{IP: mustAddr(t, "10.0.0.1"), Port: 8080},
				{IP: mustAddr(t, "10.0.0.2"), Port: 8081},
				{IP: mustAddr(t, "10.0.0.1"), Port: 8082},
				{IP: mustAddr(t, "10.0.0.3"), Port: 8083},
			},
		}

		r.UpsertService(svc)

		key := serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 80}
		want := []netip.Addr{
			mustAddr(t, "10.0.0.1"),
			mustAddr(t, "10.0.0.2"),
			mustAddr(t, "10.0.0.3"),
		}
		assert.Equal(t, want, r.services[key])
	})

	t.Run("overwrites existing entry for same key", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		key := serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 80}

		first := domain.Service{
			VIP:      key.vip,
			Protocol: key.protocol,
			Port:     key.port,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.1"), Port: 8080}},
		}
		r.UpsertService(first)

		second := domain.Service{
			VIP:      key.vip,
			Protocol: key.protocol,
			Port:     key.port,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.9"), Port: 9090}},
		}
		r.UpsertService(second)

		assert.Equal(t, []netip.Addr{mustAddr(t, "10.0.0.9")}, r.services[key])
	})

	t.Run("stores empty backends as empty slice", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		svc := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
		}
		r.UpsertService(svc)

		key := serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 80}
		assert.Empty(t, r.services[key])
	})

	t.Run("different keys coexist independently", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		tcp := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.1"), Port: 8080}},
		}
		udp := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoUDP,
			Port:     80,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.2"), Port: 8080}},
		}
		otherPort := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     443,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.3"), Port: 8080}},
		}

		r.UpsertService(tcp)
		r.UpsertService(udp)
		r.UpsertService(otherPort)

		assert.Equal(t, []netip.Addr{mustAddr(t, "10.0.0.1")}, r.services[serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 80}])
		assert.Equal(t, []netip.Addr{mustAddr(t, "10.0.0.2")}, r.services[serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoUDP, port: 80}])
		assert.Equal(t, []netip.Addr{mustAddr(t, "10.0.0.3")}, r.services[serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 443}])
	})
}

func TestDeleteService(t *testing.T) {
	t.Run("removes existing key", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		svc := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.1"), Port: 8080}},
		}
		key := serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 80}

		r.UpsertService(svc)
		r.DeleteService(svc)

		_, ok := r.services[key]
		assert.False(t, ok)
	})

	t.Run("no-op when key is absent", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		svc := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
		}

		require.NotPanics(t, func() {
			r.DeleteService(svc)
		})
		assert.Len(t, r.services, 0)
	})

	t.Run("deleting one key leaves others intact", func(t *testing.T) {
		r, err := New(time.Hour)
		require.NoError(t, err)

		tcp := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.1"), Port: 8080}},
		}
		udp := domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoUDP,
			Port:     80,
			Backends: []domain.Backend{{IP: mustAddr(t, "10.0.0.2"), Port: 8080}},
		}

		r.UpsertService(tcp)
		r.UpsertService(udp)
		r.DeleteService(tcp)

		tcpKey := serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoTCP, port: 80}
		udpKey := serviceKey{vip: mustAddr(t, "192.168.1.10"), protocol: domain.ProtoUDP, port: 80}

		_, ok := r.services[tcpKey]
		assert.False(t, ok)
		assert.Equal(t, []netip.Addr{mustAddr(t, "10.0.0.2")}, r.services[udpKey])
	})
}

func TestResolveAll(t *testing.T) {
	setup := func(t *testing.T, pingFn func(net.IP) error) *Resolver {
		t.Helper()
		r, err := New(time.Hour)
		require.NoError(t, err)
		r.ping = pingFn
		return r
	}

	t.Run("pings each unique backend IP exactly once across services", func(t *testing.T) {
		called := make(map[netip.Addr]int)
		r := setup(t, func(ip net.IP) error {
			addr, ok := netip.AddrFromSlice(ip)
			require.True(t, ok)
			called[addr]++
			return nil
		})

		r.UpsertService(domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{
				{IP: mustAddr(t, "10.0.0.1"), Port: 8080},
				{IP: mustAddr(t, "10.0.0.2"), Port: 8080},
			},
		})
		r.UpsertService(domain.Service{
			VIP:      mustAddr(t, "192.168.1.11"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{
				{IP: mustAddr(t, "10.0.0.2"), Port: 9090},
				{IP: mustAddr(t, "10.0.0.3"), Port: 9090},
			},
		})

		r.resolveAll()

		assert.Equal(t, map[netip.Addr]int{
			mustAddr(t, "10.0.0.1"): 1,
			mustAddr(t, "10.0.0.2"): 1,
			mustAddr(t, "10.0.0.3"): 1,
		}, called)
	})

	t.Run("does nothing when there are no services", func(t *testing.T) {
		called := 0
		r := setup(t, func(net.IP) error {
			called++
			return nil
		})

		r.resolveAll()

		assert.Zero(t, called)
	})

	t.Run("skips services with empty backends", func(t *testing.T) {
		called := 0
		r := setup(t, func(net.IP) error {
			called++
			return nil
		})

		r.UpsertService(domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
		})

		r.resolveAll()

		assert.Zero(t, called)
	})

	t.Run("keeps probing remaining IPs when a ping fails", func(t *testing.T) {
		called := make(map[netip.Addr]int)
		r := setup(t, func(ip net.IP) error {
			addr, ok := netip.AddrFromSlice(ip)
			require.True(t, ok)
			called[addr]++
			if addr == mustAddr(t, "10.0.0.1") {
				return errors.New("probe failed")
			}
			return nil
		})

		r.UpsertService(domain.Service{
			VIP:      mustAddr(t, "192.168.1.10"),
			Protocol: domain.ProtoTCP,
			Port:     80,
			Backends: []domain.Backend{
				{IP: mustAddr(t, "10.0.0.1"), Port: 8080},
				{IP: mustAddr(t, "10.0.0.2"), Port: 8080},
			},
		})

		r.resolveAll()

		assert.Equal(t, map[netip.Addr]int{
			mustAddr(t, "10.0.0.1"): 1,
			mustAddr(t, "10.0.0.2"): 1,
		}, called)
	})
}
