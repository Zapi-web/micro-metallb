package announcer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"time"

	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
	"github.com/osrg/gobgp/v4/pkg/server"
)

const bgpPort = 179

var errServerIsNotStarted = errors.New("bgp server is not started")

//go:generate mockery --name speaker --inpackage
type speaker interface {
	startBgp(ctx context.Context, cfg Config) error
	addPeer(ctx context.Context, peer Peer) error
	addPath(vip netip.Prefix, nextHop netip.Addr) error
	deletePath(vip netip.Prefix, nextHop netip.Addr) error
	watchPeerState(ctx context.Context, onState func(Peer, bool)) error
	stop(ctx context.Context) error
}

type gobgpSpeaker struct {
	server *server.BgpServer
}

var _ speaker = (*gobgpSpeaker)(nil)

func newGobgpSpeaker() *gobgpSpeaker {
	return &gobgpSpeaker{}
}

func (s *gobgpSpeaker) startBgp(ctx context.Context, cfg Config) error {
	if s.server != nil {
		return errors.New("bgp server already started")
	}

	level := new(slog.LevelVar)
	level.Set(slog.LevelInfo)
	s.server = server.NewBgpServer(server.LoggerOption(slog.Default(), level))
	go s.server.Serve()

	port := cfg.ListenPort
	if port == 0 {
		port = bgpPort
	}

	err := s.server.StartBgp(ctx, &api.StartBgpRequest{
		Global: &api.Global{
			Asn:        cfg.LocalASN,
			RouterId:   cfg.RouterID.String(),
			ListenPort: int32(port),
		},
	})
	if err != nil {
		return fmt.Errorf("start bgp: %w", err)
	}
	return nil
}

func (s *gobgpSpeaker) addPeer(ctx context.Context, peer Peer) error {
	if s.server == nil {
		return errServerIsNotStarted
	}

	err := s.server.AddPeer(ctx, &api.AddPeerRequest{
		Peer: &api.Peer{
			Conf: &api.PeerConf{
				NeighborAddress: peer.Address.String(),
				PeerAsn:         peer.ASN,
			},
			AfiSafis: []*api.AfiSafi{{
				Config: &api.AfiSafiConfig{
					Family: &api.Family{
						Afi:  api.Family_AFI_IP,
						Safi: api.Family_SAFI_UNICAST,
					},
					Enabled: true,
				},
			}},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to add peer %s: %w", peer.Address, err)
	}
	return nil
}

func (s *gobgpSpeaker) addPath(vip netip.Prefix, nextHop netip.Addr) error {
	if s.server == nil {
		return errServerIsNotStarted
	}

	path, err := newPath(vip, nextHop)
	if err != nil {
		return err
	}

	if _, err := s.server.AddPath(apiutil.AddPathRequest{Paths: []*apiutil.Path{path}}); err != nil {
		return fmt.Errorf("failed to add path %s: %w", vip, err)
	}
	return nil
}

func (s *gobgpSpeaker) deletePath(vip netip.Prefix, nextHop netip.Addr) error {
	if s.server == nil {
		return errServerIsNotStarted
	}

	path, err := newPath(vip, nextHop)
	if err != nil {
		return err
	}

	if err := s.server.DeletePath(apiutil.DeletePathRequest{Paths: []*apiutil.Path{path}}); err != nil {
		return fmt.Errorf("failed to delete path %s: %w", vip, err)
	}
	return nil
}

func (s *gobgpSpeaker) watchPeerState(ctx context.Context, onState func(Peer, bool)) error {
	if s.server == nil {
		return errServerIsNotStarted
	}

	err := s.server.WatchEvent(ctx, server.WatchEventMessageCallbacks{
		OnPeerUpdate: func(ev *apiutil.WatchEventMessage_PeerEvent, _ time.Time) {
			if ev.Type != apiutil.PEER_EVENT_STATE {
				return
			}
			peerAddr, err := netip.ParseAddr(ev.Peer.Conf.NeighborAddress.String())
			if err != nil {
				slog.WarnContext(ctx, "invalid peer address in event", "err", err)
				return
			}
			peer := Peer{Address: peerAddr, ASN: ev.Peer.Conf.PeerASN}
			up := ev.Peer.State.SessionState == bgp.BGP_FSM_ESTABLISHED
			slog.DebugContext(ctx, "peer state changed", "peer", peerAddr, "state", ev.Peer.State.SessionState.String())
			if up {
				slog.InfoContext(ctx, "peer session established", "peer", peerAddr)
			}
			onState(peer, up)
		},
	}, server.WatchPeer())
	if err != nil {
		return fmt.Errorf("failed to watch peer state: %w", err)
	}
	return nil
}

func (s *gobgpSpeaker) stop(_ context.Context) error {
	if s.server == nil {
		return nil
	}

	s.server.Stop()
	s.server = nil
	return nil
}

func newPath(vip netip.Prefix, nextHop netip.Addr) (*apiutil.Path, error) {
	nlri, err := bgp.NewIPAddrPrefix(vip)
	if err != nil {
		return nil, fmt.Errorf("failed to build nlri for %s: %w", vip, err)
	}
	nh, err := bgp.NewPathAttributeNextHop(nextHop)
	if err != nil {
		return nil, fmt.Errorf("failed to build next-hop %s: %w", nextHop, err)
	}

	return &apiutil.Path{
		Family: bgp.RF_IPv4_UC,
		Nlri:   nlri,
		Attrs: []bgp.PathAttributeInterface{
			bgp.NewPathAttributeOrigin(0),
			nh,
		},
	}, nil
}
