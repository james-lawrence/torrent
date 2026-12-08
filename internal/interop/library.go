package interop

import (
	"bytes"
	"context"
	"io"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"

	"github.com/james-lawrence/torrent"
	"github.com/james-lawrence/torrent/dht"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/metainfo"
	"github.com/james-lawrence/torrent/storage"
	"github.com/james-lawrence/torrent/torrenttestx"
)

// Library is the torrent library as a Node.
type Library struct {
	name string
	dir  string
	cl   *torrent.Client

	mu   sync.Mutex
	done map[metainfo.Hash]chan error
}

// NewLibrary starts a client on loopback whose dht bootstraps from dhtnode only. dir holds the content.
func NewLibrary(t testing.TB, name string, dir string, dhtnode *DHTRecorder) *Library {
	dhts := torrenttestx.QuickDHT(t, dht.OptionBootstrapNodesNone, dht.OptionBootstrapAddrPort(dhtnode.Addr))
	l := &Library{
		name: name,
		dir:  dir,
		cl:   torrenttestx.QuickClientWithDHT(t, dhts),
		done: map[metainfo.Hash]chan error{},
	}
	t.Cleanup(func() { l.cl.Close() })
	return l
}

func (l *Library) Name() string { return l.name }
func (l *Library) Dir() string  { return l.dir }

func (l *Library) Addr() netip.AddrPort {
	port := l.cl.LocalPort16()
	for _, a := range l.cl.ListenAddrs() {
		if ap, err := netip.ParseAddrPort(a.String()); err == nil && ap.Addr().Is4() && ap.Port() == port {
			return ap
		}
	}
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
}

func (l *Library) Add(ctx context.Context, fx *Fixture, seeding bool) error {
	// content lives at dir/<name> regardless of the info hash.
	store := storage.NewFile(l.dir, storage.FileOptionPathMaker(
		func(base string, _ int160.T, info *metainfo.Info, fi *metainfo.FileInfo) string {
			if len(info.Files) == 0 {
				return filepath.Join(base, info.Name)
			}
			return filepath.Join(base, info.Name, filepath.Join(fi.Path...))
		},
	))

	mi, err := metainfo.Load(bytes.NewReader(fx.Torrent))
	if err != nil {
		return err
	}
	md, err := torrent.NewFromMetaInfo(mi, torrent.OptionStorage(store))
	if err != nil {
		return err
	}

	if seeding {
		t, _, err := l.cl.Start(md, torrent.TuneAnnounceOnce())
		if err != nil {
			return err
		}
		return torrent.Verify(ctx, t)
	}

	t, _, err := l.cl.Start(md, torrent.TuneAnnounceUntilComplete)
	if err != nil {
		return err
	}

	res := make(chan error, 1)
	l.mu.Lock()
	l.done[fx.ID] = res
	l.mu.Unlock()
	go func() {
		_, err := torrent.DownloadInto(context.Background(), io.Discard, t)
		res <- err
	}()
	return nil
}

func (l *Library) Complete(ctx context.Context, fx *Fixture) (bool, error) {
	l.mu.Lock()
	res, ok := l.done[fx.ID]
	l.mu.Unlock()
	if !ok {
		return true, nil // seeding.
	}
	select {
	case err := <-res:
		res <- err // keep reporting it.
		return err == nil, err
	default:
		return false, nil
	}
}

func (l *Library) Notes(ctx context.Context, fx *Fixture) []string { return nil }

func (l *Library) Close() error { return l.cl.Close() }
