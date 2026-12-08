package asyncx

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/james-lawrence/torrent/internal/errorsx"
)

const (
	ErrWakeupClosed = errorsx.String("wakeup closed")
)

// Wakeup wakes every waiter on it. broadcasts are counted rather than fire-and-forget: a waiter
// samples the generation before it checks its state or does its work (see Generation), and only
// waits while the generation is unchanged (see Wait). a broadcast that lands while the waiter is busy
// is therefore never lost, and any number of waiters can share one Wakeup without stealing from each other.
//
// ported from retrovibed's shallows asyncx.Wakeup, Wait exposes the wait Run does so it can be combined
// with a timeout.
//
// the zero value is not usable, use NewWakeup.
type Wakeup struct {
	m      sync.Mutex
	cond   *sync.Cond
	gen    uint64
	closed bool
}

func NewWakeup() *Wakeup {
	w := &Wakeup{}
	w.cond = sync.NewCond(&w.m)
	return w
}

// Broadcast wakes every waiter, it never blocks.
func (t *Wakeup) Broadcast() {
	t.m.Lock()
	defer t.m.Unlock()
	t.gen++
	t.cond.Broadcast()
}

// Close wakes every waiter, Wait returns ErrWakeupClosed from then on.
func (t *Wakeup) Close() error {
	t.m.Lock()
	defer t.m.Unlock()
	t.closed = true
	t.cond.Broadcast()
	return nil
}

// Generation the number of broadcasts so far. sample it BEFORE checking the state the wakeup signals
// changes of, then pass it to Wait, so a broadcast between the check and the wait is not lost.
func (t *Wakeup) Generation() uint64 {
	t.m.Lock()
	defer t.m.Unlock()
	return t.gen
}

// notify wakes the waiters without counting as a broadcast, used when a context ends.
// the state checked by waiters changes before notify runs and the lock is held while waking,
// so the wakeup cannot be missed.
func (t *Wakeup) notify() {
	t.m.Lock()
	defer t.m.Unlock()
	t.cond.Broadcast()
}

// WaitFor is w.Wait that gives up after d, returning context.DeadlineExceeded.
func WaitFor(ctx context.Context, w *Wakeup, seen uint64, d time.Duration) error {
	ctx, done := context.WithTimeout(ctx, d)
	defer done()

	return w.Wait(ctx, seen)
}

// BlockUntil blocks for d. broadcasts do not cut it short, the wakeup is only used to detect it closing.
// returns nil once d has passed, ErrWakeupClosed when the wakeup closed first, or the cause when ctx ended first.
func BlockUntil(ctx context.Context, w *Wakeup, d time.Duration) error {
	dctx, done := context.WithTimeout(ctx, d)
	defer done()

	seen := w.Generation()
	for {
		switch err := w.Wait(dctx, seen); {
		case err == nil:
			seen = w.Generation()
		case errors.Is(err, ErrWakeupClosed):
			return err
		default:
			return context.Cause(ctx)
		}
	}
}

// Wait blocks until a broadcast happened since seen (returns nil), the wakeup is closed
// (returns ErrWakeupClosed), or ctx ends (returns its cause).
func (t *Wakeup) Wait(ctx context.Context, seen uint64) error {
	defer context.AfterFunc(ctx, t.notify)()

	t.m.Lock()
	defer t.m.Unlock()

	for t.gen == seen && !t.closed && ctx.Err() == nil {
		t.cond.Wait()
	}

	switch {
	case t.closed:
		return ErrWakeupClosed
	case t.gen != seen:
		return nil
	default:
		return context.Cause(ctx)
	}
}
