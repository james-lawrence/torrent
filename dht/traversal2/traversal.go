package traversal2

import (
	"context"
	"errors"
	"iter"
	"math"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/google/btree"

	"github.com/james-lawrence/torrent/internal/asynccompute"
	"github.com/james-lawrence/torrent/internal/backoffx"
	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/multiless"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/dht/types"
)

const (
	defaultK = 8
	// the traversal walks one node at a time, so a dead node stalls the whole walk for this long. it covers
	// the three sends of a query, 2s apart (defaultQueryResendDelay), plus the reply to the last one.
	defaultQueryTimeout = 8 * time.Second
)

// Peer is a DHT node the traversal knows about.
type Peer struct {
	Info     krpc.NodeInfo
	Distance int160.T
	Token    string // what the node returned, empty if none. only meaningful from Closest.
}

func nodeLess(a, b Peer) bool {
	var ml multiless.T
	ml.Compare(a.Distance.Cmp(b.Distance))
	ml.Compare(a.Info.Addr.Compare(b.Info.Addr))
	return ml.Less()
}

// ErrBackpressure is returned by a Querier when the node was not contacted because the network pushed
// back (ie. a paced socket). nothing is known about the node, so it is tried again later rather than failed.
const ErrBackpressure = errorsx.String("traversal2: backpressure")

// Logger receives the debug output of a traversal, ie. the dht server's debug logger.
type Logger interface {
	Printf(format string, v ...any)
}

type discard struct{}

func (discard) Printf(string, ...any) {}

// candidate is a node the traversal is about to query, or about to query again.
type candidate struct {
	peer      Peer
	attempts  uint      // times the node was deferred by backpressure.
	notbefore time.Time // zero when due immediately.
}

// candidateLess orders deferred candidates by when they are due, the address breaks ties since a btree
// holds one item per key and two nodes can be due at the same instant.
func candidateLess(a, b candidate) bool {
	var ml multiless.T
	ml.Compare(a.notbefore.Compare(b.notbefore))
	ml.Compare(a.peer.Info.Addr.Compare(b.peer.Info.Addr))
	return ml.Less()
}

// outcome is what a pool workload hands back to the goroutine ranging Results, which is the only one
// that touches the traversal's sets.
type outcome struct {
	res     *QueryResult    // nil when there is nothing to yield.
	add     []krpc.NodeInfo // nodes the response named, to queue.
	closest *Peer           // the responder, when it may enter the closest set.
	retry   *candidate      // set on backpressure, the node with its new deadline.
}

// Traversal performs a DHT traversal toward a target, yielding peers found.
type Traversal struct {
	target       int160.T
	querier      Querier
	k            int
	queryTimeout time.Duration
	scrape       bool
	unqueried    *btree.BTreeG[Peer]
	queried      map[netip.AddrPort]struct{}
	closest      *btree.BTreeG[Peer]
	filter       func(types.AddrMaybeId) bool // never nil, New defaults it.
	accept       func(Peer) bool              // gates entry to closest, never nil, New defaults it.
	parallelism  int                          // queries in flight at once, never < 1, New defaults it.
	debug        Logger                       // never nil, New defaults it.
	limiter      types.Limiter                // paces the queries, never nil, New defaults it.
	maxdeferrals uint                         // times a backpressured node is tried again before it fails.
	backoff      backoffx.Strategy            // wait before each retry of a backpressured node, never nil.
	tried        atomic.Uint32                // counters are atomic so Stats is safe to read while Results runs.
	responses    atomic.Uint32
	failures     atomic.Uint32
	deferred     atomic.Uint32
	err          error
}

// New creates a new Traversal.
func New(target int160.T, querier Querier, opts ...Option) *Traversal {
	t := &Traversal{
		target:       target,
		querier:      querier,
		k:            defaultK,
		queryTimeout: defaultQueryTimeout,
		unqueried:    btree.NewG(2, nodeLess),
		queried:      make(map[netip.AddrPort]struct{}),
		closest:      btree.NewG(2, nodeLess),
		filter:       func(types.AddrMaybeId) bool { return true },
		accept:       func(Peer) bool { return true },
		parallelism:  16,
		debug:        discard{},
		limiter:      types.Unlimited{},
		maxdeferrals: math.MaxUint,
		backoff:      backoffx.New(backoffx.Exponential(time.Second), backoffx.Maximum(time.Minute)),
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// Option configures a Traversal.
type Option func(*Traversal)

// WithK sets the maximum number of closest nodes to track.
func WithK(k int) Option {
	return func(t *Traversal) {
		t.k = k
	}
}

// WithQueryTimeout sets the per-query timeout.
func WithQueryTimeout(d time.Duration) Option {
	return func(t *Traversal) {
		t.queryTimeout = d
	}
}

// WithParallelism sets how many queries are in flight at once. dead nodes cost a full query timeout,
// so a serial walk spends most of its life waiting on them. n < 1 is treated as 1 (serial).
func WithParallelism(n int) Option {
	return func(t *Traversal) {
		t.parallelism = max(n, 1)
	}
}

// WithDebugLogger sets where the traversal logs what it skips, ie. nodes whose query failed.
// a nil l leaves the traversal quiet.
func WithDebugLogger(l Logger) Option {
	return func(t *Traversal) {
		if l != nil {
			t.debug = l
		}
	}
}

// WithLimiter paces the queries, every query waits on l first and a backpressured one lowers its rate.
// a nil l leaves the traversal unpaced.
func WithLimiter(l types.Limiter) Option {
	return func(t *Traversal) {
		if l != nil {
			t.limiter = l
		}
	}
}

// WithBackpressureAttempts caps how many times a node the querier reports ErrBackpressure for is tried
// again before it counts as failed. by default there is no cap, the node is tried until the context ends.
func WithBackpressureAttempts(n uint) Option {
	return func(t *Traversal) {
		t.maxdeferrals = n
	}
}

// WithBackpressureBackoff sets how long to wait before retry n of a node the querier reported
// ErrBackpressure for, Backoff(0) is the wait before the first retry.
func WithBackpressureBackoff(s backoffx.Strategy) Option {
	return func(t *Traversal) {
		t.backoff = s
	}
}

// WithScrape sets the scrape argument (BEP 33) passed to the querier.
func WithScrape(scrape bool) Option {
	return func(t *Traversal) {
		t.scrape = scrape
	}
}

// WithSeeds adds initial nodes to query.
func WithSeeds(nodes ...krpc.NodeInfo) Option {
	return WithMaybeIdSeeds(types.AddrMaybeIdSliceFromNodeInfoSlice(nodes)...)
}

// WithMaybeIdSeeds adds initial nodes to query whose id may not be known, ie. the bootstrap routers.
// a node without an id reaches the node filter as such, so it is not held to the id a node must
// have for its address (BEP 42).
func WithMaybeIdSeeds(nodes ...types.AddrMaybeId) Option {
	return func(t *Traversal) {
		t.addNodes(nodes...)
	}
}

func (t *Traversal) addNodes(nodes ...types.AddrMaybeId) {
	for _, n := range nodes {
		if _, ok := t.queried[n.Addr.AddrPort]; ok {
			continue
		}
		if !t.filter(n) {
			continue
		}
		distance := n.Id.Value.Distance(t.target)
		if t.closest.Len() >= t.k {
			farthest, _ := t.closest.Max()
			if distance.Cmp(farthest.Distance) > 0 {
				continue
			}
		}
		t.unqueried.ReplaceOrInsert(Peer{
			Info:     krpc.NodeInfo{ID: n.Id.Value.AsByteArray(), Addr: n.Addr},
			Distance: distance,
		})
	}
}

func (t *Traversal) next() (Peer, bool) {
	return t.unqueried.DeleteMin()
}

func (t *Traversal) updateClosest(n Peer) {
	if !t.accept(n) {
		return
	}
	t.closest.ReplaceOrInsert(n)
	if t.closest.Len() > t.k {
		t.closest.DeleteMax()
	}
}

// Each returns an iterator that yields peers found during traversal.
func (t *Traversal) Results(parent context.Context) iter.Seq[QueryResult] {
	return func(yield func(QueryResult) bool) {
		// cancelling on exit aborts the queries still in flight when the consumer breaks or the context ends.
		ctx, cancel := context.WithCancel(parent)

		// at most `parallelism` workloads exist at once, so neither this channel nor the pool's backlog fills
		// and a worker never blocks reporting.
		outcomes := make(chan outcome, t.parallelism)
		pool := asynccompute.New(
			func(ctx context.Context, c candidate) error {
				outcomes <- t.query(ctx, c)
				return nil
			},
			asynccompute.Workers[candidate](uint16(min(t.parallelism, math.MaxUint16))),
			asynccompute.Backlog[candidate](uint16(min(t.parallelism, math.MaxUint16))),
		)
		defer func() {
			cancel()
			errorsx.Log(pool.Close()) // the workers leave promptly, their queries were just cancelled.
		}()

		var (
			waiting  = btree.NewG(2, candidateLess) // backpressured nodes, ordered by when they are due.
			inflight int
		)

		for {
			if err := parent.Err(); err != nil {
				t.err = err
				return
			}

			// top the window up, nodes that are due again first since they were the closest when first chosen.
			for inflight < t.parallelism {
				var c candidate
				if due, ok := waiting.Min(); ok && !due.notbefore.After(time.Now()) {
					c, _ = waiting.DeleteMin()
				} else if n, ok := t.next(); ok {
					t.queried[n.Info.Addr.AddrPort] = struct{}{}
					c = candidate{peer: n}
				} else {
					break
				}

				if err := pool.Run(ctx, c); err != nil {
					t.err = err
					return
				}
				inflight++
			}

			if inflight == 0 && waiting.Len() == 0 { // nothing queued, nothing outstanding, nothing deferred.
				return
			}

			var wake <-chan time.Time // fires when the earliest deferred node is due.
			if due, ok := waiting.Min(); ok {
				wake = time.After(time.Until(due.notbefore))
			}

			select {
			case <-parent.Done():
				t.err = parent.Err()
				return
			case <-wake:
			case o := <-outcomes:
				inflight--

				if o.retry != nil {
					waiting.ReplaceOrInsert(*o.retry)
					continue
				}

				t.addNodes(types.AddrMaybeIdSliceFromNodeInfoSlice(o.add)...)

				if o.closest != nil {
					t.updateClosest(*o.closest)
				}

				if o.res != nil && !yield(*o.res) {
					return
				}
			}
		}
	}
}

// query is the pool workload. it does all the accounting for a node, the goroutine ranging Results only applies
// the outcome to the sets, which it alone touches.
func (t *Traversal) query(ctx context.Context, c candidate) outcome {
	// waiting is outside the query timeout, a paced traversal must not time its own queue out.
	if err := t.limiter.Wait(ctx); err != nil { // ctx ended, the iterator is already leaving.
		return outcome{}
	}

	qctx, cancel := context.WithTimeout(ctx, t.queryTimeout)
	defer cancel()

	if c.attempts == 0 {
		t.tried.Add(1)
	}
	res, err := t.querier.Query(qctx, c.peer.Info.Addr, t.target, t.scrape)

	switch {
	case errors.Is(err, ErrBackpressure):
		t.limiter.Pressure(err) // before the retry decision, so a node that fails lowers the pace too.
		if c.attempts >= t.maxdeferrals {
			t.failures.Add(1)
			return outcome{}
		}

		t.deferred.Add(1)
		c.notbefore = time.Now().Add(t.backoff.Backoff(int(min(c.attempts, math.MaxInt32))))
		c.attempts++
		return outcome{retry: &c}
	case err != nil: // skip this node, timeouts are routine for dead nodes and are not pressure.
		t.debug.Printf("traversal %v query to %v failed: %v\n", t.target, c.peer.Info.Addr.AddrPort, err)
		t.failures.Add(1)
		return outcome{}
	}

	o := outcome{res: &res, add: res.Nodes}
	if res.ResponseFrom != nil {
		t.responses.Add(1)
		o.closest = &Peer{
			Info:     *res.ResponseFrom,
			Distance: res.ResponseFrom.ID.Int160().Distance(t.target),
			Token:    res.Token,
		}
	}
	return o
}

// Each returns an iterator that yields peers found during traversal.
func (t *Traversal) Each(ctx context.Context) iter.Seq[krpc.NodeAddr] {
	return func(yield func(krpc.NodeAddr) bool) {
		for res := range t.Results(ctx) {
			for _, peer := range res.Peers {
				if !yield(peer) {
					return
				}
			}
		}
	}
}

// WithNodeFilter drops candidate nodes, ie. Server.TraversalNodeFilter. Must precede WithSeeds
// for the seeds to be filtered.
func WithNodeFilter(f func(types.AddrMaybeId) bool) Option {
	return func(t *Traversal) {
		t.filter = f
	}
}

// WithClosestFilter keeps responders that fail f out of the closest set, so they neither take one
// of the K slots nor tighten the bound that prunes farther candidates. Their nodes and peers are
// still processed and yielded. ie. announce_peer needs a token, so get_peers walks accept only
// responders that returned one.
func WithClosestFilter(f func(Peer) bool) Option {
	return func(t *Traversal) {
		t.accept = f
	}
}

// AddNodes queues more candidates. Not goroutine safe: call it from the loop ranging Results.
func (t *Traversal) AddNodes(nodes ...krpc.NodeInfo) {
	t.addNodes(types.AddrMaybeIdSliceFromNodeInfoSlice(nodes)...)
}

// Closest yields the K closest responders, nearest first, with the token each returned
// (empty when none; callers that need a token skip those).
func Closest(t *Traversal) iter.Seq[Peer] {
	return func(yield func(Peer) bool) {
		t.closest.Ascend(yield)
	}
}

// Stats counts what a traversal did; read it after Results ends.
type Stats struct {
	NumAddrsTried uint32
	NumResponses  uint32
	NumFailures   uint32 // Query returned an error.
	NumDeferred   uint32 // Query reported backpressure and the node was queued to be tried again.
}

func (s Stats) Add(o Stats) Stats {
	return Stats{
		NumAddrsTried: s.NumAddrsTried + o.NumAddrsTried,
		NumResponses:  s.NumResponses + o.NumResponses,
		NumFailures:   s.NumFailures + o.NumFailures,
		NumDeferred:   s.NumDeferred + o.NumDeferred,
	}
}

// Stats returns what the traversal did so far, safe to call while Results is running.
func (t *Traversal) Stats() Stats {
	return Stats{
		NumAddrsTried: t.tried.Load(),
		NumResponses:  t.responses.Load(),
		NumFailures:   t.failures.Load(),
		NumDeferred:   t.deferred.Load(),
	}
}

// Err returns any error encountered during iteration.
func (t *Traversal) Err() error {
	return t.err
}
