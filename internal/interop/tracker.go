package interop

import (
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/james-lawrence/torrent/bencode"
)

// Announce one request received by the tracker.
type Announce struct {
	InfoHash  string // hex
	PeerID    string
	Port      uint16
	Event     string
	Left      string
	NumWant   string
	Params    []string // sorted names of every query parameter sent.
	UserAgent string
	PasskeyOK bool
	At        time.Time
}

type swarmPeer struct {
	id   string
	ip   netip.Addr
	port uint16
}

// Tracker is a small http tracker. peers are only handed out to requests with the right passkey, and the
// address handed out for a peer is replaced by the address registered for it (the recording proxy).
type Tracker struct {
	Passkey string

	l  net.Listener
	mu sync.Mutex
	// infohash (raw) -> peer id -> peer
	swarm     map[string]map[string]swarmPeer
	shown     map[uint16]netip.AddrPort // announced port -> address handed out.
	names     map[uint16]string         // announced port -> node name.
	announces []Announce
}

// NewTracker starts a tracker on loopback, it stops when the test ends.
func NewTracker(t testing.TB, passkey string) *Tracker {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tr := &Tracker{
		Passkey: passkey,
		l:       l,
		swarm:   map[string]map[string]swarmPeer{},
		shown:   map[uint16]netip.AddrPort{},
		names:   map[uint16]string{},
	}
	srv := &http.Server{Handler: tr}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return tr
}

// URL announce url including the passkey.
func (tr *Tracker) URL() string {
	return "http://" + tr.l.Addr().String() + "/" + tr.Passkey + "/announce"
}

// Register a node that announces from port, other peers are given shown to reach it.
func (tr *Tracker) Register(name string, port uint16, shown netip.AddrPort) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.shown[port] = shown
	tr.names[port] = name
}

// Name of the node registered for the announced port.
func (tr *Tracker) Name(port uint16) string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.names[port]
}

// Announces received so far.
func (tr *Tracker) Announces() []Announce {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]Announce(nil), tr.announces...)
}

func (tr *Tracker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a := Announce{
		InfoHash:  hexs(q.Get("info_hash")),
		PeerID:    q.Get("peer_id"),
		Event:     q.Get("event"),
		Left:      q.Get("left"),
		NumWant:   q.Get("numwant"),
		UserAgent: r.UserAgent(),
		PasskeyOK: strings.Trim(r.URL.Path, "/") == tr.Passkey+"/announce",
		At:        time.Now(),
	}
	for k := range q {
		a.Params = append(a.Params, k)
	}
	sort.Strings(a.Params)
	p, _ := strconv.ParseUint(q.Get("port"), 10, 16)
	a.Port = uint16(p)

	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.announces = append(tr.announces, a)

	if !a.PasskeyOK {
		body, _ := bencode.Marshal(map[string]any{"failure reason": "invalid passkey"})
		w.Write(body)
		return
	}

	key := q.Get("info_hash")
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip, _ := netip.ParseAddr(host)
	if tr.swarm[key] == nil {
		tr.swarm[key] = map[string]swarmPeer{}
	}
	if a.Event == "stopped" {
		delete(tr.swarm[key], a.PeerID)
	} else {
		tr.swarm[key][a.PeerID] = swarmPeer{id: a.PeerID, ip: ip, port: a.Port}
	}

	var compact []byte
	for id, sp := range tr.swarm[key] {
		if id == a.PeerID {
			continue
		}
		ap := netip.AddrPortFrom(sp.ip, sp.port)
		if s, ok := tr.shown[sp.port]; ok {
			ap = s
		}
		if !ap.Addr().Is4() {
			continue
		}
		b := ap.Addr().As4()
		compact = append(compact, b[:]...)
		compact = binary.BigEndian.AppendUint16(compact, ap.Port())
	}

	body, _ := bencode.Marshal(map[string]any{"interval": 30, "min interval": 5, "peers": string(compact)})
	w.Write(body)
}

func hexs(raw string) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(raw)*2)
	for i := 0; i < len(raw); i++ {
		out = append(out, digits[raw[i]>>4], digits[raw[i]&0xf])
	}
	return string(out)
}
