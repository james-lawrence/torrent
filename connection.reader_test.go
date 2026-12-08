package torrent

import (
	"bytes"
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	pp "github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/cstate"
	"github.com/james-lawrence/torrent/internal/atomicx"
	"github.com/james-lawrence/torrent/metainfo"
)

// TestConnReaderIdleRespectsUploadBackoff proves connreaderidle does not let
// a pending, unrelated peer request (needsupload) bypass an
// already-computed, not-yet-elapsed upload rate-limit backoff
// (uploadavailable). An eager peer that keeps sending requests must not be
// able to starve the seed's own upload rate limiter by repeatedly forcing
// connreaderidle straight back to connreaderactive -> upload() before the
// backoff deadline is reached.
func TestConnReaderIdleRespectsUploadBackoff(t *testing.T) {
	cfg := TestingConfig(t, t.TempDir(), ClientConfigSeed(true))
	cl, err := NewClient(cfg)
	require.NoError(t, err)
	defer cl.Close()

	ts, err := New(metainfo.Hash{})
	require.NoError(t, err)
	tt := newTorrent(cl, ts)
	require.NoError(t, tt.setInfo(&metainfo.Info{
		Pieces:      make([]byte, metainfo.HashSize*3),
		Length:      24 * (1 << 10),
		PieceLength: 8 * (1 << 10),
	}))

	c := cl.newConnection(nil, false, netip.AddrPort{})
	c.setTorrent(tt)
	// a peer request just arrived, exactly what updateRequests() sets on
	// every incoming pp.Request message.
	c.needsupload.Store(true)

	ctx, done := context.WithCancel(t.Context())
	defer done()

	ws := &readerstate{
		connection:       c,
		keepAliveTimeout: 10 * time.Minute,
		chokeduntil:      time.Now().Add(-time.Minute),
		// a rate-limited upload() call just computed a backoff that hasn't
		// elapsed yet.
		uploadavailable: atomicx.Pointer(time.Now().Add(2 * time.Second)),
		seed:            true,
		Idler:           cstate.Idle(ctx, c.upload),
		requestbuffer:   new(bytes.Buffer),
		pool: &sync.Pool{
			New: func() interface{} {
				b := make([]byte, defaultChunkSize)
				return &b
			},
		},
	}
	defer ws.Idler.Stop()

	next := connreaderidle(ws)

	_, bypassed := next.(_connreaderAllowRequests)
	require.False(t, bypassed, "connreaderidle must not bypass a pending upload backoff just because needsupload is set")
}

// TestConnReaderAllowRequestsDoesNotMutateChokeState proves the reader loop
// no longer decides whether to choke/unchoke the peer. That decision is made
// concurrently by the writer loop's _connwriterRequests.determineInterest
// using the exact same condition (seed || chokeduntil.After(now)) - having
// both goroutines write cn.Choked with no synchronization is a data race
// (confirmed via -race: cn.Choked was the highest-frequency race reported
// across repeated runs of TestSocketsBindSockets/TestClientTransferVarious).
// The reader must only read Choked (e.g. in upload()), never write it.
func TestConnReaderAllowRequestsDoesNotMutateChokeState(t *testing.T) {
	cfg := TestingConfig(t, t.TempDir(), ClientConfigSeed(true))
	cl, err := NewClient(cfg)
	require.NoError(t, err)
	defer cl.Close()

	ts, err := New(metainfo.Hash{})
	require.NoError(t, err)
	tt := newTorrent(cl, ts)
	require.NoError(t, tt.setInfo(&metainfo.Info{
		Pieces:      make([]byte, metainfo.HashSize*3),
		Length:      24 * (1 << 10),
		PieceLength: 8 * (1 << 10),
	}))

	c := cl.newConnection(nil, false, netip.AddrPort{})
	c.setTorrent(tt)
	require.True(t, c.Choked.Load(), "sanity: connections start choked")

	ctx, done := context.WithCancel(t.Context())
	defer done()

	ws := &readerstate{
		connection:       c,
		keepAliveTimeout: 10 * time.Minute,
		// seed=true is exactly the condition under which the old reader-side
		// logic would have called Unchoke(), flipping c.Choked to false.
		chokeduntil:     time.Now().Add(-time.Minute),
		uploadavailable: atomicx.Pointer(time.Now()),
		seed:            true,
		Idler:           cstate.Idle(ctx, c.upload),
		requestbuffer:   new(bytes.Buffer),
		pool: &sync.Pool{
			New: func() interface{} {
				b := make([]byte, defaultChunkSize)
				return &b
			},
		},
	}
	defer ws.Idler.Stop()

	_connreaderAllowRequests{readerstate: ws, next: connReaderUpload(ws)}.Update(ctx, nil)

	require.True(t, c.Choked.Load(), "reader loop must not decide choke state - that must be left solely to the writer loop")
}

func TestConnReaderUpload(t *testing.T) {
	t.Run("a request after the queue drained wakes the upload loop", func(t *testing.T) {
		cfg := TestingConfig(t, t.TempDir(), ClientConfigSeed(true))
		cl, err := NewClient(cfg)
		require.NoError(t, err)
		defer cl.Close()

		ts, err := New(metainfo.Hash{})
		require.NoError(t, err)
		tt := newTorrent(cl, ts)
		require.NoError(t, tt.setInfo(&metainfo.Info{
			Pieces:      make([]byte, metainfo.HashSize*3),
			Length:      24 * (1 << 10),
			PieceLength: 8 * (1 << 10),
		}))

		c := cl.newConnection(nil, false, netip.AddrPort{})
		c.setTorrent(tt)
		c.Choked.Store(false)

		// the state left behind by the previous burst of requests, they were all served and
		// the flag was never cleared.
		c.needsupload.Store(true)

		ctx, done := context.WithCancel(t.Context())
		defer done()

		ws := &readerstate{
			connection:       c,
			writer:           newWriterState(c),
			keepAliveTimeout: 10 * time.Minute,
			chokeduntil:      time.Now().Add(-time.Minute),
			uploadavailable:  atomicx.Pointer(time.Now()),
			lograte:          rate.NewLimiter(rate.Inf, 1),
			seed:             true,
			Idler:            cstate.Idle(ctx, c.upload),
			requestbuffer:    new(bytes.Buffer),
			pool: &sync.Pool{
				New: func() interface{} {
					b := make([]byte, defaultChunkSize)
					return &b
				},
			},
		}
		defer ws.Idler.Stop()

		d, err := _connreaderUpload{readerstate: ws}.upload()
		require.NoError(t, err)
		require.Equal(t, time.Minute, d, "sanity: nothing was pending")

		// drain the token from earlier signals so only the next request can provide one.
		select {
		case <-c.upload.Wait():
		default:
		}

		c.updateRequests()

		select {
		case <-c.upload.Wait():
		case <-time.After(time.Second):
			t.Fatal("a new request must wake the upload loop, otherwise it is only served when the idle timer fires")
		}
	})

	t.Run("request whose data cannot be read is dropped and rejected", func(t *testing.T) {
		cfg := TestingConfig(t, t.TempDir(), ClientConfigSeed(true))
		cl, err := NewClient(cfg)
		require.NoError(t, err)
		defer cl.Close()

		ts, err := New(metainfo.Hash{})
		require.NoError(t, err)
		tt := newTorrent(cl, ts)
		require.NoError(t, tt.setInfo(&metainfo.Info{
			Pieces:      make([]byte, metainfo.HashSize*3),
			Length:      24 * (1 << 10),
			PieceLength: 8 * (1 << 10),
		}))

		c := cl.newConnection(nil, false, netip.AddrPort{})
		c.setTorrent(tt)
		c.PeerExtensionBytes.SetBit(pp.ExtensionBitFast)
		// already choked, which makes Choke() a no-op, with the choke window expired so uploads are allowed.
		c.Choked.Store(true)

		// nothing was ever written to storage, so the read for this request comes up short.
		r := newRequest(0, 0, 1024)
		c.cmu().Lock()
		c.PeerRequests[r] = struct{}{}
		c.cmu().Unlock()

		ctx, done := context.WithCancel(t.Context())
		defer done()

		ws := &readerstate{
			connection:       c,
			writer:           newWriterState(c),
			keepAliveTimeout: 10 * time.Minute,
			chokeduntil:      time.Now().Add(-time.Minute),
			uploadavailable:  atomicx.Pointer(time.Now()),
			lograte:          rate.NewLimiter(rate.Inf, 1),
			seed:             true,
			Idler:            cstate.Idle(ctx, c.upload),
			requestbuffer:    new(bytes.Buffer),
			pool: &sync.Pool{
				New: func() interface{} {
					b := make([]byte, defaultChunkSize)
					return &b
				},
			},
		}
		defer ws.Idler.Stop()

		_, err = _connreaderUpload{readerstate: ws}.upload()
		require.NoError(t, err)

		require.Zero(t, c.peerRequestsLen(), "a request that failed to be read must be dropped, otherwise it is retried (and logged) in a tight loop")
		require.NotZero(t, wsBufferLen(ws.writer), "the peer must be told the request was rejected")
	})
}
