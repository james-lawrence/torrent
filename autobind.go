package torrent

import (
	"cmp"
	"errors"
	"slices"

	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/james-lawrence/torrent/sockets"
)

type Binder interface {
	Bind(s sockets.Socket) (err error)
	Close() error
}

// Gateway binds network sockets to the client.
type Bindable interface {
	Bind(n Binder) error
	Close() error
}

func NewGateway(b Bindable) Gateway {
	return Gateway{Bindable: b}
}

type Gateway struct {
	Bindable
}

// Bind the given binder (dht, client) to the gateway's sockets.
func (t Gateway) Bind[T Binder](b T) (T, error) {
	return b, t.Bindable.Bind(b)
}

// BindMaybe binds the given binder if err is nil, otherwise returns the error.
// consumes the result of constructors like NewClient.
func (t Gateway) BindMaybe[T Binder](b T, err error) (_zero T, _ error) {
	if err != nil {
		return _zero, err
	}

	return t.Bind(b)
}

// NewSocketsBind binds a set of sockets to the client.
// it bypasses any disable checks (tcp,udp, ip4/6) from the configuration.
func NewSocketsBind(s ...sockets.Socket) binder {
	return binder{sockets: s}
}

type binder struct {
	sockets []sockets.Socket
}

func cmpSockets(a, b sockets.Socket) int {
	ap, _ := netx.AddrPort(a.Addr())
	bp, _ := netx.AddrPort(b.Addr())
	return cmp.Compare(netx.AddrPortPriority(ap), netx.AddrPortPriority(bp))
}

// Bind the client to available networks. consumes the result of NewClient.
func (t binder) Bind(cl Binder) (err error) {
	defer func() {
		if err == nil {
			return
		}

		errorsx.Log(cl.Close())
	}()

	slices.SortStableFunc(t.sockets, cmpSockets)

	if len(t.sockets) == 0 {
		return errorsx.Errorf("at least one socket is required")
	}

	for _, s := range t.sockets {
		if err = cl.Bind(s); err != nil {
			return err
		}
	}

	return nil
}

func (t binder) Close() (err error) {
	for _, s := range t.sockets {
		err = errors.Join(err, s.Close())
	}

	return err
}
