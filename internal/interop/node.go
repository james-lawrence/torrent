package interop

import (
	"context"
	"net/netip"
)

// Node is one bittorrent client under observation.
type Node interface {
	// Name identifies the node in reports.
	Name() string
	// Addr is where peers reach the node. its port is the one the node announces.
	Addr() netip.AddrPort
	// Dir is the directory holding the node's copy of the content (see Fixture.Path).
	Dir() string
	// Add the torrent. a seeding node already has the content in Dir, otherwise it downloads into Dir.
	Add(ctx context.Context, fx *Fixture, seeding bool) error
	// Complete reports whether the node has all of the content.
	Complete(ctx context.Context, fx *Fixture) (bool, error)
	// Notes are node specific observations about the torrent, free form.
	Notes(ctx context.Context, fx *Fixture) []string
	Close() error
}
