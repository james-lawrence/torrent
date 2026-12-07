package dht

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNodeOptionLastQuery(t *testing.T) {
	t.Run("records the time of the last query", func(t *testing.T) {
		ts := time.Now().Add(-time.Minute)
		n := &node{}
		NodeOptionLastQuery(ts)(n)
		require.Equal(t, ts, n.lastGotQuery)
	})

	t.Run("leaves the last response alone", func(t *testing.T) {
		n := &node{}
		NodeOptionLastQuery(time.Now())(n)
		require.True(t, n.lastGotResponse.IsZero())
	})
}
