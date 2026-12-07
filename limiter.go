package torrent

import (
	"time"

	"golang.org/x/time/rate"
)

// limiter is the subset of *rate.Limiter the client uses, so adaptive
// limiters can be supplied in its place. *rate.Limiter satisfies it.
type limiter interface {
	Allow() bool
	Burst() int
	ReserveN(t time.Time, n int) *rate.Reservation
}

var _ limiter = (*rate.Limiter)(nil)
