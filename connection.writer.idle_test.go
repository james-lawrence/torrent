package torrent

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/atomicx"
)

// TestConnwriteridle covers when the writer decides a connection has been idle for too long and closes it.
func TestConnwriteridle(t *testing.T) {
	t.Run("closes the connection after being idle for more than the allowed keepalives", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.lastactive = time.Now().Add(-time.Duration(ws.idlekeepalives+1) * ws.cfg.keepAliveTimeout)

		require.Contains(t, fmt.Sprint(connwriteridle(ws)), "connection idle")
	})

	t.Run("keeps the connection while it has been idle for less than the allowed keepalives", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.lastactive = time.Now().Add(-time.Duration(ws.idlekeepalives-1) * ws.cfg.keepAliveTimeout)
		// a refresh that is due makes the writer skip idling, the test has no idler to wait on.
		ws.refreshrequestable.Store(new(time.Now().Add(-time.Second)))
		ws.keepaliverequired = atomicx.Pointer(time.Time{})

		require.NotContains(t, fmt.Sprint(connwriteridle(ws)), "connection idle")
	})

	t.Run("closes the connection immediately when both peers have everything", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.t.chunks.completed.AddRange(0, ws.t.chunks.pieces)
		ws.t.chunks.zero(ws.t.chunks.missing)
		ws.peerSentHaveAll.Store(true)

		require.False(t, ws.t.needData(), "sanity: we have everything")

		require.Contains(t, fmt.Sprint(connwriteridle(ws)), "both peers have everything")
	})

	t.Run("keeps the connection when the peer has everything but we do not", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.peerSentHaveAll.Store(true)
		ws.refreshrequestable.Store(new(time.Now().Add(-time.Second)))
		ws.keepaliverequired = atomicx.Pointer(time.Time{})

		require.True(t, ws.t.needData(), "sanity: pieces are missing")

		require.NotContains(t, fmt.Sprint(connwriteridle(ws)), "connection idle")
	})

	t.Run("keeps the connection when we have everything but the peer does not", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.t.chunks.completed.AddRange(0, ws.t.chunks.pieces)
		ws.t.chunks.zero(ws.t.chunks.missing)
		ws.refreshrequestable.Store(new(time.Now().Add(-time.Second)))
		ws.keepaliverequired = atomicx.Pointer(time.Time{})

		require.False(t, ws.t.needData(), "sanity: we have everything")

		require.NotContains(t, fmt.Sprint(connwriteridle(ws)), "connection idle")
	})
}

// TestConnwriteridleInterest covers interest in data counting as activity, the idle clock only runs while neither party wants anything.
func TestConnwriteridleInterest(t *testing.T) {
	t.Run("the peer being interested in us counts as activity", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.lastactive = time.Now().Add(-time.Duration(ws.idlekeepalives+1) * ws.cfg.keepAliveTimeout)
		ws.refreshrequestable.Store(new(time.Now().Add(-time.Second)))
		ws.keepaliverequired = atomicx.Pointer(time.Time{})
		ws.PeerInterested.Store(true)

		require.NotContains(t, fmt.Sprint(connwriteridle(ws)), "connection idle")
		require.WithinDuration(t, time.Now(), ws.lastactive, time.Second)
	})

	t.Run("us being interested in the peer counts as activity", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.lastactive = time.Now().Add(-time.Duration(ws.idlekeepalives+1) * ws.cfg.keepAliveTimeout)
		ws.refreshrequestable.Store(new(time.Now().Add(-time.Second)))
		ws.keepaliverequired = atomicx.Pointer(time.Time{})
		ws.Interested = true

		require.NotContains(t, fmt.Sprint(connwriteridle(ws)), "connection idle")
		require.WithinDuration(t, time.Now(), ws.lastactive, time.Second)
	})
}
