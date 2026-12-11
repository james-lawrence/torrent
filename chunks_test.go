package torrent

import (
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/bitmapx"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/internal/cryptox"
	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/james-lawrence/torrent/torrenttest"
)

// returns a 16KiB torrent with 1 KiB pieces.
func tinyTorrentInfo() *metainfo.Info {
	return torrentInfoN(16*bytesx.KiB, bytesx.KiB)
}

func torrentInfoN(n int64, pn int64) *metainfo.Info {
	b := []byte(nil)
	if pn > 0 {
		b = make([]byte, 20*(n/pn))
	}
	return &metainfo.Info{
		Length:      n,
		PieceLength: pn,
		Pieces:      b,
	}
}

func fromFile(path string) (info metainfo.Info, err error) {
	var (
		mi *metainfo.MetaInfo
	)

	if mi, err = metainfo.LoadFromFile(path); err != nil {
		return info, err
	}

	if info, err = mi.UnmarshalInfo(); err != nil {
		return info, err
	}

	return info, nil
}

func quickpopulate(p *chunks) *chunks {
	p.fill(p.missing, uint64(p.cmaximum))
	return p
}

func smallpopulate(p *chunks) *chunks {
	p.missing.AddRange(0, 10)
	return p
}

func BenchmarkChunksPop(b *testing.B) {
	info, err := fromFile("testdata/bootstrap.dat.torrent")
	require.NoError(b, err)
	p := quickpopulate(newChunks(defaultChunkSize, &info))

	n := p.Read(rcoptCardinality(p.missing))
	available := bitmapx.Fill(n)

	for i := 0; i < b.N && i < n; i++ {
		reqs := p.Write(wcoptPop(1, wcoptPopRatio(1, available)))
		require.NotEmpty(b, reqs)
	}
}

func TestNumChunks(t *testing.T) {
	// common denominators
	// 32 KiB, 8 KiB, 1 KiB
	assert.Equal(t, int64(32), numChunks(32*(1<<10), 8*1<<10, 1<<10))
	// 32 KiB, 8 KiB, 2 KiB
	assert.Equal(t, int64(16), numChunks(32*(1<<10), 8*1<<10, 2*1<<10))
	// 32 KiB, 8 KiB, 4 KiB
	assert.Equal(t, int64(8), numChunks(32*(1<<10), 8*1<<10, 4*1<<10))
	// 32 KiB, 8 KiB, 8 KiB
	assert.Equal(t, int64(4), numChunks(32*1<<10, 8*1<<10, 8*1<<10))
	// 32 KiB, 8 KiB, 16 KiB, when chunksize > piece size we get 1 chunk per piece
	assert.Equal(t, int64(4), numChunks(32*1<<10, 8*1<<10, 16*1<<10))

	// no common denominators
	// 32 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(12), numChunks(32*1<<10, 8*1<<10, 3*1<<10))
	// 33 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(13), numChunks(33*1<<10, 8*1<<10, 3*1<<10))
	// 34 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(13), numChunks(34*1<<10, 8*1<<10, 3*1<<10))
	// 35 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(13), numChunks(35*1<<10, 8*1<<10, 3*1<<10))
	// 36 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(14), numChunks(36*1<<10, 8*1<<10, 3*1<<10))
	// 37 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(14), numChunks(37*1<<10, 8*1<<10, 3*1<<10))
	// 38 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(14), numChunks(38*1<<10, 8*1<<10, 3*1<<10))
	// 39 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(15), numChunks(39*1<<10, 8*1<<10, 3*1<<10))
	// 40 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(15), numChunks(40*1<<10, 8*1<<10, 3*1<<10))
	// 41 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(16), numChunks(41*1<<10, 8*1<<10, 3*1<<10))
	// 42 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(16), numChunks(42*1<<10, 8*1<<10, 3*1<<10))
	// 43 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(16), numChunks(43*1<<10, 8*1<<10, 3*1<<10))
	// 44 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(17), numChunks(44*1<<10, 8*1<<10, 3*1<<10))
	// 45 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(17), numChunks(45*1<<10, 8*1<<10, 3*1<<10))
	// 46 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(17), numChunks(46*1<<10, 8*1<<10, 3*1<<10))
	// 47 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(18), numChunks(47*1<<10, 8*1<<10, 3*1<<10))
	// 48 KiB, 8 KiB, 3 KiB
	assert.Equal(t, int64(18), numChunks(48*1<<10, 8*1<<10, 3*1<<10))
	// real world example 1.
	assert.Equal(t, int64(134509), numChunks(2203780254, 262144, 16384))
	// real world example 2.
	assert.Equal(t, int64(1), numChunks(1024, 1048576, 16384))
}

func TestChunkOffset(t *testing.T) {
	// common denominators
	// 32 KiB, 8 KiB, 1 KiB
	assert.Equal(t, int64(0*1<<10), chunkOffset(0, 8*1<<10, 1<<10))
	assert.Equal(t, int64(1*1<<10), chunkOffset(1, 8*1<<10, 1<<10))
	assert.Equal(t, int64(2*1<<10), chunkOffset(2, 8*1<<10, 1<<10))
	assert.Equal(t, int64(3*1<<10), chunkOffset(3, 8*1<<10, 1<<10))
	assert.Equal(t, int64(4*1<<10), chunkOffset(4, 8*1<<10, 1<<10))
	assert.Equal(t, int64(5*1<<10), chunkOffset(5, 8*1<<10, 1<<10))
	assert.Equal(t, int64(6*1<<10), chunkOffset(6, 8*1<<10, 1<<10))
	assert.Equal(t, int64(7*1<<10), chunkOffset(7, 8*1<<10, 1<<10))
	assert.Equal(t, int64(0*1<<10), chunkOffset(0, 8*1<<10, 1<<10))
	assert.Equal(t, int64(1*1<<10), chunkOffset(1, 8*1<<10, 1<<10))
	assert.Equal(t, int64(2*1<<10), chunkOffset(2, 8*1<<10, 1<<10))
	assert.Equal(t, int64(3*1<<10), chunkOffset(3, 8*1<<10, 1<<10))
	assert.Equal(t, int64(4*1<<10), chunkOffset(4, 8*1<<10, 1<<10))
	assert.Equal(t, int64(5*1<<10), chunkOffset(5, 8*1<<10, 1<<10))
	assert.Equal(t, int64(6*1<<10), chunkOffset(6, 8*1<<10, 1<<10))
	assert.Equal(t, int64(7*1<<10), chunkOffset(7, 8*1<<10, 1<<10))
	assert.Equal(t, int64(0*1<<10), chunkOffset(0, 8*1<<10, 1<<10))
	assert.Equal(t, int64(7*1<<10), chunkOffset(7, 8*1<<10, 1<<10))
	// ensure it would capture all of bytes.
	assert.Equal(t, int64(8*1<<10), chunkOffset(7, 8*1<<10, 1<<10)+1<<10)
}

func TestChunkLength(t *testing.T) {
	// clength < plength - Length 13, PLength 5, CLength 2
	// (total, cidx, plength, clength int64, maximum bool)
	assert.Equal(t, int64(2), chunkLength(13, 0, 5, 2, false))
	assert.Equal(t, int64(2), chunkLength(13, 1, 5, 2, false))
	assert.Equal(t, int64(1), chunkLength(13, 2, 5, 2, false))
	assert.Equal(t, int64(2), chunkLength(13, 3, 5, 2, false))
	assert.Equal(t, int64(2), chunkLength(13, 4, 5, 2, false))
	assert.Equal(t, int64(1), chunkLength(13, 5, 5, 2, false))
	assert.Equal(t, int64(2), chunkLength(13, 6, 5, 2, false))
	assert.Equal(t, int64(1), chunkLength(13, 7, 5, 2, true))

	// clength < plength - Length 13, PLength 5, CLength 3
	assert.Equal(t, int64(3), chunkLength(13, 0, 5, 3, false))
	assert.Equal(t, int64(2), chunkLength(13, 1, 5, 3, false))
	assert.Equal(t, int64(3), chunkLength(13, 2, 5, 3, false))
	assert.Equal(t, int64(2), chunkLength(13, 3, 5, 3, false))
	assert.Equal(t, int64(3), chunkLength(13, 4, 5, 3, true))

	// clength == plength - Length 13, PLength 5, CLength 5
	assert.Equal(t, int64(5), chunkLength(13, 0, 5, 5, false))
	assert.Equal(t, int64(5), chunkLength(13, 1, 5, 5, false))
	assert.Equal(t, int64(3), chunkLength(13, 2, 5, 5, true))

	// clength > plength - Length 13, PLength 5, CLength 5
	assert.Equal(t, int64(5), chunkLength(13, 0, 5, 6, false))
	assert.Equal(t, int64(5), chunkLength(13, 1, 5, 6, false))
	assert.Equal(t, int64(3), chunkLength(13, 2, 5, 6, true))

	// clength > plength - Length 13, PLength 5, CLength 5
	assert.Equal(t, int64(5), chunkLength(13, 0, 5, 10, false))
	assert.Equal(t, int64(5), chunkLength(13, 1, 5, 10, false))
	assert.Equal(t, int64(3), chunkLength(13, 2, 5, 10, true))

	assert.Equal(t, int64(16384), chunkLength(687865856, 31, 524288, 16384, false))
	assert.Equal(t, int64(16384), chunkLength(687865856, 41983, 524288, 16384, true))
	assert.Equal(t, int64(1182), chunkLength(2203780254, 134508, 262144, 16384, true))

	// cid(134508) cmax(134509) - total(2203780254) plength(262144) clength(16384)
	assert.Equal(t, int64(1182), chunkLength(2203780254, 134508, 262144, 16384, true))
}

func TestChunkFill(t *testing.T) {
	c := newChunks(256, tinyTorrentInfo())
	filled := c.fill(roaring.NewBitmap(), uint64(c.cmaximum))
	require.Equal(t, uint64(c.cmaximum), filled.GetCardinality())
	require.Equal(t, uint64(c.cmaximum)-1, uint64(filled.Maximum()))
}

func TestChunksRequests(t *testing.T) {
	greetingTempDir := t.TempDir()
	mi := testutil.GreetingTestTorrent(greetingTempDir)

	info, err := mi.UnmarshalInfo()
	require.NoError(t, err)
	test := func(expected, r request, err error) {
		expected.Digest = r.Digest
		expected.Reserved = r.Reserved
		assert.NoError(t, err)
		assert.Equal(t, expected, r)
	}

	c := quickpopulate(newChunks(2, &info))
	r, err := c.request(0)
	test(request{Index: 0, chunkSpec: chunkSpec{Begin: 0, Length: 2}}, r, err)
	r, err = c.request(1)
	test(request{Index: 0, chunkSpec: chunkSpec{Begin: 2, Length: 2}}, r, err)
	r, err = c.request(2)
	test(request{Index: 0, chunkSpec: chunkSpec{Begin: 4, Length: 1}}, r, err)
	r, err = c.request(3)
	test(request{Index: 1, chunkSpec: chunkSpec{Begin: 0, Length: 2}}, r, err)
	r, err = c.request(4)
	test(request{Index: 1, chunkSpec: chunkSpec{Begin: 2, Length: 2}}, r, err)
	r, err = c.request(5)
	test(request{Index: 1, chunkSpec: chunkSpec{Begin: 4, Length: 1}}, r, err)
	r, err = c.request(6)
	test(request{Index: 2, chunkSpec: chunkSpec{Begin: 0, Length: 2}}, r, err)
	r, err = c.request(7)
	test(request{Index: 2, chunkSpec: chunkSpec{Begin: 2, Length: 1}}, r, err)

	c = quickpopulate(newChunks(3, &info))
	r, err = c.request(0)
	test(request{Index: 0, chunkSpec: chunkSpec{Begin: 0, Length: 3}}, r, err)
	r, err = c.request(1)
	test(request{Index: 0, chunkSpec: chunkSpec{Begin: 3, Length: 2}}, r, err)
	r, err = c.request(2)
	test(request{Index: 1, chunkSpec: chunkSpec{Begin: 0, Length: 3}}, r, err)
	r, err = c.request(3)
	test(request{Index: 1, chunkSpec: chunkSpec{Begin: 3, Length: 2}}, r, err)
	r, err = c.request(4)
	test(request{Index: 2, chunkSpec: chunkSpec{Begin: 0, Length: 3}}, r, err)
}

func TestChunksVariousCLength(t *testing.T) {
	greetingTempDir := t.TempDir()
	mi := testutil.GreetingTestTorrent(greetingTempDir)

	info, err := mi.UnmarshalInfo()
	require.NoError(t, err)

	c := quickpopulate(newChunks(1, &info))
	require.Equal(t, 13, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(2, &info))
	assert.Equal(t, []int{0, 1, 2}, c.chunks(0))
	assert.Equal(t, []int{3, 4, 5}, c.chunks(1))
	assert.Equal(t, []int{6, 7}, c.chunks(2))
	require.Equal(t, 8, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(3, &info))
	assert.Equal(t, []int{0, 1}, c.chunks(0))
	assert.Equal(t, []int{2, 3}, c.chunks(1))
	assert.Equal(t, []int{4}, c.chunks(2))
	require.Equal(t, 5, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(4, &info))
	assert.Equal(t, []int{0, 1}, c.chunks(0))
	assert.Equal(t, []int{2, 3}, c.chunks(1))
	assert.Equal(t, []int{4}, c.chunks(2))
	require.Equal(t, 5, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(5, &info))
	assert.Equal(t, []int{0}, c.chunks(0))
	assert.Equal(t, []int{1}, c.chunks(1))
	assert.Equal(t, []int{2}, c.chunks(2))
	require.Equal(t, 3, c.Read(rcoptCardinality(c.missing)))
}

func TestRangeVariousCLength(t *testing.T) {
	testrange := func(min, max uint64, c *chunks, pid int) {
		cid0, cidn := c.Range(uint64(pid))
		assert.Equal(t, cid0, min)
		assert.Equal(t, cidn, max)
	}

	greetingTempDir := t.TempDir()
	mi := testutil.GreetingTestTorrent(greetingTempDir)
	info, err := mi.UnmarshalInfo()
	require.NoError(t, err)

	c := quickpopulate(newChunks(1, &info))
	require.Equal(t, 13, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(2, &info))
	testrange(0, 3, c, 0)
	testrange(3, 6, c, 1)
	testrange(6, 8, c, 2)
	require.Equal(t, 8, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(3, &info))
	testrange(0, 2, c, 0)
	testrange(2, 4, c, 1)
	testrange(4, 5, c, 2)
	require.Equal(t, 5, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(4, &info))
	testrange(0, 2, c, 0)
	testrange(2, 4, c, 1)
	testrange(4, 5, c, 2)
	require.Equal(t, 5, c.Read(rcoptCardinality(c.missing)))

	c = quickpopulate(newChunks(5, &info))
	testrange(0, 1, c, 0)
	testrange(1, 2, c, 1)
	testrange(2, 3, c, 2)
	require.Equal(t, 3, c.Read(rcoptCardinality(c.missing)))
}

func TestChunksFailed(t *testing.T) {
	greetingTempDir := t.TempDir()
	mi := testutil.GreetingTestTorrent(greetingTempDir)

	info, err := mi.UnmarshalInfo()
	require.NoError(t, err)

	c := quickpopulate(newChunks(1, &info))
	touched := roaring.NewBitmap()

	require.Equal(t, 13, c.Read(rcoptCardinality(c.missing)))

	reqs := c.Write(wcoptPop(5, wcoptPopRatio(1, c.missing.Clone())))
	for _, r := range reqs {
		touched.AddInt(c.requestCID(r))
	}
	c.ChunksFailed(0)

	assert.Equal(t, int(len(reqs)), int(c.failed.GetCardinality()))
	union := c.Failed(touched)
	assert.Equal(t, uint64(len(reqs)), union.GetCardinality())
	assert.Equal(t, uint64(0), c.failed.GetCardinality())
}

func TestChunksFailedThenRetryClearsUnverified(t *testing.T) {
	info, _, err := torrenttest.Seeded(t.TempDir(), 13, cryptox.NewChaCha8(t.Name()), metainfo.OptionPieceLength(5))
	require.NoError(t, err)

	c := quickpopulate(newChunks(1, info))

	reqs := c.Write(wcoptPop(5, wcoptPopRatio(1, c.missing.Clone())))
	for _, r := range reqs {
		require.NoError(t, c.Verify(r))
	}
	require.True(t, c.Available(reqs[0]), "sanity: piece 0 should be provisionally available after Verify")

	c.ChunksFailed(0)
	require.False(t, c.Available(reqs[0]), "a chunk from a failed piece must not be reported as already-available")
	require.False(t, c.ChunksReadable(0), "a failed piece must not be reported as readable")

	c.ChunksRetry(0)
	require.False(t, c.Available(reqs[0]), "retry must not leave the chunk misclassified as available")
}

func TestChunksPop(t *testing.T) {
	t.Run("pops missing chunks in index order", func(t *testing.T) {
		info, err := fromFile("testdata/bootstrap.dat.torrent")
		require.NoError(t, err)
		p := quickpopulate(newChunks(uint64(info.PieceLength), &info))

		reqs := p.Write(wcoptPop(1, wcoptPopRatio(1, p.missing.Clone())))
		for _, req := range reqs {
			require.Equal(t, 0, int(req.Index))
			require.Equal(t, true, req.Reserved.Before(time.Now()))
		}

		reqs = p.Write(wcoptPop(1, wcoptPopRatio(1, p.missing.Clone())))
		for _, req := range reqs {
			require.Equal(t, 1, int(req.Index))
			require.Equal(t, true, req.Reserved.Before(time.Now()))
		}
	})

	t.Run("far from completion: a chunk already inflight to one connection is not offered to another", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		reqs := p.Write(wcoptPop(1, wcoptPopRatio(1, p.missing.Clone())))
		require.Len(t, reqs, 1)
		victim := reqs[0]

		available := roaring.New()
		available.AddInt(p.requestCID(victim))

		second := p.Write(wcoptPop(1, wcoptPopRatio(1, available)))
		require.Empty(t, second, "the only candidate is already inflight to someone else and should not be offered again")
	})

	t.Run("near completion: a chunk already inflight to one connection is offered to another", func(t *testing.T) {
		p := quickpopulate(newChunks(256, tinyTorrentInfo()))

		reqs := p.Write(wcoptPop(1, wcoptPopRatio(1, p.missing.Clone())))
		require.Len(t, reqs, 1)
		victim := reqs[0]

		// force near completion. rcoptRequestPool only reads completed/pieces,
		// so it doesn't need to be otherwise consistent with missing here.
		p.completed.AddRange(0, p.pieces)

		available := roaring.New()
		available.AddInt(p.requestCID(victim))

		second := p.Write(wcoptPop(1, wcoptPopRatio(1, available)))
		require.Len(t, second, 1)
		require.Equal(t, victim.Digest, second[0].Digest)
	})
}

func TestChunksComplete(t *testing.T) {
	p := quickpopulate(newChunks(256, tinyTorrentInfo()))

	// we start out with 64 chunks missing.
	require.Equal(t, 64, p.Read(rcoptCardinality(p.missing)))
	require.True(t, p.ChunksMissing(0))

	available := bitmapx.Fill(p.lastChunk(0) + 1)
	for {
		rs := p.Write(wcoptPop(1, wcoptPopRatio(1, available)))
		if len(rs) == 0 {
			break
		}
		for _, r := range rs {
			require.NoError(t, p.Verify(r))
		}
		require.True(t, p.ChunksHashing(0))
	}
	require.False(t, p.ChunksMissing(0))

	// complete the first piece
	require.True(t, p.Complete(0))
	require.False(t, p.ChunksMissing(0))
	require.False(t, p.ChunksHashing(0))
	require.True(t, p.ChunksComplete(0))

	require.False(t, p.ChunksComplete(1))

	// we finish with 60 chunks missing.
	require.Equal(t, 60, p.Read(rcoptCardinality(p.missing)))
}

func TestChunksAvailable(t *testing.T) {
	p := quickpopulate(newChunks(256, tinyTorrentInfo()))
	require.Equal(t, 64, p.Read(rcoptCardinality(p.missing)))
	for _, r := range p.chunksRequests(0) {
		p.Verify(r)
	}
	require.True(t, p.ChunksAvailable(0))
}

func TestChunksPend(t *testing.T) {
	p := quickpopulate(newChunks(256, tinyTorrentInfo()))
	require.Equal(t, 64, p.Read(rcoptCardinality(p.missing)))
	p.missing.Remove(0)
	require.True(t, p.ChunksPend(0))
}

func TestChunksRelease(t *testing.T) {
	p := quickpopulate(newChunks(256, tinyTorrentInfo()))
	require.Equal(t, 64, p.Read(rcoptCardinality(p.missing)))
	require.False(t, p.ChunksRelease(0))
}

func TestChunksReadable(t *testing.T) {
	t.Run("with less data than a single chunk", func(t *testing.T) {
		p := newChunks(16*bytesx.KiB, torrentInfoN(64*bytesx.KiB, bytesx.MiB))
		p.Mut(DownloadedSnapshotRestore(bitmapx.Fill(uint64(p.cmaximum))))
		require.Equal(t, 0, p.Read(rcoptCardinality(p.missing)))
		require.Equal(t, int64(4), p.cmaximum)
		require.Equal(t, uint64(p.cmaximum), p.unverified.GetCardinality())
		require.Equal(t, uint64(4), p.Readable())
	})

	t.Run("with total length smaller than chunk length and piece length and all pieces completed", func(t *testing.T) {
		p := newChunks(16*bytesx.KiB, torrentInfoN(1024, bytesx.MiB))
		p.completed = bitmapx.Fill(1)
		p.pieces = 1
		require.Equal(t, 0, p.Read(rcoptCardinality(p.missing)))
		require.Equal(t, int64(1), p.cmaximum)
		require.Equal(t, uint64(0), p.unverified.GetCardinality())
		require.Equal(t, uint64(1), p.Readable())
	})
}

func TestChunksInitFromMissing(t *testing.T) {
	t.Run("properly initialize unverified and missing from bitmap", func(t *testing.T) {
		const chunksmissing = 8
		p := newChunks(256, tinyTorrentInfo())
		chunksunverified := uint64(p.cmaximum - chunksmissing)
		p.Mut(DownloadedSnapshotRestore(bitmapx.RandomFromSource(uint64(p.cmaximum), chunksunverified, cryptox.NewChaCha8(t.Name()))))
		require.EqualValues(t, chunksunverified, p.unverified.GetCardinality())
		require.EqualValues(t, chunksmissing, p.missing.GetCardinality())
		require.True(t, p.completed.IsEmpty())
		require.Equal(t, []uint32{0x2, 0x7, 0x1c, 0x24, 0x29, 0x31, 0x38, 0x3a}, p.missing.ToArray())
	})

	t.Run("with an empty missing bitmap", func(t *testing.T) {
		p := newChunks(256, tinyTorrentInfo())
		p.Mut(DownloadedSnapshotRestore(roaring.New()))
		require.Equal(t, []uint32{}, p.unverified.ToArray())
		require.Equal(t, uint64(p.cmaximum), p.missing.GetCardinality())
		require.Equal(t, uint64(0), p.unverified.GetCardinality())
	})
}

func TestDataAvailableForOffset(t *testing.T) {
	t.Run("piece length is zero", func(t *testing.T) {
		info := torrentInfoN(100, 0) // Length 100, PieceLength 0
		c := newChunks(1, info)
		require.Equal(t, int64(0), c.DataAvailableForOffset(0))
		require.Equal(t, int64(0), c.DataAvailableForOffset(100))
	})

	t.Run("offsets within a fully completed bitmap", func(t *testing.T) {
		info := tinyTorrentInfo() // 16KiB total, 1KiB pieceLength
		c := newChunks(1, info)
		c.completed.AddRange(0, c.pieces)

		require.Equal(t, uint64(16), c.completed.GetCardinality())
		require.Equal(t, int64(16*bytesx.KiB), c.DataAvailableForOffset(0))
		require.Equal(t, int64(16*bytesx.KiB-500), c.DataAvailableForOffset(500))                     // Middle of piece 0
		require.Equal(t, int64(16*bytesx.KiB-(bytesx.KiB-1)), c.DataAvailableForOffset(bytesx.KiB-1)) // End of piece 0
		require.Equal(t, int64(16*bytesx.KiB-bytesx.KiB), c.DataAvailableForOffset(bytesx.KiB))       // Start of piece 2

		require.Equal(t, int64(11*bytesx.KiB), c.DataAvailableForOffset(5*bytesx.KiB))
		require.Equal(t, int64(16*bytesx.KiB-(6*bytesx.KiB-1)), c.DataAvailableForOffset(6*bytesx.KiB-1))
		require.Equal(t, int64(10*bytesx.KiB), c.DataAvailableForOffset(6*bytesx.KiB)) // Start of piece 7
	})

	t.Run("offset in a completed piece", func(t *testing.T) {
		info := tinyTorrentInfo() // 16KiB total, 1KiB pieceLength
		c := newChunks(1, info)
		c.completed.Add(0) // Mark piece 0 as completed
		require.Equal(t, int64(bytesx.KiB), c.DataAvailableForOffset(0))
		require.Equal(t, int64(524), c.DataAvailableForOffset(500))        // Middle of piece 0
		require.Equal(t, int64(1), c.DataAvailableForOffset(bytesx.KiB-1)) // End of piece 0
		require.Equal(t, int64(-1), c.DataAvailableForOffset(bytesx.KiB))  // Start of piece 2

		c.completed.Add(5) // Mark piece 5 as completed
		require.Equal(t, int64(bytesx.KiB), c.DataAvailableForOffset(5*bytesx.KiB))
		require.Equal(t, int64(1), c.DataAvailableForOffset(6*bytesx.KiB-1))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(6*bytesx.KiB)) // Start of piece 7
	})

	t.Run("offset in a missing piece", func(t *testing.T) {
		info := tinyTorrentInfo() // 16KiB total, 1KiB pieceLength (16 pieces: 0-15)
		c := newChunks(1, info)   // Ensure all pieces are missing

		// Offset at the start of a missing piece
		require.Equal(t, int64(-1), c.DataAvailableForOffset(0))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(1*bytesx.KiB))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(15*bytesx.KiB))

		// Offset in the middle of a missing piece
		require.Equal(t, int64(-1), c.DataAvailableForOffset(512))               // Middle of piece 0
		require.Equal(t, int64(-1), c.DataAvailableForOffset(1*bytesx.KiB+200))  // Middle of piece 1
		require.Equal(t, int64(-1), c.DataAvailableForOffset(15*bytesx.KiB+500)) // Middle of piece 15
	})

	t.Run("offset exactly at or beyond total length", func(t *testing.T) {
		info := tinyTorrentInfo() // Length 16KiB, 1KiB pieceLength
		c := newChunks(1, info)   // All pieces missing

		// Offset exactly at the total length (end of file)
		require.Equal(t, int64(-1), c.DataAvailableForOffset(16*bytesx.KiB))

		// Offset beyond the total length
		require.Equal(t, int64(-1), c.DataAvailableForOffset(17*bytesx.KiB))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(100*bytesx.KiB))
	})

	t.Run("offset in a missing piece, with some completed pieces elsewhere", func(t *testing.T) {
		info := tinyTorrentInfo() // 16KiB total, 1KiB pieceLength
		c := newChunks(1, info)
		// Pieces 2, 4, 6 are completed
		c.completed.Add(2)
		c.completed.Add(4)
		c.completed.Add(6)

		// Offset in piece 0 (missing)
		require.Equal(t, int64(-1), c.DataAvailableForOffset(0))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(500))

		// Offset in piece 1 (missing)
		require.Equal(t, int64(-1), c.DataAvailableForOffset(1*bytesx.KiB))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(2*bytesx.KiB-1))

		// Offset in piece 3 (missing)
		require.Equal(t, int64(-1), c.DataAvailableForOffset(3*bytesx.KiB))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(4*bytesx.KiB-1))

		// Offset in piece 7 (missing) - last piece
		require.Equal(t, int64(-1), c.DataAvailableForOffset(7*bytesx.KiB))
		require.Equal(t, int64(-1), c.DataAvailableForOffset(7*bytesx.KiB+300))
	})
}

func BenchmarkChunksPopBatch(b *testing.B) {
	info, err := fromFile("testdata/bootstrap.dat.torrent")
	require.NoError(b, err)
	p := quickpopulate(newChunks(defaultChunkSize, &info))

	available := bitmapx.Fill(uint64(p.cmaximum))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reqs := p.Write(wcoptPop(32, wcoptPopRatio(1, available)))
		if len(reqs) == 0 {
			// Stop if queue empties; real benchmark runs will adjust N accordingly.
			break
		}
	}
}
