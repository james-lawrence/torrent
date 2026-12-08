package interop

import (
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/bencode"
)

// DHTQuery one krpc query received.
type DHTQuery struct {
	Query    string
	InfoHash string // hex, from info_hash or target.
	At       time.Time
}

// DHTRecorder is a dht node that records every query sent to it and answers each with an empty
// but valid response, so a client keeps using it.
type DHTRecorder struct {
	Addr netip.AddrPort

	pc      net.PacketConn
	mu      sync.Mutex
	queries []DHTQuery
}

// NewDHTRecorder listens on a loopback udp port, it stops when the test ends.
func NewDHTRecorder(t testing.TB) *DHTRecorder {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &DHTRecorder{pc: pc, Addr: netip.MustParseAddrPort(pc.LocalAddr().String())}
	go d.serve()
	t.Cleanup(func() { pc.Close() })
	return d
}

// Queries received so far.
func (d *DHTRecorder) Queries() []DHTQuery {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]DHTQuery(nil), d.queries...)
}

type krpcQuery struct {
	T string `bencode:"t"`
	Y string `bencode:"y"`
	Q string `bencode:"q"`
	A struct {
		ID       string `bencode:"id"`
		InfoHash string `bencode:"info_hash"`
		Target   string `bencode:"target"`
	} `bencode:"a"`
}

func (d *DHTRecorder) serve() {
	buf := make([]byte, 64<<10)
	for {
		n, from, err := d.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		var q krpcQuery
		if err := bencode.Unmarshal(buf[:n], &q); err != nil || q.Y != "q" {
			continue
		}

		ih := q.A.InfoHash
		if ih == "" {
			ih = q.A.Target
		}
		d.mu.Lock()
		d.queries = append(d.queries, DHTQuery{Query: q.Q, InfoHash: hexs(ih), At: time.Now()})
		d.mu.Unlock()

		resp, err := bencode.Marshal(map[string]any{
			"t": q.T,
			"y": "r",
			"r": map[string]any{"id": "interop-recorder-id!", "token": "interop", "nodes": ""},
		})
		if err == nil {
			d.pc.WriteTo(resp, from)
		}
	}
}
