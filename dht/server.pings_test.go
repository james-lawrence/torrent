package dht

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestServerPings(t *testing.T) {
	t.Run("bounds concurrently running pings to the worker count", func(t *testing.T) {
		s := mustNewServer(t)
		defer s.Close()

		var (
			wg       sync.WaitGroup
			inflight atomic.Int64
			peak     atomic.Int64
			total    = runtime.NumCPU() * 4
		)

		for range total {
			wg.Add(1)
			require.NoError(t, s.pings.Run(t.Context(), pingjob{timeout: time.Second, do: func(ctx context.Context) error {
				defer wg.Done()
				cur := inflight.Add(1)
				defer inflight.Add(-1)
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				return nil
			}}))
		}

		wg.Wait()
		require.LessOrEqual(t, peak.Load(), int64(runtime.NumCPU()))
	})
}
