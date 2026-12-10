package torrent

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestConnWriterClosedUpdate covers what the writer does when the torrent enters endgame.
func TestConnWriterClosedUpdate(t *testing.T) {
	t.Run("entering endgame chooses the priority again from the chunks that remain", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.remoteAddr = netip.MustParseAddrPort("10.0.0.1:6881")
		before := ws.priority

		// all but the last two pieces are done, what remains is a small part of the torrent.
		ws.t.chunks.completed.AddRange(0, ws.t.chunks.pieces-2)
		ws.t.chunks.missing.RemoveRange(0, uint64(ws.t.chunks.cmaximum)-8)
		require.True(t, ws.t.chunks.Read(rcoptEndgame))

		_connWriterClosed{writerstate: ws}.Update(t.Context(), nil)

		require.NotSame(t, before, ws.priority)
		require.EqualValues(t, 1, ws.priority.GetCardinality(), "an eighth of the 8 chunks that remain")
		require.True(t, ws.t.chunks.Read(rcoptRequestPool).Contains(ws.priority.Minimum()), "the priority is chosen from the chunks that can still be requested")
		require.Equal(t, ws.cfg.endgameIdleTimeout, ws.idletimeout)
	})

	t.Run("the priority is only chosen again once", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.t.chunks.completed.AddRange(0, ws.t.chunks.pieces)

		_connWriterClosed{writerstate: ws}.Update(t.Context(), nil)
		chosen := ws.priority

		_connWriterClosed{writerstate: ws}.Update(t.Context(), nil)
		require.Same(t, chosen, ws.priority)
	})

	t.Run("outside endgame the priority and the idle timeout are unchanged", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		before, idle := ws.priority, ws.idletimeout
		require.False(t, ws.t.chunks.Read(rcoptEndgame))

		_connWriterClosed{writerstate: ws}.Update(t.Context(), nil)

		require.Same(t, before, ws.priority)
		require.Equal(t, idle, ws.idletimeout)
	})

	t.Run("connections to different peers choose different priorities", func(t *testing.T) {
		first := newTestWriterState(t)
		second := newTestWriterState(t)
		chunks := quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(first.t.chunks.cond)))
		chunks.completed.AddRange(0, chunks.pieces)
		first.t.chunks, second.t.chunks = chunks, chunks
		first.remoteAddr = netip.MustParseAddrPort("10.0.0.1:6881")
		second.remoteAddr = netip.MustParseAddrPort("10.0.0.2:6881")

		_connWriterClosed{writerstate: first}.Update(t.Context(), nil)
		_connWriterClosed{writerstate: second}.Update(t.Context(), nil)

		require.False(t, first.priority.Equals(second.priority))
	})

	t.Run("a connection chooses the same priority for the same peer", func(t *testing.T) {
		first := newTestWriterState(t)
		second := newTestWriterState(t)
		chunks := quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(first.t.chunks.cond)))
		chunks.completed.AddRange(0, chunks.pieces)
		first.t.chunks, second.t.chunks = chunks, chunks
		first.remoteAddr = netip.MustParseAddrPort("10.0.0.1:6881")
		second.remoteAddr = netip.MustParseAddrPort("10.0.0.1:6881")

		_connWriterClosed{writerstate: first}.Update(t.Context(), nil)
		_connWriterClosed{writerstate: second}.Update(t.Context(), nil)

		require.True(t, first.priority.Equals(second.priority))
	})
}
