package interop_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/interop"
)

// TestLibraryAgainstLibrary exercises the harness itself without qBittorrent: two library clients take the
// qBittorrent slots, so the corpus generation, tracker, proxies, recorders, reset and report are all covered.
func TestLibraryAgainstLibrary(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	specs := interop.DefaultSpecs()[:2]

	lab, err := interop.NewLab(t, "pk-interop", specs, "a", "b")
	require.NoError(t, err)

	a := interop.NewLibrary(t, "a", lab.Content, lab.DHT("a"))
	b := interop.NewLibrary(t, "b", t.TempDir(), lab.DHT("b"))

	obs, err := lab.Run(ctx, t, "self", a, b, 60*time.Second)
	require.NoError(t, err)
	t.Log("\n" + obs.Report())

	for _, f := range obs.Fixtures {
		require.True(t, f.Complete, f.Name)
		require.True(t, f.Intact, f.Name)
	}
}
