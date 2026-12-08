package dht

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/stretchr/testify/require"
)

func TestSocketBindingSendToNode(t *testing.T) {
	t.Run("passive binding refuses to send and writes nothing", func(t *testing.T) {
		s := mustNewServer(t, OptionPassive(true))
		pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = peer.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		sent, err := b.(*socketbinding).SendToNode(t.Context(), []byte("ping"), NewAddr(netip.MustParseAddrPort(peer.LocalAddr().String())), 1)
		require.Error(t, err)
		require.False(t, sent)

		require.NoError(t, peer.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
		_, _, err = peer.ReadFrom(make([]byte, 16))
		require.Error(t, err, "nothing may be received by the peer")
	})

	t.Run("active binding sends", func(t *testing.T) {
		s := mustNewServer(t)
		pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = peer.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		sent, err := b.(*socketbinding).SendToNode(t.Context(), []byte("ping"), NewAddr(netip.MustParseAddrPort(peer.LocalAddr().String())), 1)
		require.NoError(t, err)
		require.True(t, sent)
	})
}
