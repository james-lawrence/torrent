package torrent

import (
	"errors"
	"io"
	"time"
)

type rateLimitedReader struct {
	l limiter
	r io.Reader
}

func (t *rateLimitedReader) Read(b []byte) (n int, err error) {
	// read first and charge the limiter for the bytes actually received. reserving up front
	// for len(b) bills small reads (handshakes, control messages) as if they were full reads.
	m := min(len(b), t.l.Burst())
	n, err = io.LimitReader(t.r, int64(m)).Read(b)
	if n <= 0 {
		return n, err
	}

	reserved := t.l.ReserveN(time.Now(), n)
	if !reserved.OK() {
		return n, errors.New("rate limiter reservation failed")
	}

	time.Sleep(reserved.Delay())
	return n, err
}
