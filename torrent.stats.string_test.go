package torrent_test

import (
	"testing"

	"github.com/james-lawrence/torrent"
	"github.com/stretchr/testify/require"
)

func TestStatsString(t *testing.T) {
	t.Run("reports zero webseeds when the torrent has none", func(t *testing.T) {
		stats := torrent.Stats{Seeders: 1, ActivePeers: 2, Completed: 3}
		require.Equal(t, "trackers(0) seeding(false) peers(s1:a2:h0:p0:t0) pieces(m0:o0:u0:c3 - f0) webseeds(w0:b0:c0:e0)", stats.String())
	})

	t.Run("reports the webseeds", func(t *testing.T) {
		stats := torrent.Stats{Webseeds: 3, WebseedBytes: 1024, WebseedChunks: 4, WebseedErrors: 2}
		require.Equal(t, "trackers(0) seeding(false) peers(s0:a0:h0:p0:t0) pieces(m0:o0:u0:c0 - f0) webseeds(w3:b1024:c4:e2)", stats.String())
	})
}
