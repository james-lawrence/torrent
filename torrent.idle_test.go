package torrent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/storage"
)

func TestTorrentIdle(t *testing.T) {
	t.Run("is not idle before the timeout has elapsed", func(t *testing.T) {
		dir := t.TempDir()

		cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, dir, ClientConfigSeed(true), ClientConfigIdleTimeout(time.Minute))))
		require.NoError(t, err)
		defer cl.Close()

		md, err := NewFromMetaInfo(testutil.GreetingMetaInfo(), OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		dl, _, err := cl.Start(md)
		require.NoError(t, err)
		tor := dl.(*torrent)

		tor.touch()

		idle, wait := tor.idle()
		require.False(t, idle)
		require.Greater(t, wait, time.Duration(0))
	})

	t.Run("is idle once the timeout has elapsed without activity", func(t *testing.T) {
		dir := t.TempDir()

		cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, dir, ClientConfigSeed(true), ClientConfigIdleTimeout(time.Minute))))
		require.NoError(t, err)
		defer cl.Close()

		md, err := NewFromMetaInfo(testutil.GreetingMetaInfo(), OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		dl, _, err := cl.Start(md)
		require.NoError(t, err)
		tor := dl.(*torrent)

		tor.lastActivity.Store(new(time.Now().Add(-time.Hour)))

		idle, _ := tor.idle()
		require.True(t, idle)
	})
}
