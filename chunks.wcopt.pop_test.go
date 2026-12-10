package torrent

import (
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/bitmapx"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/internal/cryptox"
)

func TestWcoptPop(t *testing.T) {
	t.Run("selectors fill what the previous ones left, in order", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		priority := roaring.BitmapOf(10, 12)

		reqs := p.Write(wcoptPop(4,
			wcoptPopPriority(0.5, p.missing.Clone(), priority),
			wcoptPopRemainder(1, p.missing.Clone(), priority),
		))
		require.Len(t, reqs, 4)
		require.Equal(t, 10, p.requestCID(reqs[0]))
		require.Equal(t, 12, p.requestCID(reqs[1]))
		require.Equal(t, 0, p.requestCID(reqs[2]))
		require.Equal(t, 1, p.requestCID(reqs[3]))
	})

	t.Run("a selector with nothing to offer leaves the room to the next", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		reqs := p.Write(wcoptPop(4,
			wcoptPopPriority(0.5, p.missing.Clone(), roaring.New()),
			wcoptPopRemainder(1, p.missing.Clone(), roaring.New()),
		))
		require.Len(t, reqs, 4)
		require.Equal(t, 0, p.requestCID(reqs[0]))
	})

	t.Run("priority and remainder never select the same chunk near completion", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))
		p.completed.AddRange(0, p.pieces)
		priority := roaring.BitmapOf(0, 1, 2, 3, 4, 5, 6, 7)

		// repeat so the chunks are outstanding, which near completion are offered again.
		for range 3 {
			reqs := p.Write(wcoptPop(16,
				wcoptPopPriority(0.5, bitmapx.Fill(uint64(p.cmaximum)), priority),
				wcoptPopRemainder(1, bitmapx.Fill(uint64(p.cmaximum)), priority),
			))
			require.Len(t, reqs, 16)

			seen := roaring.New()
			for _, r := range reqs {
				require.True(t, seen.CheckedAdd(uint32(p.requestCID(r))), "chunk %d selected twice", p.requestCID(r))
			}
			require.EqualValues(t, 8, seen.AndCardinality(priority), "half of the selection comes from priority")
		}
	})

	t.Run("selects no more than requested", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		reqs := p.Write(wcoptPop(3,
			wcoptPopRatio(1, p.missing.Clone()),
			wcoptPopRatio(1, p.missing.Clone()),
		))
		require.Len(t, reqs, 3)
	})

	t.Run("advances the selection from missing to outstanding and stamps the reservation", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		reqs := p.Write(wcoptPop(2, wcoptPopRatio(1, p.missing.Clone())))
		require.Len(t, reqs, 2)
		for _, r := range reqs {
			cidx := p.requestCID(r)
			require.True(t, p.inflight.ContainsInt(cidx))
			require.False(t, p.missing.ContainsInt(cidx))
			require.False(t, r.Reserved.IsZero())
		}
	})

	t.Run("nothing requested selects nothing", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		require.Empty(t, p.Write(wcoptPop(0, wcoptPopRatio(1, p.missing.Clone()))))
		require.Empty(t, p.Write(wcoptPop(-1, wcoptPopRatio(1, p.missing.Clone()))))
		require.EqualValues(t, 64, p.missing.GetCardinality())
		require.True(t, p.inflight.IsEmpty())
	})
}

// BenchmarkWcoptPop compares the cost of a genrequests style pop in endgame. the single selector is what
// every connection did before the priority bitmap, the split is a priority selector followed by the rest,
// and the eager split combines the bitmaps up front instead of iterating them lazily.
//
// the bitmaps are either a single run, the best case for combining them, or fragmented like a torrent that
// is part way through downloading.
func BenchmarkWcoptPop(b *testing.B) {
	const max = 32

	// 4GiB of default sized chunks, roughly 260k chunks. everything is completed so the torrent is in endgame
	// and the request pool is missing + inflight, the largest it gets.
	p := quickpopulate(newChunks(defaultChunkSize, torrentInfoN(4*bytesx.GiB, bytesx.MiB)))
	p.completed.AddRange(0, p.pieces)
	require.True(b, p.Read(rcoptEndgame))

	full := bitmapx.Fill(uint64(p.cmaximum))
	src := cryptox.NewChaCha8(b.Name())

	shapes := []struct {
		name    string
		pending *roaring.Bitmap
		missing *roaring.Bitmap
	}{
		{name: "single run", pending: full, missing: full.Clone()},
		{
			name:    "fragmented",
			pending: bitmapx.RandomSubsetFromSource(full, uint64(p.cmaximum)*7/10, src),
			missing: bitmapx.RandomSubsetFromSource(full, uint64(p.cmaximum)*9/10, src),
		},
	}

	for _, s := range shapes {
		p.missing = s.missing
		pending := s.pending
		priority := bitmapx.RandomSubsetFromSource(pending, uint64(pending.GetCardinality())/8, src)

		b.Run(s.name+"/single selector", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				reqs := p.Write(wcoptPop(max, wcoptPopRatio(1, pending)))
				require.Len(b, reqs, max)
			}
		})

		b.Run(s.name+"/priority then the rest", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				reqs := p.Write(wcoptPop(max,
					wcoptPopPriority(0.25, pending, priority),
					wcoptPopRemainder(1, pending, priority),
				))
				require.Len(b, reqs, max)
			}
		})

		b.Run(s.name+"/priority then the rest, eager", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				reqs := p.Write(wcoptPop(max,
					wcoptPopRatio(0.25, roaring.And(pending, priority)),
					wcoptPopRatio(1, roaring.AndNot(pending, priority)),
				))
				require.Len(b, reqs, max)
			}
		})
	}
}
