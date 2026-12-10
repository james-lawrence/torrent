package torrent

import (
	"testing"

	"github.com/stretchr/testify/require"

	pp "github.com/james-lawrence/torrent/btprotocol"
)

func TestWriterStateCancelOverlaps(t *testing.T) {
	t.Run("does nothing without outstanding requests", func(t *testing.T) {
		ws := newTestWriterState(t)

		ws.cancelOverlaps()

		require.Zero(t, ws.requestsLen())
		require.Zero(t, ws.buffer.Len())
	})

	t.Run("leaves requests whose chunk has not arrived", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs, err := ws.t.chunks.Pop(int(ws.t.chunks.cmaximum), ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.NotEmpty(t, reqs)

		ws.mutate(func(ws *writerstate) {
			for _, r := range reqs {
				ws.requests[r.Digest] = r
				ws.requested.AddInt(ws.t.chunks.requestCID(r))
			}
		})

		ws.cancelOverlaps()

		require.Equal(t, len(reqs), ws.requestsLen())
		require.EqualValues(t, len(reqs), ws.requested.GetCardinality())
		require.Zero(t, ws.buffer.Len(), "nothing was received, nothing should be cancelled")
	})

	t.Run("does nothing outside endgame", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs, err := ws.t.chunks.Pop(int(ws.t.chunks.cmaximum), ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.NotEmpty(t, reqs)

		ws.mutate(func(ws *writerstate) {
			for _, r := range reqs {
				ws.requests[r.Digest] = r
				ws.requested.AddInt(ws.t.chunks.requestCID(r))
			}
		})

		require.NoError(t, ws.t.chunks.Verify(reqs[0]))

		ws.idletimeout = ws.cfg.keepAliveTimeout
		ws.cancelOverlaps()

		require.Equal(t, len(reqs), ws.requestsLen())
		require.Zero(t, ws.buffer.Len(), "not in endgame, nothing should be cancelled")
	})

	t.Run("cancels a request whose chunk arrived from another connection", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.idletimeout = ws.cfg.endgameIdleTimeout
		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs, err := ws.t.chunks.Pop(int(ws.t.chunks.cmaximum), ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.Greater(t, len(reqs), 1, "need at least 2 requests to prove only the received chunk is cancelled")

		ws.mutate(func(ws *writerstate) {
			for _, r := range reqs {
				ws.requests[r.Digest] = r
				ws.requested.AddInt(ws.t.chunks.requestCID(r))
			}
		})

		// another connection delivers the first chunk.
		require.NoError(t, ws.t.chunks.Verify(reqs[0]))

		ws.cancelOverlaps()

		expected, err := pp.MakeCancelMessage(reqs[0].Index, reqs[0].Begin, reqs[0].Length).MarshalBinary()
		require.NoError(t, err)

		require.Equal(t, expected, ws.buffer.Bytes())
		require.Equal(t, len(reqs)-1, ws.requestsLen())
		require.NotContains(t, ws.requests, reqs[0].Digest)
		require.False(t, ws.requested.ContainsInt(ws.t.chunks.requestCID(reqs[0])))
		for _, r := range reqs[1:] {
			require.Contains(t, ws.requests, r.Digest)
			require.True(t, ws.requested.ContainsInt(ws.t.chunks.requestCID(r)))
		}
	})

	t.Run("cancels a request whose piece completed", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.idletimeout = ws.cfg.endgameIdleTimeout
		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs, err := ws.t.chunks.Pop(int(ws.t.chunks.cmaximum), ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.Greater(t, len(reqs), 1, "need at least 2 requests to prove only the completed piece is cancelled")

		ws.mutate(func(ws *writerstate) {
			for _, r := range reqs {
				ws.requests[r.Digest] = r
				ws.requested.AddInt(ws.t.chunks.requestCID(r))
			}
		})

		ws.t.chunks.Complete(uint64(reqs[0].Index))

		ws.cancelOverlaps()

		expected, err := pp.MakeCancelMessage(reqs[0].Index, reqs[0].Begin, reqs[0].Length).MarshalBinary()
		require.NoError(t, err)

		require.Equal(t, expected, ws.buffer.Bytes())
		require.NotContains(t, ws.requests, reqs[0].Digest)
		require.Equal(t, len(reqs)-1, ws.requestsLen())
	})

	t.Run("cancels every fulfilled request in one pass", func(t *testing.T) {
		ws := newTestWriterState(t)
		ws.idletimeout = ws.cfg.endgameIdleTimeout
		ws.t.chunks.fill(ws.t.chunks.missing, uint64(ws.t.chunks.cmaximum))

		reqs, err := ws.t.chunks.Pop(int(ws.t.chunks.cmaximum), ws.t.chunks.missing.Clone())
		require.NoError(t, err)
		require.NotEmpty(t, reqs)

		ws.mutate(func(ws *writerstate) {
			for _, r := range reqs {
				ws.requests[r.Digest] = r
				ws.requested.AddInt(ws.t.chunks.requestCID(r))
			}
		})

		for _, r := range reqs {
			require.NoError(t, ws.t.chunks.Verify(r))
		}

		ws.cancelOverlaps()

		single, err := pp.MakeCancelMessage(reqs[0].Index, reqs[0].Begin, reqs[0].Length).MarshalBinary()
		require.NoError(t, err)

		require.Zero(t, ws.requestsLen())
		require.True(t, ws.requested.IsEmpty())
		require.Equal(t, len(reqs)*len(single), ws.buffer.Len(), "one cancel per fulfilled request")
	})
}
