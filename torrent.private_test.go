package torrent

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/metainfo"
)

// TestTorrentPrivate covers when a torrent is treated as private (BEP 27). every peer discovery path
// besides the tracker is gated on it.
func TestTorrentPrivate(t *testing.T) {
	newtorrent := func(t *testing.T) *torrent {
		cl, err := NewClient(TestingConfig(t, t.TempDir()))
		require.NoError(t, err)
		t.Cleanup(func() { cl.Close() })

		ts, err := New(metainfo.Hash{})
		require.NoError(t, err)

		return newTorrent(cl, ts)
	}

	t.Run("without info is not private", func(t *testing.T) {
		require.False(t, newtorrent(t).private(), "magnets have no info yet, the flag is unknown")
	})

	t.Run("info without the flag is not private", func(t *testing.T) {
		tt := newtorrent(t)
		require.NoError(t, tt.setInfo(&metainfo.Info{
			Pieces:      make([]byte, metainfo.HashSize),
			Length:      8 * (1 << 10),
			PieceLength: 8 * (1 << 10),
		}))

		require.False(t, tt.private())
	})

	t.Run("info with the flag set to false is not private", func(t *testing.T) {
		tt := newtorrent(t)
		private := false
		require.NoError(t, tt.setInfo(&metainfo.Info{
			Pieces:      make([]byte, metainfo.HashSize),
			Length:      8 * (1 << 10),
			PieceLength: 8 * (1 << 10),
			Private:     &private,
		}))

		require.False(t, tt.private())
	})

	t.Run("info with the flag set to true is private", func(t *testing.T) {
		tt := newtorrent(t)
		private := true
		require.NoError(t, tt.setInfo(&metainfo.Info{
			Pieces:      make([]byte, metainfo.HashSize),
			Length:      8 * (1 << 10),
			PieceLength: 8 * (1 << 10),
			Private:     &private,
		}))

		require.True(t, tt.private())
	})
}
