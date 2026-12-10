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

		reqs := ws.t.chunks.Write(wcoptPop(1, wcoptPopRatio(1, ws.t.chunks.missing.Clone())))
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
		again := ws.t.chunks.Write(wcoptPop(1, wcoptPopRatio(1, ws.t.chunks.missing.Clone())))
		require.Len(t, again, 1)
		require.Equal(t, r.Digest, again[0].Digest, "the reaped chunk is the next one handed out")
		ws.t.chunks.unverified.AddInt(cidx)

		// the slow peer finally answers the original request.
		require.NoError(t, cn.receiveChunk(&pp.Message{Type: pp.Piece, Index: r.Index, Begin: r.Begin, Piece: make([]byte, r.Length)}, ws))

		require.EqualValues(t, 1, cn.stats.ChunksReadWasted.Int64(), "the late copy of a reaped request is wasted")
		require.Zero(t, cn.stats.ChunksReadUseful.Int64())
	})

	t.Run("a choke keeps the requests of a fast peer, which serves or rejects each", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection
		// with the fast extension a choke does not discard the peer's queued requests (BEP 6), it has to
		// serve or reject each one.
		cn.PeerExtensionBytes.SetBit(pp.ExtensionBitFast)

		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs := ws.t.chunks.Write(wcoptPop(2, wcoptPopRatio(1, ws.t.chunks.missing.Clone())))
		require.Len(t, reqs, 2)
		served, rejected := reqs[0], reqs[1]

		ws.mutate(func(ws *writerstate) {
			for _, r := range reqs {
				ws.requests[r.Digest] = r
				ws.requested.AddInt(ws.t.chunks.requestCID(r))
			}
		})

		d := pp.NewDecoder(bytes.NewReader(pp.Message{Type: pp.Choke}.MustMarshalBinary()), cn.t.chunks.pool)
		msg, err := cn.ReadOne(t.Context(), d, ws)
		require.NoError(t, err)
		require.Equal(t, pp.Choke, msg.Type)

		require.Equal(t, 2, ws.requestsLen(), "the requests stay outstanding, the peer answers each of them")
		require.True(t, ws.t.chunks.inflight.ContainsInt(ws.t.chunks.requestCID(served)), "the chunks stay with this connection, nobody else requests them")
		require.False(t, ws.t.chunks.missing.ContainsInt(ws.t.chunks.requestCID(served)))

		// the peer serves one request, the delivery is useful because nobody else has it.
		require.NoError(t, cn.receiveChunk(&pp.Message{Type: pp.Piece, Index: served.Index, Begin: served.Begin, Piece: make([]byte, served.Length)}, ws))
		require.EqualValues(t, 1, cn.stats.ChunksReadUseful.Int64())
		require.Zero(t, cn.stats.ChunksReadWasted.Int64())

		// and rejects the other, which hands the chunk back to the pool.
		d = pp.NewDecoder(bytes.NewReader(pp.Message{Type: pp.Reject, Index: rejected.Index, Begin: rejected.Begin, Length: rejected.Length}.MustMarshalBinary()), cn.t.chunks.pool)
		_, err = cn.ReadOne(t.Context(), d, ws)
		require.NoError(t, err)
		require.Zero(t, ws.requestsLen())
		require.True(t, ws.t.chunks.missing.ContainsInt(ws.t.chunks.requestCID(rejected)))
	})

	t.Run("requests released by a choke are wasted when a peer without the fast extension delivers them anyway", func(t *testing.T) {
		ws := newTestWriterState(t)
		cn := ws.connection

		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs := ws.t.chunks.Write(wcoptPop(1, wcoptPopRatio(1, ws.t.chunks.missing.Clone())))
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

		require.Zero(t, ws.requestsLen(), "a choke discards the requests of a peer without the fast extension")
		require.True(t, ws.t.chunks.missing.ContainsInt(cidx), "the released chunk is back in the pool")

		// another connection claims the chunk and delivers it.
		again := ws.t.chunks.Write(wcoptPop(1, wcoptPopRatio(1, ws.t.chunks.missing.Clone())))
		require.Len(t, again, 1)
		require.Equal(t, r.Digest, again[0].Digest, "the released chunk is the next one handed out")
		ws.t.chunks.unverified.AddInt(cidx)

		// the choking peer still serves the request it was queued.
		require.NoError(t, cn.receiveChunk(&pp.Message{Type: pp.Piece, Index: r.Index, Begin: r.Begin, Piece: make([]byte, r.Length)}, ws))

		require.EqualValues(t, 1, cn.stats.ChunksReadWasted.Int64(), "the choking peer's copy of a released request is wasted")
		require.Zero(t, cn.stats.ChunksReadUseful.Int64())
	})
}
