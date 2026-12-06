package traversal2

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/dht/types"
)

func TestTraversalPriority(t *testing.T) {
	target := id(0x00)

	t.Run("queries the closest seed first", func(t *testing.T) {
		var order []netip.AddrPort
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			order = append(order, a.AddrPort)
			return QueryResult{}, nil
		}), WithSeeds(
			info(id(0x03), addr("127.0.0.3", 1000)),
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
		))

		for range tr.Results(t.Context()) {
		}

		require.Equal(t, []netip.AddrPort{
			addr("127.0.0.1", 1000).AddrPort,
			addr("127.0.0.2", 1000).AddrPort,
			addr("127.0.0.3", 1000).AddrPort,
		}, order)
	})

	t.Run("discovered closer node jumps the queue", func(t *testing.T) {
		var order []netip.AddrPort
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			order = append(order, a.AddrPort)
			if a.AddrPort == addr("127.0.0.10", 1000).AddrPort {
				return QueryResult{Nodes: []krpc.NodeInfo{info(id(0x01), addr("127.0.0.1", 1000))}}, nil
			}
			return QueryResult{}, nil
		}), WithSeeds(
			info(id(0x10), addr("127.0.0.10", 1000)),
			info(id(0x20), addr("127.0.0.20", 1000)),
		))

		for range tr.Results(t.Context()) {
		}

		require.Equal(t, []netip.AddrPort{
			addr("127.0.0.10", 1000).AddrPort,
			addr("127.0.0.1", 1000).AddrPort,
			addr("127.0.0.20", 1000).AddrPort,
		}, order)
	})

	t.Run("never queries an address twice", func(t *testing.T) {
		counts := map[netip.AddrPort]int{}
		a := info(id(0x01), addr("127.0.0.1", 1000))
		b := info(id(0x02), addr("127.0.0.2", 1000))
		tr := New(target, QuerierFunc(func(_ context.Context, q krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			counts[q.AddrPort]++
			return QueryResult{Nodes: []krpc.NodeInfo{a, b}}, nil // every node advertises both, including itself.
		}), WithSeeds(a, b))

		for range tr.Results(t.Context()) {
		}

		require.Equal(t, map[netip.AddrPort]int{a.Addr.AddrPort: 1, b.Addr.AddrPort: 1}, counts)
	})

	t.Run("node filter drops seeds and discovered nodes", func(t *testing.T) {
		blocked := addr("127.0.0.2", 1000)
		var order []netip.AddrPort
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			order = append(order, a.AddrPort)
			if a.AddrPort == addr("127.0.0.1", 1000).AddrPort {
				return QueryResult{Nodes: []krpc.NodeInfo{info(id(0x04), blocked)}}, nil
			}
			return QueryResult{}, nil
		}),
			WithNodeFilter(func(n types.AddrMaybeId) bool { return n.Addr.AddrPort != blocked.AddrPort }),
			WithSeeds(
				info(id(0x01), addr("127.0.0.1", 1000)),
				info(id(0x02), blocked),
			),
		)

		for range tr.Results(t.Context()) {
		}

		require.Equal(t, []netip.AddrPort{addr("127.0.0.1", 1000).AddrPort}, order)
	})

	t.Run("AddNodes queues candidates while iterating", func(t *testing.T) {
		var order []netip.AddrPort
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			order = append(order, a.AddrPort)
			return QueryResult{}, nil
		}), WithSeeds(info(id(0x10), addr("127.0.0.10", 1000))))

		for range tr.Results(t.Context()) {
			tr.AddNodes(info(id(0x01), addr("127.0.0.1", 1000)))
		}

		require.Equal(t, []netip.AddrPort{
			addr("127.0.0.10", 1000).AddrPort,
			addr("127.0.0.1", 1000).AddrPort,
		}, order)
	})

	t.Run("failed queries are skipped and counted", func(t *testing.T) {
		bad := addr("127.0.0.1", 1000)
		good := info(id(0x02), addr("127.0.0.2", 1000))
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			if a.AddrPort == bad.AddrPort {
				return QueryResult{}, errors.New("timeout")
			}
			return QueryResult{ResponseFrom: &good}, nil
		}), WithSeeds(info(id(0x01), bad), good))

		var yielded int
		for range tr.Results(t.Context()) {
			yielded++
		}

		require.NoError(t, tr.Err())
		require.Equal(t, 1, yielded, "failed nodes are not yielded")
		require.Equal(t, Stats{NumAddrsTried: 2, NumResponses: 1, NumFailures: 1}, tr.Stats())
	})

	t.Run("closest yields responders nearest first with their tokens", func(t *testing.T) {
		near := info(id(0x01), addr("127.0.0.1", 1000))
		far := info(id(0x02), addr("127.0.0.2", 1000))
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			if a.AddrPort == near.Addr.AddrPort {
				return QueryResult{ResponseFrom: &near, Token: "near"}, nil
			}
			return QueryResult{ResponseFrom: &far}, nil // no token.
		}), WithSeeds(far, near))

		for range tr.Results(t.Context()) {
		}

		var (
			infos  []krpc.NodeInfo
			tokens []string
		)
		for p := range Closest(tr) {
			infos = append(infos, p.Info)
			tokens = append(tokens, p.Token)
		}
		require.Equal(t, []krpc.NodeInfo{near, far}, infos)
		require.Equal(t, []string{"near", ""}, tokens)
	})

	t.Run("closest is capped at k keeping the nearest", func(t *testing.T) {
		seeds := []krpc.NodeInfo{
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
			info(id(0x03), addr("127.0.0.3", 1000)),
		}
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			i := slices.IndexFunc(seeds, func(n krpc.NodeInfo) bool { return n.Addr.AddrPort == a.AddrPort })
			return QueryResult{ResponseFrom: &seeds[i]}, nil
		}), WithK(2), WithSeeds(seeds...))

		for range tr.Results(t.Context()) {
		}

		var got []krpc.NodeInfo
		for p := range Closest(tr) {
			got = append(got, p.Info)
		}
		require.Equal(t, seeds[:2], got)
	})

	t.Run("closest filter keeps rejected responders out of the slots and the prune bound", func(t *testing.T) {
		var order []netip.AddrPort
		near := info(id(0x01), addr("127.0.0.1", 1000)) // no token, rejected.
		far := info(id(0x03), addr("127.0.0.3", 1000))  // token.
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			order = append(order, a.AddrPort)
			if a.AddrPort == near.Addr.AddrPort {
				return QueryResult{ResponseFrom: &near}, nil
			}
			return QueryResult{ResponseFrom: &far, Token: "tok"}, nil
		}), WithK(1), WithClosestFilter(func(p Peer) bool { return p.Token != "" }), WithSeeds(near, far))

		for range tr.Results(t.Context()) {
			tr.AddNodes(info(id(0x02), addr("127.0.0.2", 1000))) // farther than near, but closest only holds far.
		}

		var got []Peer
		for p := range Closest(tr) {
			got = append(got, p)
		}
		require.Len(t, got, 1)
		require.Equal(t, far, got[0].Info)
		require.Contains(t, order, addr("127.0.0.2", 1000).AddrPort)
	})

	t.Run("a repeated responder replaces its closest entry", func(t *testing.T) {
		responder := info(id(0x03), addr("127.0.0.3", 1000))
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			if a.AddrPort == addr("127.0.0.1", 1000).AddrPort {
				return QueryResult{ResponseFrom: &responder, Token: "first"}, nil
			}
			return QueryResult{ResponseFrom: &responder, Token: "second"}, nil
		}), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
		))

		for range tr.Results(t.Context()) {
		}

		var got []Peer
		for p := range Closest(tr) {
			got = append(got, p)
		}
		require.Len(t, got, 1)
		require.Equal(t, "second", got[0].Token)
	})

	t.Run("candidates farther than a full closest set are dropped", func(t *testing.T) {
		var order []netip.AddrPort
		near := info(id(0x01), addr("127.0.0.1", 1000))
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			order = append(order, a.AddrPort)
			return QueryResult{ResponseFrom: &near}, nil
		}), WithK(1), WithSeeds(near))

		for range tr.Results(t.Context()) {
			tr.AddNodes(
				info(id(0x02), addr("127.0.0.2", 1000)), // farther than near, k is full.
				info(id(0x00), addr("127.0.0.9", 1000)), // closer than near.
			)
		}

		require.Equal(t, []netip.AddrPort{
			addr("127.0.0.1", 1000).AddrPort,
			addr("127.0.0.9", 1000).AddrPort,
		}, order)
	})
}

func TestResults(t *testing.T) {
	target := id(0x00)

	t.Run("a cancelled context ends the traversal with its error", func(t *testing.T) {
		var queried int
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			queried++
			return QueryResult{}, nil
		}), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		for range tr.Results(ctx) {
		}

		require.ErrorIs(t, tr.Err(), context.Canceled)
		require.Zero(t, queried)
	})

	t.Run("cancelling mid iteration stops before the next query", func(t *testing.T) {
		var queried int
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			queried++
			return QueryResult{}, nil
		}), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
		))

		for range tr.Results(ctx) {
			cancel()
		}

		require.ErrorIs(t, tr.Err(), context.Canceled)
		require.Equal(t, 1, queried)
	})

	t.Run("breaking out of the loop stops querying", func(t *testing.T) {
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			return QueryResult{}, nil
		}), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
			info(id(0x03), addr("127.0.0.3", 1000)),
		))

		for range tr.Results(t.Context()) {
			break
		}

		require.NoError(t, tr.Err())
		require.Equal(t, uint32(1), tr.Stats().NumAddrsTried)
	})

	t.Run("the scrape option and the target reach the querier", func(t *testing.T) {
		for _, scrape := range []bool{false, true} {
			var (
				gotScrape bool
				gotTarget int160.T
			)
			tr := New(id(0x07), QuerierFunc(func(_ context.Context, _ krpc.NodeAddr, target int160.T, scrape bool) (QueryResult, error) {
				gotScrape, gotTarget = scrape, target
				return QueryResult{}, nil
			}), WithScrape(scrape), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

			for range tr.Results(t.Context()) {
			}

			require.Equal(t, scrape, gotScrape)
			require.Equal(t, id(0x07), gotTarget)
		}
	})

	t.Run("each query gets the configured timeout", func(t *testing.T) {
		var remaining time.Duration
		tr := New(target, QuerierFunc(func(ctx context.Context, _ krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "query context has no deadline")
			remaining = time.Until(deadline)
			return QueryResult{}, nil
		}), WithQueryTimeout(time.Minute), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		for range tr.Results(t.Context()) {
		}

		require.Positive(t, remaining)
		require.LessOrEqual(t, remaining, time.Minute)
	})

	t.Run("stats are readable while a query is in flight", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			close(started)
			<-release
			return QueryResult{}, nil
		}), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		done := make(chan struct{})
		go func() {
			defer close(done)
			for range tr.Results(t.Context()) {
			}
		}()

		<-started
		require.Equal(t, uint32(1), tr.Stats().NumAddrsTried)
		close(release)
		<-done
	})
}

func TestEach(t *testing.T) {
	target := id(0x00)
	p1 := addr("10.0.0.1", 1)
	p2 := addr("10.0.0.2", 2)
	p3 := addr("10.0.0.3", 3)

	t.Run("flattens the peers of every result", func(t *testing.T) {
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			if a.AddrPort == addr("127.0.0.1", 1000).AddrPort {
				return QueryResult{Peers: []krpc.NodeAddr{p1, p2}}, nil
			}
			return QueryResult{Peers: []krpc.NodeAddr{p3}}, nil
		}), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
		))

		require.Equal(t, []krpc.NodeAddr{p1, p2, p3}, slices.Collect(tr.Each(t.Context())))
	})

	t.Run("stops when the consumer stops", func(t *testing.T) {
		var queried int
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			queried++
			return QueryResult{Peers: []krpc.NodeAddr{p1, p2}}, nil
		}), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
		))

		for range tr.Each(t.Context()) {
			break
		}

		require.Equal(t, 1, queried)
	})
}
