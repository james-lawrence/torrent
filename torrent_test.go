package torrent_test

import (
	"crypto/md5"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/missinggo/pubsub"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent"
	"github.com/james-lawrence/torrent/autobind"
	"github.com/james-lawrence/torrent/bencode"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/internal/md5x"
	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/internal/testx"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/james-lawrence/torrent/storage"
	"github.com/james-lawrence/torrent/torrenttestx"
)

func TestAppendToCopySlice(t *testing.T) {
	orig := []int{1, 2, 3}
	dupe := append([]int{}, orig...)
	dupe[0] = 4
	if orig[0] != 1 {
		t.FailNow()
	}
}

// Check that a torrent containing zero-length file(s) will start, and that
// they're created in the filesystem. The client storage is assumed to be
// file-based on the native filesystem based.
func testEmptyFilesAndZeroPieceLength(t *testing.T, dir string, cfg *torrent.ClientConfig, options ...torrent.Option) {
	var (
		digest = md5.New()
	)
	ctx, done := testx.Context(t)
	defer done()

	cl, err := torrent.Autosocket(t).BindMaybe(torrent.NewClient(cfg))
	require.NoError(t, err)
	defer cl.Close()
	ib, err := bencode.Marshal(metainfo.Info{
		Name:        "empty",
		Length:      0,
		PieceLength: 0,
	})
	require.NoError(t, err)

	ts, err := torrent.NewFromMetaInfo(&metainfo.MetaInfo{
		InfoBytes: ib,
	}, options...)
	require.NoError(t, err)

	fp := filepath.Join(dir, ts.ID.String())
	assert.NoFileExists(t, fp)

	tt, _, err := cl.Start(ts)
	require.NoError(t, err)
	defer cl.Stop(ts)

	n, err := torrent.DownloadInto(ctx, digest, tt)
	require.NoError(t, err)
	require.Equal(t, int64(0), n)
	require.Equal(t, md5x.FormatHex(digest), testx.ReadMD5(fp))
}

func TestEmptyFilesAndZeroPieceLengthWithFileStorage(t *testing.T) {
	dir := t.TempDir()
	cfg := torrent.TestingConfig(
		t,
		dir,
	)
	ci := storage.NewFile(dir)
	defer ci.Close()
	testEmptyFilesAndZeroPieceLength(t, dir, cfg, torrent.OptionStorage(ci))
}

func TestEmptyFilesAndZeroPieceLengthWithMMapStorage(t *testing.T) {
	dir := t.TempDir()
	cfg := torrent.TestingConfig(
		t,
		dir,
	)
	ci := storage.NewMMap(dir)
	defer ci.Close()
	testEmptyFilesAndZeroPieceLength(t, dir, cfg, torrent.OptionStorage(ci))
}

func TestDHTAnnouncer(t *testing.T) {
	t.Parallel()

	t.Run("private torrents are not announced to the dht", func(t *testing.T) {
		dir := t.TempDir()

		// the same content as the public torrent, flagged private so it has its own infohash.
		private := testutil.GreetingMetaInfo()
		info, err := private.UnmarshalInfo()
		require.NoError(t, err)
		flag := true
		info.Private = &flag
		private.InfoBytes, err = metainfo.Encode(info)
		require.NoError(t, err)

		d := torrenttestx.QuickDHT(t)
		gw, err := autobind.NewLoopback().Gateway()
		require.NoError(t, err)
		_, err = gw.Bind(d)
		require.NoError(t, err)
		cl, err := gw.BindMaybe(torrent.NewClient(
			torrent.TestingConfig(t, dir, torrent.ClientConfigDHT(d))))

		require.NoError(t, err)
		defer cl.Close()

		privatemd, err := torrent.NewFromMetaInfo(private, torrent.OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)
		publicmd, err := torrent.NewFromMetaInfo(testutil.GreetingMetaInfo(), torrent.OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		privatet, _, err := cl.Start(privatemd)
		require.NoError(t, err)
		publict, _, err := cl.Start(publicmd)
		require.NoError(t, err)

		// the public torrent shows the announcer is running, once it has announced the private torrent had its chance.
		require.Eventually(t, func() bool {
			stats := publict.Stats()
			return stats.DHTAnnounce.Int64() > 0
		}, 10*time.Second, 10*time.Millisecond)

		stats := privatet.Stats()
		require.Zero(t, stats.DHTAnnounce.Int64())
	})

	t.Run("a finished announce is not repeated right away", func(t *testing.T) {
		dir := t.TempDir()

		d := torrenttestx.QuickDHT(t)
		gw, err := autobind.NewLoopback().Gateway()
		require.NoError(t, err)
		_, err = gw.Bind(d)
		require.NoError(t, err)
		cl, err := gw.BindMaybe(torrent.NewClient(
			torrent.TestingConfig(t, dir, torrent.ClientConfigDHT(d))))

		require.NoError(t, err)
		defer cl.Close()

		md, err := torrent.NewFromMetaInfo(testutil.GreetingMetaInfo(), torrent.OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		tor, _, err := cl.Start(md)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			stats := tor.Stats()
			return stats.DHTAnnounce.Int64() == 1
		}, 10*time.Second, 10*time.Millisecond)

		// an announce that completed waits for its interval, it used to be retried a second later.
		require.Never(t, func() bool {
			stats := tor.Stats()
			return stats.DHTAnnounce.Int64() > 1
		}, 3*time.Second, 50*time.Millisecond)
	})
}

func TestTorrentClose(t *testing.T) {
	t.Parallel()

	t.Run("stopping the torrent closes its subscriptions", func(t *testing.T) {
		dir := t.TempDir()
		info, _, err := testutil.RandomDataTorrent(dir, 64*bytesx.KiB, metainfo.OptionPieceLength(16*bytesx.KiB))
		require.NoError(t, err)

		store := storage.NewFile(dir)
		defer store.Close()

		md, err := torrent.NewFromInfo(info, torrent.OptionStorage(store))
		require.NoError(t, err)

		cl, err := torrenttestx.Autosocket(t).BindMaybe(torrent.NewClient(torrent.TestingConfig(t, dir)))
		require.NoError(t, err)
		defer cl.Close()

		var sub pubsub.Subscription
		_, _, err = cl.Start(md, torrent.TuneSubscribe(&sub))
		require.NoError(t, err)
		defer sub.Close()

		require.NoError(t, cl.Stop(md))

		// anything watching the torrent must observe it stopping, a subscription
		// that stays open after the torrent is gone leaves its watcher waiting forever.
		require.Eventually(t, func() bool {
			select {
			case _, ok := <-sub.Values:
				return !ok
			default:
				return false
			}
		}, 5*time.Second, 10*time.Millisecond)
	})
}
