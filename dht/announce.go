package dht

// get_peers and announce_peers.

import (
	"context"
	"fmt"
	"runtime/trace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/dht/traversal2"
	"github.com/james-lawrence/torrent/internal/langx"
)

// Maintains state for an ongoing Announce operation. An Announce is started by calling
// Server.AnnounceTraversal.
type Announce struct {
	Peers chan PeersValues

	server   *Server
	infoHash int160.T // Target
	implied  bool     // BEP 5 implied_port for announce_peer.

	stop      context.CancelFunc // halts the traversal.
	traversal *traversal2.Traversal

	peerAnnounced chan struct{}
	closed        chan struct{}
	closer        *sync.Once
	endtranversal *sync.Once
}

func (a *Announce) String() string {
	return fmt.Sprintf("%[1]T %[1]p of %v on %v", a, a.infoHash, a.server)
}

// Returns the number of distinct remote addresses the announce has queried.
func (a *Announce) NumContacted() uint32 {
	return a.traversal.Stats().NumAddrsTried
}

func (a *Announce) TraversalStats() TraversalStats {
	return a.traversal.Stats()
}

// Traverses the DHT graph toward nodes that store peers for the infohash, streaming them to the
// caller, then announces this server as a peer for the infohash to the closest nodes.
//
// implied sets the BEP 5 implied_port flag, the receiver then takes the port from the source of
// the packet.
func (s *Server) AnnounceTraversal(ctx context.Context, id int160.T, implied bool, opts ...traversal2.Option) (_ *Announce, err error) {
	// a task covers the whole announce, from the traversal through announcing to the closest nodes. it
	// nests under the caller's task, and is ended by the traversal goroutine or on failing to start.
	ctx, task := trace.NewTask(ctx, "dht.announce")
	trace.Logf(ctx, "dht.infohash", "%s", id)

	nodes, err := s.TraversalStartingNodes()
	if err != nil {
		trace.Log(ctx, "dht.announce", "no starting nodes")
		task.End()
		return
	}
	trace.Logf(ctx, "dht.announce", "starting nodes=%d", len(nodes))

	// StopTraversing cancels only the traversal, announcing continues on ctx.
	tctx, stop := context.WithCancel(ctx)
	a := &Announce{
		Peers:         make(chan PeersValues),
		server:        s,
		infoHash:      id,
		implied:       implied,
		peerAnnounced: make(chan struct{}),
		closed:        make(chan struct{}),
		closer:        &sync.Once{},
		endtranversal: &sync.Once{},
		stop:          stop,
		traversal: traversal2.New(
			id,
			traversal2.QuerierFunc(func(ctx context.Context, addr krpc.NodeAddr, target int160.T, scrape bool) (traversal2.QueryResult, error) {
				return s.GetPeers(ctx, NewAddr(addr.AddrPort), target, scrape).TraversalQueryResult(addr)
			}),
			// the traversal walks one node at a time, so a dead node stalls the whole walk for this long. it covers
			// the three sends of a query, 2s apart (defaultQueryResendDelay), plus the reply to the last one.
			traversal2.WithQueryTimeout(8*time.Second),
			traversal2.WithNodeFilter(s.TraversalNodeFilter),
			traversal2.WithClosestFilter(func(p traversal2.Peer) bool { return p.Token != "" }), // announce_peer requires the node's token.
			traversal2.WithMaybeIdSeeds(nodes...),
			langx.Compose(opts...),
		),
	}

	go func() {
		defer task.End()
		defer stop()

		region := trace.StartRegion(ctx, "dht.traversal")
		for res := range a.traversal.Results(tctx) { // the iterator ending is the old Stalled().
			s.debugger().Printf("announce %v traversal result: peers=%d nodes=%d\n", id, len(res.Peers), len(res.Nodes))

			if len(res.Peers) == 0 || res.ResponseFrom == nil {
				continue
			}

			select {
			case a.Peers <- PeersValues{Peers: res.Peers, NodeInfo: *res.ResponseFrom}:
			case <-tctx.Done():
			}
		}
		s.debugger().Printf("announce %v traversal finished: %+v err=%v\n", id, a.traversal.Stats(), a.traversal.Err())
		region.End()
		trace.Logf(ctx, "dht.announce", "traversal contacted=%d", a.NumContacted())

		region = trace.StartRegion(ctx, "dht.announce_peer")
		a.announceClosest(ctx)
		region.End()

		a.endtranversal.Do(func() {
			close(a.peerAnnounced)
			close(a.Peers)
		})
	}()

	return a, nil
}

func (a *Announce) announceClosest(ctx context.Context) {
	var (
		wg     sync.WaitGroup
		nodes  atomic.Int32
		failed atomic.Int32
	)

	for p := range traversal2.Closest(a.traversal) {
		wg.Add(1)
		go func() {
			err := a.announcePeer(ctx, p)
			a.logger().Printf("announce_peer to %s - %s: %v\n", p.Info.ID, p.Info.Addr.AddrPort, err)
			nodes.Add(1)
			if err != nil {
				failed.Add(1)
			}
			wg.Done()
		}()
	}
	wg.Wait()

	// only counts, the addresses of the nodes are not ours to put in a trace.
	trace.Logf(ctx, "dht.announce", "announce_peer nodes=%d failed=%d", nodes.Load(), failed.Load())
}

func (a *Announce) announcePeer(ctx context.Context, peer traversal2.Peer) error {
	port := a.server.AddrPort(peer.Info.Addr.AddrPort).Port()
	if port == 0 && !a.implied { // nothing to do in this case its invalid just ignore.
		return nil
	}

	ctx, done := context.WithTimeout(ctx, 30*time.Second)
	defer done()

	go func() {
		select {
		case <-a.closed:
		case <-ctx.Done():
		}
	}()
	return a.server.announcePeer(
		ctx,
		NewAddr(peer.Info.Addr.AddrPort),
		a.infoHash,
		port,
		peer.Token,
		a.implied,
	).Err
}

// Corresponds to the "values" key in a get_peers KRPC response. A list of
// peers that a node has reported as being in the swarm for a queried info
// hash.
type PeersValues struct {
	Peers         []Peer // Peers given in get_peers response.
	krpc.NodeInfo        // The node that gave the response.
}

// Stop the announce.
func (a *Announce) Close() {
	a.StopTraversing()
	a.closer.Do(func() {
		// This will prevent peer announces from proceeding.
		close(a.closed)
	})
}

func (a *Announce) logger() logging {
	return a.server.logger()
}

// Halts traversal, but won't block peer announcing.
func (a *Announce) StopTraversing() {
	a.stop()
}

// Traversal and peer announcing steps are done.
func (a *Announce) Finished() <-chan struct{} {
	// This is the last step in an announce.
	return a.peerAnnounced
}
