package tracker

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/internal/testx"
)

func TestAnnounceHTTP(t *testing.T) {
	t.Run("failure reason with intervals is returned as a FailureError carrying the retry interval", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d14:failure reason53:Client is not acceptable. Please check our blacklist.8:intervali5400e12:min intervali5400ee"))
		}))
		defer srv.Close()

		_, err := Announce{TrackerUrl: srv.URL}.Do(ctx, NewAccounceRequest(int160.Random(), 0, int160.Random()))
		require.Error(t, err)

		var failure FailureError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "Client is not acceptable. Please check our blacklist.", failure.Reason)
		require.EqualValues(t, 5400, failure.Interval)
	})

	t.Run("failure reason without intervals has a zero retry interval", func(t *testing.T) {
		ctx, done := testx.Context(t)
		defer done()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("d14:failure reason6:deniede"))
		}))
		defer srv.Close()

		_, err := Announce{TrackerUrl: srv.URL}.Do(ctx, NewAccounceRequest(int160.Random(), 0, int160.Random()))

		var failure FailureError
		require.ErrorAs(t, err, &failure)
		require.EqualValues(t, 0, failure.Interval)
	})
}
