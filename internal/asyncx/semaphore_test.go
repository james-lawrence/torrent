package asyncx_test

import (
	"sync"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/internal/asyncx"
	"github.com/james-lawrence/torrent/internal/testx"
	"github.com/stretchr/testify/require"
)

func TestSemaphore(t *testing.T) {
	// empty reports whether no token is available, without blocking.
	empty := func(s *asyncx.Semaphore) bool {
		select {
		case <-s.Wait():
			return false
		default:
			return true
		}
	}

	t.Run("panics when capacity is less than one", func(t *testing.T) {
		require.Panics(t, func() { asyncx.NewSemaphore(0) })
		require.Panics(t, func() { asyncx.NewSemaphore(-1) })
	})

	t.Run("starts empty", func(t *testing.T) {
		require.True(t, empty(asyncx.NewSemaphore(1)))
	})

	t.Run("broadcast before wait is remembered", func(t *testing.T) {
		s := asyncx.NewSemaphore(1)
		require.True(t, s.Signal())

		start := time.Now()
		select {
		case <-s.Wait():
		case <-time.After(time.Second):
			t.Fatal("token was not delivered")
		}
		require.Less(t, time.Since(start), 100*time.Millisecond)
	})

	t.Run("broadcasts beyond capacity are dropped", func(t *testing.T) {
		s := asyncx.NewSemaphore(2)
		require.True(t, s.Signal())
		require.True(t, s.Signal())
		require.False(t, s.Signal())

		require.False(t, empty(s))
		require.False(t, empty(s))
		require.True(t, empty(s))
	})

	t.Run("binary semaphore collapses repeated broadcasts into one wakeup", func(t *testing.T) {
		s := asyncx.NewSemaphore(1)
		for range 10 {
			s.Signal()
		}

		require.False(t, empty(s))
		require.True(t, empty(s))
	})

	t.Run("wait blocks until broadcast", func(t *testing.T) {
		s := asyncx.NewSemaphore(1)
		woken := make(chan struct{})
		go func() { <-s.Wait(); close(woken) }()

		select {
		case <-woken:
			t.Fatal("woken without a broadcast")
		case <-time.After(50 * time.Millisecond):
		}

		s.Signal()

		select {
		case <-woken:
		case <-time.After(time.Second):
			t.Fatal("wait was not woken by broadcast")
		}
	})

	t.Run("wait can be combined with other channels in a select", func(t *testing.T) {
		ctx, cancel := testx.ContextWithTimeout(t, 20*time.Millisecond)
		defer cancel()

		s := asyncx.NewSemaphore(1)

		select {
		case <-s.Wait():
			t.Fatal("unexpected token")
		case <-ctx.Done():
		}
	})

	t.Run("each broadcast wakes at most one waiter", func(t *testing.T) {
		ctx, cancel := testx.ContextWithTimeout(t, 5*time.Second)
		defer cancel()

		const waiters = 4
		var (
			s  = asyncx.NewSemaphore(waiters)
			wg sync.WaitGroup
			mu sync.Mutex
			n  int
		)

		for range waiters {
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case <-s.Wait():
					mu.Lock()
					n++
					mu.Unlock()
				case <-ctx.Done():
				}
			}()
		}

		s.Signal()
		s.Signal()
		require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return n == 2 }, time.Second, 5*time.Millisecond)

		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		require.Equal(t, 2, n)
		mu.Unlock()

		cancel()
		wg.Wait()
	})
}
