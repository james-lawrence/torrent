package torrent

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/metainfo"
)

func TestReadable(t *testing.T) {
	// 3 pieces of 4 chunks, the last piece is short: 2 chunks. 10 chunks in total.
	info := func() *metainfo.Info {
		return &metainfo.Info{
			Length:      2560,
			PieceLength: 1024,
			Pieces:      make([]byte, 20*3),
		}
	}

	t.Run("nothing readable", func(t *testing.T) {
		c := newChunks(256, info())
		require.Equal(t, int64(10), c.cmaximum)
		require.Equal(t, uint64(0), c.Readable())
	})

	t.Run("completed pieces are counted by the chunks they hold", func(t *testing.T) {
		c := newChunks(256, info())
		c.completed.Add(0)
		require.Equal(t, uint64(4), c.Readable())
	})

	t.Run("unverified chunks are counted individually", func(t *testing.T) {
		c := newChunks(256, info())
		c.unverified.AddRange(0, 4)
		require.Equal(t, uint64(4), c.Readable())
	})

	t.Run("every piece completed equals the chunk maximum", func(t *testing.T) {
		c := newChunks(256, info())
		c.completed.AddMany([]uint32{0, 1, 2})
		require.Equal(t, uint64(c.cmaximum), c.Readable())
	})

	t.Run("completed and unverified pieces covering the torrent equal the chunk maximum", func(t *testing.T) {
		// a cache filled seed after a restart: some pieces are known good, the rest are present but not yet hashed.
		// the short final piece makes completed*chunks-per-piece overshoot the chunk maximum, which hid
		// the torrent as fully readable and had the seed advertise a bitfield of only the completed pieces.
		c := newChunks(256, info())
		c.unverified.AddRange(0, 4)
		c.completed.AddMany([]uint32{1, 2})
		require.Equal(t, uint64(c.cmaximum), c.Readable())
	})
}
