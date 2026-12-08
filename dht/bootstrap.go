package dht

import (
	"context"
	"slices"

	"github.com/james-lawrence/torrent/dht/traversal2"
)

type TraversalStats = traversal2.Stats

// Bootstrap populates all binding routing tables, ie. one TableMaintainer pass without the waiting.
func (s *Server) Bootstrap(ctx context.Context) (total TraversalStats, err error) {
	if s.passive {
		return total, nil
	}

	s.mu.RLock()
	bindings := slices.Clone(s.bindings)
	s.mu.RUnlock()

	for _, b := range bindings {
		total = total.Add(s.refreshBuckets(ctx, b))
	}

	return total, ctx.Err()
}
