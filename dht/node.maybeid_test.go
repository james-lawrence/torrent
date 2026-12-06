package dht

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/dht/int160"
)

func TestNodeMaybeId(t *testing.T) {
	addr := NewAddr(netip.MustParseAddrPort("127.0.0.1:6881"))

	t.Run("a node with an id reports it", func(t *testing.T) {
		id := int160.Random()
		n := node{nodeKey: nodeKey{Addr: addr, Id: id}}

		got := n.MaybeId()
		require.True(t, got.Id.Ok)
		require.Equal(t, id, got.Id.Value)
		require.Equal(t, addr.KRPC(), got.Addr)
	})

	t.Run("a node without an id reports none", func(t *testing.T) {
		n := node{nodeKey: nodeKey{Addr: addr}}

		got := n.MaybeId()
		require.False(t, got.Id.Ok)
		require.Equal(t, addr.KRPC(), got.Addr)
	})
}
