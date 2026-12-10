package torrent

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/testutil"
	"github.com/james-lawrence/torrent/storage"
)

func TestOpenNewConns(t *testing.T) {
	t.Run("wakes the dht announcer when no peers are left to connect to", func(t *testing.T) {
		dir := t.TempDir()

		cl, err := Autosocket(t).BindMaybe(NewClient(TestingConfig(t, dir)))
		require.NoError(t, err)
		defer cl.Close()

		md, err := NewFromMetaInfo(testutil.GreetingMetaInfo(), OptionStorage(storage.NewFile(dir)))
		require.NoError(t, err)

		dl, _, err := cl.Start(md)
		require.NoError(t, err)
		tor := dl.(*torrent)

		// the announcer is only woken when the torrent is added and when its info arrives, a torrent that
		// has used up its peers later on has to wake it as well, otherwise it waits out the announce interval.
		generation := tor.wantpeers.Generation()
		tor.openNewConns()
		require.Greater(t, tor.wantpeers.Generation(), generation)
	})
}
