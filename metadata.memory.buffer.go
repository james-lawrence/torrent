package torrent

import (
	"io"
	"slices"
	"sync"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/internal/errorsx"
)

// The size in bytes of a full metadata extension piece.
const metadataBlockSize = 16 * 1024

// The size in bytes of a metadata extension piece.
func metadataPieceSize(totalSize int, piece int) int {
	return min(totalSize-piece*(16*bytesx.KiB), 16*bytesx.KiB)
}

// metadatabuf is a fixed size buffer that concurrent goroutines fill and read in ranges. the buffer is divided
// into blocks and tracks which blocks have been completely written, a read only succeeds
// for blocks that are held. it has its own lock, callers need no other synchronization.
// the zero value is an empty buffer, use Allocate or Fill to give it a size.
type metadatabuf struct {
	mu    sync.RWMutex
	buf   []byte
	block int
	have  roaring.Bitmap
}

func metadataBlocks(size int, block int) int {
	if block <= 0 {
		return 0
	}

	return (size + block - 1) / block
}

// Allocate sizes the buffer to size bytes divided into blocks of block bytes, the last block may be short.
// only the first call, or the first after Fill, has an effect. it reports whether this call sized the buffer.
func (r *metadatabuf) Allocate(size int, block int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.buf != nil {
		return false
	}

	r.buf = make([]byte, size)
	r.block = block
	r.have.Clear()

	return true
}

// Fill replaces the buffer with b, which is held in its entirety.
func (r *metadatabuf) Fill(b []byte, block int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.buf = b
	r.block = block
	r.have.Clear()
	r.have.AddRange(0, uint64(metadataBlocks(len(b), block)))
}

// Len is the size of the buffer.
func (r *metadatabuf) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.buf)
}

// Blocks is the number of blocks in the buffer.
func (r *metadatabuf) Blocks() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return metadataBlocks(len(r.buf), r.block)
}

// PieceSize is the size in bytes of the block, the last block may be short.
func (r *metadatabuf) PieceSize(piece int) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return metadataPieceSize(len(r.buf), piece)
}

// Has reports whether the block has been completely written.
func (r *metadatabuf) Has(block int) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return block >= 0 && r.have.Contains(uint32(block))
}

// Complete reports whether every block has been written. an empty buffer is never complete.
func (r *metadatabuf) Complete() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	n := metadataBlocks(len(r.buf), r.block)

	return n > 0 && r.have.GetCardinality() == uint64(n)
}

// WriteAt writes p at off, every block completely covered by the write becomes held.
// the write must fit within the buffer.
func (r *metadatabuf) WriteAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if off < 0 || off+int64(len(p)) > int64(len(r.buf)) {
		return 0, errorsx.Errorf("write of %d bytes at %d is outside of the buffer of %d bytes", len(p), off, len(r.buf))
	}

	n := copy(r.buf[off:], p)
	end := off + int64(n)

	// the blocks the write touches, only the ones it covers entirely are held.
	for i := int(off) / r.block; int64(i*r.block) < end; i++ {
		bstart := int64(i * r.block)
		bend := min(bstart+int64(r.block), int64(len(r.buf)))
		if bstart >= off && bend <= end {
			r.have.Add(uint32(i))
		}
	}

	return n, nil
}

// ReadAt reads into p from off. it fails if any block it touches is not held.
func (r *metadatabuf) ReadAt(p []byte, off int64) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if off < 0 || off >= int64(len(r.buf)) {
		return 0, io.EOF
	}

	end := min(off+int64(len(p)), int64(len(r.buf)))
	for i := int(off) / r.block; int64(i*r.block) < end; i++ {
		if !r.have.Contains(uint32(i)) {
			return 0, errorsx.Errorf("block %d is not held", i)
		}
	}

	n := copy(p, r.buf[off:end])
	if n < len(p) {
		return n, io.EOF
	}

	return n, nil
}

// Reset forgets which blocks are held, the buffer is kept.
func (r *metadatabuf) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.have.Clear()
}

// Bytes is a copy of the buffer, writers may still be filling the buffer.
func (r *metadatabuf) Bytes() []byte {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.buf)
}
