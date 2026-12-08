package interop

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"

	"github.com/james-lawrence/torrent/bencode"
)

// ExtHandshake the bep 10 extended handshake as sent by one side.
type ExtHandshake struct {
	M            map[string]int `bencode:"m"`
	V            string         `bencode:"v"`
	MetadataSize int            `bencode:"metadata_size"`
	Reqq         int            `bencode:"reqq"`
	Port         int            `bencode:"p"`
}

// Stream everything one side sent on one connection.
type Stream struct {
	From      string
	InfoHash  string // hex
	Reserved  [8]byte
	PeerID    string
	Handshake *ExtHandshake
	Messages  map[byte]int // by message id.
	Extended  map[byte]int // by extended message id.
	Note      string       // set when the stream could not be decoded.
}

// Conn one proxied connection. Up is client to server.
type Conn struct {
	Client, Server string
	Up, Down       Stream
}

// Proxy forwards to target while decoding the bittorrent wire protocol in both directions.
type Proxy struct {
	Addr netip.AddrPort

	client, server string
	target         netip.AddrPort
	l              net.Listener
	wg             sync.WaitGroup
	mu             sync.Mutex
	conns          []*Conn
	live           []net.Conn
	closed         bool
}

// NewProxy listens on loopback and forwards connections to target. client is the name of whoever dials
// the proxy, server the name of the node behind it.
func NewProxy(t testing.TB, client, server string, target netip.AddrPort) *Proxy {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{
		Addr:   netip.MustParseAddrPort(l.Addr().String()),
		client: client,
		server: server,
		target: target,
		l:      l,
	}
	p.wg.Add(1)
	go p.accept()
	t.Cleanup(p.Close)
	return p
}

// Conns the connections seen so far.
func (p *Proxy) Conns() []*Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*Conn(nil), p.conns...)
}

// Close stops accepting and tears down live connections, the clients on either side may still be open.
func (p *Proxy) Close() {
	p.l.Close()
	p.mu.Lock()
	p.closed = true
	for _, c := range p.live {
		c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *Proxy) accept() {
	defer p.wg.Done()
	for {
		c, err := p.l.Accept()
		if err != nil {
			return
		}
		p.wg.Add(1)
		go p.forward(c)
	}
}

func (p *Proxy) forward(c net.Conn) {
	defer p.wg.Done()
	defer c.Close()

	s, err := net.Dial("tcp4", p.target.String())
	if err != nil {
		return
	}
	defer s.Close()

	conn := &Conn{
		Client: p.client,
		Server: p.server,
		Up:     Stream{From: p.client},
		Down:   Stream{From: p.server},
	}
	p.mu.Lock()
	p.conns = append(p.conns, conn)
	p.live = append(p.live, c, s)
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return
	}

	upr, upw := io.Pipe()
	downr, downw := io.Pipe()

	var parsers sync.WaitGroup
	parsers.Add(2)
	go func() { defer parsers.Done(); conn.Up.parse(&p.mu, upr) }()
	go func() { defer parsers.Done(); conn.Down.parse(&p.mu, downr) }()

	var copies sync.WaitGroup
	copies.Add(2)
	go func() {
		defer copies.Done()
		io.Copy(io.MultiWriter(s, upw), c)
		s.Close()
		c.Close()
	}()
	go func() {
		defer copies.Done()
		io.Copy(io.MultiWriter(c, downw), s)
		s.Close()
		c.Close()
	}()
	copies.Wait()
	upw.Close()
	downw.Close()
	parsers.Wait()
}

func (s *Stream) parse(mu *sync.Mutex, r io.Reader) {
	defer io.Copy(io.Discard, r) // always drain, the forwarding blocks on the pipe otherwise.

	br := bufio.NewReader(r)
	hs := make([]byte, 68)
	if _, err := io.ReadFull(br, hs); err != nil {
		return
	}

	mu.Lock()
	s.Messages = map[byte]int{}
	s.Extended = map[byte]int{}
	if hs[0] != 19 || string(hs[1:20]) != "BitTorrent protocol" {
		s.Note = "not a plain bittorrent handshake (encrypted or another protocol)"
		mu.Unlock()
		return
	}
	copy(s.Reserved[:], hs[20:28])
	s.InfoHash = hexs(string(hs[28:48]))
	s.PeerID = string(hs[48:68])
	mu.Unlock()

	for {
		var prefix [4]byte
		if _, err := io.ReadFull(br, prefix[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(prefix[:])
		if n == 0 {
			continue // keepalive
		}
		if n > 1<<25 {
			mu.Lock()
			s.Note = "message length out of range, stream abandoned"
			mu.Unlock()
			return
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			return
		}

		mu.Lock()
		s.Messages[payload[0]]++
		if payload[0] == 20 && len(payload) >= 2 {
			s.Extended[payload[1]]++
			if payload[1] == 0 && s.Handshake == nil {
				var h ExtHandshake
				if err := bencode.Unmarshal(payload[2:], &h); err == nil {
					s.Handshake = &h
				} else {
					s.Note = "undecodable extended handshake: " + err.Error()
				}
			}
		}
		mu.Unlock()
	}
}
