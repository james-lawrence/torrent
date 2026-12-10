// Package asynccompute provides a pool of workers for running work in the background.
package asynccompute

import (
	"context"
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/james-lawrence/torrent/internal/chansync"
	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/langx"
)

// ErrClosed is returned when queueing a workload on a pool that is closed.
const ErrClosed = errorsx.String("asynccompute: pool closed")

// Pool of workers.
type Pool[T any] struct {
	workers  int
	active   atomic.Int64     // workers started, at most workers.
	idle     atomic.Int64     // workers waiting for work.
	shutdown sync.WaitGroup   // track active compute routines
	closing  chansync.SetOnce // set by Close, workloads are not accepted afterwards.
	spawning sync.Mutex       // serialises starting workers with Close, see spawn.
	async    func(ctx context.Context, w T) error
	queued   chan pending
	failed   atomic.Pointer[error]
}

// Run queues the workload, it blocks while the backlog is full. the context given is the one
// the workload is run with. returns ErrClosed once the pool is closed.
func (t *Pool[T]) Run(ctx context.Context, w T) error {
	return t.enqueue(ctx, ctx, w)
}

// MaybeRun is Run for workloads that should not be bound by the context given: ctx only limits how long to wait for
// room in the backlog, the workload runs with its values but without its cancellation or deadline.
func (t *Pool[T]) MaybeRun(ctx context.Context, w T) error {
	return t.enqueue(ctx, context.WithoutCancel(ctx), w)
}

// enqueue queues the workload, waiting for room in the backlog until ctx is done. the workload runs with run.
func (t *Pool[T]) enqueue(ctx context.Context, run context.Context, w T) error {
	// checked up front rather than left to the select below: once ctx is
	// already done, the send on t.queued is typically also ready (it only
	// blocks when the backlog is full), so select would otherwise pick
	// pseudo-randomly between the two instead of consistently refusing to
	// enqueue on a dead context.
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}

	if t.closing.IsSet() {
		return ErrClosed
	}

	select {
	case t.queued <- pending{workload: func() error { return t.async(run, w) }}:
		t.spawn()
		return nil
	case <-t.closing.Done():
		return ErrClosed
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Close stops accepting workloads and waits for the queued ones to complete, returning the first failure.
func (t *Pool[T]) Close() error {
	return t.CloseWithError(nil)
}

// CloseWithError is Close for a pool that is closed because of err, i.e. the producer feeding it failed. a non-nil err
// counts as a failure of the pool like one of the workloads, the first failure is the one returned.
func (t *Pool[T]) CloseWithError(err error) error {
	if err != nil {
		t.failed.CompareAndSwap(nil, &err)
	}

	t.closing.Set()

	// barrier, a spawn either completed (its worker is counted) or observes closing and starts nothing.
	t.spawning.Lock()
	t.spawning.Unlock() //nolint:staticcheck // empty critical section is the barrier.

	t.shutdown.Wait()
	return langx.Zero(t.failed.Load())
}

// acquire claims a worker slot, false when all the workers are started.
func (t *Pool[T]) acquire() bool {
	for {
		n := t.active.Load()
		if n >= int64(t.workers) {
			return false
		}

		if t.active.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// spawn starts a worker when the queued work outnumbers the idle workers and there is a free slot. workers are
// started on demand and stay until the pool is closed, a pool that was never used holds no goroutines.
func (t *Pool[T]) spawn() {
	// WaitGroup.Add must not race Close's Wait, once Close has passed the barrier no worker is started.
	t.spawning.Lock()
	defer t.spawning.Unlock()

	if t.closing.IsSet() || int64(len(t.queued)) <= t.idle.Load() {
		return
	}

	if !t.acquire() {
		return
	}

	t.shutdown.Add(1)
	go t.work()
}

func (t *Pool[T]) work() {
	defer t.shutdown.Done()

	t.idle.Add(1)
	for {
		select {
		case pending := <-t.queued:
			t.idle.Add(-1)
			t.execute(pending)
			t.idle.Add(1)
		case <-t.closing.Done():
			// run what was accepted before the pool closed.
			for {
				select {
				case pending := <-t.queued:
					t.execute(pending)
				default:
					return
				}
			}
		}
	}
}

func (t *Pool[T]) execute(p pending) {
	// only record failures, a successful workload must not mask a later error.
	if cause := errorsx.LogErr(p.workload()); cause != nil {
		t.failed.CompareAndSwap(nil, &cause)
	}
}

type pending struct {
	workload func() error
}

type Option[T any] func(*Pool[T])

// Backlog is how many workloads can be queued before Run blocks. n == 0 falls back to
// runtime.NumCPU(), since an unbuffered queue paired with the default worker count can deadlock.
func Backlog[T any](n uint16) Option[T] {
	return func(p *Pool[T]) {
		p.queued = make(chan pending, langx.FirstNonZero(n, uint16(runtime.NumCPU())))
	}
}

// Workers is how many workloads run concurrently. n == 0 falls back to runtime.NumCPU(),
// since zero workers would leave queued workloads unprocessed forever.
func Workers[T any](n uint16) Option[T] {
	return func(p *Pool[T]) {
		p.workers = int(langx.FirstNonZero(n, uint16(runtime.NumCPU())))
	}
}

func Compose[T any](options ...Option[T]) Option[T] {
	return func(p *Pool[T]) {
		for _, opt := range options {
			opt(p)
		}
	}
}

func New[T any](async func(ctx context.Context, w T) error, options ...Option[T]) *Pool[T] {
	return new(langx.Clone(Pool[T]{
		workers: runtime.NumCPU(),
		queued:  make(chan pending, runtime.NumCPU()),
		async:   async,
	}, options...))
}

// gracefully shutdown by invoking close on each pool, in the order given, and waiting until its workers complete or
// the context times out. the order is the dependency order: a pool whose workloads feed another is shut down before it.
// a pool that fails does not stop the others from being shut down, the failures are joined. when the context ends the
// pools that are not closed yet are left alone, closing one while the one feeding it still runs would break it.
func Shutdown(ctx context.Context, pools ...io.Closer) error {
	var failed error

	for _, p := range pools {
		dctx, cancelled := context.WithCancelCause(ctx)
		go func() {
			cancelled(p.Close())
		}()

		<-dctx.Done()
		failed = errors.Join(failed, errorsx.Ignore(context.Cause(dctx), context.Canceled))

		if ctx.Err() != nil {
			break
		}
	}

	return failed
}
