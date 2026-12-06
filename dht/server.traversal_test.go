package dht

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTableMaintainer(t *testing.T) {
	t.Run("stops when the context is cancelled during its pause", func(t *testing.T) {
		rconn := mustListen("127.0.0.1:0")
		aconn := mustListen("127.0.0.1:0")

		receiver, err := NewServer(32)
		require.NoError(t, err)
		backgroundServe(t, receiver, rconn)
		defer receiver.Close()

		s, err := NewServer(32, OptionBootstrapFixedAddrs(NewAddr(rconn.LocalAddr().(*net.UDPAddr).AddrPort())))
		require.NoError(t, err)
		backgroundServe(t, s, aconn)
		defer s.Close()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.TableMaintainer(ctx)
		}()

		// the first pass fills the table, then the maintainer is in its pause.
		require.Eventually(t, func() bool { return len(s.Nodes()) > 0 }, 10*time.Second, 10*time.Millisecond)

		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the table maintainer did not stop")
		}
	})
}
