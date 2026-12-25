package announcer

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/zapi-web/micro-metallb/internal/announcer/mocks"
)

func newTestAnnouncer(t *testing.T) (*Announcer, *mockSpeaker) {
	t.Helper()

	sp := newMockSpeaker(t)
	metrics := mocks.NewMetrics(t)
	metrics.On("SetAnnouncedVIPs", mock.Anything).Maybe()
	metrics.On("SetBGPSessionUp", mock.Anything, mock.Anything, mock.Anything).Maybe()
	a := &Announcer{
		cfg:             Config{LocalASN: 64512, RouterID: netip.MustParseAddr("10.0.0.1")},
		nextHop:         netip.MustParseAddr("10.0.0.1"),
		speaker:         sp,
		metrics:         metrics,
		shutdownTimeout: time.Second,
		held:            make(map[netip.Addr]struct{}),
	}

	return a, sp
}

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		nextHop string
		wantErr string
	}{
		{
			name:    "IPv4 next-hop",
			nextHop: "10.0.0.1",
		},
		{
			name:    "IPv6 next-hop",
			nextHop: "2001:db8::1",
			wantErr: "next-hop must be IPv4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := New(Config{}, netip.MustParseAddr(tt.nextHop), 3*time.Second, mocks.NewMetrics(t))

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, a)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, a)
			require.Equal(t, netip.MustParseAddr(tt.nextHop), a.nextHop)
			require.Equal(t, 3*time.Second, a.shutdownTimeout)
			require.NotNil(t, a.speaker)
			require.Empty(t, a.held)
		})
	}

	t.Run("defaults non-positive shutdown timeout", func(t *testing.T) {
		a, err := New(Config{}, netip.MustParseAddr("10.0.0.1"), 0, mocks.NewMetrics(t))
		require.NoError(t, err)
		require.Equal(t, defaultShutdownTimeout, a.shutdownTimeout)
	})
}

func TestRun(t *testing.T) {
	t.Run("starts bgp, watches peers and adds configured peers", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		peer := Peer{Address: netip.MustParseAddr("10.0.0.2"), ASN: 65001}
		a.cfg.Peers = []Peer{peer}

		sp.On("startBgp", mock.Anything, mock.Anything).Return(nil).Once()
		sp.On("watchPeerState", mock.Anything, mock.Anything).Return(nil).Once()
		sp.On("addPeer", mock.Anything, peer).Return(nil).Once()

		require.NoError(t, a.Run(context.Background()))
		require.True(t, a.started.Load())
	})

	t.Run("does not start twice", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)

		err := a.Run(context.Background())
		require.ErrorContains(t, err, "already started")
		sp.AssertNotCalled(t, "startBgp", mock.Anything, mock.Anything)
	})

	t.Run("returns error when startBgp fails", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)

		sp.On("startBgp", mock.Anything, mock.Anything).Return(errors.New("boom")).Once()

		err := a.Run(context.Background())
		require.ErrorContains(t, err, "failed to start bgp")
		require.False(t, a.started.Load())
	})

	t.Run("stops speaker when watchPeerState fails", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)

		sp.On("startBgp", mock.Anything, mock.Anything).Return(nil).Once()
		sp.On("watchPeerState", mock.Anything, mock.Anything).Return(errors.New("boom")).Once()
		sp.On("stop", mock.Anything).Return(nil).Once()

		err := a.Run(context.Background())
		require.ErrorContains(t, err, "failed to watch peer state")
		require.False(t, a.started.Load())
	})

	t.Run("stops speaker when addPeer fails", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.cfg.Peers = []Peer{{Address: netip.MustParseAddr("10.0.0.2"), ASN: 65001}}

		sp.On("startBgp", mock.Anything, mock.Anything).Return(nil).Once()
		sp.On("watchPeerState", mock.Anything, mock.Anything).Return(nil).Once()
		sp.On("addPeer", mock.Anything, mock.Anything).Return(errors.New("boom")).Once()
		sp.On("stop", mock.Anything).Return(nil).Once()

		err := a.Run(context.Background())
		require.ErrorContains(t, err, "failed to add")
		require.False(t, a.started.Load())
	})
}

func TestStop(t *testing.T) {
	t.Run("is a no-op when not started", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)

		require.NoError(t, a.Stop())

		sp.AssertNotCalled(t, "deletePath", mock.Anything, mock.Anything)
		sp.AssertNotCalled(t, "stop", mock.Anything)
		require.False(t, a.started.Load())
	})

	t.Run("withdraws held vips and stops speaker", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		vip := netip.MustParseAddr("192.168.1.10")
		a.held[vip] = struct{}{}
		a.started.Store(true)

		sp.On("deletePath", prefix(vip), a.nextHop).Return(nil).Once()
		sp.On("stop", mock.Anything).Return(nil).Once()

		require.NoError(t, a.Stop())
		require.Empty(t, a.held)
		require.False(t, a.started.Load())
		sp.AssertNumberOfCalls(t, "deletePath", 1)
		sp.AssertNumberOfCalls(t, "stop", 1)
	})

	t.Run("joins withdraw and stop errors", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		vip := netip.MustParseAddr("192.168.1.10")
		a.held[vip] = struct{}{}
		a.started.Store(true)

		sp.On("deletePath", prefix(vip), a.nextHop).Return(errors.New("delete failed")).Once()
		sp.On("stop", mock.Anything).Return(errors.New("stop failed")).Once()

		err := a.Stop()
		require.ErrorContains(t, err, "failed to cleanup announcer")
		require.ErrorContains(t, err, "withdraw")
		require.ErrorContains(t, err, "stop speaker")
		require.False(t, a.started.Load())
	})

	t.Run("is idempotent", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)

		sp.On("stop", mock.Anything).Return(nil).Once()

		require.NoError(t, a.Stop())
		require.NoError(t, a.Stop())

		sp.AssertNumberOfCalls(t, "stop", 1)
	})
}

func TestAnnounce(t *testing.T) {
	vip := netip.MustParseAddr("192.168.1.10")

	t.Run("fails when not started", func(t *testing.T) {
		a, _ := newTestAnnouncer(t)

		err := a.Announce(vip)
		require.ErrorIs(t, err, ErrAnnouncerIsNotStarted)
	})

	t.Run("rejects IPv6 vip", func(t *testing.T) {
		a, _ := newTestAnnouncer(t)
		a.started.Store(true)

		err := a.Announce(netip.MustParseAddr("2001:db8::1"))
		require.ErrorContains(t, err, "must be IPv4")
		require.Empty(t, a.held)
	})

	t.Run("adds path and remembers vip", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)

		sp.On("addPath", prefix(vip), a.nextHop).Return(nil).Once()

		require.NoError(t, a.Announce(vip))
		require.Contains(t, a.held, vip)
	})

	t.Run("does not remember vip when addPath fails", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)

		sp.On("addPath", prefix(vip), a.nextHop).Return(errors.New("boom")).Once()

		err := a.Announce(vip)
		require.ErrorContains(t, err, "failed to add bgp path")
		require.NotContains(t, a.held, vip)
	})

	t.Run("does not call addPath when vip is already announced", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)
		a.held[vip] = struct{}{}

		require.NoError(t, a.Announce(vip))

		sp.AssertNumberOfCalls(t, "addPath", 0)
		require.Contains(t, a.held, vip)
	})
}

func TestWithdraw(t *testing.T) {
	vip := netip.MustParseAddr("192.168.1.10")

	t.Run("fails when not started", func(t *testing.T) {
		a, _ := newTestAnnouncer(t)

		err := a.Withdraw(vip)
		require.ErrorIs(t, err, ErrAnnouncerIsNotStarted)
	})

	t.Run("rejects IPv6 vip", func(t *testing.T) {
		a, _ := newTestAnnouncer(t)
		a.started.Store(true)

		err := a.Withdraw(netip.MustParseAddr("2001:db8::1"))
		require.ErrorContains(t, err, "must be IPv4")
	})

	t.Run("deletes path and forgets vip", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)
		a.held[vip] = struct{}{}

		sp.On("deletePath", prefix(vip), a.nextHop).Return(nil).Once()

		require.NoError(t, a.Withdraw(vip))
		require.NotContains(t, a.held, vip)
	})

	t.Run("keeps vip when deletePath fails", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)
		a.held[vip] = struct{}{}

		sp.On("deletePath", prefix(vip), a.nextHop).Return(errors.New("boom")).Once()

		err := a.Withdraw(vip)
		require.ErrorContains(t, err, "failed to delete bgp path")
		require.Contains(t, a.held, vip)
	})

	t.Run("does not call deletePath when vip is not announced", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)

		require.NoError(t, a.Withdraw(vip))

		sp.AssertNumberOfCalls(t, "deletePath", 0)
		require.NotContains(t, a.held, vip)
	})

	t.Run("calls deletePath once when withdrawn twice", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		a.started.Store(true)
		a.held[vip] = struct{}{}

		sp.On("deletePath", prefix(vip), a.nextHop).Return(nil).Once()

		require.NoError(t, a.Withdraw(vip))
		require.NoError(t, a.Withdraw(vip))

		sp.AssertNumberOfCalls(t, "deletePath", 1)
		require.NotContains(t, a.held, vip)
	})
}

func TestWithdrawAll(t *testing.T) {
	t.Run("withdraws every held vip and clears state", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		vip1 := netip.MustParseAddr("192.168.1.10")
		vip2 := netip.MustParseAddr("192.168.1.11")
		a.held[vip1] = struct{}{}
		a.held[vip2] = struct{}{}

		sp.On("deletePath", prefix(vip1), a.nextHop).Return(nil).Once()
		sp.On("deletePath", prefix(vip2), a.nextHop).Return(nil).Once()

		require.NoError(t, a.withdrawAll())
		sp.AssertNumberOfCalls(t, "deletePath", 2)
		require.Empty(t, a.held)
	})

	t.Run("aggregates delete errors and still clears state", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		vip1 := netip.MustParseAddr("192.168.1.10")
		vip2 := netip.MustParseAddr("192.168.1.11")
		a.held[vip1] = struct{}{}
		a.held[vip2] = struct{}{}

		sp.On("deletePath", prefix(vip1), a.nextHop).Return(errors.New("boom1")).Once()
		sp.On("deletePath", prefix(vip2), a.nextHop).Return(errors.New("boom2")).Once()

		err := a.withdrawAll()
		require.ErrorContains(t, err, "failed to delete paths")
		sp.AssertNumberOfCalls(t, "deletePath", 2)
		require.Empty(t, a.held)
	})
}

func TestOnSessionUp(t *testing.T) {
	t.Run("re-announces every held vip", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		vip1 := netip.MustParseAddr("192.168.1.10")
		vip2 := netip.MustParseAddr("192.168.1.11")
		a.held[vip1] = struct{}{}
		a.held[vip2] = struct{}{}

		sp.On("addPath", prefix(vip1), a.nextHop).Return(nil).Once()
		sp.On("addPath", prefix(vip2), a.nextHop).Return(nil).Once()

		a.onSessionUp()

		sp.AssertNumberOfCalls(t, "addPath", 2)
		require.Len(t, a.held, 2)
	})

	t.Run("keeps re-announcing when one vip fails", func(t *testing.T) {
		a, sp := newTestAnnouncer(t)
		vip1 := netip.MustParseAddr("192.168.1.10")
		vip2 := netip.MustParseAddr("192.168.1.11")
		a.held[vip1] = struct{}{}
		a.held[vip2] = struct{}{}

		sp.On("addPath", prefix(vip1), a.nextHop).Return(errors.New("boom")).Once()
		sp.On("addPath", prefix(vip2), a.nextHop).Return(nil).Once()

		require.NotPanics(t, a.onSessionUp)
		sp.AssertNumberOfCalls(t, "addPath", 2)
	})
}
