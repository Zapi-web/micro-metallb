package announcer

import (
	"context"
	"net/netip"
	"testing"

	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpeakerSmoke(t *testing.T) {
	sp := newGobgpSpeaker()
	ctx := context.Background()
	cfg := Config{
		LocalASN:   64512,
		RouterID:   netip.MustParseAddr("10.0.0.1"),
		ListenPort: 1790,
	}
	require.NoError(t, sp.startBgp(ctx, cfg), "startBgp")
	defer func() {
		if err := sp.stop(ctx); err != nil {
			t.Logf("stop: %v", err)
		}
	}()

	vip := netip.MustParsePrefix("192.168.200.10/32")
	nh := netip.MustParseAddr("10.0.0.1")

	require.NoError(t, sp.addPath(vip, nh), "addPath")
	assert.True(t, hasPath(t, sp, vip), "path %s not in local RIB after addPath", vip)

	require.NoError(t, sp.deletePath(vip, nh), "deletePath")
	assert.False(t, hasPath(t, sp, vip), "path %s still in RIB after deletePath", vip)
}

func hasPath(t *testing.T, sp *gobgpSpeaker, prefix netip.Prefix) bool {
	t.Helper()

	ok := false
	err := sp.server.ListPath(
		apiutil.ListPathRequest{TableType: api.TableType_TABLE_TYPE_GLOBAL, Family: bgp.RF_IPv4_UC},
		func(p bgp.NLRI, _ []*apiutil.Path) {
			if p.String() == prefix.String() {
				ok = true
			}
		},
	)
	require.NoError(t, err, "listPath")
	return ok
}
