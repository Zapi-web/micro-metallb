package health

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/zapi-web/micro-metallb/internal/domain"
	"github.com/zapi-web/micro-metallb/internal/health/mocks"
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

	metrics := mocks.NewMetrics(t)
	metrics.On("SetBackendUp", mock.Anything, mock.Anything).Maybe()
	metrics.On("DeleteBackendUp", mock.Anything).Maybe()

	c := New(workers, interval, metrics)
	c.checkInterval = interval
	c.probe = probe
	t.Cleanup(c.Stop)
	return c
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
			c := New(tt.workers, tt.interval, mocks.NewMetrics(t))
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
	refs, registered := c.backends[backend]
	backendCount := len(c.backends)
	c.mu.RUnlock()

	require.True(t, registered)
	require.Equal(t, 2, refs)
	require.Equal(t, 1, backendCount)

	ok, err := c.GetStatus(backend)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.False(t, ok)
}

func TestChecker_FirstProbeIsImmediate(t *testing.T) {
	var calls atomic.Int64
	c := newTestChecker(t, 1, 10*time.Second, func(context.Context, domain.Backend) bool {
		calls.Add(1)
		return true
	})
	backend := newTestBackend()

	c.Run(t.Context())
	c.AddBackend(backend)

	require.Eventually(t, func() bool {
		return calls.Load() >= 1
	}, time.Second, 5*time.Millisecond, "first probe should start without waiting for checkInterval")
}

func TestChecker_RemoveBackend(t *testing.T) {
	t.Run("deletes backend and its status", func(t *testing.T) {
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
	})

	t.Run("keeps status until last reference is removed", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()
		c.AddBackend(backend)
		c.AddBackend(backend)
		c.setStatus(backend, true)
		c.setStatus(backend, true)

		c.RemoveBackend(backend)

		ok, err := c.GetStatus(backend)
		require.NoError(t, err)
		require.True(t, ok)

		c.RemoveBackend(backend)

		ok, err = c.GetStatus(backend)
		require.ErrorIs(t, err, domain.ErrNotFound)
		require.False(t, ok)

		c.RemoveBackend(backend)
	})
}

func TestChecker_GetStatus(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*Checker, domain.Backend)
		wantOK  bool
		wantErr error
	}{
		{
			name:    "unregistered backend",
			wantErr: domain.ErrNotFound,
		},
		{
			name: "registered but not probed",
			setup: func(c *Checker, backend domain.Backend) {
				c.AddBackend(backend)
			},
			wantErr: domain.ErrNotFound,
		},
		{
			name: "probed and unhealthy",
			setup: func(c *Checker, backend domain.Backend) {
				c.AddBackend(backend)
				c.setStatus(backend, false)
			},
		},
		{
			name: "healthy",
			setup: func(c *Checker, backend domain.Backend) {
				c.AddBackend(backend)
				c.setStatus(backend, true)
				c.setStatus(backend, true)
			},
			wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestChecker(t, 1, 20*time.Millisecond, nil)
			backend := newTestBackend()
			if tt.setup != nil {
				tt.setup(c, backend)
			}

			ok, err := c.GetStatus(backend)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.False(t, ok)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantOK, ok)
		})
	}
}

func TestChecker_OnChange(t *testing.T) {
	t.Run("fires when backend becomes healthy and unhealthy", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()

		var events []domain.Backend
		c.SetOnChange(func(b domain.Backend) {
			if b == backend {
				events = append(events, b)
			}
		})

		c.AddBackend(backend)
		c.setStatus(backend, true)
		c.setStatus(backend, true)
		require.Len(t, events, 1)

		c.setStatus(backend, false)
		c.setStatus(backend, false)
		c.setStatus(backend, false)
		require.Len(t, events, 2)

		c.setStatus(backend, true)
		c.setStatus(backend, true)
		require.Len(t, events, 3)
	})

	t.Run("does not fire below thresholds or on removal", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()

		var events []domain.Backend
		c.SetOnChange(func(b domain.Backend) {
			if b == backend {
				events = append(events, b)
			}
		})

		c.AddBackend(backend)
		c.setStatus(backend, true)
		c.setStatus(backend, true)
		require.Len(t, events, 1)

		c.setStatus(backend, false)
		c.setStatus(backend, false)
		require.Len(t, events, 1)

		c.RemoveBackend(backend)
		require.Len(t, events, 1)
	})

	t.Run("passes changed backend key", func(t *testing.T) {
		c := newTestChecker(t, 1, 20*time.Millisecond, nil)
		backend := newTestBackend()

		var events []domain.Backend
		c.SetOnChange(func(b domain.Backend) {
			events = append(events, b)
		})

		c.AddBackend(backend)
		c.setStatus(backend, true)
		c.setStatus(backend, true)

		require.Equal(t, []domain.Backend{backend}, events)
	})
}

func TestPing(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) (context.Context, domain.Backend)
		want  bool
	}{
		{
			name: "reachable listener",
			setup: func(t *testing.T) (context.Context, domain.Backend) {
				t.Helper()
				addr := startTestListener(t)
				return t.Context(), domain.Backend{IP: addr.Addr(), Port: addr.Port()}
			},
			want: true,
		},
		{
			name: "closed port",
			setup: func(t *testing.T) (context.Context, domain.Backend) {
				t.Helper()
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				addr := ln.Addr().(*net.TCPAddr).AddrPort()
				require.NoError(t, ln.Close())
				return t.Context(), domain.Backend{IP: addr.Addr(), Port: addr.Port()}
			},
		},
		{
			name: "canceled context",
			setup: func(t *testing.T) (context.Context, domain.Backend) {
				t.Helper()
				addr := startTestListener(t)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx, domain.Backend{IP: addr.Addr(), Port: addr.Port()}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, backend := tt.setup(t)

			require.Equal(t, tt.want, ping(ctx, backend))
		})
	}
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

func TestJitteredInterval(t *testing.T) {
	tests := []struct {
		name string
		base time.Duration
		want time.Duration
	}{
		{
			name: "zero base returns zero",
			base: 0,
			want: 0,
		},
		{
			name: "negative base returns zero",
			base: -time.Second,
			want: 0,
		},
		{
			name: "below jitter granularity returns base",
			base: 5 * time.Nanosecond,
			want: 5 * time.Nanosecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, jitteredInterval(tt.base))
		})
	}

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
