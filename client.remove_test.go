package torrent_test

import (
	"io"
	"testing"
	"time"

	"github.com/james-lawrence/torrent"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/internal/testx"
	"github.com/james-lawrence/torrent/storage"
	"github.com/james-lawrence/torrent/torrenttest"
	"github.com/james-lawrence/torrent/torrenttestx"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestClientRemove(t *testing.T) {
	const torrentlen = 2 * bytesx.MiB

	t.Run("a removed torrent is not reloaded when a peer reconnects", func(t *testing.T) {
		t.Parallel()

		ctx, done := testx.Context(t)
		defer done()

		sdir := t.TempDir()
		info, _, err := torrenttest.Random(sdir, torrentlen)
		require.NoError(t, err)

		smd, err := torrent.NewFromInfo(info, torrent.OptionStorage(storage.NewFile(sdir)))
		require.NoError(t, err)

		sclient := torrenttestx.QuickClient(t)
		defer sclient.Close()

		stor, _, err := sclient.Start(smd)
		require.NoError(t, err)
		require.NoError(t, torrent.Verify(ctx, stor))

		tclient := torrenttestx.QuickClient(t, torrent.ClientConfigDownloadLimit(rate.NewLimiter(rate.Limit(256*bytesx.KiB), 64*bytesx.KiB)))
		defer tclient.Close()

		lmd, err := torrent.NewFromInfo(info)
		require.NoError(t, err)

		dl, added, err := tclient.Start(lmd, torrent.TuneClientPeer(sclient), torrent.TuneNewConns)
		require.NoError(t, err)
		require.True(t, added)

		go func() { _, _ = torrent.DownloadInto(ctx, io.Discard, dl) }()

		require.Eventually(t, func() bool {
			s := dl.Stats()
			return s.DownloadedOptimistic > 0 && s.Downloaded < torrentlen
		}, 10*time.Second, 10*time.Millisecond, "the transfer must be partially complete before the torrent is removed")

		require.NoError(t, sclient.Remove(smd))

		require.Eventually(t, func() bool {
			s := dl.Stats()
			return s.ActivePeers == 0 && s.Outstanding == 0
		}, 5*time.Second, 10*time.Millisecond, "every request must be released once the torrent is removed: %+v", dl.Stats())
	})
}
