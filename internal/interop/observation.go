package interop

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Observation everything recorded in one phase.
type Observation struct {
	Phase    string
	Seeder   string
	Leecher  string
	Fixtures []*FixtureObservation
}

// FixtureObservation what happened to one torrent.
type FixtureObservation struct {
	Name     string
	Private  bool
	Complete bool // the leecher finished.
	Intact   bool // and its content matches the seeder's.
	Elapsed  time.Duration
	Nodes    map[string]*NodeObservation
}

// NodeObservation what one node did with one torrent. only outbound behavior is recorded: what the node
// sent on the wire, announced to the tracker and queried on the dht.
type NodeObservation struct {
	Extensions    []string // names in the m dictionary of the extended handshakes it sent.
	ClientVersion string   // v of its extended handshake.
	MetadataSize  int
	Reqq          int
	Reserved      string // reserved bits of its bittorrent handshake, hex.
	PeerIDPrefix  string
	Connections   int
	Messages      map[string]int // wire messages sent by name.
	ExtMessages   map[string]int // extended messages sent, by the name the receiver registered.
	DHT           map[string]int // dht queries by type naming the torrent.
	Announces     []Announce
	Notes         []string
}

var messageNames = map[byte]string{
	0: "choke", 1: "unchoke", 2: "interested", 3: "not_interested", 4: "have", 5: "bitfield",
	6: "request", 7: "piece", 8: "cancel", 9: "port", 13: "suggest", 14: "have_all", 15: "have_none",
	16: "reject", 17: "allowed_fast", 20: "extended",
}

func (n *NodeObservation) addStream(c *Conn, s *Stream) {
	n.Connections++
	n.Reserved = fmt.Sprintf("%x", s.Reserved)
	n.PeerIDPrefix = fmt.Sprintf("%q", s.PeerID[:min(8, len(s.PeerID))])
	if n.Messages == nil {
		n.Messages = map[string]int{}
		n.ExtMessages = map[string]int{}
	}
	for id, c := range s.Messages {
		name, ok := messageNames[id]
		if !ok {
			name = fmt.Sprintf("id%d", id)
		}
		n.Messages[name] += c
	}
	if s.Handshake != nil {
		for name, id := range s.Handshake.M {
			// bep 10, an id of 0 withdraws support for the extension.
			if id == 0 {
				continue
			}
			if !slices.Contains(n.Extensions, name) {
				n.Extensions = append(n.Extensions, name)
			}
		}
		n.ClientVersion = s.Handshake.V
		n.MetadataSize = s.Handshake.MetadataSize
		n.Reqq = s.Handshake.Reqq
	}

	// extended message ids are the ones the receiver registered in its own handshake.
	other := &c.Up
	if s == &c.Up {
		other = &c.Down
	}
	for id, count := range s.Extended {
		name := fmt.Sprintf("id%d", id)
		if id == 0 {
			name = "handshake"
		} else if other.Handshake != nil {
			for k, v := range other.Handshake.M {
				if v == int(id) {
					name = k
				}
			}
		}
		n.ExtMessages[name] += count
	}
	if s.Note != "" {
		n.Notes = append(n.Notes, "wire: "+s.Note)
	}
}

func (n *NodeObservation) announceSummary() (events, params, agents []string) {
	for _, a := range n.Announces {
		ev := a.Event
		if ev == "" {
			ev = "(none)"
		}
		if !a.PasskeyOK {
			ev += "!passkey"
		}
		if !slices.Contains(events, ev) {
			events = append(events, ev)
		}
		for _, p := range a.Params {
			if !slices.Contains(params, p) {
				params = append(params, p)
			}
		}
		if !slices.Contains(agents, a.UserAgent) {
			agents = append(agents, a.UserAgent)
		}
	}
	sort.Strings(events)
	sort.Strings(params)
	sort.Strings(agents)
	return events, params, agents
}

func counts(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, " ")
}

func list(s []string) string {
	if len(s) == 0 {
		return "-"
	}
	return strings.Join(s, ", ")
}

// Report renders the observation as markdown.
func (o *Observation) Report() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s: %s seeds, %s downloads\n\n", o.Phase, o.Seeder, o.Leecher)
	for _, f := range o.Fixtures {
		fmt.Fprintf(&b, "### %s (private=%t) complete=%t intact=%t elapsed=%s\n\n", f.Name, f.Private, f.Complete, f.Intact, f.Elapsed.Round(time.Millisecond))
		names := make([]string, 0, len(f.Nodes))
		for n := range f.Nodes {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			n := f.Nodes[name]
			events, params, agents := n.announceSummary()
			fmt.Fprintf(&b, "- **%s**\n", name)
			fmt.Fprintf(&b, "  - connections made/accepted carrying this torrent: %d\n", n.Connections)
			fmt.Fprintf(&b, "  - peer id prefix: %s, reserved bits: %s, client version: %q\n", n.PeerIDPrefix, n.Reserved, n.ClientVersion)
			fmt.Fprintf(&b, "  - extensions: %s (metadata_size=%d reqq=%d)\n", list(n.Extensions), n.MetadataSize, n.Reqq)
			fmt.Fprintf(&b, "  - wire messages sent: %s\n", counts(n.Messages))
			fmt.Fprintf(&b, "  - extended messages sent: %s\n", counts(n.ExtMessages))
			fmt.Fprintf(&b, "  - dht queries: %s\n", counts(n.DHT))
			fmt.Fprintf(&b, "  - tracker: %d announces, events [%s], params [%s], user agents [%s]\n", len(n.Announces), list(events), list(params), list(agents))
			for _, note := range n.Notes {
				fmt.Fprintf(&b, "  - note: %s\n", note)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Differences compares, per torrent, the two nodes while they held the same role: the seeders of the two
// phases against each other, then the leechers. one line per field that differs.
func Differences(first, second *Observation) (diffs []string) {
	for _, f1 := range first.Fixtures {
		for _, f2 := range second.Fixtures {
			if f1.Name != f2.Name {
				continue
			}
			for _, role := range []struct{ label, l, r string }{
				{"as seeder", first.Seeder, second.Seeder},
				{"as leecher", first.Leecher, second.Leecher},
			} {
				l, r := f1.Nodes[role.l], f2.Nodes[role.r]
				if l == nil || r == nil {
					continue
				}
				diffs = append(diffs, compare(f1.Name, role.label, role.l, role.r, l, r)...)
			}
		}
	}
	return diffs
}

func compare(fixture, role, left, right string, l, r *NodeObservation) (out []string) {
	add := func(field, lv, rv string) {
		if lv != rv {
			out = append(out, fmt.Sprintf("%s %s %s: %s=%s | %s=%s", fixture, role, field, left, lv, right, rv))
		}
	}
	add("extensions", list(l.Extensions), list(r.Extensions))
	add("reserved bits", l.Reserved, r.Reserved)
	add("wire messages", keys(l.Messages), keys(r.Messages))
	add("extended messages", keys(l.ExtMessages), keys(r.ExtMessages))
	add("dht queries", keys(l.DHT), keys(r.DHT))
	le, lp, _ := l.announceSummary()
	re, rp, _ := r.announceSummary()
	add("tracker events", list(le), list(re))
	add("tracker params", list(lp), list(rp))
	return out
}

func keys(m map[string]int) string {
	k := make([]string, 0, len(m))
	for name := range m {
		k = append(k, name)
	}
	sort.Strings(k)
	return list(k)
}
