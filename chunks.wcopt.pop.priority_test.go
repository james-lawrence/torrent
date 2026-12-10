package torrent

import (
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/bitmapx"
)

func TestWcoptPopPriority(t *testing.T) {
	t.Run("selects only the chunks in priority, lowest first", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		priority := roaring.BitmapOf(40, 10, 12)

		reqs := p.Write(wcoptPop(8, wcoptPopPriority(1, p.missing.Clone(), priority)))
		require.Len(t, reqs, 3)
		require.Equal(t, 10, p.requestCID(reqs[0]))
		require.Equal(t, 12, p.requestCID(reqs[1]))
		require.Equal(t, 40, p.requestCID(reqs[2]))
	})

	t.Run("selects at most the ratio of the requested total, rounded up", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		priority := roaring.BitmapOf(10, 11, 12, 13, 14, 15)

		reqs := p.Write(wcoptPop(8, wcoptPopPriority(0.25, p.missing.Clone(), priority)))
		require.Len(t, reqs, 2)

		reqs = p.Write(wcoptPop(5, wcoptPopPriority(0.25, p.missing.Clone(), priority)))
		require.Len(t, reqs, 2, "a quarter of 5 rounds up to 2")
	})

	t.Run("skips priority chunks that are not in the available bitmap", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		priority := roaring.BitmapOf(5, 6, 7)
		available := roaring.BitmapOf(6, 20)

		reqs := p.Write(wcoptPop(8, wcoptPopPriority(1, available, priority)))
		require.Len(t, reqs, 1)
		require.Equal(t, 6, p.requestCID(reqs[0]))
	})

	t.Run("far from completion: skips priority chunks outstanding to another connection", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		p.inflight.AddInt(5)
		p.missing.Remove(5)
		priority := roaring.BitmapOf(5, 6)

		reqs := p.Write(wcoptPop(8, wcoptPopPriority(1, bitmapx.Fill(uint64(p.cmaximum)), priority)))
		require.Len(t, reqs, 1)
		require.Equal(t, 6, p.requestCID(reqs[0]))
	})

	t.Run("near completion: offers priority chunks outstanding to another connection", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		p.inflight.AddInt(5)
		p.missing.Remove(5)
		p.completed.AddRange(0, p.pieces)
		priority := roaring.BitmapOf(5, 6)

		reqs := p.Write(wcoptPop(8, wcoptPopPriority(1, bitmapx.Fill(uint64(p.cmaximum)), priority)))
		require.Len(t, reqs, 2)
		require.Equal(t, 5, p.requestCID(reqs[0]))
		require.Equal(t, 6, p.requestCID(reqs[1]))
	})

	t.Run("an empty or nil priority selects nothing", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		require.Empty(t, p.Write(wcoptPop(8, wcoptPopPriority(1, p.missing.Clone(), roaring.New()))))
		require.Empty(t, p.Write(wcoptPop(8, wcoptPopPriority(1, p.missing.Clone(), nil))))
	})

	t.Run("does not change the priority bitmap", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		priority := roaring.BitmapOf(10, 11)

		p.Write(wcoptPop(8, wcoptPopPriority(1, p.missing.Clone(), priority)))
		require.True(t, priority.Equals(roaring.BitmapOf(10, 11)))
	})
}
