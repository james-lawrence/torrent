package torrent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConnectionPeerSentBitfield(t *testing.T) {
	t.Run("a bitfield with every piece is treated as have all", func(t *testing.T) {
		ws := newTestWriterState(t)
		require.EqualValues(t, 3, ws.t.chunks.pieces, "sanity: the torrent has three pieces")

		// padded to a whole byte, the trailing bits are not pieces.
		require.NoError(t, ws.peerSentBitfield([]bool{true, true, true, false, false, false, false, false}))

		require.True(t, ws.peerSentHaveAll.Load())
	})

	t.Run("a bitfield missing a piece is not have all", func(t *testing.T) {
		ws := newTestWriterState(t)

		require.NoError(t, ws.peerSentBitfield([]bool{true, false, true, false, false, false, false, false}))

		require.False(t, ws.peerSentHaveAll.Load())
	})

	t.Run("an empty bitfield is not have all", func(t *testing.T) {
		ws := newTestWriterState(t)

		require.NoError(t, ws.peerSentBitfield(make([]bool, 8)))

		require.False(t, ws.peerSentHaveAll.Load())
	})

	t.Run("a later bitfield replaces have all", func(t *testing.T) {
		ws := newTestWriterState(t)

		require.NoError(t, ws.peerSentBitfield([]bool{true, true, true, false, false, false, false, false}))
		require.NoError(t, ws.peerSentBitfield([]bool{true, false, false, false, false, false, false, false}))

		require.False(t, ws.peerSentHaveAll.Load())
	})
}
