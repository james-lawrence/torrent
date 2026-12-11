package torrent

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	pp "github.com/james-lawrence/torrent/btprotocol"
)

// TestConnectionSendInitialPEX covers sharing the peer list with a peer that supports peer exchange.
// BEP 27, private torrents never share their peers.
func TestConnectionSendInitialPEX(t *testing.T) {
	t.Run("public torrent shares its peers", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection
		cn.PeerExtensionIDs = map[pp.ExtensionName]pp.ExtensionNumber{pp.ExtensionNamePex: 1}

		other := newConnection(cn.cfg, nil, true, netip.MustParseAddrPort("127.0.0.1:6001"), &pp.ExtensionBits{}, 0, netip.AddrPort{})
		cn.t.pex.added(other)

		cn.sendInitialPEX(ws)

		require.NotZero(t, wsBufferLen(ws), "the peer list must be sent to a peer supporting peer exchange")
	})

	t.Run("private torrent does not share its peers", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection
		private := true
		cn.t.info.Load().Private = &private
		cn.PeerExtensionIDs = map[pp.ExtensionName]pp.ExtensionNumber{pp.ExtensionNamePex: 1}

		other := newConnection(cn.cfg, nil, true, netip.MustParseAddrPort("127.0.0.1:6001"), &pp.ExtensionBits{}, 0, netip.AddrPort{})
		cn.t.pex.added(other)

		cn.sendInitialPEX(ws)

		require.Zero(t, wsBufferLen(ws), "private torrents must not leak their peers through peer exchange")
	})
}
