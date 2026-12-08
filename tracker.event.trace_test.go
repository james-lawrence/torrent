package torrent

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime/trace"
	"sync/atomic"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/internal/testx"
	"github.com/james-lawrence/torrent/storage"
	"github.com/james-lawrence/torrent/tracker"
	"github.com/stretchr/testify/require"
)

func TestTraceTrackerURI(t *testing.T) {
	t.Run("strips passkey from the path", func(t *testing.T) {
		require.Equal(t, "https://tracker.example.com:8443", traceTrackerURI("https://tracker.example.com:8443/PASSKEY123/announce"))
	})

	t.Run("strips passkey from the query", func(t *testing.T) {
		require.Equal(t, "http://tracker.example.com", traceTrackerURI("http://tracker.example.com/announce?passkey=PASSKEY123&extra=1"))
	})

	t.Run("strips userinfo", func(t *testing.T) {
		require.Equal(t, "udp://tracker.example.com:6969", traceTrackerURI("udp://user:PASSKEY123@tracker.example.com:6969/announce"))
	})

	t.Run("does not echo an unparseable url", func(t *testing.T) {
		// the control character makes url.Parse fail, and its error embeds the input.
		require.Equal(t, "invalid", traceTrackerURI("http://tracker.example.com/PASSKEY123\x7f/announce"))
	})
}

func TestTraceTrackerReason(t *testing.T) {
	t.Run("is the reason the tracker gave without the announce url", func(t *testing.T) {
		err := errorsx.Wrapf(tracker.FailureError{Reason: "unregistered torrent"}, "announce: %s", "http://tracker.example.com/PASSKEY123/announce")
		require.Equal(t, "unregistered torrent", traceTrackerReason(err))
	})

	t.Run("is empty for every other failure", func(t *testing.T) {
		require.Empty(t, traceTrackerReason(nil))
		require.Empty(t, traceTrackerReason(context.DeadlineExceeded))
		require.Empty(t, traceTrackerReason(errorsx.Wrapf(errors.New("refused"), "announce: %s", "http://tracker.example.com/PASSKEY123/announce")))
	})
}

func TestTraceTrackerOutcome(t *testing.T) {
	t.Run("classifies results", func(t *testing.T) {
		require.Equal(t, "ok", traceTrackerOutcome(nil))
		require.Equal(t, "no peers", traceTrackerOutcome(ErrNoPeers))
		require.Equal(t, "missing infohash", traceTrackerOutcome(errorsx.Wrapf(tracker.ErrMissingInfoHash, "announce: %s", "http://tracker.example.com/PASSKEY123/announce")))
		require.Equal(t, "unsupported scheme", traceTrackerOutcome(tracker.ErrBadScheme))
		require.Equal(t, "deadline exceeded", traceTrackerOutcome(fmt.Errorf("announce: %w", context.DeadlineExceeded)))
		require.Equal(t, "canceled", traceTrackerOutcome(fmt.Errorf("announce: %w", context.Canceled)))
	})

	t.Run("drops the request url that net/http and TrackerEvent embed in errors", func(t *testing.T) {
		err := errorsx.Wrapf(&url.Error{
			Op:  "Get",
			URL: "http://tracker.example.com/PASSKEY123/announce?info_hash=abc",
			Err: errors.New("dial tcp 192.0.2.1:80: connect: connection refused"),
		}, "announce: %s", "http://tracker.example.com/PASSKEY123/announce")

		outcome := traceTrackerOutcome(err)
		require.Equal(t, "dial tcp 192.0.2.1:80: connect: connection refused", outcome)
		require.NotContains(t, outcome, "PASSKEY123")
	})

	t.Run("never emits tracker controlled text", func(t *testing.T) {
		outcome := traceTrackerOutcome(fmt.Errorf("tracker gave failure reason: %q", "invalid passkey PASSKEY123"))
		require.Equal(t, "rejected", outcome)
		require.NotContains(t, outcome, "PASSKEY123")
	})
}

// runtime/trace is process global, the capture is inspected for strings since event
// and task names live in the raw trace's string table.
func TestTrackerAnnounceUntil(t *testing.T) {
	ctx, done := testx.Context(t)
	defer done()

	var capture bytes.Buffer
	require.NoError(t, trace.Start(&capture))
	stopped := false
	defer func() {
		if !stopped {
			trace.Stop()
		}
	}()

	t.Run("returns immediately when the torrent has no trackers", func(t *testing.T) {
		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		var donecalls atomic.Int32
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			TrackerAnnounceUntil(ctx, tor, func() bool { donecalls.Add(1); return true })
		}()

		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Fatal("the loop did not return, it should have nothing to announce to")
		}

		require.Zero(t, donecalls.Load())
	})

	t.Run("hard stop on a missing infohash with a single tracker", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d14:failure reason19:InfoHash not found.e"))
		}))
		defer srv.Close()

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
			OptionTrackers(srv.URL+"/PASSKEY123/announce"),
		)
		require.NoError(t, err)

		// inserted into the client so the hard stop has a torrent to drop.
		tor, err := cl.torrents.Insert(md, cl.newTorrent, tuneMerge(md))
		require.NoError(t, err)

		var donecalls atomic.Int32
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			TrackerAnnounceUntil(ctx, tor, func() bool { donecalls.Add(1); return true }, tracker.AnnounceOptionEventStarted)
		}()

		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Fatal("the loop did not stop, it should hard stop when the only tracker reports a missing infohash")
		}

		require.EqualValues(t, 1, hits.Load())
		require.Zero(t, donecalls.Load(), "a hard stop must not wait for the completion condition")

		select {
		case <-tor.closed:
		default:
			t.Fatal("the hard stop should have stopped the torrent")
		}
	})

	t.Run("returns when the torrent closes while peers are not wanted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d8:completei0e10:incompletei0e8:intervali1800e5:peers0:e"))
		}))
		defer srv.Close()

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir, ClientConfigPeerLimits(0, 1)))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
			OptionTrackers(srv.URL+"/PASSKEY123/announce"),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		tor.peers.Add(Peer{AddrPort: netip.MustParseAddrPort("192.0.2.1:6881")})
		tor.peers.Add(Peer{AddrPort: netip.MustParseAddrPort("192.0.2.2:6881")})
		require.False(t, tor.wantPeers())

		finished := make(chan struct{})
		go func() {
			defer close(finished)
			TrackerAnnounceUntil(ctx, tor, func() bool { return true })
		}()

		time.Sleep(500 * time.Millisecond)
		require.NoError(t, tor.close())

		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("the loop kept sleeping after the torrent closed")
		}
	})

	t.Run("returns when the torrent closes while waiting for a tracker to be available", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d8:completei0e10:incompletei0e8:intervali1800e5:peers0:e"))
		}))
		defer srv.Close()

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
			OptionTrackers(srv.URL+"/PASSKEY123/announce"),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		finished := make(chan struct{})
		go func() {
			defer close(finished)
			TrackerAnnounceUntil(ctx, tor, func() bool { return false })
		}()

		// the tracker asked for 30 minutes, the loop is now waiting them out.
		require.Eventually(t, func() bool { return hits.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
		time.Sleep(100 * time.Millisecond)
		require.NoError(t, tor.close())

		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("the loop kept waiting after the torrent closed")
		}

		require.EqualValues(t, 1, hits.Load())
	})

	trace.Stop()
	stopped = true

	require.NotZero(t, capture.Len())
	for _, expected := range []string{
		"torrent.announce.loop",
		"torrent.announce.round",
		"torrent.infohash",
		"torrent.trackers",
		"torrent.announce.tracker",
		"tracker.event.stats",
		"tracker.request",
		"tracker.uri",
		"tracker.initiated",
		"tracker.result",
		"tracker.failed",
		"tracker.completed",
		"missing infohash",
		"announce.stop",
		"announce.nopeers",
	} {
		// not require.Contains, a failure would print the binary capture.
		require.True(t, bytes.Contains(capture.Bytes(), []byte(expected)), "missing from trace: %s", expected)
	}

	require.False(t, bytes.Contains(capture.Bytes(), []byte("PASSKEY123")), "a passkey reached the trace")
}

func TestTrackerseqPeers(t *testing.T) {
	ctx, done := testx.Context(t)
	defer done()

	var capture bytes.Buffer
	require.NoError(t, trace.Start(&capture))
	stopped := false
	defer func() {
		if !stopped {
			trace.Stop()
		}
	}()

	t.Run("a task per tracker records the outcome of each without leaking the url", func(t *testing.T) {
		healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d8:completei1e10:incompletei2e8:intervali1800e5:peers6:\x01\x02\x03\x04\x00\x05e"))
		}))
		defer healthy.Close()

		// an address that was free a moment ago, nothing is listening on it.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		refused := l.Addr().String()
		require.NoError(t, l.Close())

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		var results []trackerresponse
		for res := range newTrackerseq(
			time.Hour,
			healthy.URL+"/PASSKEY123/announce",
			"http://"+refused+"/PASSKEY123/announce",
		).Peers(ctx, tor) {
			results = append(results, res)
		}

		require.Len(t, results, 2)
		require.NoError(t, results[0].Err)
		require.Len(t, results[0].Peers, 1)
		// sanity check, the returned error is the leak vector the trace must not copy.
		require.ErrorContains(t, results[1].Err, "PASSKEY123")
	})

	t.Run("a failed announce is logged once without the passkey", func(t *testing.T) {
		refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d14:failure reason20:unregistered torrent12:min intervali600ee"))
		}))
		defer refusing.Close()

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		var logged bytes.Buffer
		cl.config.Error = log.New(&logged, "", 0)

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		ts := newTrackerseq(time.Hour, refusing.URL+"/PASSKEY123/announce")
		for range ts.Peers(ctx, tor) {
		}
		// the tracker is left alone for the 10 minutes it asked for, a second round must not log again.
		for range ts.Peers(ctx, tor) {
		}

		require.Equal(t, 1, bytes.Count(logged.Bytes(), []byte("announce failed")), logged.String())
		require.Contains(t, logged.String(), "tracker="+refusing.URL)
		require.Contains(t, logged.String(), `reason="unregistered torrent"`)
		require.Contains(t, logged.String(), "next=10m")
		require.NotContains(t, logged.String(), "PASSKEY123")
	})

	t.Run("only announces to trackers that are available", func(t *testing.T) {
		var ahits, bhits atomic.Int32
		a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ahits.Add(1)
			w.Write([]byte("d8:completei1e10:incompletei2e8:intervali1800e5:peers6:\x01\x02\x03\x04\x00\x05e"))
		}))
		defer a.Close()
		b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bhits.Add(1)
			w.Write([]byte("d8:completei1e10:incompletei2e8:intervali1800e5:peers6:\x01\x02\x03\x04\x00\x05e"))
		}))
		defer b.Close()

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		ts := newTrackerseq(time.Hour, a.URL+"/announce", b.URL+"/announce")
		for i := range ts.h {
			if ts.h[i].uri == b.URL+"/announce" {
				ts.h[i].next = time.Now().Add(time.Hour)
			}
		}
		heap.Init(&ts.h)

		var results []trackerresponse
		for res := range ts.Peers(ctx, tor) {
			results = append(results, res)
		}

		require.Len(t, results, 1, "b asked us to wait")
		require.EqualValues(t, 1, ahits.Load())
		require.Zero(t, bhits.Load())

		// a asked for 1800s, it is not available again.
		for range ts.Peers(ctx, tor) {
			t.Fatal("no tracker should be available")
		}
		require.EqualValues(t, 1, ahits.Load())
		require.Zero(t, bhits.Load())
	})

	t.Run("a tracker that succeeds without peers is left alone for its interval even when longer than the max delay", func(t *testing.T) {
		// an empty swarm is the normal state for a seeder, hammering the tracker gets clients rate limited or banned.
		// the max delay is only the fallback for trackers that do not say.
		const maxdelay = 300 * time.Millisecond

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d8:completei0e10:incompletei0e8:intervali1800e5:peers0:e"))
		}))
		defer srv.Close()

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		ts := newTrackerseq(maxdelay, srv.URL+"/announce")

		for res := range ts.Peers(ctx, tor) {
			require.NoError(t, res.Err, "no peers is not a failure")
		}
		require.EqualValues(t, 1, hits.Load())
		require.InDelta(t, float64(30*time.Minute), float64(ts.Wait(time.Now())), float64(time.Minute), "the tracker's 30 minute interval is enforced, not the shorter max delay")

		time.Sleep(maxdelay + 50*time.Millisecond)

		for range ts.Peers(ctx, tor) {
			t.Fatal("announced again before the tracker's interval passed")
		}
		require.EqualValues(t, 1, hits.Load())
	})

	t.Run("a tracker is left alone for the interval it asked for, or the max when it did not say", func(t *testing.T) {
		short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d8:completei1e10:incompletei2e8:intervali5e5:peers6:\x01\x02\x03\x04\x00\x05e"))
		}))
		defer short.Close()

		// an address that was free a moment ago, nothing is listening on it.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		refused := l.Addr().String()
		require.NoError(t, l.Close())

		dir := t.TempDir()
		mi := testutil.GreetingTestTorrent(dir)

		cl, err := NewClient(TestingConfig(t, dir))
		require.NoError(t, err)
		defer cl.Close()

		md, err := New(
			mi.HashInfoBytes(),
			OptionStorage(storage.NewFile(t.TempDir())),
			OptionChunk(2),
			OptionInfo(mi.InfoBytes),
		)
		require.NoError(t, err)
		tor := newTorrent(cl, md)

		ts := newTrackerseq(time.Hour, short.URL+"/announce", "http://"+refused+"/announce")
		start := time.Now()
		for range ts.Peers(ctx, tor) {
		}

		next := map[string]time.Time{}
		for _, e := range ts.h {
			next[e.uri] = e.next
		}

		require.WithinDuration(t, start.Add(5*time.Second), next[short.URL+"/announce"], 2*time.Second, "an interval below the max is honoured as is")
		require.WithinDuration(t, start.Add(time.Hour), next["http://"+refused+"/announce"], 2*time.Second, "a failure without an interval is left alone for the max")
	})

	t.Run("wait is the time until the earliest tracker is available", func(t *testing.T) {
		now := time.Now()

		require.Equal(t, time.Hour, newTrackerseq(time.Hour).Wait(now), "nothing to wait for, check again after the max delay")

		ts := newTrackerseq(time.Hour, "http://a.example.com/announce", "http://b.example.com/announce")
		require.Zero(t, ts.Wait(now), "new trackers are available immediately")

		for i := range ts.h {
			ts.h[i].next = now.Add(time.Duration(10+i) * time.Minute)
		}
		heap.Init(&ts.h)
		require.Equal(t, 10*time.Minute, ts.Wait(now))

		for i := range ts.h {
			ts.h[i].next = now.Add(48 * time.Hour)
		}
		heap.Init(&ts.h)
		require.Equal(t, 48*time.Hour, ts.Wait(now), "the tracker's schedule is not capped by the max delay")
	})

	t.Run("sync keeps schedules, adds new trackers as available and drops removed ones", func(t *testing.T) {
		now := time.Now()
		future := now.Add(time.Hour)

		ts := newTrackerseq(time.Hour, "http://a.example.com/announce", "http://b.example.com/announce")
		for i := range ts.h {
			ts.h[i].next = future
		}
		heap.Init(&ts.h)

		ts.Sync([]string{"http://b.example.com/announce", "http://c.example.com/announce", "http://c.example.com/announce"})

		next := map[string]time.Time{}
		for _, e := range ts.h {
			next[e.uri] = e.next
		}
		require.Len(t, next, 2)
		require.Len(t, ts.h, 2, "duplicates collapse")
		require.Equal(t, future, next["http://b.example.com/announce"])
		require.True(t, next["http://c.example.com/announce"].Before(now))
		require.Equal(t, "http://c.example.com/announce", ts.h[0].uri, "the available tracker is the root")
	})

	trace.Stop()
	stopped = true

	require.NotZero(t, capture.Len())
	for _, expected := range []string{
		"torrent.announce.tracker",
		"tracker.uri",
		"tracker.initiated",
		"tracker.result",
		"tracker.completed",
		"tracker.failed",
		"outcome=ok peers=1",
		"connection refused",
	} {
		// not require.Contains, a failure would print the binary capture.
		require.True(t, bytes.Contains(capture.Bytes(), []byte(expected)), "missing from trace: %s", expected)
	}

	require.False(t, bytes.Contains(capture.Bytes(), []byte("PASSKEY123")), "a passkey reached the trace")
}
