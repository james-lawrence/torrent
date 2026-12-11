package torrent_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/james-lawrence/torrent"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/internal/testx"
	"github.com/james-lawrence/torrent/tracker"
	"github.com/stretchr/testify/require"
)

func TestTrackersAnnounceOnce(t *testing.T) {
	t.Run("announces to every tracker and returns the longest interval", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		var hits atomic.Int64
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d8:intervali1800e5:peers0:e"))
		}))
		defer slow.Close()

		fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d8:intervali900e5:peers0:e"))
		}))
		defer fast.Close()

		delay, err := torrent.TrackersAnnounceOnce(ctx, tracker.Announce{}, tracker.NewAccounceRequest(int160.Random(), 0, int160.Random()), slow.URL, fast.URL)
		require.NoError(t, err)
		require.Equal(t, 30*time.Minute, delay)
		require.EqualValues(t, 2, hits.Load())
	})

	t.Run("skips blank and duplicate trackers", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d8:intervali1800e5:peers0:e"))
		}))
		defer srv.Close()

		delay, err := torrent.TrackersAnnounceOnce(ctx, tracker.Announce{}, tracker.NewAccounceRequest(int160.Random(), 0, int160.Random()), "", srv.URL, srv.URL)
		require.NoError(t, err)
		require.Equal(t, 30*time.Minute, delay)
		require.EqualValues(t, 1, hits.Load())
	})

	t.Run("does nothing without trackers", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		delay, err := torrent.TrackersAnnounceOnce(ctx, tracker.Announce{}, tracker.NewAccounceRequest(int160.Random(), 0, int160.Random()))
		require.NoError(t, err)
		require.Zero(t, delay)
	})

	t.Run("a failing tracker does not stop the others", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		var hits atomic.Int64
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d14:failure reason6:deniede"))
		}))
		defer failing.Close()

		accepting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Write([]byte("d8:intervali1800e5:peers0:e"))
		}))
		defer accepting.Close()

		delay, err := torrent.TrackersAnnounceOnce(ctx, tracker.Announce{}, tracker.NewAccounceRequest(int160.Random(), 0, int160.Random()), failing.URL, accepting.URL)
		require.Error(t, err)
		require.ErrorAs(t, err, new(tracker.FailureError))
		require.Equal(t, 30*time.Minute, delay)
		require.EqualValues(t, 2, hits.Load())
	})

	t.Run("delay is zero when no tracker accepts the announce", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d14:failure reason6:deniede"))
		}))
		defer failing.Close()

		delay, err := torrent.TrackersAnnounceOnce(ctx, tracker.Announce{}, tracker.NewAccounceRequest(int160.Random(), 0, int160.Random()), failing.URL)
		require.Error(t, err)
		require.Zero(t, delay)
	})

	t.Run("failures do not echo the passkey of the tracker", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d14:failure reason6:deniede"))
		}))
		defer failing.Close()

		_, err := torrent.TrackersAnnounceOnce(ctx, tracker.Announce{}, tracker.NewAccounceRequest(int160.Random(), 0, int160.Random()), failing.URL+"/PASSKEY123/announce")
		require.Error(t, err)
		require.NotContains(t, err.Error(), "PASSKEY123")
	})
}
