package dht

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"reflect"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/james-lawrence/torrent/bencode"
	"github.com/james-lawrence/torrent/internal/asynccompute"
	"github.com/james-lawrence/torrent/internal/atomicx"
	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/james-lawrence/torrent/internal/slicesx"
	"github.com/james-lawrence/torrent/iplist"
	"github.com/james-lawrence/torrent/logonce"
	"github.com/james-lawrence/torrent/sockets"
	"golang.org/x/time/rate"

	"github.com/james-lawrence/torrent/dht/bep44"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	peer_store "github.com/james-lawrence/torrent/dht/peer-store"
	"github.com/james-lawrence/torrent/dht/transactions"
	"github.com/james-lawrence/torrent/dht/traversal2"
	"github.com/james-lawrence/torrent/dht/types"
	"github.com/james-lawrence/torrent/internal/langx"
)

type dnscacher interface {
	LookupHost(ctx context.Context, host string) (addrs []string, err error)
}

// Binding represents the per-socket identity for one registered DHT socket.
type Binding interface {
	ID() int160.T
	AddrPort() netip.AddrPort
	SendToNode(ctx context.Context, buf []byte, node Addr, maximum int) (bool, error)
	Routing() *table
}

// A Server defines parameters for a DHT node server that is able to send
// queries, and respond to the ones from the network. Each node has a globally
// unique identifier known as the "node ID." Node IDs are chosen at random
// from the same 160-bit space as BitTorrent infohashes and define the
// behaviour of the node. Zero valued Server does not have a valid ID and thus
// is unable to function properly. Use `NewServer(nil)` to initialize a
// default node.
type Server struct {
	k           int
	id          *atomic.Pointer[int160.T]
	dynamicaddr *atomic.Pointer[netip.AddrPort]
	bindings    []*socketbinding
	passive     bool // never serve sockets, see OptionPassive.

	mu           sync.RWMutex
	wg           sync.WaitGroup
	transactions transactions.Dispatcher[*transaction]
	closed       chan struct{}
	tokenServer  tokenServer // Manages tokens we issue to our queriers.
	stats        ServerStats
	announceto   []PeerAnnounce
	dnscache     dnscacher

	resolvepublicaddr PublicAddrPort
	computeBestAddr   func(net.Addr) netip.AddrPort
	// Hook received queries. Return false if you don't want to propagate to the default handlers.
	hookQuery HookQuery
	// How long to wait before resending queries that haven't received a response. Defaults to 2s.
	// After the last send, a query is aborted after this time.
	queryResendDelay func() time.Duration
	retryon          func(error) bool // see OptionRetryOn.
	defaultWant      []krpc.Want
	// How many of the closest nodes to our own id the self walk of each table maintenance pass keeps.
	selfWalkK int

	// used when there are no good nodes to use in the routing table. This might be called any
	// time when there are no nodes, including during bootstrap if one is performed. Typically it
	// returns the resolve addresses of bootstrap or "router" nodes that are designed to kick-start
	// a routing table.
	bootstrap []StartingNodesGetter

	// Initial IP blocklist to use. Applied before serving and bootstrapping
	// begins.
	blocklist iplist.Ranger
	peers     peer_store.Interface
	// BEP-44: Storing arbitrary data in the DHT.
	store bep44.Store
	log   logging
	debug logging

	mux Muxer

	// bounded pool for pings, prevents a burst of questionable nodes from spawning a goroutine each.
	pings *asynccompute.Pool[pingjob]
}

// pingjob is a unit of work for the ping pool.
type pingjob struct {
	timeout time.Duration // how long the ping may run once a worker picks it up.
	do      func(ctx context.Context) error
}

func (s *Server) numGoodNodes() (num int) {
	for _, b := range s.bindings {
		root := b.ID()
		b.table.forNodes(func(n *node) bool {
			if b.table.isGood(root, n) {
				num++
			}
			return true
		})
	}
	return
}

func (s *Server) numNodes() (num int) {
	for _, b := range s.bindings {
		num += b.table.numNodes()
	}
	return
}

// Stats returns statistics for the server.
func (s *Server) Stats() ServerStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.stats
	ss.GoodNodes = s.numGoodNodes()
	ss.Nodes = s.numNodes()
	ss.OutstandingTransactions = s.transactions.NumActive()
	ss.BoundAddrs = make([]netip.AddrPort, 0, len(s.bindings))
	for _, b := range s.bindings {
		ss.BoundAddrs = append(ss.BoundAddrs, b.LocalAddr())
	}
	ss.PublicAddr = s.DynamicAddrPort()
	return ss
}

// DynamicAddrPort returns the server's best-known public address across all bindings.
func (s *Server) DynamicAddrPort() netip.AddrPort {
	if s == nil {
		return netip.AddrPortFrom(netip.IPv6Unspecified(), 0)
	}

	addr := langx.Zero(s.dynamicaddr.Load())

	if ip := addr.Addr(); ip.Is4In6() {
		return netip.AddrPortFrom(ip.Unmap(), addr.Port())
	}

	return addr
}

// AddrPort returns the public address of the binding matching source's address
// family, falling back to the first binding.
func (s *Server) AddrPort(source netip.AddrPort) netip.AddrPort {
	if s == nil {
		return netip.AddrPort{}
	}
	b := s.Binding(source)
	if b == nil {
		return netip.AddrPort{}
	}
	return b.AddrPort()
}

func (s *Server) numBindings() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.bindings)
}

type discard struct{}

func (discard) Output(int, string) error {
	return nil
}

// Println replicates the behaviour of the standard logger.
func (t discard) Println(v ...any) {
}

func (t discard) Printf(format string, v ...any) {
}

func (t discard) Print(v ...any) {

}

// NewServer initializes a new DHT node server.
func NewServer(k int, options ...Option) (s *Server, err error) {
	s = new(langx.Clone(Server{
		k:           k,
		id:          atomicx.Pointer(int160.Random()),
		dynamicaddr: atomicx.Pointer(netip.AddrPortFrom(netip.IPv6Unspecified(), 0)),
		blocklist:   iplist.Zero(),
		tokenServer: tokenServer{
			maxIntervalDelta: 2,
			interval:         5 * time.Minute,
			secret:           make([]byte, 20),
		},
		dnscache:          net.DefaultResolver,
		store:             bep44.NewWrapper(bep44.NewMemory(), 2*time.Hour),
		peers:             &peer_store.InMemory{},
		closed:            make(chan struct{}),
		resolvepublicaddr: PublicAddrPortFromPacketConn,
		computeBestAddr:   netx.ComputeBestAddr,
		mux:               DefaultMuxer(),
		queryResendDelay:  defaultQueryResendDelay,
		defaultWant:       []krpc.Want{krpc.WantNodes, krpc.WantNodes6},
		selfWalkK:         64, // v1's bootstrap value.
		log:               discard{},
		debug:             discard{},
		hookQuery:         func(source netip.AddrPort, query *krpc.Msg) (propagate bool) { return true },
		pings: asynccompute.New(
			func(ctx context.Context, j pingjob) error {
				ctx, done := context.WithTimeout(ctx, j.timeout)
				defer done()
				return j.do(ctx)
			},
			asynccompute.Backlog[pingjob](128),
		),
	}, options...))

	if _, err = rand.Read(s.tokenServer.secret); err != nil {
		return nil, err
	}

	return s, nil
}

func (s *Server) Binding(addr netip.AddrPort) *socketbinding {
	// a nil server has no bindings.
	if s == nil {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bindingLocked(addr)
}

func (s *Server) bindingLocked(addr netip.AddrPort) *socketbinding {
	if len(s.bindings) == 0 {
		return nil
	}

	for _, b := range s.bindings {
		if netx.Reachable(addr, langx.Zero(b.dynamicaddr.Load())) {
			return b
		}
	}

	return nil
}

// ServeBinding starts serving on pc and returns the associated Binding once
// the public address is resolved. Callers can use the Binding to observe
// the per-socket node ID.
func (s *Server) ServeBinding(ctx context.Context, pc net.PacketConn, bestaddr netip.AddrPort) (Binding, error) {
	return s.serveBinding(ctx, pc, bestaddr, true)
}

func (s *Server) serveBinding(ctx context.Context, pc net.PacketConn, bestaddr netip.AddrPort, dedup bool) (Binding, error) {
	_dedup := func(pc net.PacketConn) (*socketbinding, bool) {
		return slicesx.Find(func(b *socketbinding) bool {
			return samesocket(b.pc, pc)
		}, s.bindings...)
	}

	b := &socketbinding{
		// its important that the id different than the actual id so that updateaddr works properly on first pass
		pc:          pc,
		id:          atomicx.Pointer(langx.Zero(s.id.Load())),
		dynamicaddr: atomicx.Pointer(bestaddr),
		table:       newTable(s.k),
		log:         s.log,
		retryon:     s.retryon,
		passive:     s.passive,
	}

	if dedup {
		s.mu.Lock()
		_b, found := _dedup(pc)
		if !found {
			s.bindings = append(s.bindings, b)
		}
		s.mu.Unlock()
		if found {
			return _b, nil
		}
	} else {
		s.mu.Lock()
		s.bindings = append(s.bindings, b)
		s.mu.Unlock()
	}

	updateaddr := func(fixed int160.T, detected netip.AddrPort) {
		latest := fixed.Secure(detected.Addr())
		old := langx.Zero(b.id.Swap(&latest))
		if latest.Cmp(old) == 0 {
			return
		}

		b.logger().Println("binding id changed", bestaddr, detected, old, "->", latest)

		b.dynamicaddr.Store(&detected)
		current := langx.Zero(s.dynamicaddr.Load())

		if current.Port() == 0 || netx.AddrPortPriority(detected) < netx.AddrPortPriority(current) {
			s.dynamicaddr.Store(&detected)
		}
	}

	fixed := langx.Zero(b.id.Load())
	dctx, done := context.WithCancelCause(context.Background())
	seq, err := s.resolvepublicaddr(dctx, s, b, fixed, bestaddr, pc)
	if err != nil {
		s.logger().Println("failed to resolve", err)
		done(nil)
		return nil, err
	}

	for detected := range seq {
		updateaddr(fixed, detected)
		break
	}

	s.wg.Go(func() {
		for detected := range seq {
			updateaddr(fixed, detected)
		}
	})
	// a passive server only resolves its public address, it never reads the socket (answering queries)
	// and never sends queries over it (see socketbinding.SendToNode).
	if s.passive {
		s.wg.Go(func() {
			<-s.closed
			done(nil)
		})
		return b, nil
	}

	s.wg.Go(func() {
		done(s.serveUntilClosed(ctx, b))
	})

	return b, nil
}

// Bind the socket to the server. only packet sockets are served, others are ignored.
func (s *Server) Bind(sock sockets.Socket) error {
	pc, ok := sock.(net.PacketConn)
	if !ok {
		return nil
	}

	return s.Serve(context.Background(), pc)
}

// samesocket returns true when both sockets are bound to the same ip and port.
func samesocket(a, b net.PacketConn) bool {
	ap, err := netx.AddrPort(a.LocalAddr())
	if err != nil {
		return false
	}

	bp, err := netx.AddrPort(b.LocalAddr())
	if err != nil {
		return false
	}

	return ap == bp
}

// serving returns true if the socket is already bound to the server.
func (s *Server) serving(pc net.PacketConn) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return slices.ContainsFunc(s.bindings, func(b *socketbinding) bool {
		return samesocket(b.pc, pc)
	})
}

// Serve the packet socket, serving a socket that is already bound is a noop.
func (s *Server) Serve(ctx context.Context, pc net.PacketConn) error {
	if s.serving(pc) {
		return nil
	}

	bound := pc.LocalAddr()

	ap, err := netx.AddrPort(bound)
	if err != nil {
		return errorsx.Wrap(err, "unable to determine bound address")
	}

	if !netx.Wildcard(ap) {
		_, err := s.ServeBinding(ctx, pc, s.computeBestAddr(bound))
		return err
	}

	// A wildcard bind is reachable at every local scope (loopback, link-local,
	// routed) simultaneously, on every family it covers (assumed dual-stack for
	// IPv6) - register a binding per scope actually present, rather than
	// collapsing to a single routed-scope "best" pick that can never include
	// loopback or link-local. serveBinding blocks until its address is
	// resolved (e.g. real UPnP discovery/port-mapping I/O), so these run
	// concurrently - otherwise Serve's latency would be the sum of every
	// group's resolution cost instead of the slowest one.
	addrs := netx.ComputeReachableAddrs(bound)
	errs := make([]error, len(addrs))
	var wg sync.WaitGroup
	for i, addr := range addrs {
		wg.Add(1)
		go func(i int, addr netip.AddrPort) {
			defer wg.Done()
			_, errs[i] = s.serveBinding(ctx, pc, addr, false)
		}(i, addr)
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return err
	}

	return nil
}

func (s *Server) isClosed() bool {
	select {
	case _, ok := <-s.closed:
		return !ok
	default:
		return false
	}
}

func (s *Server) AttachAnnouncer(a PeerAnnounce) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.announceto = append(s.announceto, a)
}

func (s *Server) DetachAnnouncer(a PeerAnnounce) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slices.SortStableFunc(s.announceto, func(a, b PeerAnnounce) int {
		aptr := reflect.ValueOf(a).Pointer()
		bptr := reflect.ValueOf(b).Pointer()
		return int(aptr) - int(bptr)
	})
	s.announceto = slices.CompactFunc(s.announceto, func(a, b PeerAnnounce) bool {
		aptr := reflect.ValueOf(a).Pointer()
		bptr := reflect.ValueOf(b).Pointer()
		return aptr == bptr
	})
}

func (s *Server) serveUntilClosed(ctx context.Context, b *socketbinding) error {
	err := s.serve(ctx, b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed() {
		return nil
	}
	return err
}

// Returns a description of the Server.
func (s *Server) String() string {
	return fmt.Sprintf("dht server on %s", langx.Zero(s.dynamicaddr.Load()))
}

// Packets to and from any address matching a range in the list are dropped.
func (s *Server) SetIPBlockList(list iplist.Ranger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blocklist = list
}

func (s *Server) IPBlocklist() iplist.Ranger {
	return s.blocklist
}

func (s *Server) processPacket(ctx context.Context, binding *socketbinding, b []byte, addr Addr) {
	// log.Printf("got packet %q", b)
	if len(b) < 2 || b[0] != 'd' {
		// KRPC messages are bencoded dicts.
		readNotKRPCDict.Add(1)
		return
	}
	var d krpc.Msg
	err := bencode.Unmarshal(b, &d)
	if _, ok := err.(bencode.ErrUnusedTrailingBytes); ok {
		// log.Printf("%s: received message packet with %d trailing bytes: %q", s, _err.NumUnusedBytes, b[len(b)-_err.NumUnusedBytes:])
		expvars.Add("processed packets with trailing bytes", 1)
	} else if err != nil {
		readUnmarshalError.Add(1)
		// log.Printf("%s: received bad krpc message from %s: %s: %+q", s, addr, err, b)
		func() {
			if se, ok := err.(*bencode.SyntaxError); ok {
				// The message was truncated.
				if int(se.Offset) == len(b) {
					return
				}
				// Some messages seem to drop to nul chars abruptly.
				if int(se.Offset) < len(b) && b[se.Offset] == 0 {
					return
				}
				// The message isn't bencode from the first.
				if se.Offset == 0 {
					return
				}
			}
			log.Printf("%s: received bad krpc message from %s: %s: %+q", s, addr, err, b)
		}()
		return
	}

	if s.isClosed() {
		return
	}

	if d.Y == krpc.YQuery {
		s.debugger().Printf("received query %q from %v\n", d.Q, addr)
		s.handleQuery(ctx, binding, addr, b, d)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tk := transactionKey{
		RemoteAddr: addr.AddrPort(),
		T:          d.T,
	}
	if !s.transactions.Have(tk) {
		s.debugger().Printf("received response for untracked transaction %q from %v\n", d.T, addr)
		return
	}
	t := s.transactions.Pop(tk)

	// s.logger().Printf("received response for transaction %q from %v\n", d.T, addr)
	go t.handleResponse(b, d)

	if id := d.SenderID(); id != nil {
		_ = binding.updateNode(NodeFromAddr(addr, *id), !d.ReadOnly, func(n *node) {
			n.lastGotResponse = time.Now()
			n.failedLastQuestionablePing = false
			n.numReceivesFrom++
		})
	}
}

func (s *Server) serve(ctx context.Context, binding *socketbinding) error {
	var b [0x10000]byte
	for {
		n, addr, err := binding.pc.ReadFrom(b[:])
		if err != nil {
			if ignoreReadFromError(err) {
				continue
			}
			return err
		}

		if n == len(b) {
			logonce.Stderr.Printf("received dht packet exceeds buffer size")
			continue
		}

		if errorsx.Zero(netx.NetPort(addr)) == 0 {
			readZeroPort.Add(1)
			continue
		}

		blocked, err := func() (bool, error) {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.isClosed() {
				return false, errors.New("server is closed")
			}
			return s.ipBlocked(netx.NetIPOrNil(addr)), nil
		}()
		if err != nil {
			return err
		}
		if blocked {
			readBlocked.Add(1)
			continue
		}

		s.processPacket(ctx, binding, b[:n], NewAddr(errorsx.Zero(netx.AddrPort(addr))))
	}
}

func (s *Server) ipBlocked(ip net.IP) (blocked bool) {
	_, blocked = s.blocklist.Lookup(ip)
	return blocked
}

// Adds directly to the node table.
func (s *Server) AddNode(nodes ...*node) error {
	addnode := func(n *node) error {
		b := s.Binding(n.Addr.AddrPort())
		if b == nil {
			return nil
		}
		return b.updateNode(n, true, func(*node) {})
	}

	for _, n := range nodes {
		if n.Id.IsZero() {
			// the ping pool is closed along with the server.
			if s.isClosed() {
				return nil
			}

			errorsx.Log(s.pings.Run(context.Background(), pingjob{timeout: 30 * time.Second, do: func(ctx context.Context) error {
				return s.PingQueryInput(ctx, n.Addr.AddrPort(), QueryInput{}).Err
			}}))
			continue
		}

		if err := addnode(n); err != nil {
			return err
		}
	}

	return nil
}

func shouldReturnNodes(queryWants []krpc.Want, querySource net.IP) bool {
	if len(queryWants) != 0 {
		return slices.Contains(queryWants, krpc.WantNodes)
	}
	// Is it possible to be over IPv6 with IPv4 endpoints?
	return querySource.To4() != nil
}

func shouldReturnNodes6(queryWants []krpc.Want, querySource net.IP) bool {
	if len(queryWants) != 0 {
		return slices.Contains(queryWants, krpc.WantNodes6)
	}
	return querySource.To4() == nil
}

func (s *Server) MakeReturnNodes(b Binding, target int160.T, filter func(krpc.NodeAddr) bool) []krpc.NodeInfo {
	return s.closestGoodNodeInfos(b, 8, target, filter)
}

var krpcErrMissingArguments = krpc.Error{
	Code: krpc.ErrorCodeProtocolError,
	Msg:  "missing arguments dict",
}

// Filters peers per BEP 32 to return in the values field to a get_peers query.
func filterPeers(querySourceIp net.IP, queryWants []krpc.Want, allPeers []krpc.NodeAddr) (filtered []krpc.NodeAddr) {
	// The logic here is common with nodes, see BEP 32.
	retain4 := shouldReturnNodes(queryWants, querySourceIp)
	retain6 := shouldReturnNodes6(queryWants, querySourceIp)
	for _, peer := range allPeers {
		if ip, ok := func(ip net.IP) (net.IP, bool) {
			as4 := peer.IP().To4()
			as16 := peer.IP().To16()
			switch {
			case retain4 && len(ip) == net.IPv4len:
				return ip, true
			case retain6 && len(ip) == net.IPv6len:
				return ip, true
			case retain4 && as4 != nil:
				// Is it possible that we're converting to an IPv4 address when the transport in use
				// is IPv6?
				return as4, true
			case retain6 && as16 != nil:
				// Couldn't any IPv4 address be converted to IPv6, but isn't listening over IPv6?
				return as16, true
			default:
				return nil, false
			}
		}(peer.IP()); ok {
			filtered = append(filtered, krpc.NewNodeAddrFromIPPort(ip, peer.Port()))
		}
	}
	return
}

func (s *Server) setReturnNodes(b Binding, r *krpc.Return, queryMsg krpc.Msg, querySource Addr) *krpc.Error {
	if queryMsg.A == nil {
		return &krpcErrMissingArguments
	}
	target := int160.FromByteArray(queryMsg.A.InfoHash)
	if shouldReturnNodes(queryMsg.A.Want, querySource.IP()) {
		r.Nodes = s.MakeReturnNodes(b, target, func(na krpc.NodeAddr) bool { return na.Addr().Is4() })
	}
	if shouldReturnNodes6(queryMsg.A.Want, querySource.IP()) {
		r.Nodes6 = s.MakeReturnNodes(b, target, func(krpc.NodeAddr) bool { return true })
	}
	return nil
}

func (s *Server) handleQuery(ctx context.Context, binding *socketbinding, source Addr, raw []byte, m krpc.Msg) {
	var (
		pattern string
		fn      Handler
	)

	if id := m.SenderID(); id != nil {
		_ = binding.updateNode(NodeFromAddr(source, *id), !m.ReadOnly, func(n *node) {
			n.lastGotQuery = time.Now()
			n.numReceivesFrom++
		})
	}

	propagate := s.hookQuery(source.AddrPort(), &m)
	if !propagate {
		return
	}

	if pattern, fn = s.mux.Handler(raw, &m); fn == nil {
		log.Println("unable to locate a handler for", pattern)
		return
	}

	started := time.Now()
	err := fn.Handle(ctx, source, s, binding, raw, &m)
	s.debugger().Printf("handled %s from %s in %v err=%v\n", pattern, source, time.Since(started), err)
	if err != nil {
		log.Printf("query failed %s - %T - %v\n", source.String(), err, err)
		if cause, ok := err.(krpc.Error); ok {
			if err := s.sendError(ctx, binding, source, m.T, cause); err != nil {
				log.Println("unable to return an error", err)
			}
		}
		if cause, ok := err.(*krpc.Error); ok {
			if err := s.sendError(ctx, binding, source, m.T, *cause); err != nil {
				log.Println("unable to return an error", err)
			}
		}
	}
}

func nodeIsBad(root int160.T, n *node) bool {
	return nodeErr(root, n) != nil
}

func nodeErr(root int160.T, n *node) error {
	// root := langx.Zero(s.id.Load())
	if n.Id == root {
		return errors.New("is self")
	}

	if n.Id.IsZero() {
		return errors.New("has zero id")
	}
	if !(n.IsSecure()) {
		return errors.New("not secure")
	}
	if n.failedLastQuestionablePing {
		return errors.New("didn't respond to last questionable node ping")
	}
	return nil
}

func (s *Server) SendMessageToNode(ctx context.Context, m any, node Addr, maximum int) (wrote bool, err error) {
	b, err := bencode.Marshal(m)
	if err != nil {
		return false, err
	}
	return s.SendToNode(ctx, b, node, maximum)
}

func (s *Server) SendToNode(ctx context.Context, b []byte, node Addr, maximum int) (wrote bool, err error) {
	err = func() error {
		// This is a pain. It would be better if the blocklist returned an error if it was closed
		// instead.
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.isClosed() {
			return errors.New("server is closed")
		}

		if r, ok := s.blocklist.Lookup(node.IP()); ok {
			return fmt.Errorf("write to %v blocked by %v", node, r)
		}

		return nil
	}()

	if err != nil {
		return false, err
	}

	binding := s.Binding(node.AddrPort())
	if binding == nil {
		return false, fmt.Errorf("no socket available: %s", node.AddrPort())
	}
	n, err := repeatsend(ctx, binding.pc, node.Raw(), b, s.queryResendDelay(), maximum, s.retryon)
	if err != nil {
		return false, err
	}

	wrote = true
	if n != len(b) {
		return wrote, io.ErrShortWrite
	}

	return wrote, nil
}

func (s *Server) sendError(ctx context.Context, b Binding, addr Addr, t string, e krpc.Error) error {
	m := krpc.Msg{T: t, Y: krpc.YError, E: &e}
	buf, err := bencode.Marshal(m)
	if err != nil {
		return err
	}
	s.logger().Printf("sending error to %q: %v", addr, e)
	_, err = b.SendToNode(ctx, buf, addr, 1)
	if err != nil {
		s.logger().Printf("error replying to %q: %v", addr, err)
	}
	return err
}

func (s *Server) reply(ctx context.Context, b Binding, addr Addr, t string, r krpc.Return) error {
	r.ID = b.ID().AsByteArray()
	m := krpc.Msg{T: t, Y: krpc.YResponse, R: &r, IP: addr.KRPC()}
	buf := bencode.MustMarshal(m)
	s.debugger().Printf("replying to %s\n", addr)
	_, err := b.SendToNode(ctx, buf, addr, 1)
	if err != nil {
		s.logger().Printf("error replying to %s: %s\n", addr, err)
	}
	return err
}

func (s *Server) deleteTransaction(k transactionKey) {
	if s.transactions.Have(k) {
		s.transactions.Pop(k)
	}
}

func (s *Server) addTransaction(k transactionKey, t *transaction) {
	s.transactions.Add(k, t)
}

// ID returns the node ID for the binding matching the given source address. a server that
// isn't available (nothing bound, the default state of a server) has no bindings to ask, its id
// is the node id of the server. its how a client without a packet socket tells its own connections
// apart from those of its peers.
func (s *Server) ID(addr netip.AddrPort) int160.T {
	if s == nil {
		return int160.Zero()
	}

	if !s.Available() {
		return langx.Zero(s.id.Load())
	}

	b := s.Binding(addr)
	if b == nil {
		return int160.Zero()
	}
	return b.ID()
}

// Available reports whether the server is serving any socket. a server that isn't has no one to talk to,
// but still has an identity (see ID), which is all a client without a packet socket needs from it.
func (s *Server) Available() bool {
	if s == nil {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.passive && len(s.bindings) > 0
}

func (s *Server) createToken(addr Addr) string {
	return s.tokenServer.CreateToken(addr)
}

func (s *Server) validToken(token string, addr Addr) bool {
	return s.tokenServer.ValidToken(token, addr)
}

type numWrites int

type QueryResult struct {
	Raw    []byte
	Reply  krpc.Msg
	Writes numWrites
	Err    error
}

func (qr QueryResult) ToError() error {
	if qr.Err != nil {
		return qr.Err
	}

	return nil
}

// Converts a Server QueryResult to a traversal2.QueryResult.
func (me QueryResult) TraversalQueryResult(addr krpc.NodeAddr) (traversal2.QueryResult, error) {
	r := me.Reply.R
	if r == nil {
		if err := me.ToError(); err != nil { // transport error (timeout, send failure).
			return traversal2.QueryResult{}, err
		}
		if me.Reply.E != nil { // the remote answered with a krpc error, return what they sent.
			return traversal2.QueryResult{}, *me.Reply.E
		}
		return traversal2.QueryResult{}, errors.New("reply missing response body") // neither R nor E: malformed.
	}
	return traversal2.QueryResult{
		IP:           me.Reply.IP.AddrPort,
		ResponseFrom: &krpc.NodeInfo{Addr: addr, ID: r.ID},
		Nodes:        append(r.Nodes6, r.Nodes...),
		Peers:        r.Values,
		Token:        langx.Zero(r.Token),
	}, nil
}

// The zero value for QueryInput uses reasonable/traditional defaults on Server methods.
type QueryInput struct {
	Method   string
	Tid      string
	Encoded  []byte
	NumTries int
}

// Performs an arbitrary query. `q` is the query value, defined by the DHT BEP. `a` should contain
// the appropriate argument values, if any. `a.ID` is clobbered by the Server. Responses to queries
// made this way are not interpreted by the Server. More specific methods like FindNode and GetPeers
// may make use of the response internally before passing it back to the caller.
func (s *Server) Query(ctx context.Context, addr Addr, input QueryInput) (ret QueryResult) {
	defer func(started time.Time) {
		s.debugger().Printf(
			"Query(%v) %s returned after %v (err=%v, reply.Y=%v, reply.E=%v, writes=%v) encoded=%s\n",
			input.Method, addr, time.Since(started), ret.Err, ret.Reply.Y, ret.Reply.E, ret.Writes, base64.URLEncoding.EncodeToString(input.Encoded))
	}(time.Now())

	replyChan := make(chan *QueryResult, 1)
	sctx, done := context.WithCancelCause(pprof.WithLabels(ctx, pprof.Labels("q", input.Method)))
	// Make sure the query sender stops.
	defer done(nil)

	t := &transaction{
		onResponse: func(m []byte, r krpc.Msg) {
			select {
			case replyChan <- &QueryResult{
				Raw:   m,
				Reply: r,
				Err:   r.Error(),
			}:
			case <-sctx.Done():
			}
		},
	}
	tk := transactionKey{
		RemoteAddr: addr.AddrPort(),
	}
	s.mu.Lock()
	s.stats.OutboundQueriesAttempted++
	tk.T = input.Tid
	s.addTransaction(tk, t)
	s.mu.Unlock()

	go func() {
		s.debugger().Printf("transmitting initiated %s %s %x %d\n", addr, input.Method, input.Tid, input.NumTries)
		_, err := s.SendToNode(sctx, input.Encoded, addr, input.NumTries)
		s.debugger().Printf("transmitting completed %s %s %x %d %v\n", addr, input.Method, input.Tid, input.NumTries, err)
		if err != nil {
			done(err)
		}
	}()

	defer func() {
		s.mu.Lock()
		s.deleteTransaction(tk)
		s.mu.Unlock()
	}()

	select {
	case qr := <-replyChan:
		return *qr
	case <-sctx.Done():
		return NewQueryResultErr(errorsx.Compact(context.Cause(sctx), sctx.Err()))
	}
}

// Sends a ping query to the address given.
func (s *Server) PingQueryInput(ctx context.Context, node netip.AddrPort, qi QueryInput) QueryResult {
	res := PingDuration(ctx, 30*time.Second, s, node, s.ID(node))
	if res.Err == nil {
		id := res.Reply.SenderID()
		if id != nil {
			if b := s.Binding(node); b != nil {
				b.NodeRespondedToPing(NewAddr(node), id.Int160())
			}
		}
	}

	return res
}

// Sends a ping query to the address given.
func (s *Server) Ping(node netip.AddrPort) QueryResult {
	return s.PingQueryInput(context.Background(), node, QueryInput{})
}

func (s *Server) announcePeer(
	ctx context.Context,
	node Addr, infoHash int160.T, port uint16, token string, impliedPort bool,
) (
	ret QueryResult,
) {
	b := s.Binding(node.AddrPort())
	if b == nil {
		return NewQueryResultErr(fmt.Errorf("no socket available: %s", node.AddrPort()))
	}

	qi, err := NewAnnouncePeerRequest(b.ID().AsByteArray(), infoHash.AsByteArray(), port, token, impliedPort)
	if err != nil {
		return NewQueryResultErr(err)
	}

	if ret = s.Query(ctx, node, qi); ret.Err != nil {
		return ret
	}

	if ret.Err != nil {
		return ret
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.SuccessfulOutboundAnnouncePeerQueries++
	return
}

// Returns how many nodes are in the node table.
func (s *Server) NumNodes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.numNodes()
}

// Returns non-bad nodes from the routing table.
func (s *Server) Nodes() (nis []krpc.NodeInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.bindings {
		for n := range b.notBadNodes() {
			nis = append(nis, n.NodeInfo())
		}
	}

	return nis
}

// Stops the server network activity and blocks until the goroutines it
// started (per binding) have exited. This is all that's required to
// clean-up a Server.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.isClosed() {
		s.mu.Unlock()
		return nil
	}
	close(s.closed)
	bindings := slices.Clone(s.bindings)
	s.mu.Unlock()

	for _, b := range bindings {
		// some PacketConns (e.g. utp.Socket) do not wake a blocked ReadFrom on Close,
		// a deadline in the past does. serve exits on any read error once closed.
		// go-libutp's Socket panics("not implemented") on SetReadDeadline, but its Close wakes
		// ReadFrom itself, so a panicking deadline is safe to skip.
		func() {
			defer func() { _ = recover() }()
			_ = b.pc.SetReadDeadline(time.Now())
		}()
		b.pc.Close()
	}
	s.wg.Wait()

	sctx, done := context.WithTimeout(context.Background(), 15*time.Second)
	defer done()
	errorsx.Log(asynccompute.Shutdown(sctx, s.pings))

	return nil
}

func (s *Server) GetPeers(
	ctx context.Context,
	addr Addr,
	infoHash int160.T,
	// Be advised that if you set this, you might not get any "Return.values" back. That wasn't my
	// reading of BEP 33 but there you go.
	scrape bool,
) (ret QueryResult) {
	return FindPeers(ctx, s, addr, s.ID(addr.AddrPort()).AsByteArray(), infoHash.AsByteArray(), scrape)
}

func (s *Server) ClosestGoodNodeInfos(source netip.AddrPort, k int, targetID int160.T) []krpc.NodeInfo {
	b := s.Binding(source)
	if b == nil {
		return nil
	}
	return s.closestGoodNodeInfos(b, k, targetID, func(krpc.NodeAddr) bool { return true })
}

func (s *Server) closestGoodNodeInfos(
	b Binding,
	k int,
	targetID int160.T,
	filter func(krpc.NodeAddr) bool,
) (
	ret []krpc.NodeInfo,
) {
	root := b.ID()
	tbl := b.Routing()
	for _, n := range tbl.closestNodes(root, k, targetID, func(n *node) bool {
		return tbl.isGood(root, n) && filter(n.NodeInfo().Addr)
	}) {
		ret = append(ret, n.NodeInfo())
	}
	return
}

func (s *Server) TraversalStartingNodes() (nodes []types.AddrMaybeId, err error) {
	s.mu.RLock()
	for _, b := range s.bindings {
		b.table.forNodes(func(n *node) bool {
			nodes = append(nodes, n.MaybeId())
			return true
		})
	}
	s.mu.RUnlock()
	if len(nodes) > 0 {
		return nodes, nil
	}

	for _, fn := range s.bootstrap {
		// There seems to be floods on this call on occasion, which may cause a barrage of DNS
		// resolution attempts. This would require that we're unable to get replies because we can't
		// resolve, transmit or receive on the network. Nodes currently don't get expired from the
		// table, so once we have some entries, we should never have to fallback.
		// s.logger().Println("falling back on starting nodes")
		starting, err := fn(context.Background(), s.dnscache)
		if err != nil {
			return nil, errorsx.Wrap(err, "getting starting nodes")
		}

		for _, n := range starting {
			nodes = append(nodes, n.MaybeId())

			// nodes with an id (i.e. restored from a previous run) belong in the table, not only
			// in the traversal. the ones without are routers, only good for starting a traversal.
			if !n.Id.IsZero() {
				errorsx.Log(errorsx.Wrap(s.AddNode(n), "unable to add starting node"))
			}
		}
	}

	if len(nodes) == 0 {
		return nil, ErrDHTNoInitialNodes
	}

	return nodes, nil
}

func (s *Server) logger() logging {
	return s.log
}

func (s *Server) debugger() logging {
	return s.debug
}

func (s *Server) PeerStore() peer_store.Interface {
	return s.peers
}

// refreshBucket walks find_node toward a random id inside the bucket until it is full and healthy.
// Running this to completion with K matching the full-bucket size should result in a good, full
// bucket, since the Server will add nodes that respond to its table to replace the bad ones we're
// presumably refreshing.
func (s *Server) refreshBucket(ctx context.Context, binding *socketbinding, bucketIndex int) (traversal2.Stats, error) {
	return s.walkFindNode(
		ctx,
		binding,
		binding.table.randomIdForBucket(binding.ID(), bucketIndex),
		binding.table.K(),
		func() bool { return binding.shouldStopRefreshingBucket(bucketIndex) },
	)
}

// walkFindNode walks find_node toward target, seeded from the table or the routers when the table is
// empty, until the traversal stalls or done reports true. Responders are added to the table as a
// side effect of the queries.
func (s *Server) walkFindNode(ctx context.Context, binding *socketbinding, target int160.T, k int, done func() bool) (traversal2.Stats, error) {
	seeds, err := s.TraversalStartingNodes()
	if err != nil {
		return traversal2.Stats{}, err
	}

	tr := traversal2.New(
		target,
		traversal2.QuerierFunc(func(ctx context.Context, addr krpc.NodeAddr, target int160.T, _ bool) (traversal2.QueryResult, error) {
			res := FindNode(ctx, s, NewAddr(addr.AddrPort), s.ID(addr.AddrPort).AsByteArray(), target, s.defaultWant)
			if err := res.Err; err != nil && !errors.Is(err, ErrTransactionTimeout) {
				binding.logger().Printf("error doing find node while refreshing bucket: %v\n", err)
			}
			return res.TraversalQueryResult(addr)
		}),
		traversal2.WithK(k),
		traversal2.WithNodeFilter(s.TraversalNodeFilter),
		traversal2.WithMaybeIdSeeds(seeds...),
	)

	for range tr.Results(ctx) {
		if done() {
			break
		}
		// replaces v1's bucketChanged wakeup.
		tr.AddNodes(slicesx.MapTransform(func(n *node) krpc.NodeInfo {
			return n.NodeInfo()
		}, slices.Collect(binding.notBadNodes())...)...)
	}

	return tr.Stats(), tr.Err() // Err is only ever our ctx ending.
}

// A routine that maintains the Server's routing table, by pinging questionable nodes, and
// refreshing buckets. This should be invoked on a running Server when the caller is satisfied with
// having set it up. It is not necessary to explicitly Bootstrap the Server once this routine has
// started.
func (s *Server) TableMaintainer(ctx context.Context) {
	if s.isClosed() || s.passive {
		return
	}

	// tracked so Close waits for the maintainer before closing the ping pool it submits to.
	s.wg.Add(1)
	defer s.wg.Done()

	// the maintainer must stop promptly on Close, even in the middle of a pass.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-s.closed:
			cancel()
		case <-ctx.Done():
		}
	}()

	freq := rate.NewLimiter(rate.Every(5*time.Minute), 1)
	for {
		if err := freq.Wait(ctx); err != nil {
			log.Println("table maintenance failed", err)
			return
		}

		s.mu.RLock()
		bindings := slices.Clone(s.bindings)
		s.mu.RUnlock()
		for _, binding := range bindings {
			s.refreshBuckets(ctx, binding)
		}

		select {
		case <-s.closed:
			return
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// refreshBuckets pings and refreshes the unhealthy buckets of a binding, shared by
// TableMaintainer and Bootstrap.
func (s *Server) refreshBuckets(ctx context.Context, binding *socketbinding) (total traversal2.Stats) {
	logger := s.logger()

	// walk toward our own id first (v1's bootstrap, kademlia's self lookup) so the closest buckets
	// fill, the bucket loop below stops at the first unfillable one.
	stats, err := s.walkFindNode(ctx, binding, binding.ID(), s.selfWalkK, func() bool { return false })
	if err != nil {
		logger.Printf("error walking toward our own id: %v\n", err)
	}
	total = total.Add(stats)

	for i := range binding.table.buckets {
		binding.pingQuestionableNodesInBucket(ctx, s, i)
		if binding.shouldStopRefreshingBucket(i) {
			continue
		}

		logger.Printf("refreshing bucket %v\n", i)
		stats, err := s.refreshBucket(ctx, binding, i)
		if err != nil { // seeds unavailable (DNS, no routers) or our ctx ended.
			binding.logger().Printf("error refreshing bucket %d: %v\n", i, err)
		}
		logger.Printf("finished refreshing bucket %v: %v\n", i, stats)
		total = total.Add(stats)

		if !binding.shouldStopRefreshingBucket(i) {
			// Presumably we couldn't fill the bucket anymore, so assume we're as deep in the
			// available node space as we can go.
			break
		}
	}
	return total
}

// Whether we should consider a node for contact based on its address and possible ID.
func (s *Server) TraversalNodeFilter(node types.AddrMaybeId) bool {
	if !validNodeAddr(node.Addr.UDP()) {
		return false
	}

	if s.ipBlocked(node.Addr.IP()) {
		return false
	}

	if !node.Id.Ok {
		return true
	}

	return node.Id.Value.IsSecure(node.Addr.AddrPort.Addr())
}

func validNodeAddr(addr net.Addr) bool {
	// At least for UDP addresses, we know what doesn't work.
	ua := addr.(*net.UDPAddr)
	if ua.Port == 0 {
		return false
	}
	if ip4 := ua.IP.To4(); ip4 != nil && ip4[0] == 0 {
		// Why?
		return false
	}
	return true
}
