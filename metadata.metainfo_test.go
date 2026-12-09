package torrent_test

import (
	"bytes"
	"testing"

	"github.com/james-lawrence/torrent"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/stretchr/testify/require"
)

func TestMetadataMetainfo(t *testing.T) {
	t.Run("keeps the webseeds", func(t *testing.T) {
		md := torrent.Metadata{
			Trackers: []string{"https://tracker.example.com/announce"},
			Webseeds: []string{"https://mirror.example.com/iso/", "https://mirror.example.org/iso/"},
		}

		mi := md.Metainfo()
		require.Equal(t, metainfo.UrlList{"https://mirror.example.com/iso/", "https://mirror.example.org/iso/"}, mi.UrlList)

		// the webseeds must survive being stored and loaded again, the metadata cache does exactly that.
		encoded, err := metainfo.Encode(mi)
		require.NoError(t, err)

		decoded, err := metainfo.Load(bytes.NewReader(encoded))
		require.NoError(t, err)
		require.Equal(t, mi.UrlList, decoded.UrlList)
	})
}
