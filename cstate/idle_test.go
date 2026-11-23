package cstate

import (
	"context"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/internal/asyncx"
	"github.com/james-lawrence/torrent/internal/testx"
	"github.com/stretchr/testify/require"
)

func TestIdle(t *testing.T) {
	t.Run("function", func(t *testing.T) {
		t.Run("initializes _idle struct correctly", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			targetCond := asyncx.NewSemaphore(1)
			signalCond1 := sync.NewCond(&sync.Mutex{})
			signalCond2 := sync.NewCond(&sync.Mutex{})

			i := Idle(ctx, targetCond, signalCond1, signalCond2)

			require.NotNil(t, i)
			require.NotNil(t, i.timeout)
			require.Equal(t, targetCond, i.target)
			require.Len(t, i.signals, 2)
			require.Equal(t, signalCond1, i.signals[0])
			require.Equal(t, signalCond2, i.signals[1])
		})
	})

	t.Run("method", func(t *testing.T) {
		t.Run("resets timeout when duration is positive", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			targetCond := asyncx.NewSemaphore(1)
			idleInstance := Idle(ctx, targetCond)

			newDuration := 100 * time.Millisecond
			returnedIdle := idleInstance.Idle(Halt(), newDuration)

			require.NotNil(t, returnedIdle.Idler)
			require.Equal(t, idleInstance, returnedIdle.Idler)
			require.NotNil(t, returnedIdle.next)
		})

		t.Run("does not reset timeout when duration is zero", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			targetCond := asyncx.NewSemaphore(1)
			idleInstance := Idle(ctx, targetCond)

			initialTimeoutC := idleInstance.timeout.C // Store initial channel

			returnedIdle := idleInstance.Idle(Halt(), 0)

			require.NotNil(t, returnedIdle.Idler)
			require.Equal(t, idleInstance, returnedIdle.Idler)
			require.NotNil(t, returnedIdle.next)

			// If timeout was stopped initially, and not reset, its channel should remain the same.
			require.Equal(t, initialTimeoutC, idleInstance.timeout.C)
		})
	})

	t.Run("update", func(t *testing.T) {
		t.Run("returns next when a signal condition is met", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			targetCond := asyncx.NewSemaphore(1)
			signalCond1 := sync.NewCond(&sync.Mutex{})
			signalCond2 := sync.NewCond(&sync.Mutex{})

			idleInstance := Idle(ctx, targetCond, signalCond1, signalCond2)

			expectedNext := Halt()
			i := idleInstance.Idle(expectedNext, 0) // No timeout for this test

			updateDone := make(chan struct{})
			go func() {
				returnedNext := i.Update(ctx, &Shared{})
				require.Equal(t, expectedNext, returnedNext)
				close(updateDone)
			}()

			// Give Update a moment to start
			time.Sleep(50 * time.Millisecond)

			// Signal one of the conditions
			signalCond1.Broadcast()

			// Wait for Update to complete
			select {
			case <-updateDone:
				// Success
			case <-time.After(500 * time.Millisecond):
				t.Fatal("Update did not complete after signal")
			}
		})

		t.Run("returns next when timeout occurs", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			targetCond := asyncx.NewSemaphore(1)
			idleInstance := Idle(ctx, targetCond) // No signals for this test

			testDuration := 100 * time.Millisecond
			expectedNext := Halt()
			i := idleInstance.Idle(expectedNext, testDuration) // Set a short timeout

			updateDone := make(chan struct{})
			startTime := time.Now()
			go func() {
				returnedNext := i.Update(ctx, &Shared{})
				require.Equal(t, expectedNext, returnedNext)
				close(updateDone)
			}()

			// Wait for Update to complete
			select {
			case <-updateDone:
				elapsed := time.Since(startTime)
				require.True(t, elapsed >= testDuration, "Update returned too early (elapsed: %v, expected: %v)", elapsed, testDuration)
			case <-time.After(testDuration + 200*time.Millisecond): // Add buffer for goroutine scheduling
				t.Fatal("Update did not complete after timeout")
			}
		})

		t.Run("returns next when context is cancelled", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())

			targetCond := asyncx.NewSemaphore(1)
			signalCond := sync.NewCond(&sync.Mutex{}) // Include a signal to ensure it's not the cause
			idleInstance := Idle(ctx, targetCond, signalCond)

			expectedNext := Halt()
			i := idleInstance.Idle(expectedNext, 0) // No timeout for this test

			updateDone := make(chan struct{})
			go func() {
				returnedNext := i.Update(ctx, &Shared{})
				require.Equal(t, expectedNext, returnedNext)
				close(updateDone)
			}()

			// Give Update a moment to start
			time.Sleep(50 * time.Millisecond)

			// Cancel the context
			cancel()

			// Wait for Update to complete
			select {
			case <-updateDone:
				// Success
			case <-time.After(500 * time.Millisecond):
				t.Fatal("Update did not complete after context cancellation")
			}
		})

		t.Run("a wakeup that arrives before Update is called is not lost", func(t *testing.T) {
			// A Broadcast that arrives while nothing has called idle.Update() yet
			// must not be dropped - it needs to be durably queued so the very next Update()
			// call sees it immediately, rather than blocking for its full timeout.
			ctx, cancel := testx.Context(t)
			defer cancel()

			targetCond := asyncx.NewSemaphore(1)
			signalCond := sync.NewCond(&sync.Mutex{})
			idleInstance := Idle(ctx, targetCond, signalCond)

			// Give the monitor goroutines time to actually reach Wait() before
			// broadcasting, so a failure here can only be the delivery logic's
			// fault, not scheduling luck.
			time.Sleep(100 * time.Millisecond)

			signalCond.Broadcast()

			// Give the broadcast time to propagate: signal's monitor goroutine
			// wakes and relays via target.Signal().
			time.Sleep(100 * time.Millisecond)

			expectedNext := Halt()
			i := idleInstance.Idle(expectedNext, time.Second) // long timeout - must not be what fires below

			start := time.Now()
			returnedNext := i.Update(ctx, &Shared{})
			require.Equal(t, expectedNext, returnedNext)
			require.Less(t, time.Since(start), 200*time.Millisecond, "the queued wakeup from before Update was called must be delivered immediately, not lost until the timeout")
		})
	})

	// the connection reader/writer state machines park in Idler.Update after checking their state.
	// a stalled download has both ends of the connection parked there with work outstanding.
	// these tests drive the Idler the same way: publish work, Broadcast, go idle with a long timeout.
	// an idle that sleeps its full timeout while work is pending is a lost wakeup.
	t.Run("stalls", func(t *testing.T) {
		t.Run("wakeups", func(t *testing.T) {
			t.Run("does not lose wakeups under load", func(t *testing.T) {
				const (
					producers = 4
					events    = 2000
					idleFor   = 750 * time.Millisecond
				)

				ctx, cancel := testx.Context(t)
				defer cancel()

				var (
					target    = asyncx.NewSemaphore(1)
					signal    = sync.NewCond(&sync.Mutex{}) // stands in for chunks.cond
					idler     = Idle(ctx, target, signal)
					pending   atomic.Int64
					published atomic.Int64
					wg        sync.WaitGroup
				)
				defer idler.Stop()

				for range producers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for range events / producers {
							pending.Add(1)
							published.Add(1)
							// either chunk completions (signal) or peer messages (target).
							if rand.IntN(2) == 0 {
								signal.Broadcast()
							} else {
								target.Signal()
							}
							// jitter so broadcasts land in every window of the relay.
							switch rand.IntN(4) {
							case 0:
								runtime.Gosched()
							case 1:
								time.Sleep(time.Duration(rand.IntN(50)) * time.Microsecond)
							}
						}
					}()
				}

				finished := make(chan struct{})
				go func() { wg.Wait(); close(finished) }()

				var processed int64
				for processed < events {
					// the "check state" half of a writer cycle.
					if n := pending.Swap(0); n > 0 {
						processed += n
						continue
					}

					// nothing visible, go idle until something wakes us.
					start := time.Now()
					idler.Idle(Halt(), idleFor).Update(ctx, &Shared{})

					if slept := time.Since(start); slept >= idleFor-50*time.Millisecond && pending.Load() > 0 {
						t.Fatalf("lost wakeup: idled %s with %d events pending (published %d, processed %d)", slept, pending.Load(), published.Load(), processed)
					}

					select {
					case <-finished:
						processed += pending.Swap(0)
					default:
					}
				}
			})

			t.Run("a wakeup broadcast directly to the target right after the previous one was consumed is not lost", func(t *testing.T) {
				// the second broadcast arrives while the relay goroutines are still unwinding from the first
				// (no longer in Wait), an Update started after the first was consumed must still observe it.
				for i := range 500 {
					func() {
						ctx, cancel := testx.Context(t)
						defer cancel()

						var (
							target = asyncx.NewSemaphore(1)
							signal = sync.NewCond(&sync.Mutex{})
							idler  = Idle(ctx, target, signal)
						)
						defer idler.Stop()

						// first event, consumed by a normal cycle.
						target.Signal()
						idler.Idle(Halt(), time.Second).Update(ctx, &Shared{})

						// second event with no pause.
						target.Signal()

						start := time.Now()
						idler.Idle(Halt(), time.Second).Update(ctx, &Shared{})
						require.Less(t, time.Since(start), 500*time.Millisecond, "iteration %d: second event lost, slept until the timeout", i)
					}()
				}
			})
		})

		t.Run("stop", func(t *testing.T) {
			relays := func() int {
				buf := make([]byte, 1<<20)
				buf = buf[:runtime.Stack(buf, true)]
				return strings.Count(string(buf), "cstate.(*Idler).monitor")
			}

			t.Run("releases relay goroutines when there are no signals", func(t *testing.T) {
				// the connection reader builds its Idler with no signal conds, Stop only broadcasts
				// the signals so the goroutine waiting on target is never woken.
				before := relays()

				for range 50 {
					ctx, cancel := context.WithCancel(context.Background())
					idler := Idle(ctx, asyncx.NewSemaphore(1))
					time.Sleep(time.Millisecond)
					idler.Stop()
					cancel()
				}

				require.Eventually(t, func() bool { return relays() <= before }, 2*time.Second, 10*time.Millisecond,
					"idler relay goroutines leaked after Stop: %d running, %d before", relays(), before)
			})

			t.Run("releases relay goroutines when there are signals", func(t *testing.T) {
				before := relays()

				for range 50 {
					ctx, cancel := context.WithCancel(context.Background())
					idler := Idle(ctx, asyncx.NewSemaphore(1), sync.NewCond(&sync.Mutex{}))
					time.Sleep(time.Millisecond)
					idler.Stop()
					cancel()
				}

				require.Eventually(t, func() bool { return relays() <= before }, 2*time.Second, 10*time.Millisecond,
					"idler relay goroutines leaked after Stop: %d running, %d before", relays(), before)
			})
		})
	})
}
