// Package ingest turns raw observations into node facts and link samples.
package ingest

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/geo"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
)

// Node is what the resolver knows about a node, learned from ADVERT packets.
type Node struct {
	Key       string // full public key, uppercase hex
	Name      string
	NodeType  uint8
	Latitude  *float64
	Longitude *float64
	// PathHashSize is the path hash width (1..4 bytes) the node uses for packets
	// it originates, read from its adverts; 0 until one is seen.
	PathHashSize uint8
	// RegionScope says whether the node floods its own packets under a default
	// region, read from its flood adverts; ScopeUnknown until one is seen.
	RegionScope RegionScope
	// RegionName is the default region its scoped adverts carry, when one of
	// the candidate names (Resolver.Regions) fits; "" when unscoped or unknown.
	RegionName string
	// LastHeard is the last time the node was heard: an advert from it, a path
	// that unambiguously names it as a relay, or a packet it observed. The map
	// hides nodes silent for too long (see api Deps.NodeMaxAge).
	LastHeard time.Time
	// LastRelayed is the last time the node was named in a packet's path (or a
	// trace's): it forwards packets. Observers often do not, which a trace
	// routed through one finds out the hard way.
	LastRelayed time.Time
	// Observer: the node has published what it hears to one of our brokers.
	// Set on the copies Get and Nodes return, from Resolver.observers.
	Observer bool
	// ClockOffset is the node's clock minus ours when its latest advert first
	// reached us (adverts carry the sender's time), and ClockAt when that was.
	// Zero ClockAt: no advert timed yet. Propagation adds a few seconds at most.
	ClockOffset time.Duration
	ClockAt     time.Time
	// advertTS is the timestamp of the advert ClockOffset was taken from, so
	// further receptions of that advert, later by nature, do not re-time it.
	advertTS uint32
}

// observerName catches observers feeding other brokers than ours: by
// convention their names say so ("FR35CESS-OBS-01", "Lorient Observer").
var observerName = regexp.MustCompile(`(?i)obs`)

// IsObserver: the node publishes what it hears to our brokers, or its name
// says it is an observer (one feeding other brokers).
func (n *Node) IsObserver() bool {
	return n.Observer || observerName.MatchString(n.Name)
}

// ListenOnly reports an observer not seen relaying within window of now: it
// publishes what it hears but does not forward, so its links carry no
// traffic. The map draws it apart and leaves its links out. An observer named
// in a recent path is an uplinked repeater, and an ordinary node. The window
// matters: adverts do not say whether repeating is on, so a node switched to
// listen-only is only known by no longer showing up in paths.
func (n *Node) ListenOnly(now time.Time, window time.Duration) bool {
	if !n.IsObserver() {
		return false
	}
	return n.LastRelayed.IsZero() || now.Sub(n.LastRelayed) > window
}

// HasPosition reports whether this node can be drawn on a map.
func (n *Node) HasPosition() bool { return n.Latitude != nil && n.Longitude != nil }

// Resolution is the outcome of mapping a path hash back to a node.
//
// Ambiguity is a first-class result, not an error. A 1-byte path hash has only
// 256 values, so on a mesh of a few hundred nodes collisions are routine; a link
// built from an ambiguous hop would be a fabricated edge. The counters let the
// API report how much of the traffic could not be attributed, which is the
// honest denominator for everything else on the map.
type Resolution struct {
	Key        string
	Ambiguous  bool
	Candidates int
	// Keys are the live candidates of an ambiguous hash, for the decoder to
	// pick from by geography (Disambiguate).
	Keys []string
}

// Resolved reports whether exactly one node answers to the hash.
func (r Resolution) Resolved() bool { return r.Key != "" && !r.Ambiguous }

// Resolver maps path hashes to node public keys.
type Resolver struct {
	// MaxHopKm bounds the length of a single radio hop. Zero disables the check.
	// Set it before the resolver is shared.
	MaxHopKm float64
	// Regions names the region of scoped adverts. Set it before sharing.
	Regions *meshcore.RegionBook
	// MinPathHashBytes: narrower path hashes are not attributed to any node.
	// With hundreds of known nodes, a 1-byte hash (256 values) that matches a
	// single known node is as likely an unknown relay sharing its byte. Zero
	// accepts every width. Set it before sharing.
	MinPathHashBytes int
	// CandidateWindow: a node silent longer is no candidate for a hash another
	// live node shares. Nodes come and go, and a corrupted advert from before
	// signatures were checked left ghosts: near-copies of real keys, same
	// leading bytes, never heard again. Set it before sharing.
	CandidateWindow time.Duration
	now             func() time.Time

	mu    sync.RWMutex
	nodes map[string]*Node
	// byHash indexes every node under each hash width the format allows, so a
	// lookup is O(1) regardless of the width the sender chose.
	byHash map[meshcore.Hash][]string
	// observers holds every key that has published as an observer, whether or
	// not its advert has been heard yet.
	observers map[string]struct{}
	// advertSeen: per node, when each recent advert timestamp first arrived.
	advertSeen map[string]map[uint32]time.Time
}

// NewResolver returns an empty resolver.
func NewResolver() *Resolver {
	return &Resolver{
		CandidateWindow: 7 * 24 * time.Hour,
		now:             time.Now,
		nodes:           make(map[string]*Node),
		byHash:          make(map[meshcore.Hash][]string),
		observers:       make(map[string]struct{}),
		advertSeen:      make(map[string]map[uint32]time.Time),
	}
}

// Upsert records or updates a node. It returns the stored node and whether
// anything actually changed, so callers can avoid pointless database writes.
func (r *Resolver) Upsert(n Node) (*Node, bool) {
	key := strings.ToUpper(n.Key)
	if key == "" {
		return nil, false
	}
	// Positions stored before adverts were range-checked may be garbage.
	if n.Latitude != nil && n.Longitude != nil && !meshcore.ValidPosition(*n.Latitude, *n.Longitude) {
		n.Latitude, n.Longitude = nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, exists := r.nodes[key]
	if !exists {
		cp := n
		cp.Key = key
		r.nodes[key] = &cp
		r.indexLocked(key)
		return &cp, true
	}

	changed := false
	if n.Name != "" && n.Name != cur.Name {
		cur.Name, changed = n.Name, true
	}
	if n.NodeType != 0 && n.NodeType != cur.NodeType {
		cur.NodeType, changed = n.NodeType, true
	}
	if n.PathHashSize != 0 && n.PathHashSize != cur.PathHashSize {
		cur.PathHashSize, changed = n.PathHashSize, true
	}
	// A flood advert tells the scope, and the region when its name is known:
	// both replace what an older advert said.
	if n.RegionScope != ScopeUnknown && (n.RegionScope != cur.RegionScope || n.RegionName != cur.RegionName) {
		cur.RegionScope, cur.RegionName, changed = n.RegionScope, n.RegionName, true
	}
	// From storage at startup; NoteClock times live adverts.
	if n.ClockAt.After(cur.ClockAt) {
		cur.ClockOffset, cur.ClockAt = n.ClockOffset, n.ClockAt
	}
	// Not a change to persist: the database keeps its own last_seen.
	if n.LastHeard.After(cur.LastHeard) {
		cur.LastHeard = n.LastHeard
	}
	// Persisted separately (Sink.MarkRelayed), not through Upsert.
	if n.LastRelayed.After(cur.LastRelayed) {
		cur.LastRelayed = n.LastRelayed
	}
	// A node that has reported a position keeps it until it reports another one:
	// adverts without the lat/lon flag must not erase a known location.
	if n.Latitude != nil && n.Longitude != nil {
		if cur.Latitude == nil || cur.Longitude == nil || *cur.Latitude != *n.Latitude || *cur.Longitude != *n.Longitude {
			cur.Latitude, cur.Longitude, changed = n.Latitude, n.Longitude, true
		}
	}
	return cur, changed
}

// indexLocked adds key under every hash width. Caller holds the write lock.
func (r *Resolver) indexLocked(key string) {
	raw := decodeHex(key)
	if len(raw) == 0 {
		return
	}
	for w := 1; w <= meshcore.MaxHashSize && w <= len(raw); w++ {
		h := meshcore.NewHash(raw[:w])
		for _, existing := range r.byHash[h] {
			if existing == key {
				return
			}
		}
		r.byHash[h] = append(r.byHash[h], key)
	}
}

// Resolve maps a path hash to a node. Hashes narrower than MinPathHashBytes
// resolve to nothing.
func (r *Resolver) Resolve(h meshcore.Hash) Resolution {
	if r.MinPathHashBytes > 0 && h.Size() < r.MinPathHashBytes {
		return Resolution{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	c := r.byHash[h]
	switch len(c) {
	case 0:
		return Resolution{}
	case 1:
		return Resolution{Key: c[0], Candidates: 1}
	}
	// Several nodes share the hash: only the live ones count.
	var live []string
	if r.CandidateWindow > 0 {
		cut := r.now().Add(-r.CandidateWindow)
		for _, k := range c {
			if n := r.nodes[k]; n != nil && (n.LastHeard.After(cut) || n.LastRelayed.After(cut)) {
				live = append(live, k)
			}
		}
	}
	if len(live) == 0 {
		live = c
	}
	if len(live) == 1 {
		return Resolution{Key: live[0], Candidates: len(c)}
	}
	return Resolution{Ambiguous: true, Candidates: len(c), Keys: append([]string(nil), live...)}
}

// Disambiguate picks among the candidates of an ambiguous hop the only one
// within one radio hop (MaxHopKm) of every anchor: the hops either side
// already known, or the observer that heard it. Anchors without a position
// tell nothing and are skipped; with none placed, nothing is picked. "" when
// no single candidate fits.
func (r *Resolver) Disambiguate(keys []string, anchors ...string) string {
	if r.MaxHopKm <= 0 {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var placed []*Node
	for _, a := range anchors {
		if n := r.nodes[a]; n != nil && n.HasPosition() {
			placed = append(placed, n)
		}
	}
	if len(placed) == 0 {
		return ""
	}
	pick := ""
	for _, k := range keys {
		c := r.nodes[k]
		if c == nil || !c.HasPosition() {
			continue
		}
		fits := true
		for _, a := range placed {
			if geo.HaversineKm(*c.Latitude, *c.Longitude, *a.Latitude, *a.Longitude) > r.MaxHopKm {
				fits = false
				break
			}
		}
		if !fits {
			continue
		}
		if pick != "" {
			return "" // two fit: still ambiguous
		}
		pick = k
	}
	return pick
}

// Plausible reports whether nodes a and b can be one radio hop apart.
//
// A hash that matches a single known node is only unique among the nodes we
// have heard adverts from. When the real hop never advertised, the hash lands on
// whichever node shares it, possibly on another continent: every broker feeds
// the same resolver. Distance is the one check that does not depend on knowing
// every node. A pair with an unknown position passes, since it is not drawn.
func (r *Resolver) Plausible(a, b string) bool {
	if r.MaxHopKm <= 0 {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	na, nb := r.nodes[a], r.nodes[b]
	if na == nil || nb == nil || !na.HasPosition() || !nb.HasPosition() {
		return true
	}
	return geo.HaversineKm(*na.Latitude, *na.Longitude, *nb.Latitude, *nb.Longitude) <= r.MaxHopKm
}

// Touch records that a known node was heard at `at`. Unknown keys are ignored:
// a node exists only once an advert has introduced it.
func (r *Resolver) Touch(key string, at time.Time) {
	if key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := r.nodes[strings.ToUpper(key)]; n != nil && at.After(n.LastHeard) {
		n.LastHeard = at
	}
}

// MarkRelay records that key was named in a path at the given time: it
// relayed that packet, so it was also heard.
func (r *Resolver) MarkRelay(key string, at time.Time) {
	if key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := r.nodes[strings.ToUpper(key)]; n != nil {
		if at.After(n.LastHeard) {
			n.LastHeard = at
		}
		if at.After(n.LastRelayed) {
			n.LastRelayed = at
		}
	}
}

// AdvertKind is what one reception of a node's advert is.
type AdvertKind int

const (
	// AdvertCopy: an advert already received lately, come the long way round
	// (copies of one flood reach observers over a minute or so, and copies of
	// adverts sent close together interleave). Nothing new.
	AdvertCopy AdvertKind = iota
	// AdvertNew: a later advert than any before.
	AdvertNew
	// AdvertReplay: an advert first received over replayAfter ago, sent again.
	AdvertReplay
	// AdvertReset: an advert never seen, timed well before the node's latest:
	// its clock was set back (a reboot without RTC).
	AdvertReset
)

// replayAfter: an advert received again after this is no late copy.
// resetBefore: an unseen advert timed this far back is a clock set back, not
// one sent just before another and overtaken on the way.
const (
	replayAfter = time.Hour
	resetBefore = time.Hour
)

// NoteClock classifies a node's advert and times new ones against our
// clock: ts is the advert's timestamp, now when it reached relayd. Only the
// first reception of a new advert, or of one after a clock reset, sets the
// node's offset. Returns the offset and the kind; unknown nodes are AdvertCopy.
func (r *Resolver) NoteClock(key string, ts uint32, now time.Time) (time.Duration, AdvertKind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key = strings.ToUpper(key)
	n := r.nodes[key]
	if n == nil {
		return 0, AdvertCopy
	}
	seen := r.advertSeen[key]
	if seen == nil {
		seen = map[uint32]time.Time{}
		r.advertSeen[key] = seen
	}
	if first, ok := seen[ts]; ok || ts == n.advertTS {
		if ok && now.Sub(first) > replayAfter {
			return 0, AdvertReplay
		}
		return 0, AdvertCopy
	}
	seen[ts] = now
	// Keep a day of timestamps per node.
	for t, at := range seen {
		if now.Sub(at) > 24*time.Hour {
			delete(seen, t)
		}
	}
	kind := AdvertNew
	if n.advertTS != 0 && ts < n.advertTS {
		if time.Duration(n.advertTS-ts)*time.Second < resetBefore {
			return 0, AdvertCopy // sent just before the latest, overtaken on the way
		}
		kind = AdvertReset
	}
	n.advertTS = ts
	n.ClockOffset = time.Unix(int64(ts), 0).Sub(now).Round(time.Second)
	n.ClockAt = now
	return n.ClockOffset, kind
}

// MarkObserver records that key published what it hears, at the given time:
// it is alive, and it is an observer. Observer firmware often runs without
// relaying, which the UI needs to know before routing a trace through it.
func (r *Resolver) MarkObserver(key string, at time.Time) {
	if key == "" {
		return
	}
	key = strings.ToUpper(key)
	r.mu.Lock()
	r.observers[key] = struct{}{}
	r.mu.Unlock()
	r.Touch(key, at)
}

// Get returns a copy of a node by key.
func (r *Resolver) Get(key string) (Node, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n, ok := r.nodes[strings.ToUpper(key)]
	if !ok {
		return Node{}, false
	}
	cp := *n
	_, cp.Observer = r.observers[cp.Key]
	return cp, true
}

// Nodes returns every known node.
func (r *Resolver) Nodes() []Node {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Node, 0, len(r.nodes))
	for _, n := range r.nodes {
		cp := *n
		_, cp.Observer = r.observers[cp.Key]
		out = append(out, cp)
	}
	return out
}

// Len is the number of known nodes.
func (r *Resolver) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.nodes)
}

func decodeHex(s string) []byte {
	if len(s)%2 != 0 {
		return nil
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		hi, ok1 := hexVal(s[i*2])
		lo, ok2 := hexVal(s[i*2+1])
		if !ok1 || !ok2 {
			return nil
		}
		out[i] = hi<<4 | lo
	}
	return out
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}
