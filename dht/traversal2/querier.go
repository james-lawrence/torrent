package traversal2

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"syscall"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/internal/langx"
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

// NewQueryResult converts what a query to addr came back with into a QueryResult. a transport failure
// (err) wins over whatever the reply holds. a send a paced socket declined (syscall.EAGAIN) is
// ErrBackpressure, nothing is known about the node. a krpc error the remote sent is returned as the error.
func NewQueryResult(addr krpc.NodeAddr, reply krpc.Msg, err error) (QueryResult, error) {
	r := reply.R
	if r == nil {
		if errors.Is(err, syscall.EAGAIN) {
			return QueryResult{}, fmt.Errorf("%w: %w", ErrBackpressure, err)
		} else if err != nil { // transport error (timeout, send failure).
			return QueryResult{}, err
		}
		if reply.E != nil { // the remote answered with a krpc error, return what they sent.
			return QueryResult{}, *reply.E
		}
		return QueryResult{}, errors.New("reply missing response body") // neither R nor E: malformed.
	}
	return QueryResult{
		IP:           reply.IP.AddrPort,
		ResponseFrom: &krpc.NodeInfo{Addr: addr, ID: r.ID},
		Nodes:        append(r.Nodes6, r.Nodes...),
		Peers:        r.Values,
		Token:        langx.Zero(r.Token),
	}, nil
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
