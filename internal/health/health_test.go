package health

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

func newTestBackend() domain.Backend {
	return domain.Backend{IP: netip.MustParseAddr("127.0.0.1"), Port: 8080}
}

func newTestChecker(
	t *testing.T,
	workers int,
	interval time.Duration,
	probe func(context.Context, domain.Backend) bool,
) *Checker {
	t.Helper()

	if probe == nil {
		probe = func(context.Context, domain.Backend) bool { return true }
	}

	c := New(workers, interval)
	c.checkInterval = interval
	c.probe = probe
	t.Cleanup(c.Stop)
	return c
}

func TestNew(t *testing.T) {
	tests := []struct {
		name         string
		workers      int
		interval     time.Duration
		wantWorkers  int
		wantInterval time.Duration
	}{
		{
			name:         "positive values are preserved",
			workers:      2,
			interval:     2 * time.Second,
			wantWorkers:  2,
			wantInterval: 2 * time.Second,
		},
		{
			name:         "zero workers defaults",
			workers:      0,
			interval:     2 * time.Second,
			wantWorkers:  defaultWorkerCount,
			wantInterval: 2 * time.Second,
		},
		{
			name:         "negative workers defaults",
			workers:      -1,
			interval:     2 * time.Second,
			wantWorkers:  defaultWorkerCount,
			wantInterval: 2 * time.Second,
		},
		{
			name:         "zero interval defaults",
			workers:      2,
			interval:     0,
			wantWorkers:  2,
			wantInterval: defaultCheckInterval,
		},
		{
			name:         "negative interval defaults",
			workers:      2,
			interval:     -time.Second,
			wantWorkers:  2,
			wantInterval: defaultCheckInterval,
		},
		{
			name:         "sub-second interval defaults",
			workers:      2,
			interval:     999 * time.Millisecond,
			wantWorkers:  2,
			wantInterval: defaultCheckInterval,
		},
		{
			name:         "one second interval is preserved",
			workers:      2,
			interval:     time.Second,
			wantWorkers:  2,
			wantInterval: time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := New(tt.workers, tt.interval)
			t.Cleanup(c.Stop)

			require.Equal(t, tt.wantWorkers, c.workerCount)
			require.Equal(t, tt.wantInterval, c.checkInterval)
			require.NotNil(t, c.probe)
		})
	}
}

func TestChecker_RunAndStop(t *testing.T) {
	var calls atomic.Int64
	var alive atomic.Bool
	alive.Store(true)

	c := newTestChecker(t, 1, 20*time.Millisecond, func(context.Context, domain.Backend) bool {
		calls.Add(1)
		return alive.Load()
	})
	backend := newTestBackend()

	c.Run(t.Context())
	c.AddBackend(backend)

	require.Eventually(t, func() bool {
		ok, err := c.GetStatus(backend)
		return err == nil && ok
	}, 2*time.Second, 5*time.Millisecond, "backend should become healthy after two consecutive successes")

	alive.Store(false)

	require.Eventually(t, func() bool {
		ok, err := c.GetStatus(backend)
		return err == nil && !ok
	}, 2*time.Second, 5*time.Millisecond, "backend should become unhealthy after three consecutive failures")
	require.GreaterOrEqual(t, calls.Load(), int64(healthyThreshold+unhealthyThreshold))

	c.Stop()
	c.Stop()

	require.True(t, c.queue.ShuttingDown())
	require.Nil(t, c.cancel)
}

func TestChecker_AddBackend(t *testing.T) {
	c := newTestChecker(t, 1, 20*time.Millisecond, nil)
	backend := newTestBackend()

	c.AddBackend(backend)
	c.AddBackend(backend)

	c.mu.RLock()
	_, registered := c.backends[backend]
	backendCount := len(c.backends)
	c.mu.RUnlock()

	require.True(t, registered)
	require.Equal(t, 1, backendCount)

	ok, err := c.GetStatus(backend)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.False(t, ok)
}

func TestChecker_RemoveBackend(t *testing.T) {
	c := newTestChecker(t, 1, 20*time.Millisecond, nil)
	backend := newTestBackend()
	c.AddBackend(backend)
	c.setStatus(backend, true)
	c.setStatus(backend, true)

	ok, err := c.GetStatus(backend)
	require.NoError(t, err)
	require.True(t, ok)

	c.RemoveBackend(backend)

	ok, err = c.GetStatus(backend)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.False(t, ok)

	c.setStatus(backend, true)

	ok, err = c.GetStatus(backend)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.False(t, ok)
}

func TestChecker_GetStatus(t *testing.T) {
	t.Run("unregistered backend", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()

		ok, err := c.GetStatus(backend)

		require.ErrorIs(t, err, domain.ErrNotFound)
		require.False(t, ok)
	})

	t.Run("registered but not probed", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()
		c.AddBackend(backend)

		ok, err := c.GetStatus(backend)

		require.ErrorIs(t, err, domain.ErrNotFound)
		require.False(t, ok)
	})

	t.Run("probed and unhealthy", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()
		c.AddBackend(backend)
		c.setStatus(backend, false)

		ok, err := c.GetStatus(backend)

		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("healthy", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()
		c.AddBackend(backend)
		c.setStatus(backend, true)
		c.setStatus(backend, true)

		ok, err := c.GetStatus(backend)

		require.NoError(t, err)
		require.True(t, ok)
	})
}

func TestPing(t *testing.T) {
	t.Run("reachable listener", func(t *testing.T) {
		addr := startTestListener(t)
		backend := domain.Backend{IP: addr.Addr(), Port: addr.Port()}

		require.True(t, ping(t.Context(), backend))
	})

	t.Run("closed port", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().(*net.TCPAddr).AddrPort()
		require.NoError(t, ln.Close())
		backend := domain.Backend{IP: addr.Addr(), Port: addr.Port()}

		require.False(t, ping(t.Context(), backend))
	})

	t.Run("canceled context", func(t *testing.T) {
		addr := startTestListener(t)
		backend := domain.Backend{IP: addr.Addr(), Port: addr.Port()}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.False(t, ping(ctx, backend))
	})
}

func startTestListener(t *testing.T) netip.AddrPort {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	return ln.Addr().(*net.TCPAddr).AddrPort()
}

func TestChecker_setStatus(t *testing.T) {
	tests := []struct {
		name    string
		initial status
		steps   []bool
		want    status
	}{
		{
			name:  "stays unhealthy after single success",
			steps: []bool{true},
			want:  status{alive: false, ok: 1, fails: 0},
		},
		{
			name:  "becomes healthy after two consecutive successes",
			steps: []bool{true, true},
			want:  status{alive: true, ok: 2, fails: 0},
		},
		{
			name:  "failure resets success streak",
			steps: []bool{true, false, true},
			want:  status{alive: false, ok: 1, fails: 0},
		},
		{
			name:    "marks unhealthy after three failures",
			initial: status{alive: true, ok: 2},
			steps:   []bool{false, false, false},
			want:    status{alive: false, ok: 0, fails: 3},
		},
		{
			name:    "two failures do not flap a healthy backend",
			initial: status{alive: true, ok: 2},
			steps:   []bool{false, false},
			want:    status{alive: true, ok: 0, fails: 2},
		},
		{
			name:    "success resets failure streak",
			initial: status{alive: true, ok: 2},
			steps:   []bool{false, false, true, false, false},
			want:    status{alive: true, ok: 0, fails: 2},
		},
		{
			name:    "recovers after two consecutive successes",
			initial: status{alive: false, fails: 3},
			steps:   []bool{true, true},
			want:    status{alive: true, ok: 2, fails: 0},
		},
		{
			name:    "success streak resets after failure while unhealthy",
			initial: status{alive: false, ok: 1},
			steps:   []bool{false, true},
			want:    status{alive: false, ok: 1, fails: 0},
		},
		{
			name:    "success counter saturates",
			initial: status{alive: true, ok: 2},
			steps:   []bool{true, true, true},
			want:    status{alive: true, ok: 2, fails: 0},
		},
		{
			name:    "failure counter saturates",
			initial: status{alive: false, fails: 3},
			steps:   []bool{false, false, false},
			want:    status{alive: false, ok: 0, fails: 3},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestChecker(t, 1, 20*time.Millisecond, nil)
			backend := newTestBackend()
			c.AddBackend(backend)

			c.mu.Lock()
			c.backendsStatus[backend] = tt.initial
			c.mu.Unlock()

			for _, alive := range tt.steps {
				c.setStatus(backend, alive)
			}

			c.mu.RLock()
			got := c.backendsStatus[backend]
			c.mu.RUnlock()

			require.Equal(t, tt.want, got)
		})
	}

	t.Run("ignores unregistered backend", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()

		c.setStatus(backend, true)

		c.mu.RLock()
		_, exists := c.backendsStatus[backend]
		c.mu.RUnlock()

		require.False(t, exists)
	})
}

func TestRandomDuration(t *testing.T) {
	t.Run("non-positive max returns zero", func(t *testing.T) {
		require.Equal(t, time.Duration(0), randomDuration(0))
		require.Equal(t, time.Duration(0), randomDuration(-time.Second))
	})

	t.Run("positive max returns value below max", func(t *testing.T) {
		const maxVal = time.Second

		for range 1000 {
			d := randomDuration(maxVal)
			require.GreaterOrEqual(t, d, time.Duration(0))
			require.Less(t, d, maxVal)
		}
	})
}

func TestJitteredInterval(t *testing.T) {
	t.Run("non-positive base returns zero", func(t *testing.T) {
		require.Equal(t, time.Duration(0), jitteredInterval(0))
		require.Equal(t, time.Duration(0), jitteredInterval(-time.Second))
	})

	t.Run("below jitter granularity returns base", func(t *testing.T) {
		const base = 5 * time.Nanosecond
		require.Equal(t, base, jitteredInterval(base))
	})

	t.Run("within ten percent above base", func(t *testing.T) {
		const base = time.Second
		maxJitter := base / 10

		for range 1000 {
			d := jitteredInterval(base)
			require.GreaterOrEqual(t, d, base)
			require.LessOrEqual(t, d, base+maxJitter)
		}
	})
}
