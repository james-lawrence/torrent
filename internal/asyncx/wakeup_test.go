package asyncx_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/internal/asyncx"
	"github.com/stretchr/testify/require"
)

func TestWakeup(t *testing.T) {
	t.Run("a broadcast after the generation was sampled is not lost", func(t *testing.T) {
		w := asyncx.NewWakeup()

		seen := w.Generation()
		w.Broadcast() // lands while the waiter is busy, between the sample and the wait.

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, w.Wait(ctx, seen))
	})

	t.Run("a broadcast before the generation was sampled does not wake", func(t *testing.T) {
		w := asyncx.NewWakeup()
		w.Broadcast()

		seen := w.Generation()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, w.Wait(ctx, seen), context.DeadlineExceeded)
	})

	t.Run("wakes every waiter", func(t *testing.T) {
		w := asyncx.NewWakeup()

		var woken sync.WaitGroup
		for i := 0; i < 5; i++ {
			seen := w.Generation()
			woken.Add(1)
			go func() {
				defer woken.Done()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				require.NoError(t, w.Wait(ctx, seen))
			}()
		}

		time.Sleep(50 * time.Millisecond)
		w.Broadcast()

		done := make(chan struct{})
		go func() { woken.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("not every waiter was woken")
		}
	})

	t.Run("close returns ErrWakeupClosed to waiters, current and future", func(t *testing.T) {
		w := asyncx.NewWakeup()

		result := make(chan error, 1)
		seen := w.Generation()
		go func() { result <- w.Wait(t.Context(), seen) }()

		time.Sleep(50 * time.Millisecond)
		require.NoError(t, w.Close())

		select {
		case err := <-result:
			require.ErrorIs(t, err, asyncx.ErrWakeupClosed)
		case <-time.After(5 * time.Second):
			t.Fatal("the waiter was not woken by close")
		}

		require.ErrorIs(t, w.Wait(t.Context(), w.Generation()), asyncx.ErrWakeupClosed)
	})

	t.Run("returns the cause of the context when it ends", func(t *testing.T) {
		w := asyncx.NewWakeup()

		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		require.ErrorIs(t, w.Wait(ctx, w.Generation()), context.DeadlineExceeded)
		require.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("wait for gives up after the duration, unless woken first", func(t *testing.T) {
		w := asyncx.NewWakeup()

		require.ErrorIs(t, asyncx.WaitFor(t.Context(), w, w.Generation(), 50*time.Millisecond), context.DeadlineExceeded)

		seen := w.Generation()
		go func() {
			time.Sleep(50 * time.Millisecond)
			w.Broadcast()
		}()

		start := time.Now()
		require.NoError(t, asyncx.WaitFor(t.Context(), w, seen, 5*time.Second))
		require.Less(t, time.Since(start), 4*time.Second)
	})

	t.Run("block until ignores broadcasts and waits the full duration", func(t *testing.T) {
		w := asyncx.NewWakeup()
		go func() {
			for range 5 {
				time.Sleep(10 * time.Millisecond)
				w.Broadcast()
			}
		}()

		start := time.Now()
		require.NoError(t, asyncx.BlockUntil(t.Context(), w, 200*time.Millisecond))
		require.GreaterOrEqual(t, time.Since(start), 190*time.Millisecond)
	})

	t.Run("block until returns when the wakeup closes or the context ends", func(t *testing.T) {
		w := asyncx.NewWakeup()
		go func() {
			time.Sleep(50 * time.Millisecond)
			w.Close()
		}()
		require.ErrorIs(t, asyncx.BlockUntil(t.Context(), w, 5*time.Second), asyncx.ErrWakeupClosed)

		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(context.Canceled)
		require.ErrorIs(t, asyncx.BlockUntil(ctx, asyncx.NewWakeup(), 5*time.Second), context.Canceled)
	})
}
