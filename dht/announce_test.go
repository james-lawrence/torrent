package dht

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/bencode"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestAnnounceNoStartingNodes(t *testing.T) {
	s, err := NewServer(32)
	require.NoError(t, err)
	backgroundServe(t, s, mustListen(":0"))
	defer s.Close()

	_, err = s.AnnounceTraversal(t.Context(), int160.Random(), true)
	require.ErrorIs(t, err, ErrDHTNoInitialNodes)
}

func TestAnnounceStopsNoPending(t *testing.T) {
	s, err := NewServer(
		32,
		OptionBootstrapFixedAddrs(NewAddr(netip.AddrPort{})),
	)
	backgroundServe(t, s, mustListen(":0"))

	require.NoError(t, err)
	a, err := s.AnnounceTraversal(t.Context(), int160.Random(), true)
	require.NoError(t, err)
	defer a.Close()
	<-a.Peers
}

func TestAnnounceTraversal(t *testing.T) {
	t.Run("announce_peer echoes the token the node returned, nodes without one are skipped", func(t *testing.T) {
		token := "tok"
		for _, c := range []struct {
			name  string
			token *string
			want  []string
		}{
			{name: "token", token: &token, want: []string{"tok"}},
			{name: "no token", token: nil, want: nil},
		} {
			t.Run(c.name, func(t *testing.T) {
				node := mustListen("127.0.0.1:0")
				t.Cleanup(func() { _ = node.Close() })

				nodeid := krpc.ID(int160.Random().Bytes())
				announced := make(chan string, 8)
				go func() {
					buf := make([]byte, 0x10000)
					for {
						n, from, err := node.ReadFrom(buf)
						if err != nil {
							return
						}
						var msg krpc.Msg
						if bencode.Unmarshal(buf[:n], &msg) != nil {
							continue
						}
						if msg.Q == "announce_peer" && msg.A != nil {
							announced <- msg.A.Token
						}
						reply, err := bencode.Marshal(krpc.Msg{Y: krpc.YResponse, T: msg.T, R: &krpc.Return{ID: nodeid, Token: c.token}})
						if err != nil {
							return
						}
						_, _ = node.WriteTo(reply, from)
					}
				}()

				s, err := NewServer(32, OptionBootstrapFixedAddrs(NewAddr(node.LocalAddr().(*net.UDPAddr).AddrPort())))
				require.NoError(t, err)
				backgroundServe(t, s, mustListen("127.0.0.1:0"))
				defer s.Close()

				a, err := s.AnnounceTraversal(t.Context(), int160.Random(), true)
				require.NoError(t, err)
				defer a.Close()

				select {
				case <-a.Finished():
				case <-time.After(10 * time.Second):
					t.Fatal("the announce did not finish")
				}

				var got []string
				for len(announced) > 0 {
					got = append(got, <-announced)
				}
				require.Equal(t, c.want, got)
			})
		}
	})

	t.Run("peers announced by another node are streamed", func(t *testing.T) {
		rconn := mustListen("127.0.0.1:0")
		receiver, err := NewServer(32)
		require.NoError(t, err)
		backgroundServe(t, receiver, rconn)
		defer receiver.Close()
		bootstrap := OptionBootstrapFixedAddrs(NewAddr(rconn.LocalAddr().(*net.UDPAddr).AddrPort()))

		infohash := int160.Random()

		announcer, err := NewServer(32, bootstrap)
		require.NoError(t, err)
		backgroundServe(t, announcer, mustListen("127.0.0.1:0"))
		defer announcer.Close()

		a, err := announcer.AnnounceTraversal(t.Context(), infohash, true)
		require.NoError(t, err)
		defer a.Close()
		select {
		case <-a.Finished():
		case <-time.After(10 * time.Second):
			t.Fatal("the announce did not finish")
		}

		searcher, err := NewServer(32, bootstrap)
		require.NoError(t, err)
		backgroundServe(t, searcher, mustListen("127.0.0.1:0"))
		defer searcher.Close()

		b, err := searcher.AnnounceTraversal(t.Context(), infohash, true)
		require.NoError(t, err)
		defer b.Close()

		select {
		case found, ok := <-b.Peers:
			require.True(t, ok, "no peers were streamed")
			require.NotEmpty(t, found.Peers)
		case <-time.After(10 * time.Second):
			t.Fatal("no peers were streamed")
		}
	})

	t.Run("stats are live and StopTraversing ends the traversal", func(t *testing.T) {
		silent := mustListen("127.0.0.1:0") // never replies, the query stays in flight.
		t.Cleanup(func() { _ = silent.Close() })

		s, err := NewServer(32, OptionBootstrapFixedAddrs(NewAddr(silent.LocalAddr().(*net.UDPAddr).AddrPort())))
		require.NoError(t, err)
		backgroundServe(t, s, mustListen("127.0.0.1:0"))
		defer s.Close()

		a, err := s.AnnounceTraversal(t.Context(), int160.Random(), true)
		require.NoError(t, err)
		defer a.Close()

		require.Eventually(t, func() bool { return a.NumContacted() == 1 }, 5*time.Second, 10*time.Millisecond)
		select {
		case <-a.Finished():
			t.Fatal("finished while a query was in flight")
		default:
		}

		a.StopTraversing()
		select {
		case <-a.Finished():
		case <-time.After(10 * time.Second):
			t.Fatal("StopTraversing did not end the traversal")
		}
		require.Equal(t, uint32(1), a.TraversalStats().NumAddrsTried)
	})
}

// Assert that rate.Limiter won't wake-up waiters once they have determined a
// delay. This means we can't use it to cancel reservations for queries that
// are successful.
func TestRateLimiterInadequate(t *testing.T) {
	rl := rate.NewLimiter(rate.Every(time.Hour), 1)
	assert.NoError(t, rl.Wait(context.Background()))
	time.AfterFunc(time.Millisecond, func() { rl.AllowN(time.Now(), -1) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(2*time.Millisecond, cancel)
	assert.EqualValues(t, context.Canceled, rl.Wait(ctx))
}
