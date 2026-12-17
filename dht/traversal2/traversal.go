package traversal2

import (
	"context"
	"iter"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/google/btree"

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
	tried        atomic.Uint32                // counters are atomic so Stats is safe to read while Results runs.
	responses    atomic.Uint32
	failures     atomic.Uint32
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
func (t *Traversal) Results(ctx context.Context) iter.Seq[QueryResult] {
	return func(yield func(QueryResult) bool) {
		for {
			if err := ctx.Err(); err != nil {
				t.err = err
				return
			}

			n, ok := t.next()
			if !ok {
				return
			}

			t.queried[n.Info.Addr.AddrPort] = struct{}{}
			qctx, qcancel := context.WithTimeout(ctx, t.queryTimeout)
			t.tried.Add(1)
			res, err := t.querier.Query(qctx, n.Info.Addr, t.target, t.scrape)
			qcancel()

			if err != nil { // skip this node; the loop head ends us if our own ctx is what failed.
				t.failures.Add(1)
				continue
			}

			t.addNodes(types.AddrMaybeIdSliceFromNodeInfoSlice(res.Nodes)...)

			if res.ResponseFrom != nil {
				t.responses.Add(1)
				t.updateClosest(Peer{
					Info:     *res.ResponseFrom,
					Distance: res.ResponseFrom.ID.Int160().Distance(t.target),
					Token:    res.Token,
				})
			}

			if !yield(res) {
				return
			}
		}
	}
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
}

func (s Stats) Add(o Stats) Stats {
	return Stats{
		NumAddrsTried: s.NumAddrsTried + o.NumAddrsTried,
		NumResponses:  s.NumResponses + o.NumResponses,
		NumFailures:   s.NumFailures + o.NumFailures,
	}
}

// Stats returns what the traversal did so far, safe to call while Results is running.
func (t *Traversal) Stats() Stats {
	return Stats{
		NumAddrsTried: t.tried.Load(),
		NumResponses:  t.responses.Load(),
		NumFailures:   t.failures.Load(),
	}
}

// Err returns any error encountered during iteration.
func (t *Traversal) Err() error {
	return t.err
}
