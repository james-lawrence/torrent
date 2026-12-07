package dht

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNodeOptionLastResponse(t *testing.T) {
	t.Run("records the time of the last response", func(t *testing.T) {
		ts := time.Now().Add(-time.Minute)
		n := &node{}
		NodeOptionLastResponse(ts)(n)
		require.Equal(t, ts, n.lastGotResponse)
	})

	t.Run("leaves the last query alone", func(t *testing.T) {
		n := &node{}
		NodeOptionLastResponse(time.Now())(n)
		require.True(t, n.lastGotQuery.IsZero())
	})
}
