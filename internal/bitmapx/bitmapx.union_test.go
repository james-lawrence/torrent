package bitmapx_test

import (
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/bitmapx"
	"github.com/james-lawrence/torrent/internal/cryptox"
)

func TestUnion(t *testing.T) {
	t.Run("yields the values in any bitmap once, in order", func(t *testing.T) {
		it := bitmapx.Union{roaring.BitmapOf(1, 3, 5, 100000), roaring.BitmapOf(2, 3, 6, 100000), roaring.BitmapOf(3, 7)}.Iterator()

		var got []uint32
		for it.HasNext() {
			got = append(got, it.Next())
		}
		require.Equal(t, []uint32{1, 2, 3, 5, 6, 7, 100000}, got)
	})

	t.Run("no bitmaps yield nothing", func(t *testing.T) {
		require.False(t, bitmapx.Union{}.Iterator().HasNext())
	})

	t.Run("nil bitmaps are empty", func(t *testing.T) {
		it := bitmapx.Union{nil, roaring.BitmapOf(4), nil}.Iterator()
		require.True(t, it.HasNext())
		require.Equal(t, uint32(4), it.Next())
		require.False(t, it.HasNext())
	})

	t.Run("peek next does not advance", func(t *testing.T) {
		it := bitmapx.Union{roaring.BitmapOf(5), roaring.BitmapOf(2)}.Iterator()
		require.Equal(t, uint32(2), it.PeekNext())
		require.Equal(t, uint32(2), it.PeekNext())
		require.Equal(t, uint32(2), it.Next())
		require.Equal(t, uint32(5), it.PeekNext())
	})

	t.Run("advance if needed skips the values below the minimum", func(t *testing.T) {
		it := bitmapx.Union{roaring.BitmapOf(1, 4, 9), roaring.BitmapOf(2, 5, 8)}.Iterator()
		it.AdvanceIfNeeded(5)
		require.Equal(t, uint32(5), it.Next())
		require.Equal(t, uint32(8), it.Next())
		require.Equal(t, uint32(9), it.Next())
		require.False(t, it.HasNext())
	})

	t.Run("is usable as a source of an intersection", func(t *testing.T) {
		a := roaring.BitmapOf(1, 2, 3, 4, 5, 6)
		pool := bitmapx.Union{roaring.BitmapOf(2, 3), roaring.BitmapOf(3, 5, 7)}

		it := bitmapx.Intersect(a, pool)

		var got []uint32
		for it.HasNext() {
			got = append(got, it.Next())
		}
		require.Equal(t, []uint32{2, 3, 5}, got)
	})

	t.Run("matches the eager union on random bitmaps", func(t *testing.T) {
		const max = 300000
		src := cryptox.NewChaCha8(t.Name())
		a := bitmapx.RandomSubsetFromSource(bitmapx.Fill(max), 90000, src)
		b := bitmapx.RandomSubsetFromSource(bitmapx.Fill(max), 120000, src)
		c := bitmapx.RandomSubsetFromSource(bitmapx.Fill(max), 5000, src)

		actual := roaring.New()
		it := bitmapx.Union{a, b, c}.Iterator()
		for it.HasNext() {
			actual.Add(it.Next())
		}

		require.True(t, roaring.FastOr(a, b, c).Equals(actual))
	})
}
