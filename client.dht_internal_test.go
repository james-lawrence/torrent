package torrent

import (
	"net/netip"
	"testing"

	"github.com/james-lawrence/torrent/dht"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/internal/utpx"
	"github.com/james-lawrence/torrent/sockets"
	"github.com/stretchr/testify/require"
)

func TestClientAlwaysHasDHTIdentity(t *testing.T) {
	cl := TestingClient(t)

	require.NotNil(t, cl.config.dht)
	require.False(t, cl.config.dht.Available())

	// the client must be able to tell peers apart from itself.
	require.NotEqual(t, int160.Zero(), cl.config.dht.ID(netip.MustParseAddrPort("127.0.0.1:2000")))
}

func TestClientConfigDHT(t *testing.T) {
	id := int160.Random()
	d, err := dht.NewServer(32, dht.OptionNodeID(id))
	require.NoError(t, err)
	defer d.Close()

	cl := TestingClient(t, ClientConfigDHT(d))
	require.Same(t, d, cl.config.dht)
	require.Equal(t, id, cl.config.dht.ID(netip.MustParseAddrPort("127.0.0.1:2000")))

	// nil keeps the socketless default.
	cl = TestingClient(t, ClientConfigDHT(nil))
	require.NotNil(t, cl.config.dht)
	require.NotSame(t, d, cl.config.dht)
}

func TestBindServesPacketSockets(t *testing.T) {
	cl := TestingClient(t)

	u, err := utpx.New("udp4", "localhost:")
	require.NoError(t, err)
	defer u.Close()

	require.False(t, cl.config.dht.Available())
	require.NoError(t, cl.Bind(sockets.New(u, u)))
	require.True(t, cl.config.dht.Available())
}
