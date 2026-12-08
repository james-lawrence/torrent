package torrent_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent"
	"github.com/james-lawrence/torrent/autobind"
	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/james-lawrence/torrent/storage"
	"github.com/james-lawrence/torrent/torrenttestx"
)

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

		cl, err := autobind.NewLoopback(autobind.EnableDHT(torrenttestx.QuickDHT(t))).Bind(
			torrent.NewClient(torrent.TestingConfig(t, dir)),
		)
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
}
