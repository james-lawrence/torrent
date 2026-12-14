package torrent

import (
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	pp "github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/metainfo"

	"github.com/james-lawrence/torrent/internal/bitmapx"
	"github.com/james-lawrence/torrent/internal/langx"
)

// empty error signifies that the queue is empty.
type empty struct {
	Outstanding int
	Missing     int
	Failed      int
}

func (t empty) Error() string {
	return fmt.Sprintf("empty queue: outstanding requests(%d) - missing requests(%d) - failed requests(%d)", t.Outstanding, t.Missing, t.Failed)
}

func chunksPerPiece(plength, clength int64) int64 {
	return int64(math.Ceil(float64(plength) / float64(clength)))
}

func numChunks(total, plength, clength int64) int64 {
	if total == 0 || plength == 0 {
		return 0
	}

	npieces := total / plength // golang floors integer division.
	remainder := total - (npieces * plength)
	chunksper := chunksPerPiece(plength, clength)
	rchunks := int64(math.Ceil(float64(remainder) / float64(clength)))
	return (chunksper * npieces) + rchunks
}

func chunkOffset(cidx, plength, clength int64) int64 {
	cidx = cidx % chunksPerPiece(plength, clength)
	return cidx * clength
}

func chunkLength(total, cidx, plength, clength int64, maximum bool) int64 {
	chunksper := chunksPerPiece(plength, clength)

	maxlength := min(clength, plength)

	if maximum {
		max := total % plength
		if max == 0 {
			max = plength
		}

		return max - ((cidx % chunksper) * maxlength)
	}

	if cidx%chunksper == chunksper-1 && plength%clength > 0 {
		return plength % clength
	}

	return maxlength
}

func pindex(chunk, plength, clength int64) int64 {
	return chunk / chunksPerPiece(plength, clength)
}

type chunkopt func(*chunks)

func wcoptCond(cond *sync.Cond) chunkopt {
	return func(c *chunks) {
		c.cond = cond
	}
}

func wcoptCompleted(completed *roaring.Bitmap) chunkopt {
	return func(c *chunks) {
		c.completed = completed
	}
}

// wcoptEndgame overrides the fraction of remaining pieces (0.0-1.0) below
// which rcoptRequestPool starts offering chunks already outstanding to another
// connection. Defaults to 0.15.
func wcoptEndgame(fraction float64) chunkopt {
	return func(c *chunks) {
		c.endgame = fraction
	}
}

// popfn selects requests for wcoptPop. pool is the chunks that may be requested, n is the total wanted,
// dst is the part of the result not yet filled, the selector fills it from the start and returns how many
// it filled. chunk state is unchanged, see wcoptPop.
type popfn func(c *chunks, pool bitmapx.Source, n int, dst []request) int

// wcoptPopRatio fills dst with up to ratio (0.0-1.0) of n, rounded up, from the chunks of b
// that are in the request pool.
func wcoptPopRatio(ratio float64, b *roaring.Bitmap) popfn {
	return wcoptPopRemainder(ratio, b, nil)
}

// wcoptPopPriority is wcoptPopRatio limited to the chunks that are also in priority.
// the bitmaps are intersected while iterating instead of being combined, which would
// build a bitmap the size of b on every call.
func wcoptPopPriority(ratio float64, b *roaring.Bitmap, priority *roaring.Bitmap) popfn {
	return func(c *chunks, pool bitmapx.Source, n int, dst []request) int {
		room := min(len(dst), int(math.Ceil(float64(n)*ratio)))
		if room <= 0 {
			return 0
		}

		// an empty pool is not an error here, the caller decides what no requests means.
		it := bitmapx.Intersect(priority, b, pool)

		filled := 0
		for filled < room && it.HasNext() {
			req, err := c.request(int64(it.Next()))
			if err != nil {
				break
			}
			dst[filled] = req
			filled++
		}

		return filled
	}
}

// wcoptPopRemainder is wcoptPopRatio limited to the chunks that are not in priority, which may be nil.
func wcoptPopRemainder(ratio float64, b *roaring.Bitmap, priority *roaring.Bitmap) popfn {
	return func(c *chunks, pool bitmapx.Source, n int, dst []request) int {
		room := min(len(dst), int(math.Ceil(float64(n)*ratio)))
		if room <= 0 {
			return 0
		}

		// an empty pool is not an error here, the caller decides what no requests means.
		it := bitmapx.Intersect(b, pool).Excluding(priority)

		filled := 0
		for filled < room && it.HasNext() {
			req, err := c.request(int64(it.Next()))
			if err != nil {
				break
			}
			dst[filled] = req
			filled++
		}

		return filled
	}
}

// wcoptPop selects up to n requests by running the selectors in order, each filling
// what the previous left, then advances them from missing to outstanding.
func wcoptPop(n int, selectors ...popfn) ChunkOp[[]request] {
	return func(c *chunks) []request {
		if n <= 0 { // sanity check.
			return nil
		}

		// the same for all the selectors. nothing leaves the pool until they have all run.
		pool := rcoptRequestPoolSource(c)

		dst := make([]request, 0, n)
		filled := 0
		for _, s := range selectors {
			filled += s(c, pool, n, dst[filled:n])
		}
		reqs := dst[:filled]

		// stamp the reservation as the chunk becomes outstanding - the owning
		// connection uses this to reap its own expired requests.
		ts := time.Now()
		for i := range reqs {
			cidx := c.requestCID(reqs[i])
			reqs[i].Reserved = ts
			c.inflight.AddInt(cidx)
			c.missing.Remove(uint32(cidx))
		}

		return reqs
	}
}

func newChunks(clength uint64, m *metainfo.Info, options ...chunkopt) *chunks {
	if clength == 0 {
		panic("chunksize cannot be zero")
	}

	pieces := m.NumPieces()

	p := new(langx.Clone(chunks{
		chunkstate: chunkstate{
			meta:        m,
			pieces:      pieces,
			shortfall:   (pieces * uint64(m.PieceLength)) - uint64(m.TotalLength()),
			cmaximum:    numChunks(m.TotalLength(), m.PieceLength, int64(clength)),
			clength:     int64(clength),
			gracePeriod: 2 * time.Minute,
			endgame:     0.15,
			inflight:    roaring.New(),
			missing:     roaring.New(),
			unverified:  roaring.New(),
			failed:      roaring.New(),
			completed:   roaring.New(),
			credited:    roaring.New(),
			pool: &sync.Pool{
				New: func() interface{} {
					b := make([]byte, clength)
					return &b
				},
			},
		},
		cond: sync.NewCond(&sync.Mutex{}),
		mu:   &sync.RWMutex{},
	}, options...))

	return p
}

// resetChunks rebuilds orig's state for a new chunk size / metainfo,
// preserving its completed bitmap. orig's mutex and cond are left untouched
// (never overwritten) so that goroutines blocked acquiring them via orig.mu
// or orig.cond.L are unaffected. Locks orig.mu for the duration of the
// rebuild, so it is safe to call concurrently with other *chunks methods.
func resetChunks(orig *chunks, clength uint64, m *metainfo.Info) *chunks {
	orig.mu.Lock()
	defer orig.mu.Unlock()

	fresh := newChunks(clength, m, wcoptCompleted(orig.completed), wcoptEndgame(orig.endgame))
	orig.chunkstate = fresh.chunkstate

	return orig
}

// chunkstate is the rebuildable state of a chunks. it is embedded separately
// from chunks' mutex/cond so resetChunks can replace it wholesale
// (orig.chunkstate = fresh.chunkstate) under orig.mu without ever writing to
// the mu/cond fields themselves - code locking those reads them without
// holding orig.mu, so overwriting them (even with identical values) would
// race.
type chunkstate struct {
	meta *metainfo.Info

	pieces uint64

	// shortfall how many bytes the last piece falls short of a full piece length. zero when
	// the torrent length divides evenly by the piece length, and when there are no pieces.
	shortfall uint64

	// chunk length
	clength int64
	// maximum valid chunk index.
	cmaximum int64

	// gracePeriod how long to wait before reaping outstanding requests.
	gracePeriod time.Duration

	// endgame is the fraction of remaining pieces (0.0-1.0) below which
	// rcoptRequestPool starts offering chunks already outstanding to another
	// connection, so one slow/stalled peer holding the last few chunks
	// can't stall the finish.
	endgame float64

	// cache of chunks we're missing.
	missing *roaring.Bitmap

	// cache of chunks that failed the digest process. this bitmap is used to force
	// connections to kill themselves when a digest fails validation.
	failed *roaring.Bitmap

	// cache of chunks currently checked out to some connection.
	inflight *roaring.Bitmap

	// cache of the pieces that need to be verified.
	unverified *roaring.Bitmap

	// cache of completed piece indices, this means they have been retrieved and verified.
	completed *roaring.Bitmap

	// cache of piece indices that were counted as validated when the torrent was resumed
	// without being hashed. they are not counted again when they are eventually hashed.
	credited *roaring.Bitmap

	// buffer pool for storing chunks
	pool *sync.Pool
}

// chunks manages retrieving specific chunks of the torrent. its concurrent safe,
// and automatically recovers chunks that were requested but not received.
// the goal here is to have a single source of truth for what chunks are outstanding.
type chunks struct {
	chunkstate

	cond *sync.Cond
	mu   *sync.RWMutex
}

type peeked struct {
	cidx int64
	req  request
}

// chunks returns the set of chunk id's for the given piece.
// deprecated: use Range.
func (t *chunks) chunks(pid uint64) (cidxs []int) {
	for cidx, cidn := t.Range(pid); cidx < cidn; cidx++ {
		cidxs = append(cidxs, int(cidx))
	}

	return cidxs
}

// returns the range of chunks for the given piece id.
func (t *chunks) Range(pid uint64) (_min, _max uint64) {
	cpp := chunksPerPiece(t.meta.PieceLength, t.clength)
	cid0 := pid * uint64(cpp)
	cidn := min(cid0+uint64(cpp), uint64(t.cmaximum))
	// log.Println("range calc", t.meta.PieceLength, t.clength, cpp, t.cmaximum, "->", cid0, cidn, math.MaxUint32)
	return cid0, cidn
}

func (t *chunks) lastChunk(pid int) int {
	cpp := chunksPerPiece(t.meta.PieceLength, t.clength)
	chunks := numChunks(t.meta.PieceLength, t.meta.PieceLength, t.clength)
	return (pid * int(cpp)) + int(chunks-1)
}

func (t *chunks) request(cidx int64) (r request, err error) {
	if t.cmaximum <= cidx {
		return r, fmt.Errorf("chunk index out of range: %d - %d", cidx, t.cmaximum)
	}

	pidx := pindex(cidx, t.meta.PieceLength, t.clength)
	start := chunkOffset(cidx, t.meta.PieceLength, t.clength)
	length := chunkLength(t.meta.TotalLength(), cidx, t.meta.PieceLength, t.clength, cidx == t.cmaximum-1)

	return newRequest(pp.Integer(pidx), pp.Integer(start), pp.Integer(length)), nil
}

func (t *chunks) requestCID(r request) int {
	return int((chunksPerPiece(t.meta.PieceLength, t.clength) * int64(r.Index)) + int64(r.Begin)/t.clength)
}

func (t *chunks) pindex(cidx int) int {
	return int(pindex(int64(cidx), t.meta.PieceLength, t.clength))
}

func (t *chunks) fill(b *roaring.Bitmap, max uint64) *roaring.Bitmap {
	t.mu.Lock()
	defer t.mu.Unlock()
	b.AddRange(0, max)
	return b
}

func (t *chunks) zero(b *roaring.Bitmap) *roaring.Bitmap {
	t.mu.Lock()
	defer t.mu.Unlock()
	b.Clear()
	return b
}

// Fills the provided slice with the next available chunks without modifying state.
func (t *chunks) peekn(available *roaring.Bitmap, dst []peeked) (int, error) {
	union := available.Clone()
	union.And(rcoptRequestPool(t))

	if union.IsEmpty() {
		return 0, empty{Outstanding: int(t.inflight.GetCardinality()), Missing: int(t.missing.GetCardinality()), Failed: int(t.failed.GetCardinality())}
	}

	it := union.Iterator()
	i := 0
	for ; i < len(dst) && it.HasNext(); i++ {
		ucidx := it.Next()
		cidx := int64(ucidx)
		req, reqerr := t.request(cidx)
		if reqerr != nil {
			return i, reqerr
		}
		dst[i] = peeked{cidx: cidx, req: req}
	}
	return i, nil
}

func (t *chunks) peek(available *roaring.Bitmap) (cidx int, req request, err error) {
	var buf [1]peeked
	n, err := t.peekn(available, buf[:])
	if err != nil {
		return -1, request{}, err
	}
	if n == 0 {
		return -1, request{}, empty{Outstanding: int(t.inflight.GetCardinality()), Missing: int(t.missing.GetCardinality()), Failed: int(t.failed.GetCardinality())}
	}
	return int(buf[0].cidx), buf[0].req, nil
}

// ChunksMissing checks if the given piece has any missing chunks.
func (t *chunks) ChunksMissing(pid uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return bitmapx.Range(t.Range(pid)).AndCardinality(t.missing) > 0
}

func (t *chunks) MergeInto(d, m *roaring.Bitmap) {
	t.mu.Lock()
	defer t.mu.Unlock()

	d.Or(m)
}

func (t *chunks) Locked(fn func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn()
}

func (t *chunks) Intersects(a, b *roaring.Bitmap) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return a.Intersects(b)
}

// used to clone bitmaps owned by chunks safely
func (t *chunks) Clone(a *roaring.Bitmap) *roaring.Bitmap {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return a.Clone()
}

// ChunksAvailable returns true iff all the chunks for the given piece are awaiting
// digesting.
func (t *chunks) ChunksAvailable(pid uint64) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()

	cid0, cidn := t.Range(pid)
	return bitmapx.Range(cid0, cidn).AndCardinality(t.unverified) == cidn-cid0
}

// ChunksHashing return true iff any chunk for the given piece has been marked as unverified.
func (t *chunks) ChunksHashing(pid uint64) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return bitmapx.Range(t.Range(pid)).AndCardinality(t.unverified) > 0
}

// ChunksComplete returns true iff all the chunks for the given piece has been marked as completed.
func (t *chunks) ChunksComplete(pid uint64) (b bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return t.completed.ContainsInt(int(pid))
}

func (t *chunks) ChunksReadable(pid uint64) (b bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return t.completed.ContainsInt(int(pid)) || bitmapx.Range(t.Range(pid)).AndCardinality(t.unverified) > 0
}

func (t *chunks) PIDForOffset(offset uint64) uint64 {
	pid0 := t.meta.OffsetToIndex(int64(offset))
	return uint64(pid0)
}

// returns the number of bytes allowed to read for the given offset.
// 0 is acceptable. -1 means read is blocked.
func (t *chunks) DataAvailableForOffset(offset int64) (allowed int64) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	if t.meta.PieceLength == 0 {
		return 0
	}

	pid0 := t.meta.OffsetToIndex(offset)
	if !t.completed.ContainsInt(int(pid0)) {
		return -1
	}

	pid := t.completed.NextAbsentValue(uint32(pid0))
	if pid < 0 {
		pid = int64(t.pieces)
	}

	endoffset := (int64(pid-1) * t.meta.PieceLength) + t.meta.PieceLength

	return endoffset - offset
}

// Chunks returns the chunk requests for the given piece.
func (t *chunks) chunksRequests(idx uint64) (requests []request) {
	for cidx, cidn := t.Range(idx); cidx < cidn; cidx++ {
		req, _ := t.request(int64(cidx))
		requests = append(requests, req)
	}

	return requests
}

// ChunksPend marks all the chunks for the given piece to the priority.
// returns true if any changes were made.
func (t *chunks) ChunksPend(idx uint64) (changed bool) {
	// trace(fmt.Sprintf("initiated: %p", t.mu.(*DebugLock).m))
	// defer trace(fmt.Sprintf("completed: %p", t.mu.(*DebugLock).m))
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, c := range t.chunksRequests(idx) {
		tmp := t.pend(c)
		changed = changed || tmp
	}

	return changed
}

// ChunksRelease releases all the chunks for the given piece back into the missing
// pool.
func (t *chunks) ChunksRelease(idx uint64) (changed bool) {
	// trace(fmt.Sprintf("initiated: %p", t.mu.(*DebugLock).m))
	// defer trace(fmt.Sprintf("completed: %p", t.mu.(*DebugLock).m))
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, c := range t.chunksRequests(idx) {
		tmp := t.release(c)
		changed = changed || tmp
	}

	return changed
}

// ChunksRetry releases all the chunks for the given piece back into the missing
// pool.
func (t *chunks) ChunksRetry(idx uint64) {
	// trace(fmt.Sprintf("initiated: %p", t.mu.(*DebugLock).m))
	// defer trace(fmt.Sprintf("completed: %p", t.mu.(*DebugLock).m))
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, c := range t.chunksRequests(idx) {
		t.retry(c)
	}
}

// Chunks returns the chunk requests for the given piece.
func (t *chunks) Chunks(idx uint64) (requests []request) {
	// trace(fmt.Sprintf("initiated: %p", t.mu.(*DebugLock).m))
	// defer trace(fmt.Sprintf("completed: %p", t.mu.(*DebugLock).m))
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.chunksRequests(idx)
}

// Priority returns the priority of the first chunk based on the piece ID.
func (t *chunks) Priority(idx int) int {
	// trace(fmt.Sprintf("initiated: %p", t.mu.(*DebugLock).m))
	// defer trace(fmt.Sprintf("completed: %p", t.mu.(*DebugLock).m))
	t.mu.Lock()
	defer t.mu.Unlock()

	cidx := chunksPerPiece(t.meta.PieceLength, t.cmaximum) * int64(idx)

	if t.missing.ContainsInt(int(cidx)) {
		return int(-1 * (cidx + 1))
	}

	return int(0)
}

// Peek at the request based on availability.
func (t *chunks) Peek(available *roaring.Bitmap) (req request, err error) {
	// trace(fmt.Sprintf("initiated: %p", t.mu.(*DebugLock).m))
	// defer trace(fmt.Sprintf("completed: %p", t.mu.(*DebugLock).m))
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, req, err = t.peek(available)
	return req, err
}

func (t *chunks) retry(r request) {
	cidx := t.requestCID(r)

	t.inflight.Remove(uint32(cidx))

	// another connection may have already satisfied this chunk (or its
	// whole piece) while this now-expired request was still outstanding -
	// do not resurrect already-verified/completed work into missing.
	if t.unverified.ContainsInt(cidx) || t.completed.ContainsInt(int(r.Index)) {
		return
	}

	t.missing.AddInt(cidx)
}

func (t *chunks) release(r request) bool {
	return t.inflight.CheckedRemove(uint32(t.requestCID(r)))
}

func (t *chunks) pend(r request) (changed bool) {
	cidx := t.requestCID(r)

	// unconditionally mark the chunk as missing.
	changed = t.missing.CheckedAdd(uint32(cidx))

	// remove from unverified.
	t.unverified.Remove(uint32(cidx))

	t.inflight.Remove(uint32(cidx))

	return changed
}

func (t *chunks) Mut(op chunkopt) {
	t.mu.Lock()
	defer t.mu.Unlock()
	op(t)
}

// ChunkOp is a read-only operation against chunks' internal state, run
// while chunks' lock is held - lets a call site read multiple related
// fields (e.g. several bitmaps, or a bitmap plus the outstanding map) as
// one consistent, safely-locked snapshot instead of chaining separate
// locked accessor calls, or reading a field directly with no lock at all.
type ChunkOp[T any] func(*chunks) T

func (t *chunks) Read[T any](op ChunkOp[T]) T {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return op(t)
}

// Write is Read for operations that modify chunks' internal state and return a result,
// run while chunks' write lock is held.
func (t *chunks) Write[T any](op ChunkOp[T]) T {
	t.mu.Lock()
	defer t.mu.Unlock()
	return op(t)
}

// rcoptCardinality is the number of entries in a, one of the chunks' bitmaps.
func rcoptCardinality(a *roaring.Bitmap) ChunkOp[int] {
	return func(*chunks) int {
		return int(a.GetCardinality())
	}
}

// FailedEmpty reports whether there are currently no known failed chunks.
func (t *chunks) FailedEmpty() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.failed.IsEmpty()
}

// returns number of pieces that are readable.
func (t *chunks) Readable() uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()

	cpp := chunksPerPiece(t.meta.PieceLength, t.clength)
	// clamp the sum, not just the completed term. a short final piece means cpp*completed over counts the chunks
	// when the final piece is complete, and once unverified is added the total can exceed cmaximum. callers compare
	// the result against cmaximum to detect a fully readable torrent (have all), an overshoot hides that.
	return min(t.unverified.GetCardinality()+uint64(cpp)*t.completed.GetCardinality(), uint64(t.cmaximum))
}

// returns true if any chunks are in incomplete states (missing, oustanding, unverified)
func (t *chunks) Incomplete() bool {
	if t == nil {
		panic("chunks should never be nil for chunks missings")
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return (int(t.missing.GetCardinality()) + int(t.inflight.GetCardinality()) + int(t.unverified.GetCardinality())) > 0
}

// FailuresReset - used to clear failures
func (t *chunks) FailuresReset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failed.Clear()
}

// Pend forces a chunks to be added to the missing queue.
func (t *chunks) Pend(reqs ...request) {
	// trace(fmt.Sprintf("initiated: %p", t.mu.(*DebugLock).m))
	// defer trace(fmt.Sprintf("completed: %p", t.mu.(*DebugLock).m))
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range reqs {
		t.pend(r)
	}
}

// Release a request from the outstanding mapping.
func (t *chunks) Release(reqs ...request) (b bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	b = true
	for _, r := range reqs {
		b = b && t.release(r)
	}

	return b
}

// Retry mark the requests to be retried.
func (t *chunks) Retry(reqs ...request) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, r := range reqs {
		t.retry(r)
	}
}

func (t *chunks) Available(r request) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.unverified.ContainsInt(t.requestCID(r)) || t.completed.ContainsInt(int(r.Index))
}

// Verify mark the chunk for verification.
func (t *chunks) Verify(r request) (err error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	cid := t.requestCID(r)

	t.inflight.Remove(uint32(cid))
	t.missing.Remove(uint32(cid))

	// a duplicate chunk can arrive after its piece completed (endgame, webseeds). Complete has already
	// cleared the piece's unverified chunks, so marking it again would leave it unverified forever
	// and the torrent would never stop wanting data.
	if t.completed.ContainsInt(int(r.Index)) {
		return nil
	}

	t.unverified.AddInt(cid)

	return nil
}

// Validate mark all the chunks of the given piece to be validated.
func (t *chunks) Validate(pid uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.unverified.AddRange(t.Range(pid))
}

func (t *chunks) Hashed(pid uint64, cause error) (completed bool) {
	if t == nil {
		panic("chunks should never be nil for hashed function call")
	}

	if cause == nil {
		return t.Complete(pid)
	}

	t.ChunksFailed(pid)

	return false
}

func (t *chunks) Complete(pid uint64) (changed bool) {
	defer t.cond.Broadcast() // wake anything waiting on completions
	// we lock the condition here so that readers currently in their critical
	// section do not miss the defered broadcast above.
	t.cond.L.Lock()
	defer t.cond.L.Unlock()

	t.mu.Lock()
	defer t.mu.Unlock()

	for _, r := range t.chunksRequests(pid) {
		cidx := t.requestCID(r)
		t.inflight.Remove(uint32(cidx))

		t.missing.Remove(uint32(cidx))
		t.unverified.Remove(uint32(cidx))
	}

	return t.completed.CheckedAdd(uint32(pid))
}

// Failed returns the union of the current failures and the provided completed mapping.
func (t *chunks) Failed(touched *roaring.Bitmap) *roaring.Bitmap {
	if touched.IsEmpty() {
		return bitmapx.Lazy(nil)
	}

	t.mu.RLock()
	union := t.failed.Clone()
	t.mu.RUnlock()

	union.And(touched)

	if union.IsEmpty() {
		return bitmapx.Lazy(nil)
	}

	t.mu.Lock()
	t.failed.AndNot(union)
	t.mu.Unlock()
	return union
}

// ChunksFailed mark a piece by index as failed.
func (t *chunks) ChunksFailed(pid uint64) {
	if t == nil {
		panic("chunks should never be nil for chunks failed")
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	min, max := t.Range(pid)
	t.unverified.RemoveRange(min, max)
	t.failed.AddRange(min, max)
}

func (t *chunks) String() string {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return fmt.Sprintf(
		"chunk(%p) m(%d) f(%d) o(%d) u(%d) c(%d) p(%d)",
		t,
		t.missing.GetCardinality(),
		t.failed.GetCardinality(),
		t.inflight.GetCardinality(),
		t.unverified.GetCardinality(),
		t.completed.GetCardinality(),
		t.pieces,
	)
}

// rcoptSnapshot populates the chunk counts and downloaded/optimistic/remaining bytes of the given stats.
func rcoptSnapshot(s *Stats) ChunkOp[*Stats] {
	return func(c *chunks) *Stats {
		s.Missing = int(c.missing.GetCardinality())
		s.Outstanding = int(c.inflight.GetCardinality())
		s.Unverified = int(c.unverified.GetCardinality())
		s.Failed = int(c.failed.GetCardinality())
		s.Completed = int(c.completed.GetCardinality())

		// only pieces known to be good are downloaded: the completed pieces and the pieces credited
		// when the torrent was resumed. unverified chunks may not match what the torrent expects.
		// every piece is assumed to be a full PieceLength, except the last piece of the torrent,
		// which is frequently shorter.
		tlength := c.meta.TotalLength()
		// when there are no pieces this wraps to MaxUint32, which is safe: the piece bitmaps are empty
		// so it is never contained, and the shortfall is zero so nothing would be subtracted anyway.
		last := uint32(c.pieces - 1)

		downloaded := c.completed.OrCardinality(c.credited) * uint64(c.meta.PieceLength)
		if c.completed.Contains(last) || c.credited.Contains(last) {
			downloaded -= c.shortfall
		}

		// optimistically assume the unverified chunks are good as well, only the completed pieces
		// are counted by piece since the chunks of credited pieces are already unverified.
		optimistic := uint64(s.Completed)*uint64(c.meta.PieceLength) + uint64(s.Unverified)*uint64(c.clength)
		if c.completed.Contains(last) {
			optimistic -= c.shortfall
		}

		s.Downloaded = downloaded
		s.DownloadedOptimistic = optimistic
		s.Remaining = uint64(tlength) - s.Downloaded

		return s
	}
}

type copCompletedOutstanding struct{ completed, outstanding int }

func rcoptCompletedOutstandingDebugSnapshot(c *chunks) copCompletedOutstanding {
	return copCompletedOutstanding{completed: int(c.completed.GetCardinality()), outstanding: int(c.inflight.GetCardinality())}
}

type copDebugCounts struct {
	missing, failed, outstanding, unverified, completed int
}

func rcoptDebugSnapshot(c *chunks) copDebugCounts {
	return copDebugCounts{
		missing:     int(c.missing.GetCardinality()),
		failed:      int(c.failed.GetCardinality()),
		outstanding: int(c.inflight.GetCardinality()),
		unverified:  int(c.unverified.GetCardinality()),
		completed:   int(c.completed.GetCardinality()),
	}
}

func rcoptCompletedBitmap(c *chunks) *roaring.Bitmap {
	return c.completed.Clone()
}

// rcoptRequestPool returns the chunk ids currently eligible to be popped for a
// request. normally that's only chunks nobody has asked for yet (missing).
// once few enough chunks remain, it also includes chunks already outstanding
// to some other connection (inflight), so one slow/stalled peer holding the
// last few chunks can't stall the finish - a connection's own
// already-requested set is still excluded upstream
// (writerstate.requested's unconditional AndNot), so this only ever lets a
// *different* connection claim it.
func rcoptRequestPool(c *chunks) *roaring.Bitmap {
	if !rcoptEndgame(c) {
		return c.missing
	}

	return roaring.Or(c.missing, c.inflight)
}

// rcoptRequestPoolSource is rcoptRequestPool as a source that can be iterated,
// without building the union of missing and inflight in endgame.
func rcoptRequestPoolSource(c *chunks) bitmapx.Source {
	if !rcoptEndgame(c) {
		return c.missing
	}

	return bitmapx.Union{c.missing, c.inflight}
}

// rcoptEndgame is true once few enough pieces remain that outstanding chunks are offered to
// other connections.
func rcoptEndgame(c *chunks) bool {
	if c.pieces == 0 {
		return false
	}

	return float64(c.pieces-c.completed.GetCardinality())/float64(c.pieces) <= c.endgame
}

// rcoptFullfilled returns the requests for the outstanding chunks (a connection's requested bitmap)
// that have since been received, awaiting verification or part of a completed piece. for use with chunks.Read.
func rcoptFullfilled(requested *roaring.Bitmap) ChunkOp[[]request] {
	return func(c *chunks) (done []request) {
		overlap := roaring.And(requested, c.unverified)
		requested.Iterate(func(cid uint32) bool {
			if c.completed.ContainsInt(c.pindex(int(cid))) {
				overlap.Add(cid)
			}

			return true
		})

		for i := overlap.Iterator(); i.HasNext(); {
			r, err := c.request(int64(i.Next()))
			if err != nil {
				continue
			}

			done = append(done, r)
		}

		return done
	}
}

func DownloadedSnapshotSave(c *chunks) *roaring.Bitmap {
	bm := c.unverified.Clone()
	c.completed.Iterate(func(x uint32) bool {
		bm.AddRange(c.Range(uint64(x)))
		return true
	})

	return bm
}

// wcoptCredit records the pieces as already counted as validated.
func wcoptCredit(pieces *roaring.Bitmap) chunkopt {
	return func(c *chunks) {
		c.credited.Or(pieces)
	}
}

// wcoptUncredit reports whether the piece was already counted as validated, and clears it
// so that only the first hash of the piece after the credit is skipped.
func wcoptUncredit(pid uint64) ChunkOp[bool] {
	return func(c *chunks) bool {
		return c.credited.CheckedRemove(uint32(pid))
	}
}

// rcoptCompletedPieces returns the pieces that have every chunk downloaded but not yet verified.
func rcoptCompletedPieces(c *chunks) *roaring.Bitmap {
	pieces := roaring.New()
	for pid := uint64(0); pid < c.pieces; pid++ {
		min, max := c.Range(pid)
		if max > min && bitmapx.Range(min, max).AndCardinality(c.unverified) == max-min {
			pieces.Add(uint32(pid))
		}
	}

	return pieces
}

// DownloadedSnapshotRestore initializes the chunks from a snapshot created by DownloadedSnapshotSave.
// the snapshot is every chunk that had been downloaded. none of it has been verified since the
// restore, so every chunk in the snapshot is restored as unverified (including the chunks of pieces
// that were completed when the snapshot was saved) and every other chunk is missing. nothing is
// completed. unverified chunks are verified as they are read (see blockingreader), or by a
// verification tuner.
// chunks outside of the torrent are ignored. inflight and failed are left untouched.
// the chunks are not locked, apply it with Mut.
func DownloadedSnapshotRestore(unverified *roaring.Bitmap) chunkopt {
	return func(c *chunks) {
		downloaded := bitmapx.Fill(uint64(c.cmaximum))
		downloaded.And(unverified)

		c.missing.Clear()
		c.missing.AddRange(0, uint64(c.cmaximum))
		c.missing.AndNot(downloaded)

		c.completed.Clear()

		c.unverified.Clear()
		c.unverified.Or(downloaded)
	}
}
