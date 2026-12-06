package traversal2

import (
	"context"
	"net/netip"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
)

// Querier executes a query against a DHT node. A non-nil error means the node is skipped
// (timeouts are routine); the traversal only stops on its own context ending.
type Querier interface {
	Query(ctx context.Context, addr krpc.NodeAddr, target int160.T, scrape bool) (QueryResult, error)
}

// QuerierFunc adapts a function to Querier.
type QuerierFunc func(ctx context.Context, addr krpc.NodeAddr, target int160.T, scrape bool) (QueryResult, error)

func (f QuerierFunc) Query(ctx context.Context, addr krpc.NodeAddr, target int160.T, scrape bool) (QueryResult, error) {
	return f(ctx, addr, target, scrape)
}

// QueryResult contains the response from a DHT query.
type QueryResult struct {
	IP           netip.AddrPort
	ResponseFrom *krpc.NodeInfo
	Nodes        []krpc.NodeInfo // Nodes and Nodes6 merged by the querier.
	Peers        []krpc.NodeAddr
	// BEP 5 get_peers token: an opaque string the queried node returns, tied to our IP. announce_peer
	// must echo it back to that same node, so the traversal remembers it for the K closest nodes.
	// Empty for find_node replies (bootstrap, bucket refresh) and when the reply had none.
	Token string
}
