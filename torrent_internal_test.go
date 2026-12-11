package torrent

import (
	"bytes"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/bencode"
	pp "github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/internal/atomicx"
	"github.com/james-lawrence/torrent/internal/cryptox"
	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/james-lawrence/torrent/torrenttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Check the given Request is correct for various torrent offsets.
func TestTorrentRequest(t *testing.T) {
	const s = 472183431 // Length of torrent.
	for _, _case := range []struct {
		off int64   // An offset into the torrent.
		req request // The expected Request. The zero value means !ok.
	}{
		// Invalid offset.
		{-1, request{}},
		{0, newRequest(0, 0, 16384)},
		// One before the end of a piece.
		{1<<18 - 1, newRequest(0, 1<<18-16384, 16384)},
		// Offset beyond torrent length.
		{472 * 1 << 20, request{}},
		// One before the end of the torrent. Complicates the chunk length.
		{s - 1, newRequest((s-1)/(1<<18), (s-1)%(1<<18)/(16384)*(16384), 12935)},
		{1, newRequest(0, 0, 16384)},
		// One before end of chunk.
		{16383, newRequest(0, 0, 16384)},
		// Second chunk.
		{16384, newRequest(0, 16384, 16384)},
	} {
		req, ok := torrentOffsetRequest(472183431, 1<<18, 16384, _case.off)
		if (_case.req == request{}) == ok {
			t.Fatalf("expected %v, got %v", _case.req, req)
		}
		if req != _case.req {
			t.Fatalf("expected %v, got %v", _case.req, req)
		}
	}
}

func TestTorrentString(t *testing.T) {
	tor := &torrent{}
	s := tor.md.ID.String()
	if s != "0000000000000000000000000000000000000000" {
		t.FailNow()
	}
}

// TestSetChunkSizeRace exercises setChunkSize concurrently with operations
// that mutate the chunks bitmaps, mirroring how tuneMerge can resize chunks
// while digest verification goroutines are calling chunks.Complete. Run with
// -race to detect unsynchronized access to *chunks fields.
func TestSetChunkSizeRace(t *testing.T) {
	info := tinyTorrentInfo()
	tor := &torrent{info: atomicx.PointerOf(info), chunks: quickpopulate(newChunks(defaultChunkSize, info))}
	pieces := tor.chunks.pieces

	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			tor.setChunkSize(uint64(1 + i%4))
		}
	}()

	for pid := range pieces {
		wg.Add(1)
		go func(pid uint64) {
			defer wg.Done()
			for range 100 {
				tor.chunks.Complete(pid)
			}
		}(pid)
	}

	wg.Wait()
}

// TestBytesLeftLastPieceShorterThanNominal exercises a torrent whose only
// piece is shorter than the nominal piece length (the common case for small
// torrents, where PieceLength is chosen independent of TotalLength).
// bytesLeft/bytesCompleted must account for each piece's real length rather
// than assuming every completed piece is exactly PieceLength bytes.
func TestBytesLeftLastPieceShorterThanNominal(t *testing.T) {
	info, _, err := torrenttest.Seeded(t.TempDir(), 100, cryptox.NewChaCha8(t.Name()), metainfo.OptionPieceLength(1024))
	require.NoError(t, err)

	tor := &torrent{info: atomicx.PointerOf(info), chunks: newChunks(defaultChunkSize, info)}
	require.EqualValues(t, 1, tor.chunks.pieces, "sanity: total length below piece length means a single piece")

	require.EqualValues(t, 100, tor.chunks.Read(rcoptSnapshot(&Stats{})).Remaining, "nothing completed yet: everything is left")

	tor.chunks.Complete(0)

	require.EqualValues(t, 0, tor.chunks.Read(rcoptSnapshot(&Stats{})).Remaining, "the only piece is complete: nothing should be left, regardless of nominal piece length")
	require.EqualValues(t, 100, tor.chunks.Read(rcoptSnapshot(&Stats{})).Downloaded)
}

// // This benchmark is from the observation that a lot of overlapping Readers on
// // a large torrent with small pieces had a lot of overhead in recalculating
// // piece priorities everytime a reader (possibly in another Torrent) changed.
// func BenchmarkUpdatePiecePriorities(b *testing.B) {
// 	const (
// 		numPieces   = 13410
// 		pieceLength = 256 << 10
// 	)
// 	cl := &Client{config: &ClientConfig{}}
// 	ts, err := New(metainfo.Hash{})
// 	require.NoError(b, err)
// 	t, err := cl.newTorrent(ts)
// 	require.NoError(b, err)
// 	require.NoError(b, t.setInfo(&metainfo.Info{
// 		Pieces:      make([]byte, metainfo.HashSize*numPieces),
// 		PieceLength: pieceLength,
// 		Length:      pieceLength * numPieces,
// 	}))
// 	assert.EqualValues(b, 13410, t.numPieces())

// 	for i := 0; i < int(t.numPieces()); i += 3 {
// 		t.chunks.Complete(i)
// 	}
// 	t.DownloadPieces(0, t.numPieces())
// 	for range iter.N(b.N) {
// 		t.updateAllPiecePriorities()
// 	}
// }

func TestPieceHashFailed(t *testing.T) {
	mi := testutil.GreetingMetaInfo()
	cl := new(Client)
	cl.config = TestingConfig(t, t.TempDir())
	ts, err := NewFromMetaInfo(mi, OptionStorage(testutil.NewBadStorage()))
	require.NoError(t, err)
	tt := newTorrent(cl, ts)
	tt.setChunkSize(2)
	require.NoError(t, tt.setInfoBytes(mi.InfoBytes))

	tt.digests.check(1)

	// the piece should be marked as a failure. this means the connections will
	// retry the piece either during their write loop or during their cleanup phase.
	require.True(t, tt.chunks.Failed(tt.chunks.failed).Contains(5))
}

// Check the behaviour of Torrent.Metainfo when metadata is not completed.
func TestTorrentMetainfoIncompleteMetadata(t *testing.T) {
	cfg := TestingConfig(t, t.TempDir())
	cl, err := Autosocket(t).BindMaybe(NewClient(cfg))
	require.NoError(t, err)
	defer cl.Close()

	mi := testutil.GreetingMetaInfo()
	ih := mi.HashInfoBytes()
	ts, err := New(ih)
	require.NoError(t, err)
	tt, _, err := cl.Start(ts)
	require.NoError(t, err)
	assert.Nil(t, tt.(*torrent).Metadata().InfoBytes)
	assert.False(t, tt.(*torrent).metadata.Complete())

	nc, err := net.Dial("tcp", fmt.Sprintf(":%d", cl.LocalPort16()))
	require.NoError(t, err)
	defer nc.Close()
	defer cl.Stop(ts)

	var pex pp.ExtensionBits
	pex.SetBit(pp.ExtensionBitExtended)

	ebits, info, err := pp.Handshake{
		Bits:   pex,
		PeerID: [20]byte{},
	}.Outgoing(nc, ih)

	require.NoError(t, err)
	assert.True(t, ebits.GetBit(pp.ExtensionBitExtended))
	assert.EqualValues(t, cl.config.dht.ID(cl.config.dht.DynamicAddrPort()), int160.FromByteArray(info.PeerID))
	assert.EqualValues(t, ih, info.Hash)
	assert.EqualValues(t, 0, tt.(*torrent).metadata.Len())

	d := pp.ExtendedHandshakeMessage{
		M: map[pp.ExtensionName]pp.ExtensionNumber{
			pp.ExtensionNameMetadata: pp.MetadataExtendedID,
		},
		MetadataSize: len(mi.InfoBytes),
	}

	b, err := bencode.Marshal(d)
	require.NoError(t, err)
	_, err = nc.Write(pp.Message{
		Type:            pp.Extended,
		ExtendedID:      pp.HandshakeExtendedID,
		ExtendedPayload: b,
	}.MustMarshalBinary())
	require.NoError(t, err)

	// waits for the torrent to receive the metadata extension message
	assert.Eventually(t, func() bool {
		return bytes.Equal(make([]byte, len(mi.InfoBytes)), tt.(*torrent).metadata.Bytes())
	}, time.Minute, 10*time.Millisecond)
	assert.EqualValues(t, 119, tt.(*torrent).metadata.Len())
	assert.False(t, tt.(*torrent).metadata.Complete())
	assert.Nil(t, tt.(*torrent).Metadata().InfoBytes)
}
