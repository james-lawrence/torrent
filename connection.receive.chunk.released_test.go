package torrent

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pp "github.com/james-lawrence/torrent/btprotocol"
)

// TestReceiveChunkAfterRelease validates the paths that hand a requested chunk back to the pool while the
// peer we asked may still deliver it. the chunk is requested again, delivered by someone else, and then the
// original peer's copy arrives: wasted data. each subtest drives one release path through to the late delivery.
func TestReceiveChunkAfterRelease(t *testing.T) {
	t.Run("a request reaped after the grace period is wasted when the slow peer delivers anyway", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection

		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs, err := ws.t.chunks.Pop(1, ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.Len(t, reqs, 1)
		r := reqs[0]
		cidx := ws.t.chunks.requestCID(r)

		ws.mutate(func(ws *writerstate) {
			ws.requests[r.Digest] = r
			ws.requested.AddInt(cidx)
		})

		// the peer is slow, the grace period elapses and the request is reaped.
		ws.t.chunks.gracePeriod = -time.Second
		ws.mutate(func(ws *writerstate) { ws.reapExpiredRequestsLocked() })
		require.Zero(t, ws.requestsLen(), "the reaped request is no longer tracked by the connection")
		require.True(t, ws.t.chunks.missing.ContainsInt(cidx), "the reaped chunk is back in the pool")

		// another connection claims the chunk and delivers it.
		again, err := ws.t.chunks.Pop(1, ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.Len(t, again, 1)
		require.Equal(t, r.Digest, again[0].Digest, "the reaped chunk is the next one handed out")
		ws.t.chunks.unverified.AddInt(cidx)

		// the slow peer finally answers the original request.
		require.NoError(t, cn.receiveChunk(&pp.Message{Type: pp.Piece, Index: r.Index, Begin: r.Begin, Piece: make([]byte, r.Length)}, ws))

		require.EqualValues(t, 1, cn.stats.ChunksReadWasted.Int64(), "the late copy of a reaped request is wasted")
		require.Zero(t, cn.stats.ChunksReadUseful.Int64())
	})

	t.Run("requests released by a choke are wasted when the fast peer delivers them anyway", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection
		// with the fast extension a choke does not discard the peer's queued requests (BEP 6), it has to
		// reject each one it will not serve.
		cn.PeerExtensionBytes.SetBit(pp.ExtensionBitFast)

		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs, err := ws.t.chunks.Pop(1, ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.Len(t, reqs, 1)
		r := reqs[0]
		cidx := ws.t.chunks.requestCID(r)

		ws.mutate(func(ws *writerstate) {
			ws.requests[r.Digest] = r
			ws.requested.AddInt(cidx)
		})

		d := pp.NewDecoder(bytes.NewReader(pp.Message{Type: pp.Choke}.MustMarshalBinary()), cn.t.chunks.pool)
		msg, err := cn.ReadOne(t.Context(), d, ws)
		require.NoError(t, err)
		require.Equal(t, pp.Choke, msg.Type)

		require.Zero(t, ws.requestsLen(), "a choke releases every outstanding request, even for fast peers")
		require.True(t, ws.t.chunks.missing.ContainsInt(cidx), "the released chunk is back in the pool")

		// another connection claims the chunk and delivers it.
		again, err := ws.t.chunks.Pop(1, ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.Len(t, again, 1)
		require.Equal(t, r.Digest, again[0].Digest, "the released chunk is the next one handed out")
		ws.t.chunks.unverified.AddInt(cidx)

		// the choking peer still serves the request it was queued.
		require.NoError(t, cn.receiveChunk(&pp.Message{Type: pp.Piece, Index: r.Index, Begin: r.Begin, Piece: make([]byte, r.Length)}, ws))

		require.EqualValues(t, 1, cn.stats.ChunksReadWasted.Int64(), "the choking peer's copy of a released request is wasted")
		require.Zero(t, cn.stats.ChunksReadUseful.Int64())
	})
}
