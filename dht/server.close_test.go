package dht

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/stretchr/testify/require"
)

// deadlineonlyconn mimics utp.Socket: ReadFrom is only woken by a read deadline, never by Close.
type deadlineonlyconn struct {
	net.PacketConn
	once     sync.Once
	deadline chan struct{}
}

func (t *deadlineonlyconn) ReadFrom([]byte) (int, net.Addr, error) {
	<-t.deadline
	return 0, nil, errTestReadTimeout
}

func (t *deadlineonlyconn) SetReadDeadline(time.Time) error {
	t.once.Do(func() { close(t.deadline) })
	return nil
}

type testReadTimeout struct{}

func (testReadTimeout) Error() string { return "test read timeout" }

var errTestReadTimeout error = testReadTimeout{}

func TestServerClose(t *testing.T) {
	t.Run("returns when the socket only wakes reads on deadline", func(t *testing.T) {
		s := mustNewServer(t)
		udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
		require.NoError(t, err)
		t.Cleanup(func() { _ = udp.Close() })

		pc := &deadlineonlyconn{PacketConn: udp, deadline: make(chan struct{})}
		_, err = s.ServeBinding(t.Context(), pc, netx.ComputeBestAddr(udp.LocalAddr()))
		require.NoError(t, err)

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Close()
		}()

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Close blocked waiting on a ReadFrom that Close alone cannot wake")
		}
	})
}
