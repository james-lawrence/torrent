//go:build interop

package interop_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/internal/interop"
)

// TestQBittorrent runs the corpus through qBittorrent and the library in both directions and reports
// how they differ. it asserts nothing about behavior, only that the harness itself worked.
//
//	go test -tags interop -run TestQBittorrent -v ./internal/interop
func TestQBittorrent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	const timeout = 60 * time.Second
	specs := interop.DefaultSpecs()

	// phase 1: qbittorrent seeds, the library downloads.
	lab1, err := interop.NewLab(t, "pk-interop", specs, "qbittorrent", "library")
	require.NoError(t, err)

	qbt1, err := interop.NewQBittorrent(ctx, t, lab1.Content, lab1.DHT("qbittorrent"))
	if errors.Is(err, interop.ErrNoBinary) {
		t.Skip(err)
	}
	require.NoError(t, err)
	lib1 := interop.NewLibrary(t, "library", t.TempDir(), lab1.DHT("library"))

	first, err := lab1.Run(ctx, t, "phase 1", qbt1, lib1, timeout)
	require.NoError(t, err)
	t.Log("\n" + first.Report())

	// reset: everything from phase 1 is stopped, nothing carries over but the specs.
	require.NoError(t, qbt1.Close())
	require.NoError(t, lib1.Close())

	// phase 2: the library seeds, qbittorrent downloads.
	lab2, err := interop.NewLab(t, "pk-interop", specs, "qbittorrent", "library")
	require.NoError(t, err)

	lib2 := interop.NewLibrary(t, "library", lab2.Content, lab2.DHT("library"))
	qbt2, err := interop.NewQBittorrent(ctx, t, t.TempDir(), lab2.DHT("qbittorrent"))
	require.NoError(t, err)

	second, err := lab2.Run(ctx, t, "phase 2", lib2, qbt2, timeout)
	require.NoError(t, err)
	t.Log("\n" + second.Report())

	diffs := interop.Differences(first, second)
	report := first.Report() + "\n" + second.Report() + "\n## differences (qbittorrent vs library, same role)\n\n"
	for _, d := range diffs {
		report += "- " + d + "\n"
		t.Log(d)
	}
	if path := os.Getenv("INTEROP_REPORT"); path != "" {
		require.NoError(t, os.WriteFile(path, []byte(report), 0o644))
	}
}
