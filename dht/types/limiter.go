package types

import "context"

// Limiter paces queries and learns from the network pushing back. ratex.Dynamic satisfies it.
type Limiter interface {
	// Wait blocks until a query may be sent.
	Wait(ctx context.Context) error
	// Pressure reports that the network pushed back (err is non-nil), and the pace should drop.
	Pressure(err error)
}

// Unlimited is the Limiter that never waits and ignores pressure.
type Unlimited struct{}

func (Unlimited) Wait(context.Context) error { return nil }
func (Unlimited) Pressure(error)             {}
