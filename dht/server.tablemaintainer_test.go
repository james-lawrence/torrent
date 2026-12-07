package dht

import (
	"net/netip"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/stretchr/testify/require"
)

func TestServerTableMaintainer(t *testing.T) {
	t.Run("close waits for the maintainer to stop", func(t *testing.T) {
		s := mustNewServer(t)

		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			s.TableMaintainer(t.Context())
		}()

		// let the maintainer register itself before closing.
		time.Sleep(50 * time.Millisecond)
		s.Close()

		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("maintainer still running after close")
		}
	})

	t.Run("returns immediately on a closed server", func(t *testing.T) {
		s := mustNewServer(t)
		s.Close()

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.TableMaintainer(t.Context())
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("maintainer ran on a closed server")
		}
	})

	t.Run("add node of an unidentified peer after close does not panic", func(t *testing.T) {
		s := mustNewServer(t)
		s.Close()

		require.NotPanics(t, func() {
			require.NoError(t, s.AddNode(NodeFromKRPC(krpc.NodeInfo{
				Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:6881")),
			})))
		})
	})
}
