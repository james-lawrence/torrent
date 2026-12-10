package bitmapx_test

import (
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/bitmapx"
	"github.com/james-lawrence/torrent/internal/cryptox"
)

func TestIntersect(t *testing.T) {
	t.Run("yields the values in every bitmap in order", func(t *testing.T) {
		a := roaring.BitmapOf(1, 3, 5, 7, 9, 100000)
		b := roaring.BitmapOf(3, 4, 5, 9, 100000, 200000)
		c := roaring.BitmapOf(0, 3, 9, 100000)

		it := bitmapx.Intersect(a, b, c)

		var got []uint32
		for it.HasNext() {
			got = append(got, it.Next())
		}
		require.Equal(t, []uint32{3, 9, 100000}, got)
	})

	t.Run("a single bitmap yields all of its values", func(t *testing.T) {
		a := roaring.BitmapOf(2, 4, 6)

		it := bitmapx.Intersect(a)

		var got []uint32
		for it.HasNext() {
			got = append(got, it.Next())
		}
		require.Equal(t, []uint32{2, 4, 6}, got)
	})

	t.Run("disjoint bitmaps yield nothing", func(t *testing.T) {
		it := bitmapx.Intersect(roaring.BitmapOf(1, 2, 3), roaring.BitmapOf(4, 5, 6))
		require.False(t, it.HasNext())
	})

	t.Run("an empty or nil bitmap yields nothing", func(t *testing.T) {
		require.False(t, bitmapx.Intersect(roaring.BitmapOf(1, 2, 3), roaring.New()).HasNext())
		require.False(t, bitmapx.Intersect(roaring.BitmapOf(1, 2, 3), nil).HasNext())
	})

	t.Run("no bitmaps yield nothing", func(t *testing.T) {
		require.False(t, bitmapx.Intersect().HasNext())
	})

	t.Run("next without has next still advances", func(t *testing.T) {
		it := bitmapx.Intersect(roaring.BitmapOf(1, 2, 3), roaring.BitmapOf(2, 3, 4))
		require.Equal(t, uint32(2), it.Next())
		require.Equal(t, uint32(3), it.Next())
		require.False(t, it.HasNext())
	})

	t.Run("excluding skips the values of the excluded bitmap", func(t *testing.T) {
		a := roaring.BitmapOf(1, 2, 3, 4, 5, 6)
		b := roaring.BitmapOf(2, 3, 4, 5, 6, 7)
		exclude := roaring.BitmapOf(3, 5, 9)

		it := bitmapx.Intersect(a, b).Excluding(exclude)

		var got []uint32
		for it.HasNext() {
			got = append(got, it.Next())
		}
		require.Equal(t, []uint32{2, 4, 6}, got)
	})

	t.Run("excluding nothing changes nothing", func(t *testing.T) {
		it := bitmapx.Intersect(roaring.BitmapOf(1, 2)).Excluding(nil)
		require.True(t, it.HasNext())
		require.Equal(t, uint32(1), it.Next())
	})

	t.Run("matches the eager intersection on random bitmaps", func(t *testing.T) {
		const max = 300000
		src := cryptox.NewChaCha8(t.Name())
		a := bitmapx.RandomSubsetFromSource(bitmapx.Fill(max), 90000, src)
		b := bitmapx.RandomSubsetFromSource(bitmapx.Fill(max), 120000, src)
		c := bitmapx.RandomSubsetFromSource(bitmapx.Fill(max), 5000, src)
		exclude := bitmapx.RandomSubsetFromSource(bitmapx.Fill(max), 40000, src)

		expected := roaring.And(roaring.And(a, b), c)
		expected.AndNot(exclude)

		actual := roaring.New()
		it := bitmapx.Intersect(a, b, c).Excluding(exclude)
		for it.HasNext() {
			actual.Add(it.Next())
		}

		require.True(t, expected.Equals(actual))
	})
}
