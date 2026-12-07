package dht

import (
	"net/netip"
	"path/filepath"
	"testing"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/stretchr/testify/require"
)

func TestOptionBootstrapPeerFile(t *testing.T) {
	t.Run("nodes restored from the file are in the table and not questionable", func(t *testing.T) {
		saved := []krpc.NodeInfo{
			{ID: int160.Random().AsByteArray(), Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.2:6881"))},
			{ID: int160.Random().AsByteArray(), Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.3:6881"))},
			{ID: int160.Random().AsByteArray(), Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.4:6881"))},
		}

		path := filepath.Join(t.TempDir(), "torrent.peers")
		require.NoError(t, WriteNodesToFile(saved, path))

		s := mustNewServer(t, OptionBootstrapPeerFile(path))
		b := backgroundServe(t, s, mustListenUDP(t, "127.0.0.1:0"))
		tbl := b.Routing()

		// the table is populated when the server first needs starting nodes, which a traversal or the maintainer does.
		_, err := s.TraversalStartingNodes()
		require.NoError(t, err)

		// the restored nodes must be in the table, otherwise the check below passes vacuously.
		require.Equal(t, len(saved), tbl.numNodes(), "restored nodes were not added to the table")

		root := b.ID()
		restored := map[int160.T]struct{}{}
		for _, ni := range saved {
			restored[int160.FromByteArray(ni.ID)] = struct{}{}
		}

		tbl.forNodes(func(n *node) bool {
			_, ok := restored[n.Id]
			require.True(t, ok, "unexpected node in the table: %v", n.Addr)
			require.False(t, tbl.isQuestionable(root, n), "restored node must not be questionable, it would be pinged on the first maintenance pass: %v", n.Addr)
			require.True(t, tbl.isGood(root, n), "restored node must be good: %v", n.Addr)
			return true
		})
	})
}
