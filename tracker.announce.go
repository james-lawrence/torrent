package torrent

import (
	"context"
	"errors"
	"time"

	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/tracker"
)

// TrackersAnnounceOnce announces the request once to each of the trackers, outside of any announce
// schedule. blank and duplicate uris are skipped. a failing tracker does not stop the others.
//
// the delay is the longest interval requested by the trackers that accepted the announce, announcing
// again after it respects the interval of every tracker. it is zero when none accepted. the error joins
// the failure of every tracker that did not accept the announce.
func TrackersAnnounceOnce(ctx context.Context, a tracker.Announce, req tracker.AnnounceRequest, uris ...string) (delay time.Duration, failed error) {
	seen := make(map[string]struct{}, len(uris))

	for _, uri := range uris {
		if _, ok := seen[uri]; ok || uri == "" {
			continue
		}

		seen[uri] = struct{}{}

		announced, err := a.ForTracker(uri).Do(ctx, req)
		if err != nil {
			// the uri can embed a passkey, only the origin is attached to the error.
			failed = errors.Join(failed, errorsx.Wrapf(err, "announce: %s", traceTrackerURI(uri)))
			continue
		}

		delay = max(delay, time.Duration(announced.Interval)*time.Second)
	}

	return delay, failed
}
