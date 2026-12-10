package torrent

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/connections"
	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/internal/testx"
	"github.com/james-lawrence/torrent/internal/utpx"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/james-lawrence/torrent/sockets"
	"github.com/james-lawrence/torrent/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestingConfig(t testing.TB, dir string, options ...ClientConfigOption) *ClientConfig {
	return NewDefaultClientConfig(
		metadatafilestore{root: dir},
		storage.NewFile(dir),
		ClientConfigStorageDir(dir),
		ClientConfigCacheDirectory(dir),
		// ClientConfigPortForward(false),
		// ClientConfigPeerID(krpc.RandomID().String()),
		// ClientConfigInfoLogger(log.New(os.Stderr, "[info] ", log.Flags())),
		// ClientConfigDebugLogger(log.New(os.Stderr, "[debug] ", log.Flags())),
		ClientConfigCompose(options...),
	)
}

// TestingClient creates an unbound client from TestingConfig, closed when the test completes.
func TestingClient(t testing.TB, options ...ClientConfigOption) *Client {
	cl, err := NewClient(TestingConfig(t, t.TempDir(), options...))
	require.NoError(t, err)
	t.Cleanup(func() { cl.Close() })
	return cl
}

func Autosocket(t *testing.T) Gateway {
	var (
		bindings []sockets.Socket
	)
	// the tcp port matches the randomly assigned udp port, which may already be
	// in use by tcp elsewhere on the machine. retry with a new udp port when that happens.
	for attempt := 0; ; attempt++ {
		s, err := utpx.New("udp4", "localhost:")
		require.NoError(t, err)

		addr, ok := s.Addr().(*net.UDPAddr)
		if !ok {
			bindings = append(bindings, sockets.New(s, s))
			break
		}

		l, err := net.Listen("tcp4", fmt.Sprintf("localhost:%d", addr.Port))
		if err != nil {
			s.Close()
			require.Less(t, attempt, 10, "unable to find a port free for both udp and tcp: %v", err)
			continue
		}

		bindings = append(bindings, sockets.New(s, s), sockets.New(l, &net.Dialer{}))
		break
	}

	return NewGateway(NewSocketsBind(bindings...))
}

func totalConns(tts []Torrent) (ret int) {
	for _, tt := range tts {
		ret += tt.Stats().ActivePeers
	}
	return
}

// DeprecatedExtractClient - used to extract the underlying client.
func DeprecatedExtractClient(t Torrent) *Client {
	return t.(*torrent).cln
}

func TestTorrentInitialState(t *testing.T) {
	ctx, done := testx.Context(t)
	defer done()
	dir := t.TempDir()
	mi := testutil.GreetingTestTorrent(dir)

	cl, err := NewClient(TestingConfig(t, dir))
	require.NoError(t, err)

	tt, err := New(
		mi.HashInfoBytes(),
		OptionStorage(storage.NewFile(t.TempDir())),
		OptionChunk(2),
		OptionInfo(mi.InfoBytes),
	)
	require.NoError(t, err)
	tor := newTorrent(cl, tt)

	require.Equal(t, uint64(3), tor.chunks.pieces)

	require.NoError(t, Verify(ctx, tor))
	require.Equal(t, uint64(3), tor.chunks.pieces)

	stats := tor.Stats()

	require.Equal(t, 8, stats.Missing)
	require.True(t, tor.chunks.ChunksMissing(0))
	assert.EqualValues(t, chunkSpec{4, 1}, chunkIndexSpec(2, tor.pieceLength(0), btprotocol.Integer(tor.md.ChunkSize)))
}

func TestReducedDialTimeout(t *testing.T) {
	rdir := t.TempDir()
	cfg := NewDefaultClientConfig(
		metadatafilestore{root: rdir},
		storage.NewFile(rdir),
		// ClientConfigBootstrapGlobal,
	)
	for _, _case := range []struct {
		Max             time.Duration
		HalfOpenLimit   int
		PendingPeers    int
		ExpectedReduced time.Duration
	}{
		{cfg.NominalDialTimeout, 40, 0, cfg.NominalDialTimeout},
		{cfg.NominalDialTimeout, 40, 1, cfg.NominalDialTimeout},
		{cfg.NominalDialTimeout, 40, 39, cfg.NominalDialTimeout},
		{cfg.NominalDialTimeout, 40, 40, cfg.NominalDialTimeout / 2},
		{cfg.NominalDialTimeout, 40, 80, cfg.NominalDialTimeout / 3},
		{cfg.NominalDialTimeout, 40, 4000, cfg.NominalDialTimeout / 101},
	} {
		reduced := reducedDialTimeout(cfg.MinDialTimeout, _case.Max, _case.HalfOpenLimit, _case.PendingPeers)
		expected := _case.ExpectedReduced
		if expected < cfg.MinDialTimeout {
			expected = cfg.MinDialTimeout
		}
		if reduced != expected {
			t.Fatalf("expected %s, got %s", _case.ExpectedReduced, reduced)
		}
	}
}

type TestDownloadCancelParams struct {
	LeecherStorageCapacity int64
	Cancel                 bool
}

func DownloadCancelTest(t *testing.T, sb Gateway, lb Gateway, ps TestDownloadCancelParams) {
	ctx, _done := testx.Context(t)
	defer _done()

	greetingTempDir := t.TempDir()
	mi := testutil.GreetingTestTorrent(greetingTempDir)

	cfg := TestingConfig(
		t,
		greetingTempDir,
		ClientConfigSeed(true),
	)
	seeder, err := sb.BindMaybe(NewClient(cfg))
	require.NoError(t, err)
	defer seeder.Close()

	tt, err := NewFromMetaInfo(mi)
	require.NoError(t, err)
	seederTorrent, _, err := seeder.Start(tt)
	require.NoError(t, err)
	require.NoError(t, Verify(ctx, seederTorrent))

	leecherDataDir := t.TempDir()
	defer os.RemoveAll(leecherDataDir)

	lcfg := TestingConfig(
		t,
		leecherDataDir,
	)
	leecher, err := lb.BindMaybe(NewClient(lcfg))
	require.NoError(t, err)
	defer leecher.Close()

	t2, err := NewFromMetaInfo(mi, OptionChunk(2), OptionStorage(storage.NewFile(leecherDataDir)))
	require.NoError(t, err)
	leecherGreeting, added, err := leecher.Start(t2)
	require.NoError(t, err)
	assert.True(t, added)

	_, err = DownloadInto(ctx, io.Discard, leecherGreeting, TuneClientPeer(seeder))
	require.NoError(t, err)
	require.Equal(t, false, leecherGreeting.(*torrent).chunks.ChunksMissing(0))
}

// Ensure that it's an error for a peer to send an invalid have message.
func TestPeerInvalidHave(t *testing.T) {
	cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, t.TempDir())))
	require.NoError(t, err)
	defer cl.Close()
	info := &metainfo.Info{
		PieceLength: 1,
		Pieces:      make([]byte, 20),
		Files:       []metainfo.FileInfo{{Length: 1}},
	}

	ts, err := NewFromInfo(info, OptionStorage(testutil.NewBadStorage()))
	require.NoError(t, err)
	tt, _added, err := cl.Start(ts)
	require.NoError(t, err)
	assert.True(t, _added)
	defer cl.Stop(ts)
	cn := newConnection(cl.config, nil, true, netip.AddrPort{}, &cl.config.extensionbits, cl.LocalPort16(), cl.config.dht.DynamicAddrPort())
	cn.t = tt.(*torrent)
	assert.NoError(t, cn.peerSentHave(0))
	assert.Error(t, cn.peerSentHave(1))
}

// Check that when the listen port is 0, all the protocols listened on have
// the same port, and it isn't zero.
func TestClientDynamicListenPortAllProtocols(t *testing.T) {
	cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, t.TempDir())))
	require.NoError(t, err)
	defer cl.Close()
	port := cl.LocalPort16()
	assert.NotEqualValues(t, 0, port)
	cl.eachListener(func(s sockets.Socket) bool {
		assert.EqualValues(t, port, errorsx.Must(netx.AddrPort(s.Addr())).Port())
		return true
	})
}

func TestSetMaxEstablishedConn(t *testing.T) {
	t.Parallel()

	var tts []Torrent
	mi := testutil.GreetingMetaInfo()
	for range 3 {
		cfg := TestingConfig(t, t.TempDir(), ClientConfigSeed(true))
		cfg.dropDuplicatePeerIds = true
		cfg.Handshaker = connections.NewHandshaker(
			connections.NewFirewall(),
		)
		cl, err := Autosocket(t).BindMaybe(NewClient(cfg))
		require.NoError(t, err)
		defer cl.Close()
		ts, err := NewFromMetaInfo(mi)
		require.NoError(t, err)
		tt, _, err := cl.Start(ts)
		require.NoError(t, err)
		require.NoError(t, tt.Tune(TuneMaxConnections(2)))
		tts = append(tts, tt)
	}

	addPeers := func() {
		for _, tt := range tts {
			for _, _tt := range tts {
				tt.Tune(TuneClientPeer(DeprecatedExtractClient(_tt)))
			}
		}
	}
	waitTotalConns := func(num int) {
		for tot := totalConns(tts); tot != num; tot = totalConns(tts) {
			addPeers()
			log.Println("want", num, "have", tot)
			time.Sleep(time.Millisecond)
		}
	}

	addPeers()
	waitTotalConns(6)
	tts[0].Tune(TuneMaxConnections(1))
	waitTotalConns(4)
	tts[0].Tune(TuneMaxConnections(0))
	waitTotalConns(2)
	tts[0].Tune(TuneMaxConnections(1))
	addPeers()
	waitTotalConns(4)
	tts[0].Tune(TuneMaxConnections(2))
	addPeers()
	waitTotalConns(6)
}

func TestAddMetainfoWithNodes(t *testing.T) {
	cfg := TestingConfig(t, t.TempDir(), ClientConfigSeed(true), ClientConfigDebugLogger(log.Default()))
	// For now, we want to just jam the nodes into the table, without
	// verifying them first. Also the DHT code doesn't support mixing secure
	// and insecure nodes if security is enabled (yet).
	cl, err := Autosocket(t).BindMaybe(NewClient(cfg))
	require.NoError(t, err)
	defer cl.Close()
	sum := func() (ret int64) {
		return cl.config.dht.Stats().OutboundQueriesAttempted
	}
	assert.EqualValues(t, 0, sum())
	ts, err := NewFromMetaInfoFile("metainfo/testdata/issue_65a.torrent")
	require.NoError(t, err)
	tt, _, err := cl.Start(ts)
	require.NoError(t, err)

	assert.Len(t, tt.Metadata().Trackers, 5)
	assert.Len(t, tt.Metadata().DHTNodes, 12)

	require.Eventually(t, func() bool {
		// There are 6 nodes in the torrent file.
		return sum() == 6
	}, time.Minute, time.Millisecond)

}

func TestTuneRecordMetadata(t *testing.T) {
	// ensure we dont panic when shutting down a torrent with record metadata.
	dir := t.TempDir()

	c, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(
		t,
		dir,
		ClientConfigSeed(true),
	)))

	require.NoError(t, err)
	defer c.Close()
	metadata, err := NewFromMagnet("magnet:?xt=urn:btih:ZOCMZQIPFFW7OLLMIC5HUB6BPCSDEOQU")
	require.NoError(t, err)

	digestdl := md5.New()
	dl1, added, err := c.Start(metadata)
	require.NoError(t, err)
	require.True(t, added)
	dctx, done := context.WithCancel(t.Context())
	pending := make(chan error, 1)
	go func() {
		pending <- nil
		dln, err := DownloadInto(dctx, digestdl, dl1)
		require.ErrorIs(t, err, ErrTorrentAttemptedToPersistNilMetadata)
		require.EqualValues(t, 0, dln)
		pending <- err
	}()
	require.NoError(t, <-pending)
	require.NoError(t, c.Stop(metadata))
	require.ErrorIs(t, <-pending, ErrTorrentAttemptedToPersistNilMetadata)
	done()
}
