package torrent

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/netip"
	"runtime/trace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/anacrolix/missinggo/pubsub"
	"github.com/anacrolix/missinggo/slices"
	"github.com/james-lawrence/torrent/dht"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/internal/asynccompute"
	"github.com/james-lawrence/torrent/internal/asyncx"
	"github.com/james-lawrence/torrent/internal/atomicx"
	"github.com/james-lawrence/torrent/internal/backoffx"
	"github.com/james-lawrence/torrent/internal/bitmapx"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/internal/chansync"
	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/iox"
	"github.com/james-lawrence/torrent/internal/langx"
	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/james-lawrence/torrent/internal/slicesx"
	"github.com/james-lawrence/torrent/internal/timex"
	"github.com/james-lawrence/torrent/tracker"

	"github.com/james-lawrence/torrent/bencode"
	"github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/james-lawrence/torrent/storage"
)

// Tuner runtime tuning of an actively running torrent.
type Tuner func(*torrent) error

func TuneNoop(t *torrent) error {
	return nil
}

// TuneMaxConnections adjust the maximum connections allowed for a torrent.
func TuneMaxConnections(max int) Tuner {
	return func(t *torrent) error {
		t.maxEstablishedConns.Store(int32(max))

		cset := t.conns.list()
		wcs := slices.HeapInterface(cset, worseConn)
		for drop := len(cset) - max; drop > -1 && wcs.Len() > 0; drop-- {
			t.cln.config.debug().Println("dropping connection", drop, wcs.Len())
			t.dropConnection(wcs.Pop().(*connection))
			t.cln.config.debug().Println("dropped connection", drop, wcs.Len())
		}

		t.openNewConns()

		return nil
	}
}

// TunePeers add peers to the torrent.
func TunePeers(peers ...Peer) Tuner {
	return func(t *torrent) error {
		t.addPeersLocked(peers)
		return nil
	}
}

// PeerSource provides the current set of peers for a torrent, it is called each time the peers are added.
// the set can change between calls, for example as the membership of a cluster changes.
type PeerSource func() []Peer

// TunePeersPeriodic adds the peers from the source to the torrent, and again every interval until the context
// is cancelled or the torrent closes. peers are discarded after repeated failed connection attempts (see ClientConfigPeerMaxAttempts),
// adding them again gives the ones that were discarded another chance, and peers that joined the source since
// are picked up. peers still in play are not duplicated.
//
// each application spawns its own loop, applying it repeatedly to the same torrent is on the caller.
// a zero interval only adds the peers once.
func TunePeersPeriodic(ctx context.Context, interval time.Duration, source PeerSource) Tuner {
	return func(t *torrent) error {
		t.addPeersLocked(source())

		if interval <= 0 {
			return nil
		}

		lctx, done := context.WithCancel(ctx)
		go func() {
			defer done()

			select {
			case <-t.closed:
			case <-lctx.Done():
			}
		}()

		go timex.NowAndEvery(lctx, interval, func(context.Context) error {
			t.addPeersLocked(source())
			return nil
		})

		return nil
	}
}

// Reset tracking data for tracker events
func TuneResetTrackingStats(s *Stats) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()
		*s = t.Stats()
		t.stats.ResetTransferMetrics()
		return nil
	}
}

// Extract the peer id from the torrent
func TuneReadPeerID(id *int160.T) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()
		*id = t.cln.config.dht.ID(t.cln.config.dht.DynamicAddrPort())
		return nil
	}
}

func TuneReadHashID(id *int160.T) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()
		*id = t.md.ID
		return nil
	}
}

func TuneReadUserAgent(v *string) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()
		*v = t.cln.config.HTTPUserAgent
		return nil
	}
}

func TuneReadPort(v *uint16) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()

		*v = t.cln.LocalPort16()
		return nil
	}
}

func TuneReadBytesRemaining(v *int64) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()

		*v = max(int64(t.chunks.Read(rcoptSnapshot(&Stats{})).Remaining), 0)
		return nil
	}
}

// The subscription emits as (int) the index of pieces as their state changes.
// A state change is when the PieceState for a piece alters in value.
func TuneSubscribe(sub *pubsub.Subscription) Tuner {
	return func(t *torrent) error {
		*sub = *t.pieceStateChanges.Subscribe()
		return nil
	}
}

func TuneReadAnnounce(v *tracker.Announce) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()

		*v = t.cln.config.AnnounceRequest(t.cln)
		return nil
	}
}

// TuneReadPeers reads the torrent's known swarm peers (active, pending, half-open).
func TuneReadPeers(peers *[]Peer) Tuner {
	return func(t *torrent) error {
		t.rLock()
		defer t.rUnlock()
		*peers = t.KnownSwarm()
		return nil
	}
}

// TuneClientPeer adds a trusted, pending peer for each of the Client's addresses.
// used for tests.
func TuneClientPeer(cl *Client) Tuner {
	return func(t *torrent) error {
		ps := []Peer{}
		id := cl.config.dht.ID(cl.config.dht.DynamicAddrPort())

		for _, la := range cl.ListenAddrs() {
			addrport := errorsx.Must(netx.AddrPort(la))
			if !addrport.IsValid() {
				addrport = netip.AddrPortFrom(netip.IPv6Loopback(), addrport.Port())
			}

			ps = append(ps, NewPeer(
				id,
				addrport,
				PeerOptionTrusted(true),
			))
		}

		t.addPeersLocked(ps)
		return nil
	}
}

func TuneDisableTrackers(t *torrent) error {
	t.lock()
	defer t.unlock()
	t.md.Trackers = nil

	return nil
}

// add trackers to the torrent.
func TuneTrackers(trackers ...string) Tuner {
	return func(t *torrent) error {
		t.lock()
		defer t.unlock()
		t.md.Trackers = append(t.md.Trackers, trackers...)
		return nil
	}
}

func TunePublicTrackers(trackers ...string) Tuner {
	return func(t *torrent) error {
		go func() {
			<-t.GotInfo()

			// the channel is also closed when the torrent closes without the info.
			info := t.Info()
			if info == nil || (info.Private != nil && langx.Zero(info.Private)) {
				return
			}

			t.lock()
			defer t.unlock()

			t.md.Trackers = append(t.md.Trackers, trackers...)
			t.openNewConns()
		}()

		return nil
	}
}

// force new connections to be found
func TuneNewConns(t *torrent) error {
	t.openNewConns()
	return nil
}

// used after info has been received to mark all chunks missing.
// will only happen if missing and completed are zero.
func TuneAutoDownload(t *torrent) error {
	if t.chunks.Read(rcoptCardinality(t.chunks.completed))+t.chunks.Read(rcoptCardinality(t.chunks.missing)) > 0 {
		return nil
	}

	t.chunks.fill(t.chunks.missing, uint64(t.chunks.cmaximum))

	return nil
}

// mark missing the provided range of bytes.
func TuneDownloadRange(offset int64, length int64) Tuner {
	return func(t *torrent) error {
		min := t.chunks.PIDForOffset(uint64(offset))
		max := t.chunks.PIDForOffset(uint64(offset + length))
		min, _ = t.chunks.Range(min)
		_, max = t.chunks.Range(max)
		t.chunks.zero(t.chunks.missing)
		t.chunks.MergeInto(t.chunks.missing, bitmapx.Range(min, max))

		return nil
	}
}

// Announce once to each of the trackers, outside of the announce schedule. used for events (started, completed).
func TuneAnnounceOnce(options ...tracker.AnnounceOption) Tuner {
	return func(t *torrent) error {
		var failed error

		for _, uri := range t.md.Trackers {
			qctx, done := context.WithTimeout(context.Background(), time.Second)
			failed = errors.Join(failed, t.tasks.MaybeRun(qctx, func(ctx context.Context) error {
				_, peers, err := TrackerAnnounceOnce(ctx, t, uri, options...)
				if err = errorsx.Ignore(err, ErrNoPeers); err != nil {
					t.cln.config.errors().Printf("announce failed infohash=%s tracker=%s outcome=%s reason=%q\n", t.md.ID, traceTrackerURI(uri), traceTrackerOutcome(err), traceTrackerReason(err))
					return nil
				}

				t.addPeers(peers...)
				return nil
			}))
			done()
		}

		return failed
	}
}

func TuneAnnounceUntilComplete(t *torrent) error {
	go TrackerAnnounceUntil(context.Background(), t, func() bool {
		return !t.chunks.Incomplete()
	})

	return nil
}

// reset all the bitmaps
func TuneResetBitmaps(t *torrent) error {
	t.chunks.Locked(func() {
		t.chunks.missing.Clear()
		t.chunks.unverified.Clear()
		t.chunks.failed.Clear()
		t.chunks.completed.Clear()
		t.chunks.credited.Clear()
	})

	return nil
}

// Verify the entirety of the torrent. will block
func TuneVerifyFull(t *torrent) error {
	t.digests.EnqueueBitmap(bitmapx.Fill(t.chunks.pieces))
	t.digests.Wait()

	t.chunks.MergeInto(t.chunks.missing, t.chunks.failed)
	t.chunks.Locked(func() {
		t.chunks.unverified.AndNot(t.chunks.missing)
	})
	t.chunks.FailuresReset()

	return nil
}

// Verify the provided byte range (expanding as needed to match piece boundaries). will block.
func TuneVerifyRange(offset, length int64) Tuner {
	return func(t *torrent) error {
		min := t.chunks.PIDForOffset(uint64(offset))
		max := t.chunks.PIDForOffset(uint64(offset + length))
		// since the Range function is a [0, n) range.
		// we need to handle the edge case of min == max.
		atomic.CompareAndSwapUint64(&max, min, max+1)

		t.digests.EnqueueBitmap(bitmapx.Range(min, max))
		t.digests.Wait()

		t.chunks.MergeInto(t.chunks.missing, t.chunks.failed)
		t.chunks.Locked(func() {
			t.chunks.unverified.AndNot(t.chunks.missing)
		})
		t.chunks.FailuresReset()

		return nil
	}
}

// Verify the contents asynchronously
func TuneVerifyAsync(t *torrent) error {
	t.digests.EnqueueBitmap(bitmapx.Fill(t.chunks.pieces))

	go func() {
		t.digests.Wait()

		t.chunks.MergeInto(t.chunks.missing, t.chunks.failed)
		t.chunks.Locked(func() {
			t.chunks.unverified.AndNot(t.chunks.missing)
		})
		t.chunks.FailuresReset()
	}()

	return nil
}

// Verify a random selection of n pieces. will block until complete blocks.
// if any of the sampled pieces failed it'll perform a full verify. it always checks
// the first and last piece regardless of the random set, as a result at most n+2 pieces
// will be verified. this makes it easy to test certain behaviors live.
// NOTE: torrents with a low completed rate will almost always perform a full verify.
// but since there will also be a smaller amount of data on disk this is a fair trade off.
func TuneVerifySample(n uint64) Tuner {
	return func(t *torrent) error {
		t.digests.EnqueueBitmap(bitmapx.Random(t.chunks.pieces, min(n, t.chunks.pieces)))
		t.digests.Enqueue(0)
		t.digests.Enqueue(min(t.chunks.pieces-1, t.chunks.pieces)) // min to handle 0 case which causes a uint wrap around.
		t.digests.Wait()

		// if everything validated assume the torrent is good and mark it as fully complete.
		if t.chunks.FailedEmpty() {
			t.chunks.fill(t.chunks.completed, t.chunks.pieces)
			t.chunks.zero(t.chunks.unverified)
			t.chunks.zero(t.chunks.missing)
			return nil
		}

		return TuneVerifyFull(t)
	}
}

// TuneVerifyBitmap initializes the chunks from a snapshot of the downloaded chunks (see
// DownloadedSnapshotSave) and verifies n of the pieces that the snapshot says were downloaded.
// the pieces are chosen at random from the pieces that have every chunk downloaded, plus the first
// and last of them. partially downloaded pieces are never chosen, they stay unverified and are
// verified once their remaining chunks arrive.
//
// if the sample is verified the bitmap is considered correct, the pieces that were not sampled
// stay unverified until they are read, they are counted as validated immediately (and not again
// when they are hashed) so the stats reflect what was downloaded before. if any of the sample fails the
// bitmap is incorrect and the entire torrent is verified.
//
// an empty snapshot means nothing is known about the data, it may be a new torrent or the data may
// be on disk without a snapshot (seeding from existing files). everything is assumed to be downloaded
// and the sample finds out, if the sample fails the entire torrent is verified and whatever is not
// there is marked missing.
// will block until complete.
func TuneVerifyBitmap(unverified *roaring.Bitmap, n uint64) Tuner {
	return func(t *torrent) error {
		if unverified.IsEmpty() {
			unverified = bitmapx.Fill(uint64(t.chunks.cmaximum))
		}

		t.chunks.Mut(DownloadedSnapshotRestore(unverified))

		downloaded := t.chunks.Read(rcoptCompletedPieces)
		if downloaded.IsEmpty() {
			return nil
		}

		sample := bitmapx.RandomSubset(downloaded, n)
		sample.Add(downloaded.Minimum())
		sample.Add(downloaded.Maximum())

		t.digests.EnqueueBitmap(sample)
		t.digests.Wait()

		if !t.chunks.FailedEmpty() {
			return TuneVerifyFull(t)
		}

		// the bitmap is correct, count the pieces that weren't sampled as validated now. they are
		// credited so that hashing them later (when they are read) doesn't count them a second time.
		unsampled := bitmapx.AndNot(downloaded, sample)
		t.chunks.Mut(wcoptCredit(unsampled))
		unsampled.Iterate(func(pid uint32) bool {
			if p := t.piece(int(pid)); p != nil {
				n := p.Length()
				t.stats.BytesValidated.Add(n)
				t.cln.stats.BytesValidated.Add(n)
			}

			return true
		})

		return nil
	}
}

func TuneSeeding(t *torrent) error {
	t.chunks.MergeInto(t.chunks.completed, bitmapx.Fill(t.chunks.pieces))
	return nil
}

func TuneComplete(t *torrent) error {
	if t.chunks.Incomplete() {
		return nil
	}
	t.pieceStateChanges.Publish(TorrentComplete{})
	return nil
}

func TuneRecordMetadata(t *torrent) error {
	if t.Info() == nil {
		return ErrTorrentAttemptedToPersistNilMetadata
	}

	t.nameMu.Lock()
	t.md.InfoBytes = t.metadata.Bytes()
	t.nameMu.Unlock()

	return errorsx.LogErr(errorsx.Wrap(t.cln.torrents.Write(t.Metadata()), "failed to perist torrent file"))
}

func tuneMerge(md Metadata) Tuner {
	return func(t *torrent) error {
		t.md.DisplayName = langx.FirstNonZero(md.DisplayName, t.md.DisplayName)
		// trackers are in priority order, keep the first occurrence of each.
		seen := make(map[string]struct{}, len(t.md.Trackers)+len(md.Trackers))
		t.md.Trackers = slicesx.Filter(func(tracker string) bool {
			if _, ok := seen[tracker]; ok {
				return false
			}

			seen[tracker] = struct{}{}
			return true
		}, slicesx.Flatten(t.md.Trackers, md.Trackers)...)

		if md.ChunkSize != t.md.ChunkSize && md.ChunkSize != 0 {
			log.Println("merging set chunk size")
			t.setChunkSize(md.ChunkSize)
		}

		return nil
	}
}

// TorrentComplete is published to pieceStateChanges when all pieces are verified.
type TorrentComplete struct{}

// Torrent represents the state of a torrent within a client.
// interface is currently being used to ease the transition of to a cleaner API.
// Many methods should not be called before the info is available,
// see .Info and .GotInfo.
type Torrent interface {
	Metadata() Metadata
	Tune(...Tuner) error
	Stats() Stats
	Info() *metainfo.Info         // TODO: remove, this should be pulled from Metadata()
	GotInfo() <-chan struct{}     // TODO: remove, torrents should never be returned if they don't have the meta info.
	Storage() storage.TorrentImpl // temporary replacement for reader.
}

// Download a torrent into a writer blocking until completion.
func DownloadInto(ctx context.Context, dst io.Writer, m Torrent, options ...Tuner) (n int64, err error) {
	if err = m.Tune(options...); err != nil {
		return 0, err
	}

	select {
	case <-m.GotInfo():
	case <-ctx.Done():
		return 0, errorsx.Compact(context.Cause(ctx), ctx.Err())
	}

	if err = m.Tune(TuneRecordMetadata, TuneAutoDownload, TuneNewConns, TuneAnnounceOnce(tracker.AnnounceOptionEventStarted)); err != nil {
		return 0, err
	}

	if n, err = io.Copy(dst, NewReader(m)); err != nil {
		return n, err
	} else if n != m.Info().TotalLength() {
		return n, errorsx.Errorf("download failed, missing data %d != %d", n, m.Info().TotalLength())
	}

	if err = m.Tune(TuneAnnounceOnce(tracker.AnnounceOptionEventCompleted), TuneComplete); err != nil {
		log.Println("failed to announce completion", err)
	}

	return n, nil
}

// Downloader returns a ReadSeekCloser for the torrent. blocks until the metadata has been retrieved,
// if that fails (ctx done, tune failure) the returned reader yields the cause as its error.
func Downloader(ctx context.Context, m Torrent, options ...Tuner) io.ReadSeekCloser {
	if err := m.Tune(options...); err != nil {
		return iox.ErrReader(err)
	}

	select {
	case <-m.GotInfo():
	case <-ctx.Done():
		return iox.ErrReader(errorsx.Compact(context.Cause(ctx), ctx.Err()))
	}

	if err := m.Tune(TuneRecordMetadata, TuneAutoDownload, TuneNewConns, TuneAnnounceOnce(tracker.AnnounceOptionEventStarted)); err != nil {
		return iox.ErrReader(err)
	}

	return NewReader(m)
}

// Return a ReadSeeker for the given range
func DownloadRange(ctx context.Context, m Torrent, off int64, length int64, options ...Tuner) (_ io.ReadSeekCloser) {
	if err := m.Tune(options...); err != nil {
		return iox.ErrReader(err)
	}

	select {
	case <-m.GotInfo():
	case <-ctx.Done():
		return iox.ErrReader(errorsx.Compact(context.Cause(ctx), ctx.Err()))
	}

	if err := m.Tune(TuneDownloadRange(off, length), TuneNewConns); err != nil {
		return iox.ErrReader(err)
	}

	d := m.Storage()
	return iox.CloseReadSeeker(io.NewSectionReader(d, off, length), d)
}

func Verify(ctx context.Context, t Torrent) error {
	if err := t.Tune(TuneNewConns); err != nil {
		return err
	}

	select {
	case <-t.GotInfo():
	case <-ctx.Done():
		return errorsx.Compact(context.Cause(ctx), ctx.Err())
	}

	return t.Tune(TuneVerifyFull, TuneComplete)
}

// returns a bitmap of the verified data within the storage implementation.
func VerifyStored(ctx context.Context, md *metainfo.MetaInfo, t io.ReaderAt) (missing *roaring.Bitmap, readable *roaring.Bitmap, _ error) {
	info, err := metainfo.NewInfoFromReader(bytes.NewReader(md.InfoBytes))
	if err != nil {
		return nil, nil, err
	}

	chunks := newChunks(defaultChunkSize, info)
	digests := newDigests(t, func(i int) *metainfo.Piece {
		return new(info.Piece(i))
	}, func(idx int, cause error) func() {
		chunks.Hashed(uint64(idx), cause)
		return func() {}
	})

	digests.EnqueueBitmap(bitmapx.Fill(chunks.pieces))
	digests.Wait()

	chunks.MergeInto(chunks.missing, chunks.failed)
	chunks.FailuresReset()

	return chunks.Clone(chunks.missing), chunks.Read(DownloadedSnapshotSave), nil
}

func zeroTorrent(md Metadata, options ...Tuner) *torrent {
	mu := &sync.RWMutex{}
	chunkcond := sync.NewCond(&sync.Mutex{})
	tmp := &torrent{
		_mu:  mu,
		info: atomicx.PointerOf[metainfo.Info](nil),
		tasks: asynccompute.New(
			func(ctx context.Context, w func(context.Context) error) error { return w(ctx) },
			asynccompute.Backlog[func(context.Context) error](128),
		),
		md: md,
		peers: newPeerPool(32, math.MaxUint64, func(p Peer) peerPriority {
			return 0
		}),
		conns:                   newconnset(2 * defaultMaxEstablishedConns),
		pieceStateChanges:       pubsub.NewPubSub(),
		maxEstablishedConns:     atomicx.Int32(defaultMaxEstablishedConns),
		duplicateRequestTimeout: time.Second,
		pex:                     newPex(),
		storage:                 storage.NewZero(),
		digests:                 new(digests),
		wantpeers:               asyncx.NewWakeup(),
		closed:                  make(chan struct{}),
		lastConnection:          atomicx.Pointer(time.Now()),
		lastActivity:            atomicx.Pointer(time.Now()),
		event:                   &sync.Cond{L: mu},
		chunks:                  newChunks(defaultChunkSize, metainfo.NewInfo(), wcoptCond(chunkcond)),
	}

	*tmp.digests = newDigestsFromTorrent(tmp)

	return tmp
}

func newTorrent(cl *Client, src Metadata, options ...Tuner) *torrent {
	m := &sync.RWMutex{}
	chunkcond := sync.NewCond(&sync.Mutex{})

	t := &torrent{
		md:   src,
		cln:  cl,
		_mu:  m,
		info: atomicx.PointerOf[metainfo.Info](nil),
		tasks: asynccompute.New(
			func(ctx context.Context, w func(context.Context) error) error { return w(ctx) },
			asynccompute.Backlog[func(context.Context) error](128),
		),
		peers: newPeerPool(32, cl.config.PeerMaxAttempts, func(p Peer) peerPriority {
			return bep40PriorityIgnoreError(cl.publicAddr(p.AddrPort), p.AddrPort)
		}),
		conns:                   newconnset(2 * defaultMaxEstablishedConns),
		pieceStateChanges:       pubsub.NewPubSub(),
		storageOpener:           storage.NewClient(langx.FirstNonZero(src.Storage, cl.config.defaultStorage)),
		maxEstablishedConns:     atomicx.Int32(defaultMaxEstablishedConns),
		duplicateRequestTimeout: time.Second,
		chunks:                  newChunks(langx.FirstNonZero(src.ChunkSize, defaultChunkSize), metainfo.NewInfo(), wcoptCond(chunkcond)),
		pex:                     newPex(),
		storage:                 storage.NewZero(),
		digests:                 new(digests),
		wantpeers:               asyncx.NewWakeup(),
		closed:                  make(chan struct{}),
		lastConnection:          atomicx.Pointer(time.Now()),
		lastActivity:            atomicx.Pointer(time.Now()),
		idleTimeout:             cl.config.idleTimeout,
		event:                   &sync.Cond{L: m},
	}
	*t.digests = newDigestsFromTorrent(t)
	if err := t.setInfoBytes(src.InfoBytes); err != nil {
		log.Println("encountered an error setting info bytes", len(src.InfoBytes), err)
	}

	if err := t.Tune(options...); err != nil {
		log.Println("encountered an error tuning torrent", err)
	}

	if err := t.Tune(TuneIdleAutoUnload); err != nil {
		log.Println("encountered an error starting the idle watcher", err)
	}

	return t
}

func newconnset(n int) *conns {
	return &conns{
		m: make(map[*connection]struct{}, n),
	}
}

type conns struct {
	_m sync.RWMutex
	m  map[*connection]struct{}
}

func (t *conns) insert(c *connection) {
	t._m.Lock()
	defer t._m.Unlock()
	t.m[c] = struct{}{}
}

func (t *conns) delete(c *connection) (int, bool) {
	t._m.Lock()
	defer t._m.Unlock()
	olen := len(t.m)
	delete(t.m, c)
	nlen := len(t.m)
	return nlen, olen != nlen
}

func (t *conns) filtered(ignore func(*connection) bool) (ret []*connection) {
	t._m.RLock()
	defer t._m.RUnlock()
	ret = make([]*connection, 0, len(t.m))
	for conn := range t.m {
		if ignore(conn) {
			continue
		}
		ret = append(ret, conn)
	}
	return ret
}

func (t *conns) list() (ret []*connection) {
	t._m.RLock()
	defer t._m.RUnlock()
	ret = make([]*connection, 0, len(t.m))
	for conn := range t.m {
		ret = append(ret, conn)
	}
	return ret
}

func (t *conns) length() int {
	t._m.RLock()
	defer t._m.RUnlock()
	return len(t.m)
}

// Maintains state of torrent within a Client.
type torrent struct {
	// Torrent-level aggregate statistics. First in struct to ensure 64-bit
	// alignment. See #262.
	stats ConnStats

	md               Metadata
	numReceivedConns int64

	cln *Client
	_mu *sync.RWMutex
	// Name used if the info name isn't available. Should be cleared when the
	// Info does become available.
	nameMu sync.RWMutex

	// How long to avoid duplicating a pending request.
	duplicateRequestTimeout time.Duration

	closed chan struct{}

	// Values are the piece indices that changed.
	pieceStateChanges *pubsub.PubSub

	// The storage to open when the info dict becomes available.
	storageOpener *storage.Client
	// Storage for torrent data.
	storage storage.TorrentImpl

	// The info dict. nil if we don't have it (yet).
	info  *atomic.Pointer[metainfo.Info]
	files []*File

	// Active peer connections, running message stream loops. TODO: Make this
	// open (not-closed) connections only.
	conns *conns

	// maxEstablishedConns is read from every connection-setup goroutine
	// (addConnection) and written from TuneMaxConnections, which runs on
	// whatever arbitrary goroutine calls Tune - atomic rather than a plain
	// int guarded by t._mu, since none of TuneMaxConnections/addConnection
	// otherwise touch that lock.
	maxEstablishedConns *atomic.Int32

	// Reserve of peers to connect to. A peer can be both here and in the
	// active connections if we're told about the peer after connecting with
	// them. That encourages us to reconnect to peers that are well known in
	// the swarm.
	peers peerPool
	// broadcast when peers become wanted, see updateWantPeersEvent. waiters sample the generation before
	// checking wantPeers so a broadcast is never lost.
	wantpeers *asyncx.Wakeup

	// rare one off background work, shutdown with the torrent.
	tasks *asynccompute.Pool[func(context.Context) error]

	readabledataavailable atomic.Bool

	// set once the info is available or the torrent is closed, see GotInfo.
	gotinfo chansync.SetOnce

	// set by the first Client.Start of the torrent. the client also loads torrents on its own
	// (a peer connecting, a dht announce) to seed them, those loads do not set it, so the first
	// Start of a torrent loaded that way is still the one that added it.
	started atomic.Bool

	// The bencoded bytes of the info dict. This is actively manipulated if
	// the info bytes aren't initially available, and we try to fetch them
	// from peers.
	// the pieces are tracked by the buffer, it is allocated once a peer reports the size.
	metadata metadatabuf
	// set while a connection is completing the metadata from the pieces.
	metadataCompleting atomic.Bool

	// chunks management tracks the current status of the different chunks
	chunks *chunks

	// digest management determines if pieces are valid.
	digests *digests

	// peer exchange for the current torrent
	pex *pex

	// last time a peer connection was established.
	lastConnection *atomic.Pointer[time.Time]

	// last time the torrent made progress: a connection was established or dropped,
	// or a piece was validated. drives idle unloading.
	lastActivity *atomic.Pointer[time.Time]

	// how long the torrent may be inactive before it is unloaded, zero disables.
	// cloned from the client config when the torrent is created.
	idleTimeout time.Duration

	// signal events on this torrent.
	event *sync.Cond

	// BEP19 webseed (HTTP mirror) chunk sources, one per url-list/ws= entry.
	webseedOnce   sync.Once
	webseedCancel context.CancelFunc
	webseedMu     sync.RWMutex
	webseeds      []*webseedWorker
}

// Returns a Reader bound to the torrent's data. All read calls block until
// the data requested is actually available.
func (t *torrent) Storage() storage.TorrentImpl {
	return newBlockingReader(t.storage, t.chunks, t.digests, t.closed)
}

// Metadata provides enough information to lookup the torrent again.
func (t *torrent) Metadata() Metadata {
	t.nameMu.RLock()
	defer t.nameMu.RUnlock()
	dup := t.md
	return dup
}

// Tune the settings of the torrent.
func (t *torrent) Tune(tuning ...Tuner) error {
	for _, opt := range tuning {
		if err := opt(t); err != nil {
			return err
		}
	}

	return nil
}

func (t *torrent) _lock(depth int) {
	// updated := atomic.AddUint64(&t.lcount, 1)
	// log.Output(depth, fmt.Sprintf("t(%p) lock initiated - %d", t, updated))
	t._mu.Lock()
	// log.Output(depth, fmt.Sprintf("t(%p) lock completed - %d", t, updated))
}

func (t *torrent) _unlock(depth int) {
	// updated := atomic.AddUint64(&t.ucount, 1)
	// log.Output(depth, fmt.Sprintf("t(%p) unlock initiated - %d", t, updated))
	t._mu.Unlock()
	// log.Output(depth, fmt.Sprintf("t(%p) unlock completed - %d", t, updated))
}

func (t *torrent) _rlock(depth int) {
	// updated := atomic.AddUint64(&t.lcount, 1)
	// l2.Output(depth, fmt.Sprintf("t(%p) rlock initiated - %d", t, updated))
	t._mu.RLock()
	// l2.Output(depth, fmt.Sprintf("t(%p) rlock completed - %d", t, updated))
}

func (t *torrent) _runlock(depth int) {
	// updated := atomic.AddUint64(&t.ucount, 1)
	// l2.Output(depth, fmt.Sprintf("t(%p) unlock initiated - %d", t, updated))
	t._mu.RUnlock()
	// l2.Output(depth, fmt.Sprintf("t(%p) unlock completed - %d", t, updated))
}

func (t *torrent) lock() {
	t._lock(3)
}

func (t *torrent) unlock() {
	t._unlock(3)
}

func (t *torrent) rLock() {
	t._rlock(3)
}

func (t *torrent) rUnlock() {
	t._runlock(3)
}

// Returns a channel that is closed when the Torrent is closed.
func (t *torrent) Closed() <-chan struct{} {
	return t.closed
}

// KnownSwarm returns the known subset of the peers in the Torrent's swarm, including active,
// pending, and half-open peers.
func (t *torrent) KnownSwarm() (ks []Peer) {
	// Add pending peers to the list
	t.peers.Each(func(peer Peer) {
		ks = append(ks, peer)
	})

	// Add active peers to the list
	for _, conn := range t.conns.list() {
		ks = append(ks, NewPeer(
			conn.PeerID,
			conn.remoteAddr,
			PeerOptionSource(conn.Discovery),
			// > If the connection is encrypted, that's certainly enough to set SupportsEncryption.
			// > But if we're not connected to them with an encrypted connection, I couldn't say
			// > what's appropriate. We can carry forward the SupportsEncryption value as we
			// > received it from trackers/DHT/PEX, or just use the encryption state for the
			// > connection. It's probably easiest to do the latter for now.
			// https://github.com/anacrolix/torrent/pull/188
			PeerOptionEncrypted(conn.headerEncrypted),
		))
	}

	return ks
}

func (t *torrent) setChunkSize(size uint64) {
	t.md.ChunkSize = size
	resetChunks(t.chunks, size, langx.FirstNonZero(t.info.Load(), metainfo.NewInfo()))
}

// There's a connection to that address already. Only checks established
// connections - initiateConn's only caller passes a peer that PopMax just
// atomically reserved, so the pool itself already guarantees no other
// in-flight dial exists for that address.
func (t *torrent) addrActive(p Peer) bool {
	for _, c := range t.conns.list() {
		if c.remoteAddr.Compare(p.AddrPort) == 0 {
			return true
		}
	}

	return false
}

func (t *torrent) unclosedConnsAsSlice() (ret []*connection) {
	return t.conns.filtered(func(c *connection) bool { return c.closed.Load() })
}

func (t *torrent) addPeersLocked(pp []Peer) {
	t.lock()
	defer t.unlock()
	t.addPeers(pp...)
}

func (t *torrent) addPeers(peers ...Peer) (total int) {
	for _, p := range peers {
		total += t.addPeer(p)
	}

	return total
}

func (t *torrent) addPeer(p Peer) int {
	select {
	case <-t.closed:
		t.cln.config.debug().Printf("torrent.addPeer closed")
		return 0
	default:
	}

	if t.peers.Add(p) {
		return 0
	}

	defer t.openNewConns()

	for t.peers.Len() > t.cln.config.TorrentPeersHighWater {
		if _, ok := t.peers.DeleteMin(); ok {
			metrics.Add("excess reserve peers discarded", 1)
		}
	}

	return 1
}

func (t *torrent) invalidateMetadata() {
	t.metadata.Reset()
	t.nameMu.Lock()
	t.info.Store(nil)
	t.nameMu.Unlock()
}

func (t *torrent) saveMetadataPiece(index int, data []byte) {
	if t.haveInfo() {
		return
	}

	if _, err := t.metadata.WriteAt(data, int64(metadataBlockSize*index)); err != nil {
		t.cln.config.warn().Printf("%s: ignoring metadata piece %d: %v\n", t, index, err)
		return
	}
}

func (t *torrent) setInfo(info *metainfo.Info) (err error) {
	if err := validateInfo(info); err != nil {
		return fmt.Errorf("bad info: %s", err)
	}

	if t.storageOpener != nil {
		t.storage, err = t.storageOpener.OpenTorrent(info, t.md.ID)
		if err != nil {
			return fmt.Errorf("error opening torrent storage: %T - %s", t.storageOpener, err)
		}
	}

	t.nameMu.Lock()
	t.info.Store(info)
	t.md.InfoBytes = t.metadata.Bytes()
	t.setChunkSize(langx.FirstNonZero(t.md.ChunkSize, defaultChunkSize))
	t.nameMu.Unlock()

	t.initFiles()

	return nil
}

func (t *torrent) onSetInfo() {
	for _, conn := range t.conns.list() {
		if err := conn.resetclaimed(); err != nil {
			t.cln.config.info().Println(errorsx.Wrap(err, "closing connection"))
			conn.Close()
		}
	}

	t.gotinfo.Set()
	t.event.Broadcast()
	t.updateWantPeersEvent()
	t.startWebseeds()
}

// Called when metadata for a torrent becomes available.
func (t *torrent) setInfoBytes(b []byte) error {
	var info metainfo.Info

	if len(b) == 0 {
		return nil
	}

	if id := int160.FromHashedBytes(b); !id.Equal(t.md.ID) {
		return errorsx.Errorf("info bytes have wrong hash %d %s != %s", len(b), id.String(), t.md.ID.String())
	}

	if err := bencode.Unmarshal(b, &info); err != nil {
		return fmt.Errorf("error unmarshalling info bytes: %s", err)
	}

	if err := t.setInfo(&info); err != nil {
		return err
	}

	t.metadata.Fill(b, metadataBlockSize)
	// only the storage changed here (setInfo opens it), and digests may already
	// have workers running against this exact pointer - so rebind the reader
	// instead of replacing the struct underneath them.
	t.digests.rebind(t.storage)

	t.onSetInfo()

	return nil
}

// TODO: Propagate errors to disconnect peer.
func (t *torrent) setMetadataSize(bytes int) (err error) {

	if t.haveInfo() {
		// We already know the correct metadata size.
		return nil
	}

	if bytes <= 0 || bytes > 16*bytesx.MiB { // arbitrary limit
		return errorsx.New("bad size")
	}

	// the size is set by the first peer to report it, connections report it concurrently.
	t.metadata.Allocate(bytes, metadataBlockSize)

	return nil
}

// newMetadataExtensionMessage builds a metadata extension message, the payload of a data message is the piece
// read from the metadata. if the piece cannot be read the peer is rejected instead.
func (t *torrent) newMetadataExtensionMessage(c *connection, msgType int, piece int) btprotocol.Message {
	d := map[string]int{
		"msg_type": msgType,
		"piece":    piece,
	}

	if msgType != btprotocol.DataMetadataExtensionMsgType {
		return btprotocol.NewExtended(c.PeerExtensionIDs[btprotocol.ExtensionNameMetadata], bencode.MustMarshal(d))
	}

	d["total_size"] = t.metadata.Len()
	header := bencode.MustMarshal(d)
	data := io.NewSectionReader(&t.metadata, int64(metadataBlockSize*piece), int64(t.metadata.PieceSize(piece)))

	p := bytes.NewBuffer(make([]byte, 0, len(header)+metadataBlockSize))
	p.Write(header)
	if _, err := p.ReadFrom(data); err != nil {
		d = map[string]int{
			"msg_type": btprotocol.RejectMetadataExtensionMsgType,
			"piece":    piece,
		}
		return btprotocol.NewExtended(c.PeerExtensionIDs[btprotocol.ExtensionNameMetadata], bencode.MustMarshal(d))
	}

	return btprotocol.NewExtended(c.PeerExtensionIDs[btprotocol.ExtensionNameMetadata], p.Bytes())
}

func (t *torrent) haveInfo() bool {
	return t.info.Load() != nil
}

func (t *torrent) usualPieceSize() int {
	return int(t.info.Load().PieceLength)
}

func (t *torrent) close() error {
	defer t.event.Broadcast()
	// wake the readers waiting on data, they observe the closed torrent and return.
	defer t.chunks.cond.Broadcast()

	t.lock()
	defer t.unlock()

	select {
	case <-t.closed:
		return nil
	default:
		close(t.closed)
		t.gotinfo.Set()
		t.wantpeers.Close() // wakes the announcers so they stop.
		go t.tasks.Close()  // not waited on, close holds the torrent lock and a task can be waiting for it.
	}

	t.stopWebseeds()

	for _, conn := range t.conns.list() {
		conn.Close()
	}

	func() {
		if t.storage == nil {
			return
		}

		t.storage.Close()
	}()

	return nil
}

func (t *torrent) writeChunk(piece int, begin int64, data []byte) (err error) {
	info := t.info.Load()

	if len(data) > int(info.PieceLength) {
		return fmt.Errorf("long write")
	}

	// calculate offset for chunk
	offset := (info.PieceLength * int64(piece)) + begin

	n, err := t.storage.WriteAt(data, offset)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}

	return err
}

func (t *torrent) pieceLength(piece uint64) btprotocol.Integer {
	info := t.info.Load()

	if info.PieceLength == 0 {
		// There will be no variance amongst pieces. Only pain.
		return 0
	}

	if piece == t.chunks.pieces-1 {
		ret := btprotocol.Integer(info.TotalLength() % info.PieceLength)
		if ret == 0 {
			return btprotocol.Integer(info.PieceLength)
		}

		return ret
	}
	return btprotocol.Integer(info.PieceLength)
}

// The worst connection is one that hasn't been sent, or sent anything useful
// for the longest. A bad connection is one that usually sends us unwanted
// pieces, or has been in worser half of the established connections for more
// than a minute.
func (t *torrent) worstBadConn() *connection {
	wcs := worseConnSlice{t.unclosedConnsAsSlice()}
	heap.Init(&wcs)
	for wcs.Len() != 0 {
		c := heap.Pop(&wcs).(*connection)
		if c.stats.ChunksReadWasted.Int64() >= 6 && c.stats.ChunksReadWasted.Int64() > c.stats.ChunksReadUseful.Int64() {
			return c
		}
		// If the connection is in the worst half of the established
		// connection quota and is older than a minute.
		if wcs.Len() >= (int(t.maxEstablishedConns.Load())+1)/2 {
			// Give connections 1 minute to prove themselves.
			if time.Since(c.completedHandshake) > time.Minute {
				return c
			}
		}
	}
	return nil
}

func (t *torrent) incrementReceivedConns(c *connection, delta int64) {
	if c.Discovery == peerSourceIncoming {
		atomic.AddInt64(&t.numReceivedConns, delta)
	}
}

func (t *torrent) openNewConns() {
	var (
		ok     bool
		popped prioritizedPeer
	)

	// log.Println("opening new connections initiated", t.md.ID)
	// defer log.Println("opening new connections completed", t.md.ID)

	// dialing uses up the pool of peers, when it runs low the dht announcer has to find more. it is only
	// woken when the torrent is added and when its info arrives otherwise, so a torrent that lost its
	// peers later on waited out the whole announce interval. the announcer rate limits itself.
	defer t.updateWantPeersEvent()

	for {
		if !t.wantConns() {
			t.cln.config.debug().Println("openNewConns: connections not wanted")
			// log.Println("openNewConns: connections not wanted")
			return
		}

		if popped, ok = t.peers.PopMax(); !ok {
			t.cln.config.debug().Println("openNewConns: no peers")
			// log.Println("openNewConns: no peers")
			return
		}

		// final guard against connecting to ourselves and triggering a ban.
		if t.cln.listening(popped.p.AddrPort) {
			t.cln.config.debug().Printf("openNewConns: skipping our own address %s\n", popped.p.AddrPort)
			continue
		}

		t.cln.config.debug().Printf("%p initiating connection to peer %s\n", t, popped.p.AddrPort)
		// log.Printf("%p initiating connection to peer %s\n", t, popped.p.AddrPort)
		t.initiateConn(context.Background(), popped.p)
	}
}

// Non-blocking read. Client lock is not required.
func (t *torrent) readAt(b []byte, off int64) (n int, err error) {
	return t.storage.ReadAt(b, off)
}

// Returns an error if the metadata was completed, but couldn't be set for
// some reason. Blame it on the last peer to contribute.
func (t *torrent) maybeCompleteMetadata(c *connection) error {
	if !t.metadata.Complete() {
		// Don't have enough metadata pieces.
		t.cln.config.debug().Printf("seeding(%t) %s: missing metadata from peers\n", t.seeding(), t)
		return nil
	}

	// every connection that delivers the last piece lands here, only one completes the metadata.
	// a failed attempt releases the guard so the pieces can be fetched again.
	if !t.metadataCompleting.CompareAndSwap(false, true) {
		return nil
	}
	defer t.metadataCompleting.Store(false)

	if t.haveInfo() {
		return nil
	}

	if err := t.setInfoBytes(t.metadata.Bytes()); err != nil {
		t.invalidateMetadata()
		return fmt.Errorf("error setting info bytes: %s", err)
	}

	t.chunks.fill(t.chunks.missing, uint64(t.chunks.cmaximum))
	t.cln.config.debug().Printf("seeding(%t) %s: received metadata from peers\n", t.seeding(), t)

	return nil
}

func (t *torrent) needData() bool {
	select {
	case <-t.closed:
		return false
	default:
	}

	if !t.haveInfo() {
		return true
	}

	return t.chunks.Incomplete()
}

func (t *torrent) dropConnection(c *connection) {
	t.touch()

	if t.deleteConnection(c) {
		t.openNewConns()
	}

	t.event.Broadcast()
}

// Returns true if connection is removed from torrent.Conns.
func (t *torrent) deleteConnection(c *connection) (ret bool) {
	t.pex.dropped(c)
	c.Close()
	// l2.Printf("closed c(%p) - pending(%d)\n", c, len(c.requests))
	nlen, ret := t.conns.delete(c)

	if nlen == 0 {
		t.assertNoPendingRequests()
	}

	return ret
}

func (t *torrent) assertNoPendingRequests() {
	if n := t.chunks.Read(rcoptCardinality(t.chunks.inflight)); n != 0 {
		t.cln.config.errors().Printf("still expecting %d requests c(%p)", n, t.chunks)
	}
}

func (t *torrent) wantPeers() (b bool) {
	select {
	case <-t.closed:
		return false
	default:
	}

	if peers := t.peers.Len(); peers > t.cln.config.TorrentPeersHighWater {
		return false
	} else if peers <= t.cln.config.TorrentPeersLowWater {
		return true
	}

	return t.needData() || t.seeding()
}

// wakes everything waiting for peers to be wanted, see wantpeers.
func (t *torrent) updateWantPeersEvent() {
	if t.wantPeers() {
		t.wantpeers.Broadcast()
	}
}

// Returns whether the client should make effort to seed the torrent.
func (t *torrent) seeding() bool {
	select {
	case <-t.closed:
		return false
	default:
	}

	if !t.cln.config.Seed {
		return false
	}

	if !t.haveInfo() {
		return false
	}

	// check if we have determined if readable data available.
	// if not, check and store the result.
	if t.readabledataavailable.Load() {
		return true
	}

	t.readabledataavailable.Store(t.chunks.Readable() > 0)

	return t.readabledataavailable.Load()
}

// Adds peers revealed in an announce until the announce ends, or we have
// enough peers.
func (t *torrent) consumeDhtAnnouncePeers(ctx context.Context, pvs <-chan dht.PeersValues) {
	for {
		select {
		case v, ok := <-pvs:
			if !ok {
				t.cln.config.debug().Println(t.md.ID, "peer events completed")
				trace.Logf(ctx, "dht.peers", "completed infohash=%s", t.md.ID)
				return
			}

			peers := slicesx.MapTransform(func(cp dht.Peer) Peer {
				return NewPeer(
					int160.Zero(),
					cp.AddrPort,
					PeerOptionSource(peerSourceDhtGetPeers),
				)
			}, slicesx.Filter(func(v dht.Peer) bool { return v.Port() != 0 }, v.Peers...)...)

			t.cln.config.debug().Println("adding peers", len(peers))
			// only counts, the addresses belong to other peers.
			trace.Logf(ctx, "dht.peers", "received=%d usable=%d", len(v.Peers), len(peers))
			t.addPeersLocked(peers)
		case <-ctx.Done():
			return
		}
	}
}

func (t *torrent) announceToDht(ctx context.Context, s *dht.Server, impliedPort bool) error {
	ctx, done := context.WithTimeout(ctx, 5*time.Minute)
	defer done()

	ps, err := s.AnnounceTraversal(ctx, t.md.ID, impliedPort)
	if err != nil {
		return err
	}

	defer ps.Close()
	go t.consumeDhtAnnouncePeers(ctx, ps.Peers)

	// the announce is done once the traversal and announce_peer have completed, the timeout is only the upper bound.
	select {
	case <-t.closed:
	case <-ps.Finished():
	case <-ctx.Done():
		return context.Cause(ctx)
	}

	return nil
}

func (t *torrent) dhtAnnouncer(s *dht.Server) {
	if !s.Available() {
		return
	}

	// a task for the lifetime of the announcer, the dht announces run nested under it. it is only
	// recorded when the announcer starts during a trace capture, the events still carry its id otherwise.
	ctx, loop := trace.NewTask(context.Background(), "torrent.dht.announcer")
	defer loop.End()
	trace.Logf(ctx, "torrent.infohash", "%s", t.md.ID.String())

	var (
		errdelay = time.Duration(0) // for the first run 0 delay to immediately find peers
		// nodes expire announced peers after about 30 minutes (BEP 5), announcing more often only adds traffic.
		interval = 30 * time.Minute
		// peers wanted does not restart an announce sooner than this after the last one started.
		minspacing = 5 * time.Minute
		failures   = backoffx.New(backoffx.Exponential(time.Minute), backoffx.Maximum(15*time.Minute))
		attempt    = 0
		started    time.Time
	)

	seen := t.wantpeers.Generation()
	for {
		t.cln.config.debug().Println("dht ancouncer waiting for peers event", s.DynamicAddrPort(), t.md.ID)
		switch err := asyncx.WaitFor(ctx, t.wantpeers, seen, errdelay); {
		case errors.Is(err, asyncx.ErrWakeupClosed):
			trace.Logf(ctx, "dht.announcer", "torrent closed addr=%s infohash=%s", s.DynamicAddrPort(), t.md.ID)
			return
		case err == nil:
			t.cln.config.debug().Println("dht ancouncing peers wanted event", s.DynamicAddrPort(), t.md.ID)
			trace.Logf(ctx, "dht.announcer", "peers wanted addr=%s infohash=%s", s.DynamicAddrPort(), t.md.ID)

			// wanting peers is common, the swarm of the last traversal is still the best answer for a while.
			if wait := minspacing - time.Since(started); wait > 0 {
				trace.Logf(ctx, "dht.announcer", "too soon after the last announce, waiting=%s infohash=%s", wait, t.md.ID)
				if err := asyncx.BlockUntil(ctx, t.wantpeers, wait); errors.Is(err, asyncx.ErrWakeupClosed) {
					trace.Logf(ctx, "dht.announcer", "torrent closed addr=%s infohash=%s", s.DynamicAddrPort(), t.md.ID)
					return
				}
			}
		default:
			trace.Logf(ctx, "dht.announcer", "delay elapsed addr=%s infohash=%s", s.DynamicAddrPort(), t.md.ID)
		}

		// before the work, a wake that happens while announcing is not lost and the next wait returns immediately.
		seen = t.wantpeers.Generation()

		// private torrents only find peers through their trackers, announcing the infohash to the public dht leaks it.
		// the info may not be available when the announcer starts (magnets), so check on every pass.
		if info := t.Info(); info != nil && langx.Zero(info.Private) {
			trace.Logf(ctx, "dht.announcer", "private torrent, not announcing infohash=%s", t.md.ID)
			return
		}

		t.stats.DHTAnnounce.Add(1)
		started = time.Now()

		if err := t.announceToDht(ctx, s, false); err == nil {
			attempt = 0
			errdelay = interval + backoffx.Random(interval/10) // when we succeeded wait unless a wantPeersEvent comes in.
			trace.Logf(ctx, "dht.announce.result", "outcome=%s next=%s addr=%s infohash=%s", traceDHTOutcome(err), errdelay, s.DynamicAddrPort(), t.md.ID)
			t.cln.config.debug().Println("dht ancouncing completed", s.DynamicAddrPort(), t.md.ID)
			t.openNewConns()
			continue
		} else if errors.Is(err, dht.ErrDHTNoInitialNodes) {
			t.cln.config.errors().Println(t, err)
			errdelay = time.Minute
			trace.Logf(ctx, "dht.announce.result", "outcome=%s next=%s infohash=%s", traceDHTOutcome(err), errdelay, t.md.ID)
			continue
		} else {
			t.cln.config.errors().Println(t, errorsx.Wrap(err, "error announcing to DHT"))
			errdelay = failures.Backoff(attempt)
			attempt++
			trace.Logf(ctx, "dht.announce.result", "outcome=%s next=%s infohash=%s", traceDHTOutcome(err), errdelay, t.md.ID)
			continue
		}
	}
}

func (t *torrent) Stats() Stats {
	t.rLock()
	defer t.rUnlock()
	return t.statsLocked()
}

func (t *torrent) statsLocked() (ret Stats) {
	conns := t.conns.list()
	ret.Seeding = t.seeding()
	ret.ActivePeers = len(conns)
	ret.Seeders = slicesx.Reduce(0, func(sum int, c *connection) int {
		if c.peerSentHaveAll.Load() {
			return sum + 1
		}
		return sum
	}, conns...)

	ret.PendingPeers, ret.HalfOpenPeers = t.peers.Stats()
	ret.LastConnection = langx.Zero(t.lastConnection.Load())
	ret.LastActivity = langx.Zero(t.lastActivity.Load())
	t.chunks.Read(rcoptSnapshot(&ret))

	// TODO: these can be moved to the connections directly.
	// moving it will reduce the need to iterate the connections
	// to compute the stats.
	ret.MaximumAllowedPeers = int(t.maxEstablishedConns.Load())

	ret.TotalPeers = t.numTotalPeers()

	ret.ConnStats = t.stats.Copy()

	t.webseedMu.RLock()
	for _, w := range t.webseeds {
		ret.Webseeds++
		ret.WebseedBytes += w.bytesFetched.Load()
		ret.WebseedChunks += w.chunksFetched.Load()
		ret.WebseedErrors += w.errors.Load()
	}
	t.webseedMu.RUnlock()

	return ret
}

// The total number of peers in the torrent.
func (t *torrent) numTotalPeers() int {
	peers := make(map[netip.AddrPort]struct{})

	for _, c := range t.conns.list() {
		if c == nil {
			continue
		}

		ra := c.conn.RemoteAddr()
		if ra == nil {
			// It's been closed and doesn't support RemoteAddr.
			continue
		}
		peers[c.remoteAddr] = struct{}{}
	}

	t.peers.Each(func(peer Peer) {
		peers[peer.AddrPort] = struct{}{}
	})

	return len(peers)
}

// Reconcile bytes transferred before connection was associated with a
// torrent.
func (t *torrent) reconcileHandshakeStats(c *connection) {
	if c.stats != (ConnStats{
		// Handshakes should only increment these fields:
		BytesWritten: c.stats.BytesWritten,
		BytesRead:    c.stats.BytesRead,
	}) {
		panic("bad stats")
	}
	c.postHandshakeStats(func(cs *ConnStats) {
		cs.BytesRead.Add(c.stats.BytesRead.Int64())
		cs.BytesWritten.Add(c.stats.BytesWritten.Int64())
	})
	c.reconciledHandshakeStats = true
}

// Returns true if the connection is added.
func (t *torrent) addConnection(c *connection) (err error) {
	var (
		dropping []*connection
	)

	select {
	case <-t.closed:
		return errorsx.New("torrent closed")
	default:
	}

	for _, c0 := range t.conns.list() {
		if c.PeerID != c0.PeerID {
			continue
		}

		if !t.cln.config.dropDuplicatePeerIds {
			continue
		}

		if left, ok := c.hasPreferredNetworkOver(c0); ok && left {
			dropping = append(dropping, c0)
		} else {
			return errorsx.New("existing connection preferred")
		}
	}

	if tot, max := t.conns.length(), int(t.maxEstablishedConns.Load()); tot >= max {
		c := t.worstBadConn()
		if c == nil {
			return errorsx.Errorf("don't want conns %d >= %d", tot, max)
		}

		dropping = append(dropping, c)
	}

	t.conns.insert(c)
	t.pex.added(c)

	t.lock()
	defer t.unlock()

	for _, d := range dropping {
		t.dropConnection(d)
	}

	t.cln.config.debug().Printf("added connections c(%p)\n", c)
	return nil
}

func (t *torrent) wantConns() bool {
	select {
	case <-t.closed:
		return false
	default:
	}

	// once we have everything there is nothing to gain from dialing out. the peers we find are mostly
	// seeders, which have nothing for us and drop the connection straight away, and we are dialing
	// them again as soon as the peer pool refills. incoming connections are still accepted for seeding.
	if !t.needData() {
		return false
	}

	if _, half := t.peers.Stats(); half >= t.cln.config.halfOpenConnsPerTorrent {
		return false
	}

	if t.conns.length() >= int(t.maxEstablishedConns.Load()) {
		return false
	}

	return true
}

// Start the process of connecting to the given peer for the given torrent if
// appropriate.
func (t *torrent) initiateConn(ctx context.Context, peer Peer) {
	if t.cln.config.dht.ID(peer.AddrPort).Cmp(peer.ID) == 0 {
		t.cln.config.debug().Println("skipping connection to self based on peer id")
		return
	}

	// ignore connections to self.
	if pubaddr := t.cln.publicAddr(peer.AddrPort); netx.CmpAddrPort(pubaddr, peer.AddrPort) == 0 {
		t.cln.config.debug().Println("skipping connection to self based on address", pubaddr, peer.AddrPort)
		return
	}

	if t.addrActive(peer) {
		return
	}

	go func() {
		defer t.openNewConns()

		var (
			timedout errorsx.Timeout
		)

		t.peers.Loaned(peer)

		// outgoing connections are bounded by the dial pool, there is no dial rate limit.
		if err := t.cln.outgoingConnection(ctx, t, peer); err == nil {
			t.cln.config.debug().Printf("outgoing connection completed\n")
			return
		} else if errors.As(err, &timedout) {
			t.cln.config.debug().Printf("timeout detected, retrying %T - %v - %s - %t\n", err, err, timedout.Timedout(), peer.Trusted)
			time.Sleep(timedout.Timedout())
			return
		} else if errorsx.Ignore(err, context.DeadlineExceeded, context.Canceled) != nil {
			t.cln.config.debug().Printf("outgoing connection failed %T - %v\n", errorsx.Compact(errorsx.Unwrap(err), err), err)
			return
		} else {
			t.cln.config.debug().Printf("outgoing connection retrying %T - %v\n", errorsx.Compact(errorsx.Unwrap(err), err), err)
			return
		}
	}()
}

func (t *torrent) dialTimeout() time.Duration {
	return reducedDialTimeout(t.cln.config.MinDialTimeout, t.cln.config.NominalDialTimeout, t.cln.config.halfOpenConnsPerTorrent, t.peers.Len())
}

func (t *torrent) piece(i int) *metainfo.Piece {
	info := t.info.Load()
	if info == nil {
		return nil
	}

	tmp := info.Piece(i)
	return &tmp
}

// Returns a channel that is closed when the info (.Info()) for the torrent
// has become available.
func (t *torrent) GotInfo() <-chan struct{} {
	return t.gotinfo.Done()
}

// Returns the metainfo info dictionary, or nil if it's not yet available.
func (t *torrent) Info() *metainfo.Info {
	t.rLock()
	defer t.rUnlock()
	return t.info.Load()
}

// private reports whether the torrent is marked private (BEP 27). false until the info is available.
func (t *torrent) private() bool {
	info := t.Info()
	return info != nil && langx.Zero(info.Private)
}

// The completed length of all the torrent data, in all its files. This is
// derived from the torrent info, when it is available.
func (t *torrent) Length() int64 {
	return t.info.Load().TotalLength()
}

func (t *torrent) initFiles() {
	var offset int64
	info := t.info.Load()
	for _, fi := range info.UpvertedFiles() {
		var path []string
		if len(fi.PathUTF8) != 0 {
			path = fi.PathUTF8
		} else {
			path = fi.Path
		}
		t.files = append(t.files, &File{
			t,
			strings.Join(append([]string{info.Name}, path...), "/"),
			offset,
			fi.Length,
			fi,
			// PiecePriorityNone,
		})
		offset += fi.Length
	}
}

// Returns handles to the files in the torrent. This requires that the Info is
// available first.
func (t *torrent) Files() []*File {
	return t.files
}

func (t *torrent) String() string {
	if s := t.md.DisplayName; s != "" {
		return strconv.Quote(s)
	}

	return t.md.ID.String()
}

func (t *torrent) ping(addr net.UDPAddr) {
	if !t.cln.config.dht.Available() {
		return
	}

	qctx, done := context.WithTimeout(context.Background(), time.Second)
	defer done()

	if err := t.tasks.MaybeRun(qctx, func(ctx context.Context) error {
		ret := dht.Ping3S(ctx, t.cln.config.dht, addr.AddrPort(), t.cln.config.dht.ID(addr.AddrPort()))
		if errorsx.Ignore(ret.Err, context.DeadlineExceeded) != nil {
			t.cln.config.debug().Println("failed to ping address", ret.Err)
		}
		return nil
	}); err != nil {
		t.cln.config.debug().Println("failed to queue ping", err)
	}
}
