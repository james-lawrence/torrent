package torrent

import (
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/bitmapx"
)

func TestWcoptPopRemainder(t *testing.T) {
	t.Run("skips the chunks in priority", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		priority := roaring.BitmapOf(0, 2)

		reqs := p.Write(wcoptPop(4, wcoptPopRemainder(1, p.missing.Clone(), priority)))
		require.Len(t, reqs, 4)
		require.Equal(t, 1, p.requestCID(reqs[0]))
		require.Equal(t, 3, p.requestCID(reqs[1]))
		require.Equal(t, 4, p.requestCID(reqs[2]))
		require.Equal(t, 5, p.requestCID(reqs[3]))
	})

	t.Run("a nil or empty priority skips nothing", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		reqs := p.Write(wcoptPop(2, wcoptPopRemainder(1, p.missing.Clone(), nil)))
		require.Len(t, reqs, 2)
		require.Equal(t, 0, p.requestCID(reqs[0]))
		require.Equal(t, 1, p.requestCID(reqs[1]))

		reqs = p.Write(wcoptPop(2, wcoptPopRemainder(1, p.missing.Clone(), roaring.New())))
		require.Len(t, reqs, 2)
		require.Equal(t, 2, p.requestCID(reqs[0]))
		require.Equal(t, 3, p.requestCID(reqs[1]))
	})

	t.Run("selects at most the ratio of the requested total, rounded up", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		require.Len(t, p.Write(wcoptPop(8, wcoptPopRemainder(0.5, p.missing.Clone(), nil))), 4)
		require.Len(t, p.Write(wcoptPop(5, wcoptPopRemainder(0.5, p.missing.Clone(), nil))), 3)
	})

	t.Run("selects what is left when fewer chunks remain than requested", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		available := roaring.BitmapOf(3, 4, 9)

		reqs := p.Write(wcoptPop(8, wcoptPopRemainder(1, available, roaring.BitmapOf(4))))
		require.Len(t, reqs, 2)
		require.Equal(t, 3, p.requestCID(reqs[0]))
		require.Equal(t, 9, p.requestCID(reqs[1]))
	})

	t.Run("far from completion: skips chunks outstanding to another connection", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		p.inflight.AddInt(0)
		p.missing.Remove(0)

		reqs := p.Write(wcoptPop(2, wcoptPopRemainder(1, bitmapx.Fill(uint64(p.cmaximum)), nil)))
		require.Len(t, reqs, 2)
		require.Equal(t, 1, p.requestCID(reqs[0]))
		require.Equal(t, 2, p.requestCID(reqs[1]))
	})

	t.Run("near completion: offers chunks outstanding to another connection", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		p.inflight.AddInt(0)
		p.missing.Remove(0)
		p.completed.AddRange(0, p.pieces)

		reqs := p.Write(wcoptPop(2, wcoptPopRemainder(1, bitmapx.Fill(uint64(p.cmaximum)), nil)))
		require.Len(t, reqs, 2)
		require.Equal(t, 0, p.requestCID(reqs[0]))
		require.Equal(t, 1, p.requestCID(reqs[1]))
	})

	t.Run("an empty pool selects nothing", func(t *testing.T) {
		p := newChunks(256, tinyTorrentInfo())

		require.Empty(t, p.Write(wcoptPop(8, wcoptPopRemainder(1, bitmapx.Fill(uint64(p.cmaximum)), nil))))
	})
}
