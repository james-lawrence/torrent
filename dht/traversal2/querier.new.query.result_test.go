package traversal2

import (
	"errors"
	"net/netip"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/dht/krpc"
)

func TestNewQueryResult(t *testing.T) {
	from := addr("127.0.0.1", 6881)
	n4 := info(id(0x04), addr("10.0.0.4", 1))
	n6 := krpc.NodeInfo{ID: krpc.ID(id(0x06).AsByteArray()), Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("[2001:db8::6]:1"))}
	responder := krpc.ID(id(0x07).AsByteArray())
	timeout := errors.New("transaction timed out")

	t.Run("transport error is returned", func(t *testing.T) {
		_, err := NewQueryResult(from, krpc.Msg{}, timeout)
		require.ErrorIs(t, err, timeout)
		require.NotErrorIs(t, err, ErrBackpressure)
	})

	t.Run("transport error wins over a remote error", func(t *testing.T) {
		_, err := NewQueryResult(from, krpc.Msg{E: &krpc.Error{Code: 201, Msg: "generic"}}, timeout)
		require.ErrorIs(t, err, timeout)
	})

	t.Run("a send a paced socket declined is backpressure", func(t *testing.T) {
		_, err := NewQueryResult(from, krpc.Msg{}, syscall.EAGAIN)
		require.ErrorIs(t, err, ErrBackpressure)
		require.ErrorIs(t, err, syscall.EAGAIN)
	})

	t.Run("the error the remote sent is returned", func(t *testing.T) {
		_, err := NewQueryResult(from, krpc.Msg{E: &krpc.Error{Code: 203, Msg: "protocol error"}}, nil)
		require.ErrorIs(t, err, krpc.Error{Code: 203, Msg: "protocol error"})
	})

	t.Run("a reply with neither response nor error is malformed", func(t *testing.T) {
		_, err := NewQueryResult(from, krpc.Msg{}, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrBackpressure)
	})

	t.Run("a response without a token has an empty token", func(t *testing.T) {
		res, err := NewQueryResult(from, krpc.Msg{R: &krpc.Return{ID: responder}}, nil)
		require.NoError(t, err)
		require.Equal(t, "", res.Token)
	})

	t.Run("a response is converted", func(t *testing.T) {
		token := "token"
		peer := addr("10.0.0.9", 9)
		observed := addr("203.0.113.1", 4242)

		res, err := NewQueryResult(from, krpc.Msg{
			IP: observed,
			R: &krpc.Return{
				ID:     responder,
				Token:  &token,
				Nodes:  krpc.CompactIPv4NodeInfo{n4},
				Nodes6: krpc.CompactIPv6NodeInfo{n6},
				Values: []krpc.NodeAddr{peer},
			},
		}, nil)
		require.NoError(t, err)

		require.Equal(t, "token", res.Token)
		require.Equal(t, observed.AddrPort, res.IP)
		require.Equal(t, &krpc.NodeInfo{Addr: from, ID: responder}, res.ResponseFrom)
		require.Equal(t, []krpc.NodeInfo{n6, n4}, res.Nodes)
		require.Equal(t, []krpc.NodeAddr{peer}, res.Peers)
	})
}
