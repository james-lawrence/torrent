package dht

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/stretchr/testify/require"
)

func TestUpdateNodeRejectsUnreachableAddress(t *testing.T) {
	id := krpc.ID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20}

	t.Run("ipv4 loopback binding rejects routed address", func(t *testing.T) {
		s := mustNewServer(t)
		pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		binding := b.(*socketbinding)
		err = binding.updateNode(
			NodeFromAddr(NewAddr(netip.MustParseAddrPort("192.168.1.1:12345")), id),
			false,
			func(*node) {},
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "node not allowed in this table")
	})

	t.Run("ipv6 loopback binding rejects routed address", func(t *testing.T) {
		s := mustNewServer(t)
		pc, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.ParseIP("::1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		binding := b.(*socketbinding)
		err = binding.updateNode(
			NodeFromAddr(NewAddr(netip.MustParseAddrPort("[2a00:1370:81ac:820:4dea:ca75:322:3d54]:12345")), id),
			false,
			func(*node) {},
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "node not allowed in this table")
	})

	t.Run("ipv4 binding rejects ipv6 address", func(t *testing.T) {
		s := mustNewServer(t)
		pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		binding := b.(*socketbinding)
		err = binding.updateNode(
			NodeFromAddr(NewAddr(netip.MustParseAddrPort("[2001:db8::1]:12345")), id),
			false,
			func(*node) {},
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "node not allowed in this table")
	})

	t.Run("ipv6 binding rejects ipv4 address", func(t *testing.T) {
		s := mustNewServer(t)
		pc, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.ParseIP("::1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		binding := b.(*socketbinding)
		err = binding.updateNode(
			NodeFromAddr(NewAddr(netip.MustParseAddrPort("192.168.1.1:12345")), id),
			false,
			func(*node) {},
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "node not allowed in this table")
	})

	t.Run("ipv4 binding rejects ipv6 loopback address", func(t *testing.T) {
		s := mustNewServer(t)
		pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		binding := b.(*socketbinding)
		err = binding.updateNode(
			NodeFromAddr(NewAddr(netip.MustParseAddrPort("[::1]:12345")), id),
			false,
			func(*node) {},
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "node not allowed in this table")
	})

	t.Run("ipv6 binding rejects ipv4 loopback address", func(t *testing.T) {
		s := mustNewServer(t)
		pc, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.ParseIP("::1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })

		b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
		require.NoError(t, err)

		binding := b.(*socketbinding)
		err = binding.updateNode(
			NodeFromAddr(NewAddr(netip.MustParseAddrPort("127.0.0.1:12345")), id),
			false,
			func(*node) {},
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "node not allowed in this table")
	})
}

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
