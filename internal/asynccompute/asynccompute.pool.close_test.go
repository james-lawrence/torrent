package asynccompute_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/james-lawrence/torrent/internal/asynccompute"
	"github.com/stretchr/testify/require"
)

func TestPoolClose(t *testing.T) {
	t.Run("waits for queued workloads", func(t *testing.T) {
		done := make(chan int, 4)
		pool := asynccompute.New(func(ctx context.Context, n int) error {
			done <- n
			return nil
		}, asynccompute.Workers[int](1))

		for i := range 4 {
			require.NoError(t, pool.Run(t.Context(), i))
		}

		require.NoError(t, pool.Close())
		require.Len(t, done, 4)
	})

	t.Run("reports the first failure", func(t *testing.T) {
		first, second := errors.New("first"), errors.New("second")

		pool := asynccompute.New(func(ctx context.Context, n int) error {
			switch n {
			case 1:
				return first
			case 2:
				return second
			default:
				return nil
			}
		}, asynccompute.Workers[int](1))

		for i := range 4 {
			require.NoError(t, pool.Run(t.Context(), i))
		}

		require.ErrorIs(t, pool.Close(), first)
	})

	t.Run("a successful workload doesn't hide a later failure", func(t *testing.T) {
		cause := errors.New("later failure")

		pool := asynccompute.New(func(ctx context.Context, n int) error {
			if n == 3 {
				return cause
			}

			return nil
		}, asynccompute.Workers[int](1))

		for i := range 5 {
			require.NoError(t, pool.Run(t.Context(), i))
		}

		require.ErrorIs(t, pool.Close(), cause)
	})

	t.Run("close with error reports the error when no workload failed", func(t *testing.T) {
		cause := errors.New("feeding failed")
		pool := asynccompute.New(func(ctx context.Context, n int) error { return nil }, asynccompute.Workers[int](1))

		require.NoError(t, pool.Run(t.Context(), 1))
		require.ErrorIs(t, pool.CloseWithError(cause), cause)
	})

	t.Run("rejects workloads once closed", func(t *testing.T) {
		var ran atomic.Int64
		pool := asynccompute.New(func(ctx context.Context, n int) error {
			ran.Add(1)
			return nil
		})

		require.NoError(t, pool.Close())
		require.ErrorIs(t, pool.Run(t.Context(), 1), asynccompute.ErrClosed)
		require.ErrorIs(t, pool.MaybeRun(t.Context(), 1), asynccompute.ErrClosed)
		require.Zero(t, ran.Load())
	})

	t.Run("queueing while closing neither panics nor races", func(t *testing.T) {
		// regression: queueing on a closed pool panicked with a send on a closed channel, and starting a worker
		// while Close waited raced the WaitGroup. meaningful under -race.
		for range 200 {
			pool := asynccompute.New(func(ctx context.Context, n int) error { return nil })

			var producers sync.WaitGroup
			for range 8 {
				producers.Add(1)
				go func() {
					defer producers.Done()
					for i := range 50 {
						if err := pool.MaybeRun(t.Context(), i); err != nil {
							require.ErrorIs(t, err, asynccompute.ErrClosed)
						}
					}
				}()
			}

			require.NoError(t, pool.Close())
			producers.Wait()
			require.ErrorIs(t, pool.Run(t.Context(), 1), asynccompute.ErrClosed)
		}
	})

	t.Run("is idempotent", func(t *testing.T) {
		cause := errors.New("boom")
		pool := asynccompute.New(func(ctx context.Context, n int) error { return cause })

		require.NoError(t, pool.Run(t.Context(), 1))
		require.ErrorIs(t, pool.Close(), cause)
		require.ErrorIs(t, pool.Close(), cause)
	})
}
