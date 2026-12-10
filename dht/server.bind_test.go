package dht

import (
	"net"
	"testing"

	"github.com/james-lawrence/torrent/internal/utpx"
	"github.com/james-lawrence/torrent/sockets"
	"github.com/stretchr/testify/require"
)

func TestServerBind(t *testing.T) {
	t.Run("ignores sockets that are not packet sockets", func(t *testing.T) {
		s := mustNewServer(t)

		l, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		require.NoError(t, s.Bind(sockets.New(l, &net.Dialer{})))
		require.False(t, s.Available())
		require.Empty(t, s.bindings)
	})

	t.Run("serves a packet socket", func(t *testing.T) {
		s := mustNewServer(t)

		u, err := utpx.New("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = u.Close() })

		require.NoError(t, s.Bind(sockets.New(u, u)))
		require.True(t, s.Available())
		require.Len(t, s.bindings, 1)
	})

	t.Run("binding the same socket twice is a noop", func(t *testing.T) {
		s := mustNewServer(t)

		u, err := utpx.New("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = u.Close() })

		sock := sockets.New(u, u)
		require.NoError(t, s.Bind(sock))
		require.NoError(t, s.Bind(sock))
		require.Len(t, s.bindings, 1)
	})

	t.Run("binding the same wildcard socket twice is a noop", func(t *testing.T) {
		s := mustNewServer(t)

		u, err := utpx.New("udp4", ":0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = u.Close() })

		sock := sockets.New(u, u)
		require.NoError(t, s.Bind(sock))
		bound := len(s.bindings)
		require.NotZero(t, bound)

		require.NoError(t, s.Bind(sock))
		require.Len(t, s.bindings, bound)
	})

	t.Run("serves distinct sockets sharing an address on different ports", func(t *testing.T) {
		s := mustNewServer(t)

		a, err := utpx.New("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = a.Close() })

		b, err := utpx.New("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })

		require.NoError(t, s.Bind(sockets.New(a, a)))
		require.NoError(t, s.Bind(sockets.New(b, b)))
		require.Len(t, s.bindings, 2)
	})
}
