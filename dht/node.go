package dht

import (
	"time"

	"github.com/anacrolix/generics"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/dht/types"
	"github.com/james-lawrence/torrent/internal/backoffx"
	"github.com/james-lawrence/torrent/internal/langx"
)

type nodeKey struct {
	Addr Addr
	Id   int160.T
}

// NodeOption configures a node when it is created.
type NodeOption func(*node)

// NodeOptionLastQuery records when the remote node last queried us, nodes that
// queried us recently are considered good.
func NodeOptionLastQuery(ts time.Time) NodeOption {
	return func(n *node) {
		n.lastGotQuery = ts
	}
}

// NodeOptionLastResponse records when the remote node last responded to us, nodes that
// responded recently are considered good.
func NodeOptionLastResponse(ts time.Time) NodeOption {
	return func(n *node) {
		n.lastGotResponse = ts
	}
}

// NodeOptionRestored marks a node restored from disk at startup as good for up to 15 minutes from ts.
// the response is backdated by a consistent per node amount within the window so the restored nodes
// expire spread across it instead of all at once, and none stay good longer than 15 minutes.
func NodeOptionRestored(ts time.Time) NodeOption {
	return func(n *node) {
		n.lastGotResponse = ts.Add(-backoffx.DynamicHashDuration(15*time.Minute, n.Id.String()))
	}
}

// NodeFromAddr creates a node for the address and id, as seen by a remote peer. without
// options the node has no history.
func NodeFromAddr(addr Addr, id krpc.ID, options ...NodeOption) *node {
	return new(
		langx.Clone(node{
			nodeKey: nodeKey{Addr: addr, Id: int160.FromByteArray(id)},
		}, options...),
	)
}

// NodeFromKRPC creates a node from the wire representation. without options the node has no history.
func NodeFromKRPC(ni krpc.NodeInfo, options ...NodeOption) *node {
	return NodeFromAddr(NewAddr(ni.Addr.AddrPort), ni.ID, options...)
}

type node struct {
	nodeKey

	lastGotQuery    time.Time // From the remote node
	lastGotResponse time.Time // From the remote node

	numReceivesFrom            int
	failedLastQuestionablePing bool
}

func (n *node) hasAddrAndID(addr Addr, id int160.T) bool {
	return id == n.Id && n.Addr.AddrPort() == addr.AddrPort()
}

func (n *node) IsSecure() bool {
	return n.Id.IsSecure(n.Addr.AddrPort().Addr())
}

func (n *node) NodeInfo() (ret krpc.NodeInfo) {
	return krpc.NodeInfo{
		Addr: n.Addr.KRPC(),
		ID:   n.Id.AsByteArray(),
	}
}

func (n *node) MaybeId() types.AddrMaybeId {
	return types.AddrMaybeId{
		Addr: n.Addr.KRPC(),
		Id:   generics.OptionFromTuple(n.Id, !n.Id.IsZero()),
	}
}

func nodeclosest(target int160.T) func(a, b *node) int {
	return func(a, b *node) int {
		return int160.CmpTo(target, a.Id, b.Id)
	}
}
