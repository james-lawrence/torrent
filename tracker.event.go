package torrent

import (
	"container/heap"
	"context"
	"errors"
	"iter"
	"log"
	"net"
	"net/url"
	"runtime/trace"
	"time"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/internal/asyncx"
	"github.com/james-lawrence/torrent/internal/backoffx"
	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/langx"
	"github.com/james-lawrence/torrent/internal/timex"

	"github.com/james-lawrence/torrent/tracker"
)

const ErrNoPeers = errorsx.String("failed to locate any peers for torrent")

type trackerresponse struct {
	Peers
	Err  error
	Next time.Duration
}

type trackerentry struct {
	uri  string
	next time.Time // earliest time the tracker may be announced to again.
}

// trackerheap is a min-heap on next, the root is the tracker that is available soonest.
type trackerheap []trackerentry

func (t trackerheap) Len() int           { return len(t) }
func (t trackerheap) Less(i, j int) bool { return t[i].next.Before(t[j].next) }
func (t trackerheap) Swap(i, j int)      { t[i], t[j] = t[j], t[i] }
func (t *trackerheap) Push(x any)        { *t = append(*t, x.(trackerentry)) }
func (t *trackerheap) Pop() any {
	old := *t
	n := len(old)
	x := old[n-1]
	*t = old[:n-1]
	return x
}

// trackerseq the trackers of a torrent and when each may next be announced to.
type trackerseq struct {
	h trackerheap
	// how long a tracker is left alone when it does not say, a tracker's own interval always wins.
	maxdelay time.Duration
}

func newTrackerseq(maxdelay time.Duration, uris ...string) *trackerseq {
	return (&trackerseq{maxdelay: maxdelay}).Sync(uris)
}

// Sync reconciles with the current trackers of the torrent, trackers still present keep their schedule,
// new trackers are available immediately and removed trackers are dropped.
func (ts *trackerseq) Sync(uris []string) *trackerseq {
	wanted := make(map[string]struct{}, len(uris))
	for _, uri := range uris {
		wanted[uri] = struct{}{}
	}

	have := make(map[string]struct{}, len(uris))
	kept := ts.h[:0]
	for _, e := range ts.h {
		if _, ok := wanted[e.uri]; ok {
			kept = append(kept, e)
			have[e.uri] = struct{}{}
		}
	}

	for _, uri := range uris {
		if _, ok := have[uri]; !ok {
			kept = append(kept, trackerentry{uri: uri, next: timex.NegInf()})
			have[uri] = struct{}{}
		}
	}

	ts.h = kept
	heap.Init(&ts.h)

	return ts
}

// Wait how long until a tracker is available, zero when one already is.
func (ts *trackerseq) Wait(now time.Time) time.Duration {
	if len(ts.h) == 0 {
		return ts.maxdelay
	}

	return max(0, ts.h[0].next.Sub(now))
}

// ready pops the next tracker whose time has passed, yields it and pushes it back once the loop body returns
// (also when the loop is left early). the body sets next from the announce result, it defaults to the minimum
// delay so a tracker is announced to at most once per round.
func (ts *trackerseq) ready(now time.Time) iter.Seq[*trackerentry] {
	return func(yield func(*trackerentry) bool) {
		for len(ts.h) > 0 && !ts.h[0].next.After(now) {
			e := heap.Pop(&ts.h).(trackerentry)
			e.next = now.Add(ts.maxdelay)
			ok := yield(&e)
			heap.Push(&ts.h, e)
			if !ok {
				return
			}
		}
	}
}

// Peers announces to the trackers that are available, a tracker is not announced to again until the
// interval it asked for has passed.
func (ts *trackerseq) Peers(ctx context.Context, t *torrent, options ...tracker.AnnounceOption) iter.Seq[trackerresponse] {
	return func(yield func(trackerresponse) bool) {
		for e := range ts.ready(time.Now()) {
			uri := e.uri

			// a task per tracker, it ends before the result is yielded so it only measures the announce.
			tctx, task := trace.NewTask(ctx, "torrent.announce.tracker")
			trace.Log(tctx, "tracker.uri", traceTrackerURI(uri))
			trace.Logf(tctx, "tracker.initiated", "infohash=%s trackers=%d metadata=%t", t.md.ID, len(ts.h), t.info.Load() != nil)
			actx, done := context.WithTimeout(tctx, time.Minute)
			d, peers, err := TrackerAnnounceOnce(actx, t, uri, options...)
			done()
			trace.Logf(tctx, "tracker.result", "outcome=%s peers=%d interval=%s", traceTrackerOutcome(err), len(peers), d)
			task.End()

			// the tracker's own interval is enforced as given, the max delay is only the fallback for trackers
			// that do not give one (errors, timeouts).
			e.next = time.Now().Add(langx.FirstNonZero(max(d, 0), ts.maxdelay))

			failed := errorsx.Ignore(err, ErrNoPeers, context.DeadlineExceeded)

			if !yield(trackerresponse{Peers: peers, Next: d, Err: failed}) {
				return
			}

			// the task has ended, these attach to the caller's task.
			if failed != nil {
				trace.Logf(ctx, "tracker.failed", "infohash=%s tracker=%s outcome=%s metadata=%t", t.md.ID, traceTrackerURI(uri), traceTrackerOutcome(failed), t.info.Load() != nil)

				// the tracker is left alone until its next announce, so this is at most one line per tracker per interval.
				t.cln.config.errors().Printf("announce failed infohash=%s tracker=%s outcome=%s next=%s reason=%q\n", t.md.ID, traceTrackerURI(uri), traceTrackerOutcome(failed), time.Until(e.next).Round(time.Second), traceTrackerReason(failed))
				continue
			}

			trace.Logf(ctx, "tracker.completed", "infohash=%s tracker=%s trackers=%d", t.md.ID, traceTrackerURI(uri), len(ts.h))
		}
	}
}

func TrackerEvent(ctx context.Context, l Torrent, announceuri string, options ...tracker.AnnounceOption) (ret *tracker.AnnounceResponse, err error) {
	var (
		announcer tracker.Announce
		port      uint16
		s         Stats
		id        int160.T
		infoid    int160.T
		remaining int64
	)

	// reading the stats resets the transfer counters, so it is its own region to
	// correlate with the announce that carries them.
	region := trace.StartRegion(ctx, "tracker.event.stats")
	err = l.Tune(
		TuneResetTrackingStats(&s),
		TuneReadPeerID(&id),
		TuneReadHashID(&infoid),
		TuneReadAnnounce(&announcer),
		TuneReadPort(&port),
		TuneReadBytesRemaining(&remaining),
	)
	region.End()
	if err != nil {
		return nil, err
	}

	req := tracker.NewAccounceRequest(
		id,
		port,
		infoid,
		tracker.AnnounceOptionKey,
		tracker.AnnounceOptionDownloaded(s.BytesValidated.Int64()),
		tracker.AnnounceOptionUploaded(s.BytesWrittenData.n),
		tracker.AnnounceOptionRemaining(remaining),
		langx.Compose(options...),
	)

	// the peer id and key are deliberately not logged, trackers correlate on them.
	trace.Logf(ctx, "tracker.request", "event=%s uploaded=%d downloaded=%d left=%d port=%d", req.Event, req.Uploaded, req.Downloaded, req.Left, req.Port)

	res, err := announcer.ForTracker(announceuri).Do(ctx, req)
	return &res, errorsx.Wrapf(err, "announce: %s", announceuri)
}

func TrackerAnnounceOnce(ctx context.Context, l Torrent, uri string, options ...tracker.AnnounceOption) (delay time.Duration, peers Peers, err error) {
	ctx, done := context.WithTimeout(ctx, 30*time.Second)
	defer done()

	announced, err := TrackerEvent(ctx, l, uri, options...)
	if rejected, ok := errors.AsType[tracker.FailureError](err); ok {
		return time.Duration(rejected.Interval) * time.Second, nil, err
	} else if err != nil {
		return delay, nil, err
	}

	delay = max(delay, time.Duration(announced.Interval)*time.Second)

	if len(announced.Peers) == 0 {
		return delay, nil, ErrNoPeers
	}

	return delay, peers.AppendFromTracker(announced.Peers), nil
}

func TrackerAnnounceUntil(ctx context.Context, t *torrent, donefn func() bool, options ...tracker.AnnounceOption) {
	var (
		maxdelay   = 1 * time.Hour
		forcecheck = time.Now().Add(maxdelay)
		trackers   = newTrackerseq(maxdelay, t.md.Trackers...)
	)

	trace.Logf(ctx, "tracker.announce.until", "infohash=%s trackers=%d", t.md.ID, len(t.md.Trackers))
	if len(t.md.Trackers) == 0 {
		log.Println(t.md.ID, "ignoring announce, trackers not available")
		return
	}

	// a task for the lifetime of the loop, it attributes the events between rounds (skips, sleeps,
	// completion) to a torrent. the ctx is replaced so everything below nests under it. it is only
	// recorded when the loop starts during a trace capture, otherwise the events still carry its id
	// but the task itself is absent from the trace, so the infohash is repeated on each round.
	ctx, loop := trace.NewTask(ctx, "torrent.announce.loop")
	defer loop.End()
	trace.Logf(ctx, "torrent.infohash", "%s", t.md.ID.String())
	trace.Logf(ctx, "torrent.trackers", "%d", len(t.md.Trackers))

	for {
		var (
			totalpeers       = 0
			failed     error = nil
		)

		if ts := time.Now(); !t.wantPeers() && ts.Before(forcecheck) {
			sleep := forcecheck.Sub(ts)
			trace.Logf(ctx, "announce.skipped", "infohash=%s peers not wanted, sleep=%s next force=%s", t.md.ID.String(), sleep, forcecheck.Format(time.RFC3339))

			if err := asyncx.BlockUntil(ctx, t.wantpeers, sleep); err != nil {
				trace.Logf(ctx, "announce.stop", "torrent closed: %v", err)
				return
			}

			continue
		} else {
			// the jitter keeps the forced checks of many torrents from lining up.
			forcecheck = ts.Add(maxdelay + backoffx.Random(max(maxdelay/10, 1)))
		}

		// trackers can be added to the torrent while announcing.
		trackers.Sync(t.md.Trackers)

		// a task per round nested under the loop, it measures the announces of a single round.
		rctx, task := trace.NewTask(ctx, "torrent.announce.round")
		trace.Logf(rctx, "torrent.infohash", "%s", t.md.ID.String())
		trace.Logf(rctx, "torrent.trackers", "%d", len(trackers.h))

		for res := range trackers.Peers(rctx, t, options...) {
			totalpeers += len(res.Peers)

			if res.Err == nil {
				failed = nil
				t.addPeers(res.Peers...)
				continue
			}

			failed = langx.FirstNonNil(failed, res.Err)
		}

		task.End()

		if errorsx.Is(failed, tracker.ErrMissingInfoHash) && len(trackers.h) == 1 {
			trace.Log(ctx, "announce.stop", "missing infohash with a single tracker")
			t.cln.config.errors().Println(errorsx.Wrap(failed, "hard stop due to no infohash and a single tacker"))
			t.cln.Stop(t.Metadata())
			return
		}

		if totalpeers == 0 && failed == nil {
			trace.Log(ctx, "announce.nopeers", "succeeded without peers")
		}

		// sleep until the first tracker is available again.
		delay := trackers.Wait(time.Now())
		trace.Logf(ctx, "announce.delay", "sleep=%s peers=%d outcome=%s", delay, totalpeers, traceTrackerOutcome(failed))
		region := trace.StartRegion(ctx, "announce.sleep")
		err := asyncx.BlockUntil(ctx, t.wantpeers, delay)
		region.End()

		if err != nil {
			trace.Logf(ctx, "announce.stop", "torrent closed: %v", err)
			return
		}

		if donefn() {
			trace.Log(ctx, "announce.done", "completion condition satisfied")
			return
		}
	}
}

// traceTrackerURI reduces a tracker url to scheme://host. private trackers embed passkeys
// in the path or query and a trace is an artifact that gets shared, so this is the only
// form of a tracker url that may be emitted into a trace.
func traceTrackerURI(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		// the parse error embeds the url.
		return "invalid"
	}

	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

// traceTrackerReason is the reason a tracker gave for refusing an announce, empty for every other failure.
// it is the tracker's own message, the rest of the errors embed the announce url and its passkey.
func traceTrackerReason(err error) string {
	if rejected, ok := errors.AsType[tracker.FailureError](err); ok {
		return rejected.Reason
	}

	return ""
}

// traceTrackerOutcome classifies the result of an announce without emitting the error text.
// announce errors embed the tracker url (TrackerEvent wraps them with it, net/http embeds the
// request url) and trackers can echo user specific details in their failure reasons.
func traceTrackerOutcome(err error) string {
	var (
		uerr *url.Error
		nerr net.Error
	)

	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrNoPeers):
		return "no peers"
	case errors.Is(err, tracker.ErrMissingInfoHash):
		return "missing infohash"
	case errors.Is(err, tracker.ErrBadScheme):
		return "unsupported scheme"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &uerr):
		return uerr.Err.Error()
	case errors.As(err, &nerr):
		return nerr.Error()
	default:
		return "rejected"
	}
}
