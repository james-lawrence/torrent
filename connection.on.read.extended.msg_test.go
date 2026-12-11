package torrent

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/bencode"
	pp "github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/dht/krpc"
)

// TestConnectionOnReadExtendedMsg covers peers received through peer exchange. BEP 27, private torrents
// only connect to the peers their tracker returned.
func TestConnectionOnReadExtendedMsg(t *testing.T) {
	payload := bencode.MustMarshal(pp.PexMsg{
		Added:      krpc.CompactIPv4NodeAddrs{krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("203.0.113.7:6881"))},
		AddedFlags: []pp.PexPeerFlags{0},
	})

	t.Run("public torrent adds peers received through peer exchange", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection

		require.NoError(t, cn.onReadExtendedMsg(pp.PEXExtendedID, payload, ws))

		require.Equal(t, 1, cn.t.peers.Len())
	})

	t.Run("private torrent ignores peers received through peer exchange", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection
		private := true
		cn.t.info.Load().Private = &private

		require.NoError(t, cn.onReadExtendedMsg(pp.PEXExtendedID, payload, ws))

		require.Zero(t, cn.t.peers.Len(), "peers from peer exchange must not be used for private torrents")
	})
}
