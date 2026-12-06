package traversal2_test

import (
	"context"
	"iter"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/dht"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/dht/traversal2"
	"github.com/james-lawrence/torrent/internal/netx"
)

func mustListen(addr string) net.PacketConn {
	ret, err := net.ListenPacket("udp", addr)
	if err != nil {
		panic(err)
	}
	return ret
}

func backgroundServe(t *testing.T, s *dht.Server, pc net.PacketConn) dht.Binding {
	b, err := s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(pc.LocalAddr()))
	require.NoError(t, err)
	return b
}

// TestLiveDHT is a smoke test of traversal2 using a live DHT lookup for
// archlinux-2026.01.01-x86_64.iso.
//
// LIVE_DHT_TEST=1 go test ./dht/traversal2 -run TestLiveDHT -v -count=1 -timeout 900s
func TestLiveDHT(t *testing.T) {
	if os.Getenv("LIVE_DHT_TEST") == "" {
		t.Skip("set LIVE_DHT_TEST=1 to run")
	}

	target, err := int160.FromHexEncodedString("1e873cd33f55737aaaefc0c282c428593c16e106")
	require.NoError(t, err)

	srv, err := dht.NewServer(32, dht.OptionBootstrapGlobal)
	require.NoError(t, err)
	backgroundServe(t, srv, mustListen("0.0.0.0:0"))
	defer srv.Close()

	bctx, bcancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer bcancel()

	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-t.Context().Done():
				return
			case <-ticker.C:
				s := srv.Stats()
				t.Logf("monitor: nodes=%d good=%d outstanding_tx=%d queries_attempted=%d bad=%d",
					s.Nodes, s.GoodNodes, s.OutstandingTransactions, s.OutboundQueriesAttempted, s.BadNodes)
			}
		}
	}()

	_, err = srv.Bootstrap(bctx)
	require.NoError(t, err)

	seeds := srv.Nodes()
	require.NotEmpty(t, seeds, "routing table empty after bootstrap")

	stats := srv.Stats()
	t.Logf("bootstrap: %d seeds, %d good, %d total", len(seeds), stats.GoodNodes, stats.Nodes)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	t.Run("new", func(t *testing.T) {
		var results []krpc.NodeAddr

		tr := traversal2.New(target, dht.NewTraversalQuerier(srv.ID(srv.DynamicAddrPort()), srv), traversal2.WithK(8), traversal2.WithSeeds(seeds...))
		next, done := iter.Pull(tr.Each(ctx))
		defer done()

		start := time.Now()
		for len(results) < 64 {
			p, ok := next()
			if !ok {
				break
			}
			results = append(results, p)
		}
		t.Logf("traversal2: %d peers in %v", len(results), time.Since(start))
		require.NotEmpty(t, results, "traversal2 found no peers")
	})

}
