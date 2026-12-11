package torrent

import (
	"testing"

	"github.com/stretchr/testify/require"

	pp "github.com/james-lawrence/torrent/btprotocol"
)

// TestConnectionLocalExtensions covers the extensions advertised in the extended handshake. BEP 27,
// private torrents must not advertise peer exchange, otherwise peers send us their peer lists.
func TestConnectionLocalExtensions(t *testing.T) {
	t.Run("public torrent advertises peer exchange", func(t *testing.T) {
		cn := newTestWriterState(t).connection

		require.Contains(t, cn.localExtensions(), pp.ExtensionNamePex)
		require.Contains(t, cn.localExtensions(), pp.ExtensionName(pp.ExtensionNameMetadata))
	})

	t.Run("private torrent does not advertise peer exchange", func(t *testing.T) {
		cn := newTestWriterState(t).connection
		private := true
		cn.t.info.Load().Private = &private

		require.NotContains(t, cn.localExtensions(), pp.ExtensionNamePex, "peer exchange must not be advertised for private torrents")
		require.Contains(t, cn.localExtensions(), pp.ExtensionName(pp.ExtensionNameMetadata), "other extensions are unaffected")
	})

	t.Run("private torrent advertises only extensions marked private", func(t *testing.T) {
		cn := newTestWriterState(t).connection
		private := true
		cn.t.info.Load().Private = &private
		cn.cfg.extensions["x_public"] = pp.Extension{ID: 9}
		cn.cfg.extensions["x_private"] = pp.Extension{ID: 10, Private: true}

		require.NotContains(t, cn.localExtensions(), pp.ExtensionName("x_public"))
		require.Equal(t, pp.ExtensionNumber(10), cn.localExtensions()["x_private"])
	})

	t.Run("public torrent advertises every extension", func(t *testing.T) {
		cn := newTestWriterState(t).connection
		cn.cfg.extensions["x_public"] = pp.Extension{ID: 9}
		cn.cfg.extensions["x_private"] = pp.Extension{ID: 10, Private: true}

		require.Equal(t, pp.ExtensionNumber(9), cn.localExtensions()["x_public"])
		require.Equal(t, pp.ExtensionNumber(10), cn.localExtensions()["x_private"])
	})

	t.Run("private torrent does not alter the client configuration", func(t *testing.T) {
		cn := newTestWriterState(t).connection
		private := true
		cn.t.info.Load().Private = &private

		_ = cn.localExtensions()

		require.Contains(t, cn.cfg.extensions, pp.ExtensionNamePex, "other torrents on the client still advertise peer exchange")
	})
}
