package interop

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"

	"github.com/james-lawrence/torrent/bencode"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/metainfo"
)

// Spec describes one custom torrent. the content is a pure function of the spec, the same seed always
// generates the same bytes (and therefore the same infohash for the same announce url).
type Spec struct {
	Name        string
	Seed        uint64
	Private     bool
	Size        int64
	PieceLength int64
	Files       int // 1 for a single file torrent, otherwise a multi file torrent.
}

// DefaultSpecs the corpus used when nothing else is asked for.
func DefaultSpecs() []Spec {
	return []Spec{
		{Name: "private-single", Seed: 1, Private: true, Size: 4 * bytesx.MiB, PieceLength: 256 * bytesx.KiB, Files: 1},
		{Name: "public-single", Seed: 2, Private: false, Size: 4 * bytesx.MiB, PieceLength: 256 * bytesx.KiB, Files: 1},
		{Name: "private-multi", Seed: 3, Private: true, Size: 4 * bytesx.MiB, PieceLength: 256 * bytesx.KiB, Files: 5},
		{Name: "public-multi", Seed: 4, Private: false, Size: 4 * bytesx.MiB, PieceLength: 256 * bytesx.KiB, Files: 5},
		{Name: "private-odd-size", Seed: 5, Private: true, Size: 3*bytesx.MiB + 12345, PieceLength: 64 * bytesx.KiB, Files: 1},
	}
}

// Fixture is a generated torrent: the content on disk plus its metainfo.
type Fixture struct {
	Spec
	Root      string // directory containing the content, the content is at Root/Name.
	Info      *metainfo.Info
	InfoBytes []byte
	Torrent   []byte // the .torrent file.
	ID        metainfo.Hash
}

// Path of the content on disk beneath dir.
func (f *Fixture) Path(dir string) string {
	return filepath.Join(dir, f.Name)
}

// Digest of the content beneath dir, empty when it is missing.
func (f *Fixture) Digest(dir string) string {
	h := sha256.New()
	err := filepath.Walk(f.Path(dir), func(path string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		fmt.Fprintln(h, rel)
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(h, src)
		return err
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Generate writes the content for the spec beneath root and builds the torrent announcing to the url.
func Generate(root string, announce string, spec Spec) (*Fixture, error) {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], spec.Seed)
	rng := rand.NewChaCha8(key)

	path := filepath.Join(root, spec.Name)
	if spec.Files <= 1 {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return nil, err
		}
		if err := write(path, rng, spec.Size); err != nil {
			return nil, err
		}
	} else {
		each := spec.Size / int64(spec.Files)
		for i := 0; i < spec.Files; i++ {
			n := each
			if i == spec.Files-1 {
				n = spec.Size - each*int64(spec.Files-1)
			}
			if err := os.MkdirAll(path, 0o755); err != nil {
				return nil, err
			}
			if err := write(filepath.Join(path, fmt.Sprintf("f%d.bin", i)), rng, n); err != nil {
				return nil, err
			}
		}
	}

	info, err := metainfo.NewFromPath(path, metainfo.OptionPieceLength(spec.PieceLength), metainfo.OptionDisplayName(spec.Name))
	if err != nil {
		return nil, err
	}
	if spec.Private {
		private := true
		info.Private = &private
	}

	infobytes, err := bencode.Marshal(info)
	if err != nil {
		return nil, err
	}

	encoded, err := bencode.Marshal(metainfo.MetaInfo{InfoBytes: infobytes, Announce: announce})
	if err != nil {
		return nil, err
	}

	return &Fixture{
		Spec:      spec,
		Root:      root,
		Info:      info,
		InfoBytes: infobytes,
		Torrent:   encoded,
		ID:        metainfo.NewHashFromBytes(infobytes),
	}, nil
}

func write(path string, rng *rand.ChaCha8, n int64) error {
	dst, err := os.Create(path)
	if err != nil {
		return err
	}
	defer dst.Close()
	_, err = io.CopyN(dst, rngReader{rng}, n)
	return err
}

type rngReader struct{ *rand.ChaCha8 }

func (r rngReader) Read(p []byte) (int, error) { return r.ChaCha8.Read(p) }
