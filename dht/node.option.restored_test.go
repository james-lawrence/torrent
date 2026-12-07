package dht

import (
	"testing"
	"time"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/stretchr/testify/require"
)

func TestNodeOptionRestored(t *testing.T) {
	t.Run("never marks a node good for longer than 15 minutes", func(t *testing.T) {
		ts := time.Now()
		for range 256 {
			n := &node{nodeKey: nodeKey{Id: int160.Random()}}
			NodeOptionRestored(ts)(n)
			require.False(t, n.lastGotResponse.After(ts))
			require.True(t, n.lastGotResponse.After(ts.Add(-15*time.Minute)))
		}
	})

	t.Run("is consistent for the same node", func(t *testing.T) {
		ts := time.Now()
		n0 := &node{nodeKey: nodeKey{Id: int160.Random()}}
		n1 := &node{nodeKey: n0.nodeKey}
		NodeOptionRestored(ts)(n0)
		NodeOptionRestored(ts)(n1)
		require.Equal(t, n0.lastGotResponse, n1.lastGotResponse)
	})

	t.Run("spreads nodes across the window", func(t *testing.T) {
		ts := time.Now()
		offsets := map[time.Duration]struct{}{}
		for range 64 {
			n := &node{nodeKey: nodeKey{Id: int160.Random()}}
			NodeOptionRestored(ts)(n)
			offsets[ts.Sub(n.lastGotResponse)] = struct{}{}
		}
		require.Greater(t, len(offsets), 32)
	})

	t.Run("leaves the last query alone", func(t *testing.T) {
		n := &node{nodeKey: nodeKey{Id: int160.Random()}}
		NodeOptionRestored(time.Now())(n)
		require.True(t, n.lastGotQuery.IsZero())
	})
}
