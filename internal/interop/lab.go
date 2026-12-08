package interop

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"
)

// Lab is the isolated environment for one phase: a tracker, a recording dht node per client, and the
// generated corpus. a new Lab is the reset between phases.
type Lab struct {
	Tracker *Tracker
	Corpus  []*Fixture
	// Content is the directory holding the generated content, the seeding node's Dir.
	Content string

	dhts    map[string]*DHTRecorder
	proxies []*Proxy
}

// NewLab generates the corpus for specs beneath a new directory. names are the nodes that will take part.
func NewLab(t testing.TB, passkey string, specs []Spec, names ...string) (*Lab, error) {
	l := &Lab{
		Tracker: NewTracker(t, passkey),
		Content: t.TempDir(),
		dhts:    map[string]*DHTRecorder{},
	}
	for _, n := range names {
		l.dhts[n] = NewDHTRecorder(t)
	}
	for _, s := range specs {
		fx, err := Generate(l.Content, l.Tracker.URL(), s)
		if err != nil {
			return nil, err
		}
		l.Corpus = append(l.Corpus, fx)
	}
	return l, nil
}

// DHT the recording dht node for the named client.
func (l *Lab) DHT(name string) *DHTRecorder { return l.dhts[name] }

// Run seeds the corpus from seeder, downloads it with leecher and records what both did. each peer is only
// ever handed the proxy in front of the other, so all peer traffic is observed.
func (l *Lab) Run(ctx context.Context, t testing.TB, phase string, seeder, leecher Node, timeout time.Duration) (*Observation, error) {
	toSeeder := NewProxy(t, leecher.Name(), seeder.Name(), seeder.Addr())
	toLeecher := NewProxy(t, seeder.Name(), leecher.Name(), leecher.Addr())
	l.proxies = append(l.proxies, toSeeder, toLeecher)
	l.Tracker.Register(seeder.Name(), seeder.Addr().Port(), toSeeder.Addr)
	l.Tracker.Register(leecher.Name(), leecher.Addr().Port(), toLeecher.Addr)

	start := time.Now()
	for _, fx := range l.Corpus {
		if err := seeder.Add(ctx, fx, true); err != nil {
			return nil, fmt.Errorf("seeder %s add %s: %w", seeder.Name(), fx.Name, err)
		}
	}
	// one deadline for the whole corpus rather than per torrent, a client that moves nothing would
	// otherwise take timeout * len(corpus).
	sctx, scancel := context.WithTimeout(ctx, timeout)
	defer scancel()
	for _, fx := range l.Corpus {
		if err := waitComplete(sctx, seeder, fx); err != nil {
			return nil, fmt.Errorf("seeder %s never finished checking %s: %w", seeder.Name(), fx.Name, err)
		}
	}

	obs := &Observation{Phase: phase, Seeder: seeder.Name(), Leecher: leecher.Name()}
	byname := map[string]*FixtureObservation{}
	for _, fx := range l.Corpus {
		if err := leecher.Add(ctx, fx, false); err != nil {
			return nil, fmt.Errorf("leecher %s add %s: %w", leecher.Name(), fx.Name, err)
		}
		fo := &FixtureObservation{Name: fx.Name, Private: fx.Private, Nodes: map[string]*NodeObservation{}}
		byname[fx.Name] = fo
		obs.Fixtures = append(obs.Fixtures, fo)
	}

	lctx, lcancel := context.WithTimeout(ctx, timeout)
	defer lcancel()
	for _, fx := range l.Corpus {
		fo := byname[fx.Name]
		// a torrent that never completes is an observation, not a harness failure.
		if err := waitComplete(lctx, leecher, fx); err == nil {
			fo.Complete = true
			fo.Elapsed = time.Since(start)
			fo.Intact = fx.Digest(leecher.Dir()) == fx.Digest(seeder.Dir())
		}
	}

	time.Sleep(3 * time.Second) // let trailing announces, dht queries and extension messages land.

	for _, fx := range l.Corpus {
		fo := byname[fx.Name]
		for _, n := range []Node{seeder, leecher} {
			no := &NodeObservation{DHT: map[string]int{}, Notes: n.Notes(ctx, fx)}
			fo.Nodes[n.Name()] = no

			for _, q := range l.dhts[n.Name()].Queries() {
				if q.InfoHash == fx.ID.String() {
					no.DHT[q.Query]++
				}
			}
			for _, a := range l.Tracker.Announces() {
				if a.InfoHash == fx.ID.String() && l.Tracker.Name(a.Port) == n.Name() {
					no.Announces = append(no.Announces, a)
				}
			}
		}
		for _, p := range l.proxies {
			for _, c := range p.Conns() {
				for _, s := range []*Stream{&c.Up, &c.Down} {
					if s.InfoHash != fx.ID.String() {
						continue
					}
					if no := fo.Nodes[s.From]; no != nil {
						no.addStream(c, s)
					}
				}
			}
		}
		for _, no := range fo.Nodes {
			sort.Strings(no.Extensions)
		}
	}
	return obs, nil
}

func waitComplete(ctx context.Context, n Node, fx *Fixture) error {
	for {
		ok, err := n.Complete(ctx, fx)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
