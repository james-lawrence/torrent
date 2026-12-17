package traversal2

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/backoffx"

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
		}), WithParallelism(1), WithSeeds(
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
		}), WithParallelism(1), WithSeeds(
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
		}), WithParallelism(1), WithSeeds(a, b))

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
		}), WithParallelism(1), WithK(1), WithClosestFilter(func(p Peer) bool { return p.Token != "" }), WithSeeds(near, far))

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
		}), WithParallelism(1), WithSeeds(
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
		}), WithParallelism(1), WithK(1), WithSeeds(near))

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
		}), WithParallelism(1), WithSeeds(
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
		}), WithParallelism(1), WithSeeds(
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

	t.Run("parallelism keeps at most n queries in flight and visits every node", func(t *testing.T) {
		var (
			current, peak atomic.Int32
			queried       sync.Map
			seeds         []krpc.NodeInfo
		)
		for i := range 12 {
			seeds = append(seeds, info(id(byte(i+1)), addr(fmt.Sprintf("127.0.0.%d", i+1), 1000)))
		}

		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			n := current.Add(1)
			defer current.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			_, dup := queried.LoadOrStore(a.AddrPort, struct{}{})
			require.False(t, dup, "an address was queried twice")
			time.Sleep(20 * time.Millisecond)
			return QueryResult{}, nil
		}), WithParallelism(4), WithSeeds(seeds...))

		for range tr.Results(t.Context()) {
		}

		require.NoError(t, tr.Err())
		require.Equal(t, uint32(12), tr.Stats().NumAddrsTried)
		require.Equal(t, int32(4), peak.Load())
	})

	t.Run("parallelism below one is serial", func(t *testing.T) {
		for _, n := range []int{-1, 0, 1} {
			tr := &Traversal{}
			WithParallelism(n)(tr)
			require.Equal(t, 1, tr.parallelism)
		}
	})

	t.Run("parallelism waits on slow nodes together", func(t *testing.T) {
		var seeds []krpc.NodeInfo
		for i := range 8 {
			seeds = append(seeds, info(id(byte(i+1)), addr(fmt.Sprintf("127.0.0.%d", i+1), 1000)))
		}

		tr := New(target, QuerierFunc(func(ctx context.Context, _ krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			time.Sleep(100 * time.Millisecond)
			return QueryResult{}, errors.New("dead")
		}), WithParallelism(8), WithSeeds(seeds...))

		start := time.Now()
		for range tr.Results(t.Context()) {
		}

		require.Less(t, time.Since(start), 400*time.Millisecond, "serial would take 800ms")
		require.Equal(t, uint32(8), tr.Stats().NumFailures)
	})

	t.Run("breaking out cancels the queries in flight", func(t *testing.T) {
		var cancelled atomic.Int32
		tr := New(target, QuerierFunc(func(ctx context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			if a.AddrPort.Port() == 1000 { // the first answers at once, the rest hang until cancelled.
				return QueryResult{}, nil
			}
			<-ctx.Done()
			cancelled.Add(1)
			return QueryResult{}, ctx.Err()
		}), WithParallelism(3), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1001)),
			info(id(0x03), addr("127.0.0.3", 1001)),
		))

		for range tr.Results(t.Context()) {
			break
		}

		require.Equal(t, int32(2), cancelled.Load(), "Results returns once the workers have left")
	})

	t.Run("a backpressured node is tried again and then yields", func(t *testing.T) {
		var calls atomic.Int32
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			if calls.Add(1) <= 3 {
				return QueryResult{}, ErrBackpressure
			}
			return QueryResult{Peers: []krpc.NodeAddr{addr("10.0.0.1", 1)}}, nil
		}), WithBackpressureBackoff(backoffx.Constant(time.Millisecond)), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		var yielded int
		for range tr.Results(t.Context()) {
			yielded++
		}

		require.NoError(t, tr.Err())
		require.Equal(t, 1, yielded)
		require.Equal(t, int32(4), calls.Load())
		require.Equal(t, uint32(1), tr.Stats().NumAddrsTried, "retries are not new nodes")
		require.Equal(t, uint32(3), tr.Stats().NumDeferred)
		require.Zero(t, tr.Stats().NumFailures)
	})

	t.Run("a node backpressured past the attempt cap fails", func(t *testing.T) {
		var calls atomic.Int32
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			calls.Add(1)
			return QueryResult{}, ErrBackpressure
		}), WithBackpressureAttempts(3), WithBackpressureBackoff(backoffx.Constant(time.Millisecond)), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		for range tr.Results(t.Context()) {
		}

		require.Equal(t, int32(4), calls.Load())
		require.Equal(t, uint32(3), tr.Stats().NumDeferred)
		require.Equal(t, uint32(1), tr.Stats().NumFailures)
	})

	t.Run("a timeout is a failure and is not tried again", func(t *testing.T) {
		var calls atomic.Int32
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			calls.Add(1)
			return QueryResult{}, context.DeadlineExceeded
		}), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		for range tr.Results(t.Context()) {
		}

		require.Equal(t, int32(1), calls.Load())
		require.Equal(t, uint32(1), tr.Stats().NumFailures)
		require.Zero(t, tr.Stats().NumDeferred)
	})

	t.Run("cancelling while a node is waiting to be tried again ends the traversal", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			cancel()
			return QueryResult{}, ErrBackpressure
		}), WithBackpressureBackoff(backoffx.Constant(time.Hour)), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		start := time.Now()
		for range tr.Results(ctx) {
		}

		require.ErrorIs(t, tr.Err(), context.Canceled)
		require.Less(t, time.Since(start), time.Minute)
	})

	t.Run("the limiter is waited on per query and told only of backpressure", func(t *testing.T) {
		var (
			l     recordingLimiter
			calls atomic.Int32
		)
		tr := New(target, QuerierFunc(func(_ context.Context, a krpc.NodeAddr, _ int160.T, _ bool) (QueryResult, error) {
			switch a.AddrPort.Port() {
			case 1001:
				return QueryResult{}, context.DeadlineExceeded
			case 1002:
				if calls.Add(1) == 1 {
					return QueryResult{}, ErrBackpressure
				}
			}
			return QueryResult{}, nil
		}), WithLimiter(&l), WithBackpressureBackoff(backoffx.Constant(time.Millisecond)), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)), // answers.
			info(id(0x02), addr("127.0.0.2", 1001)), // times out.
			info(id(0x03), addr("127.0.0.3", 1002)), // backpressured once, then answers.
		))

		for range tr.Results(t.Context()) {
		}

		require.Equal(t, int32(4), l.waits.Load(), "one per query, the retry waits again")
		require.Equal(t, int32(1), l.pressure.Load(), "timeouts and answers are not pressure")
	})

	t.Run("a limiter that fails to wait does not count the node as failed", func(t *testing.T) {
		var queried atomic.Int32
		tr := New(target, QuerierFunc(func(context.Context, krpc.NodeAddr, int160.T, bool) (QueryResult, error) {
			queried.Add(1)
			return QueryResult{}, nil
		}), WithLimiter(&recordingLimiter{err: errors.New("no")}), WithSeeds(info(id(0x01), addr("127.0.0.1", 1000))))

		for range tr.Results(t.Context()) {
		}

		require.Zero(t, queried.Load())
		require.Zero(t, tr.Stats().NumFailures)
	})
}

// recordingLimiter counts what a traversal asks of its Limiter.
type recordingLimiter struct {
	waits    atomic.Int32
	pressure atomic.Int32
	err      error // returned by Wait.
}

func (t *recordingLimiter) Wait(context.Context) error {
	t.waits.Add(1)
	return t.err
}

func (t *recordingLimiter) Pressure(err error) {
	if err != nil {
		t.pressure.Add(1)
	}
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
		}), WithParallelism(1), WithSeeds(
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
		}), WithParallelism(1), WithSeeds(
			info(id(0x01), addr("127.0.0.1", 1000)),
			info(id(0x02), addr("127.0.0.2", 1000)),
		))

		for range tr.Each(t.Context()) {
			break
		}

		require.Equal(t, 1, queried)
	})
}
