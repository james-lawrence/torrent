package dht

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/bencode"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
)

func TestTraversalQueryResult(t *testing.T) {
	addr := krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:6881"))
	n4 := krpc.NodeInfo{ID: krpc.ID(int160.Random().Bytes()), Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("10.0.0.4:1"))}
	n6 := krpc.NodeInfo{ID: krpc.ID(int160.Random().Bytes()), Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("[2001:db8::6]:1"))}
	responder := krpc.ID(int160.Random().Bytes())

	t.Run("transport error is returned", func(t *testing.T) {
		_, err := QueryResult{Err: ErrTransactionTimeout}.TraversalQueryResult(addr)
		require.ErrorIs(t, err, ErrTransactionTimeout)
	})

	t.Run("transport error wins over a remote error", func(t *testing.T) {
		_, err := QueryResult{Err: ErrTransactionTimeout, Reply: krpc.Msg{E: &krpc.Error{Code: 201, Msg: "generic"}}}.TraversalQueryResult(addr)
		require.ErrorIs(t, err, ErrTransactionTimeout)
	})

	t.Run("the error the remote sent is returned", func(t *testing.T) {
		_, err := QueryResult{Reply: krpc.Msg{E: &krpc.Error{Code: 203, Msg: "protocol error"}}}.TraversalQueryResult(addr)
		require.ErrorIs(t, err, krpc.Error{Code: 203, Msg: "protocol error"})
	})

	t.Run("a reply with neither response nor error is malformed", func(t *testing.T) {
		_, err := QueryResult{}.TraversalQueryResult(addr)
		require.Error(t, err)
		require.False(t, errors.Is(err, ErrTransactionTimeout))
	})

	t.Run("a response without a token has an empty token", func(t *testing.T) {
		res, err := QueryResult{Reply: krpc.Msg{R: &krpc.Return{ID: responder}}}.TraversalQueryResult(addr)
		require.NoError(t, err)
		require.Equal(t, "", res.Token)
	})

	t.Run("a response is converted", func(t *testing.T) {
		token := "token"
		peer := krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("10.0.0.9:9"))
		observed := krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("203.0.113.1:4242"))

		res, err := QueryResult{Reply: krpc.Msg{
			IP: observed,
			R: &krpc.Return{
				ID:     responder,
				Token:  &token,
				Nodes:  krpc.CompactIPv4NodeInfo{n4},
				Nodes6: krpc.CompactIPv6NodeInfo{n6},
				Values: []krpc.NodeAddr{peer},
			},
		}}.TraversalQueryResult(addr)
		require.NoError(t, err)

		require.Equal(t, "token", res.Token)
		require.Equal(t, observed.AddrPort, res.IP)
		require.Equal(t, &krpc.NodeInfo{Addr: addr, ID: responder}, res.ResponseFrom)
		require.Equal(t, []krpc.NodeInfo{n6, n4}, res.Nodes)
		require.Equal(t, []krpc.NodeAddr{peer}, res.Peers)
	})
}

func TestTraversalSeeds(t *testing.T) {
	t.Run("routers have no id", func(t *testing.T) {
		router := netip.MustParseAddrPort("192.0.2.1:6881")
		s := mustNewServer(t, OptionNodeID(int160.Random()), OptionBootstrapFixedAddrs(NewAddr(router)))

		seeds, err := s.TraversalStartingNodes()
		require.NoError(t, err)
		require.Len(t, seeds, 1)
		require.False(t, seeds[0].Id.Ok)
		require.Equal(t, router.Addr(), seeds[0].Addr.AddrPort.Addr().Unmap())
		require.Equal(t, router.Port(), seeds[0].Addr.AddrPort.Port())
	})

	t.Run("nodes in the table keep their id and replace the routers", func(t *testing.T) {
		pc := mustListen("127.0.0.1:0")
		t.Cleanup(func() { _ = pc.Close() })
		s := mustNewServer(t, OptionBootstrapFixedAddrs(NewAddr(netip.MustParseAddrPort("192.0.2.1:6881"))))
		backgroundServe(t, s, pc)

		known := krpc.NodeInfo{
			ID:   krpc.ID(int160.Random().Bytes()),
			Addr: krpc.NewNodeAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:6000")),
		}
		require.NoError(t, s.AddNode(NodeFromKRPC(known)))

		seeds, err := s.TraversalStartingNodes()
		require.NoError(t, err)
		require.Len(t, seeds, 1)
		require.Equal(t, known, *seeds[0].TryIntoNodeInfo())
	})

	t.Run("no nodes and no routers is an error", func(t *testing.T) {
		s := mustNewServer(t)
		_, err := s.TraversalStartingNodes()
		require.ErrorIs(t, err, ErrDHTNoInitialNodes)
	})
}

func TestRefreshBucket(t *testing.T) {
	t.Run("walks find_node from the routers when the table is empty", func(t *testing.T) {
		rconn := mustListen("127.0.0.1:0")
		aconn := mustListen("127.0.0.1:0")

		receiver, err := NewServer(32)
		require.NoError(t, err)
		backgroundServe(t, receiver, rconn)
		defer receiver.Close()

		s, err := NewServer(32, OptionBootstrapFixedAddrs(NewAddr(rconn.LocalAddr().(*net.UDPAddr).AddrPort())))
		require.NoError(t, err)
		binding := backgroundServe(t, s, aconn).(*socketbinding)
		defer s.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		stats, err := s.refreshBucket(ctx, binding, 0)
		require.NoError(t, err)
		require.GreaterOrEqual(t, stats.NumAddrsTried, uint32(1))
		require.GreaterOrEqual(t, stats.NumResponses, uint32(1))
		require.Zero(t, stats.NumFailures)
		require.NotEmpty(t, s.Nodes(), "the responder should have been added to the table")
	})

	t.Run("queries a router at a public address", func(t *testing.T) {
		// 192.0.2.1 is not private or loopback, so the BEP 42 check in the node filter applies to it.
		router := netip.MustParseAddrPort("192.0.2.1:6881")
		s := mustNewServer(t, OptionBootstrapFixedAddrs(NewAddr(router)))
		binding := backgroundServe(t, s, mustListen("127.0.0.1:0")).(*socketbinding)

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()

		stats, _ := s.refreshBucket(ctx, binding, 0)
		require.Equal(t, uint32(1), stats.NumAddrsTried, "the router must be queried, the node filter must not drop it")
	})

	t.Run("no seeds is an error", func(t *testing.T) {
		s := mustNewServer(t)
		binding := backgroundServe(t, s, mustListen("127.0.0.1:0")).(*socketbinding)

		stats, err := s.refreshBucket(t.Context(), binding, 0)
		require.ErrorIs(t, err, ErrDHTNoInitialNodes)
		require.Zero(t, stats)
	})

	t.Run("a cancelled context ends the walk with its error", func(t *testing.T) {
		silent := mustListen("127.0.0.1:0")
		t.Cleanup(func() { _ = silent.Close() })

		s := mustNewServer(t, OptionBootstrapFixedAddrs(NewAddr(silent.LocalAddr().(*net.UDPAddr).AddrPort())))
		binding := backgroundServe(t, s, mustListen("127.0.0.1:0")).(*socketbinding)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := s.refreshBucket(ctx, binding, 0)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestRefreshBuckets(t *testing.T) {
	t.Run("totals the stats of every bucket refreshed", func(t *testing.T) {
		rconn := mustListen("127.0.0.1:0")
		aconn := mustListen("127.0.0.1:0")

		receiver, err := NewServer(32)
		require.NoError(t, err)
		backgroundServe(t, receiver, rconn)
		defer receiver.Close()

		s, err := NewServer(32, OptionBootstrapFixedAddrs(NewAddr(rconn.LocalAddr().(*net.UDPAddr).AddrPort())))
		require.NoError(t, err)
		binding := backgroundServe(t, s, aconn).(*socketbinding)
		defer s.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		stats := s.refreshBuckets(ctx, binding)
		require.GreaterOrEqual(t, stats.NumResponses, uint32(1))
	})

	t.Run("seed errors are not fatal", func(t *testing.T) {
		s := mustNewServer(t)
		binding := backgroundServe(t, s, mustListen("127.0.0.1:0")).(*socketbinding)

		require.Zero(t, s.refreshBuckets(t.Context(), binding))
	})

	t.Run("every pass walks toward our own id first, cold or warm", func(t *testing.T) {
		node := mustListen("127.0.0.1:0")
		t.Cleanup(func() { _ = node.Close() })

		nodeid := krpc.ID(int160.Random().Bytes())
		targets := make(chan krpc.ID, 64)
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
				if msg.Q == "find_node" && msg.A != nil {
					targets <- msg.A.Target
				}
				reply, err := bencode.Marshal(krpc.Msg{Y: krpc.YResponse, T: msg.T, R: &krpc.Return{ID: nodeid}})
				if err != nil {
					return
				}
				_, _ = node.WriteTo(reply, from)
			}
		}()

		s, err := NewServer(32, OptionBootstrapFixedAddrs(NewAddr(node.LocalAddr().(*net.UDPAddr).AddrPort())))
		require.NoError(t, err)
		binding := backgroundServe(t, s, mustListen("127.0.0.1:0")).(*socketbinding)
		defer s.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		for pass := range 2 {
			for len(targets) > 0 {
				<-targets
			}
			if pass == 1 {
				require.NotEmpty(t, s.Nodes(), "the second pass must run on a warm table")
			}

			s.refreshBuckets(ctx, binding)

			select {
			case first := <-targets:
				require.Equal(t, krpc.ID(binding.ID().AsByteArray()), first)
			default:
				t.Fatal("no find_node was sent")
			}
		}
	})
}

func TestBootstrap(t *testing.T) {
	t.Run("fills the table of every binding", func(t *testing.T) {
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

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		stats, err := s.Bootstrap(ctx)
		require.NoError(t, err)
		require.GreaterOrEqual(t, stats.NumResponses, uint32(1))
		require.NotEmpty(t, s.Nodes())
	})

	t.Run("returns the context error", func(t *testing.T) {
		s := mustNewServer(t)
		backgroundServe(t, s, mustListen("127.0.0.1:0"))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := s.Bootstrap(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("no bindings is not an error", func(t *testing.T) {
		s := mustNewServer(t)

		stats, err := s.Bootstrap(t.Context())
		require.NoError(t, err)
		require.Zero(t, stats)
	})
}

func TestTableMaintainer(t *testing.T) {
	t.Run("the first pass fills an empty table without a bootstrap gate", func(t *testing.T) {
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

		require.Eventually(t, func() bool { return len(s.Nodes()) > 0 }, 10*time.Second, 10*time.Millisecond)

		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the table maintainer did not stop")
		}
	})
}
