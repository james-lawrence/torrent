package dht

import (
	"context"
	"errors"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/dht/traversal2"
	"github.com/james-lawrence/torrent/internal/langx"
)

func NewTraversalQuerier(id int160.T, s Queryer) traversal2.Querier {
	return querier{id: id, s: s}
}

type querier struct {
	id int160.T
	s  Queryer
}

func (q querier) Query(ctx context.Context, addr krpc.NodeAddr, target int160.T, scrape bool) (traversal2.QueryResult, error) {
	res := FindPeers(ctx, q.s, NewAddr(addr.AddrPort), q.id.AsByteArray(), target.AsByteArray(), scrape)
	r := res.Reply.R

	if r == nil {
		if res.Err != nil { // transport error (timeout, send failure).
			return traversal2.QueryResult{}, res.Err
		}
		if res.Reply.E != nil { // the remote answered with a krpc error.
			return traversal2.QueryResult{}, *res.Reply.E
		}
		return traversal2.QueryResult{}, errors.New("reply missing response body")
	}

	return traversal2.QueryResult{
		IP:           res.Reply.IP.AddrPort,
		ResponseFrom: &krpc.NodeInfo{Addr: addr, ID: r.ID},
		Nodes:        append(r.Nodes6, r.Nodes...),
		Peers:        r.Values,
		Token:        langx.Zero(r.Token),
	}, nil
}
