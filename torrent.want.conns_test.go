package torrent

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/storage"
)

func TestTorrentWantConns(t *testing.T) {
	t.Run("wants connections while it needs data", func(t *testing.T) {
		dir := t.TempDir()

		cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, dir)))
		require.NoError(t, err)
		defer cl.Close()

		md, err := NewFromMetaInfo(testutil.GreetingMetaInfo(), OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		dl, _, err := cl.Start(md)
		require.NoError(t, err)
		tor := dl.(*torrent)

		require.True(t, tor.needData())
		require.True(t, tor.wantConns())
	})

	t.Run("does not want connections once it has everything, even when seeding", func(t *testing.T) {
		dir := t.TempDir()

		cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, dir, ClientConfigSeed(true))))
		require.NoError(t, err)
		defer cl.Close()

		md, err := NewFromMetaInfo(testutil.GreetingMetaInfo(), OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		dl, _, err := cl.Start(md)
		require.NoError(t, err)
		tor := dl.(*torrent)

		// everything has arrived and been verified.
		tor.chunks.zero(tor.chunks.missing)
		tor.chunks.zero(tor.chunks.inflight)
		tor.chunks.zero(tor.chunks.unverified)
		tor.readabledataavailable.Store(true)

		require.True(t, tor.seeding(), "sanity: the torrent is seeding")
		require.False(t, tor.needData(), "sanity: nothing is left to download")
		require.False(t, tor.wantConns())
	})

	t.Run("does not want connections once closed", func(t *testing.T) {
		dir := t.TempDir()

		cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, dir)))
		require.NoError(t, err)
		defer cl.Close()

		md, err := NewFromMetaInfo(testutil.GreetingMetaInfo(), OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		dl, _, err := cl.Start(md)
		require.NoError(t, err)
		tor := dl.(*torrent)

		close(tor.closed)
		require.False(t, tor.wantConns())
	})
}
