package torrent

import (
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"

	pp "github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/internal/bitmapx"
)

// TestConnwriterRequestsGenrequests covers what the writer does once a connection has nothing left it may request.
func TestConnwriterRequestsGenrequests(t *testing.T) {
	t.Run("no work while other connections hold every chunk does not spin the writer", func(t *testing.T) {
		ws := newTestWriterState(t)

		// the initialization connwriterinit performs on a live writer, which newWriterState leaves out.
		ws.requestable = roaring.New()
		ws.lowrequestwatermark = max(1, int(ws.PeerMaxRequests.Load()/4))
		ws.chokeduntil = time.Now().Add(-time.Minute)
		ws.mutate(func(ws *writerstate) { ws.PeerChoked = false })

		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		ws.cmu().Lock()
		ws.claimed.AddRange(0, uint64(ws.t.chunks.cmaximum))
		ws.cmu().Unlock()
		ws.peerPiecesChanged()

		// another connection took every chunk, nothing is left for this one to pop.
		everything := roaring.New()
		everything.AddRange(0, uint64(ws.t.chunks.cmaximum))
		taken := ws.t.chunks.Write(wcoptPop(int(ws.t.chunks.cmaximum), wcoptPopRatio(1, everything)))
		require.Len(t, taken, int(ws.t.chunks.cmaximum))

		var requested []request
		mw := messageWriter(func(m pp.Message) error {
			if m.Type == pp.Request {
				requested = append(requested, newRequestFromMessage(&m))
			}
			return nil
		})

		gen := _connwriterRequests{writerstate: ws}
		gen.genrequests(gen.determineInterest(mw), mw)
		require.Empty(t, requested, "every chunk is outstanding elsewhere, there is nothing to request")

		// a refresh due right now makes connwriteridle skip idling, the writer loops without waiting for anything.
		require.True(t, ws.refreshrequestable.Load().After(time.Now()), "the retry for chunks held elsewhere must be in the future, otherwise the writer busy loops")
	})

	t.Run("a quarter of each batch comes from the connection's priority chunks", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.lowrequestwatermark = 8
		ws.requestable = roaring.New()
		ws.priority = roaring.BitmapOf(40, 41, 42, 43)

		var requested []int
		mw := messageWriter(func(m pp.Message) error {
			if m.Type == pp.Request {
				requested = append(requested, ws.t.chunks.requestCID(newRequestFromMessage(&m)))
			}
			return nil
		})

		gen := _connwriterRequests{writerstate: ws}
		gen.genrequests(bitmapx.Fill(uint64(ws.t.chunks.cmaximum)), mw)
		require.Equal(t, []int{40, 41, 0, 1, 2, 3, 4, 5}, requested, "two priority chunks, then the lowest of the rest")
	})

	t.Run("in endgame connections with different priorities request different chunks", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.t.chunks.completed.AddRange(0, ws.t.chunks.pieces)
		ws.lowrequestwatermark = 8
		ws.requestable = roaring.New()

		available := bitmapx.Fill(uint64(ws.t.chunks.cmaximum))

		first := newTestWriterState(t)
		first.t.chunks = ws.t.chunks
		first.lowrequestwatermark = 8
		first.requestable = roaring.New()

		ws.priority = roaring.BitmapOf(40, 41, 42, 43)
		first.priority = roaring.BitmapOf(50, 51, 52, 53)

		var mine, theirs []int
		mw := messageWriter(func(m pp.Message) error {
			if m.Type == pp.Request {
				mine = append(mine, ws.t.chunks.requestCID(newRequestFromMessage(&m)))
			}
			return nil
		})
		theirmw := messageWriter(func(m pp.Message) error {
			if m.Type == pp.Request {
				theirs = append(theirs, ws.t.chunks.requestCID(newRequestFromMessage(&m)))
			}
			return nil
		})

		_connwriterRequests{writerstate: ws}.genrequests(available, mw)
		_connwriterRequests{writerstate: first}.genrequests(available, theirmw)

		require.Len(t, mine, 8)
		require.Len(t, theirs, 8)
		require.Equal(t, []int{40, 41}, mine[:2])
		require.Equal(t, []int{50, 51}, theirs[:2], "the other connection starts on its own chunks even though mine are outstanding")
	})

	t.Run("a request is never made twice within a batch", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks = quickpopulate(newChunks(256, tinyTorrentInfo(), wcoptCond(ws.t.chunks.cond)))
		ws.t.chunks.completed.AddRange(0, ws.t.chunks.pieces)
		ws.lowrequestwatermark = 16
		ws.requestable = roaring.New()
		ws.priority = roaring.BitmapOf(0, 1, 2, 3)

		var requested []int
		mw := messageWriter(func(m pp.Message) error {
			if m.Type == pp.Request {
				requested = append(requested, ws.t.chunks.requestCID(newRequestFromMessage(&m)))
			}
			return nil
		})

		_connwriterRequests{writerstate: ws}.genrequests(bitmapx.Fill(uint64(ws.t.chunks.cmaximum)), mw)

		seen := roaring.New()
		for _, cidx := range requested {
			require.True(t, seen.CheckedAdd(uint32(cidx)), "chunk %d requested twice", cidx)
		}
		require.NotEmpty(t, requested)
	})
}
