package watch

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/store"
)

// Floods whose sender hides behind a forged path. The hops before the first
// real relay are whatever the sender wrote, so counting by first hop (B1)
// misses them: here packets are counted by what they carry (B7), forged hops
// are looked for (B6), and the zone comes from the relays all the packets went
// through (origin).
const (
	hideWindow   = 30 * time.Minute // packets searched for forged paths
	settle       = time.Minute      // copies of a flood still arriving
	surgeMin     = 40               // packets of one class in floodWindow
	surgeFactor  = 3                // × the class's p95
	surgeSlots   = 36               // 10-min slots of history needed: 6 h
	baseEvery    = 30 * time.Minute
	forgedMin    = 8 // packets with a clue, in one class
	forgedShare  = 0.25
	forgedClues  = 4     // clues naming different relays
	forgedHopKm  = 250.0 // p99 of the hops on record: 200 km
	recordMin    = 5     // packets through a relay before its silence means something
	influxWide   = 20    // new nodes in an hour, whole network (4 at most as a rule)
	influxSettle = 24 * time.Hour
	influxKnown  = 50 // nodes older than that: the database is not being filled
)

// class is one kind of traffic: a payload type, and the channel for group
// packets (-1 for the others, or for all channels together).
type class struct {
	typ     uint8
	channel int
}

func (c class) String() string {
	if c.channel < 0 {
		return typeLabel(c.typ)
	}
	return fmt.Sprintf("%s %02X", typeLabel(c.typ), c.channel)
}

// flood is one flooded packet with its copies, oldest first.
type flood struct {
	class  class
	packet string
	sender string // adverts name theirs
	first  time.Time
	copies []store.FloodCopy
	// shared are the hops all the copies start with: what the sender wrote, if
	// anything, then the relays before the flood spread.
	shared [][]byte
	// cut is how many leading hops are not to be believed.
	cut int
}

// gather groups copies, sorted by packet, into floods.
func gather(copies []store.FloodCopy) []*flood {
	var out []*flood
	for i, c := range copies {
		path := hops(c.HashSize, c.Path)
		if i == 0 || c.PacketHash != copies[i-1].PacketHash {
			out = append(out, &flood{class: class{c.PayloadType, c.Channel}, packet: c.PacketHash, sender: c.Origin,
				first: c.At, shared: path})
		}
		f := out[len(out)-1]
		f.copies = append(f.copies, c)
		f.shared = f.shared[:commonHops(f.shared, path)]
	}
	return out
}

// commonHops is how many leading hops two paths share.
func commonHops(a, b [][]byte) int {
	n := 0
	for n < len(a) && n < len(b) && bytes.Equal(a[n], b[n]) {
		n++
	}
	return n
}

func (e *Engine) resolveHops(path [][]byte, observer string) []ingest.Resolution {
	hashes := make([]meshcore.Hash, len(path))
	for i, h := range path {
		hashes[i] = meshcore.NewHash(h)
	}
	return ingest.ResolveHops(e.r, hashes, "", observer)
}

// reports is when each observer reported floods, by 5-minute slot: an observer
// offline denies nothing.
type reports map[string]map[int64]bool

func reportSlot(t time.Time) int64 { return t.Unix() / 300 }

func reportsOf(floods []*flood) reports {
	r := reports{}
	for _, f := range floods {
		for _, c := range f.copies {
			if r[c.Observer] == nil {
				r[c.Observer] = map[int64]bool{}
			}
			r[c.Observer][reportSlot(c.At)] = true
		}
	}
	return r
}

// asked tells whether a relay, itself an observer online at the time, should
// have reported the flood it is said to have relayed, and whether it did.
func (f *flood) asked(relay string, on reports) (asked, reported bool) {
	if !on[relay][reportSlot(f.first)] {
		return false, false
	}
	for _, c := range f.copies {
		if c.Observer == relay {
			return true, true
		}
	}
	return true, false
}

// baseline is the ordinary state of the network, read well before the packets
// it judges so an attack under way does not pass for normal.
type baseline struct {
	at time.Time
	// peak is the p95 of each class's packets per floodWindow, nil without
	// enough history.
	peak map[class]int
	// honest relays are observers that reported all the packets they relayed.
	honest map[string]bool
}

func (e *Engine) baseline(ctx context.Context, now time.Time) (baseline, error) {
	if !e.base.at.IsZero() && now.Sub(e.base.at) < baseEvery {
		return e.base, nil
	}
	rates, err := e.src.WatchFloodRates(ctx, now.Add(-26*time.Hour), now.Add(-2*time.Hour), floodWindow)
	if err != nil {
		return baseline{}, err
	}
	copies, err := e.src.WatchFloods(ctx, now.Add(-4*time.Hour), now.Add(-2*time.Hour), nil)
	if err != nil {
		return baseline{}, err
	}
	e.base = baseline{at: now, peak: peaks(rates), honest: e.honestRelays(gather(copies), now.Add(-4*time.Hour))}
	return e.base, nil
}

// peaks is the p95 per class over the slots with any traffic.
func peaks(rates []store.FloodRate) map[class]int {
	slots := map[int]bool{}
	counts := map[class]map[int]int{}
	add := func(c class, slot, n int) {
		if counts[c] == nil {
			counts[c] = map[int]int{}
		}
		counts[c][slot] += n
	}
	for _, r := range rates {
		slots[r.Slot] = true
		add(class{r.PayloadType, -1}, r.Slot, r.Packets)
		if r.Channel >= 0 {
			add(class{r.PayloadType, r.Channel}, r.Slot, r.Packets)
		}
	}
	if len(slots) < surgeSlots {
		return nil
	}
	out := map[class]int{}
	for c, by := range counts {
		ns := make([]int, len(slots)-len(by), len(slots))
		for _, n := range by {
			ns = append(ns, n)
		}
		sort.Ints(ns)
		out[c] = ns[int(0.95*float64(len(ns)-1))]
	}
	return out
}

func (e *Engine) honestRelays(floods []*flood, since time.Time) map[string]bool {
	on := reportsOf(floods)
	named, silent := map[string]int{}, map[string]int{}
	for _, f := range floods {
		if f.first.Before(since.Add(settle)) {
			continue // its first copies may be out of the window
		}
		relays := map[string]bool{}
		for _, c := range f.copies {
			if c.HashSize < 2 {
				continue
			}
			for _, r := range e.resolveHops(hops(c.HashSize, c.Path), c.Observer) {
				if r.Resolved() {
					relays[r.Key] = true
				}
			}
		}
		for k := range relays {
			if asked, reported := f.asked(k, on); asked {
				named[k]++
				if !reported {
					silent[k]++
				}
			}
		}
	}
	out := map[string]bool{}
	for k, n := range named {
		out[k] = n >= recordMin && silent[k]*20 <= n
	}
	return out
}

// B6, B7.
func (e *Engine) flooding(ctx context.Context, now time.Time) ([]Alert, error) {
	base, err := e.baseline(ctx, now)
	if err != nil {
		return nil, fmt.Errorf("B6/B7: %w", err)
	}
	since := now.Add(-hideWindow)
	copies, err := e.src.WatchFloods(ctx, since, now, nil)
	if err != nil {
		return nil, fmt.Errorf("B6/B7: %w", err)
	}
	floods := gather(copies)
	on := reportsOf(floods)
	byClass, lately := map[class][]*flood{}, map[class][]*flood{}
	clues := map[string][][]string{}
	for _, f := range floods {
		if f.first.Before(since.Add(settle)) {
			continue
		}
		if f.first.Before(now.Add(-settle)) {
			clues[f.packet] = e.forgedHops(f, base.honest, on)
		}
		byClass[f.class] = append(byClass[f.class], f)
		if f.first.Before(now.Add(-floodWindow)) {
			continue
		}
		lately[f.class] = append(lately[f.class], f)
		if f.class.channel >= 0 {
			all := class{f.class.typ, -1}
			lately[all] = append(lately[all], f)
		}
	}
	var out []Alert
	for c, fs := range byClass {
		if a, ok := e.forgedPaths(c, fs, clues); ok {
			out = append(out, a)
		}
	}
	return append(out, e.surges(lately, base.peak)...), nil
}

// forgedHops looks for hops the packet never went through, among those its
// copies share: a relay met again further on, a hop too long for radio, or a
// relay that is an honest observer and never heard the packet. It returns the
// relays each clue rests on, and cuts the path after the last one. Any single
// clue has innocent causes (a node misplaced, a hash misread): forgedPaths
// wants many.
func (e *Engine) forgedHops(f *flood, honest map[string]bool, on reports) [][]string {
	if len(f.copies) < 2 || len(f.shared) == 0 || len(f.shared[0]) < 2 {
		return nil // one-byte hashes repeat and collide by themselves
	}
	var out [][]string
	clue := func(i int, relays ...string) {
		out = append(out, relays)
		f.cut = max(f.cut, i+1)
	}
	res := e.resolveHops(f.shared, "")
	for i, h := range f.shared {
		if f.meetsAgain(h, i) {
			clue(i, firstNonEmpty(res[i].Key, meshcore.NewHash(h).String()))
		}
		if !res[i].Resolved() {
			continue
		}
		if asked, reported := f.asked(res[i].Key, on); asked && !reported && honest[res[i].Key] {
			clue(i, res[i].Key)
		}
		if i+1 < len(res) && res[i+1].Resolved() && e.apartKm(res[i].Key, res[i+1].Key) > forgedHopKm {
			clue(i, res[i].Key, res[i+1].Key)
		}
	}
	// The last forged hop, against the relays that really heard the sender.
	if last := len(f.shared) - 1; res[last].Resolved() {
		next, far := 0, 0
		for _, c := range f.copies {
			path := hops(c.HashSize, c.Path)
			if len(path) <= last+1 {
				continue
			}
			if k := e.entry(path[last+1]); k != "" {
				next++
				if e.apartKm(res[last].Key, k) > forgedHopKm {
					far++
				}
			}
		}
		if far > 0 && far == next {
			clue(last, res[last].Key)
		}
	}
	return out
}

func (f *flood) meetsAgain(hash []byte, at int) bool {
	for _, c := range f.copies {
		for j, h := range hops(c.HashSize, c.Path) {
			if j > at && bytes.Equal(h, hash) {
				return true
			}
		}
	}
	return false
}

// apartKm is the distance between two nodes, 0 when unknown.
func (e *Engine) apartKm(a, b string) float64 {
	_, la, lo := e.node(a, "")
	_, lb, lp := e.node(b, "")
	if la == nil || lo == nil || lb == nil || lp == nil {
		return 0
	}
	return distKm(*la, *lo, *lb, *lp)
}

func (e *Engine) forgedPaths(c class, floods []*flood, clues map[string][][]string) (Alert, bool) {
	var forged []*flood
	var packets, relays []string
	used := map[string]bool{}
	distinct := 0
	for _, f := range floods {
		if len(clues[f.packet]) == 0 {
			continue
		}
		forged = append(forged, f)
		packets = append(packets, f.packet)
		for _, names := range clues[f.packet] {
			// One misplaced or faulty node is in all the clues it causes: count
			// those that share no relay.
			fresh := true
			for _, n := range names {
				fresh = fresh && !used[n]
			}
			if !fresh {
				continue
			}
			distinct++
			for _, n := range names {
				used[n] = true
			}
			if _, ok := e.r.Get(names[0]); ok {
				relays = append(relays, names[0])
			}
		}
	}
	if len(forged) < forgedMin || float64(len(forged)) < forgedShare*float64(len(floods)) || distinct < forgedClues {
		return Alert{}, false
	}
	at, z, ok := e.origin(forged)
	if !ok {
		return Alert{}, false
	}
	nodes := []NodeRef{at.ref}
	for _, r := range firstN(relays, 10) {
		if r != at.ref.Key {
			ref, _, _ := e.node(r, "faux relais")
			nodes = append(nodes, ref)
		}
	}
	return Alert{
		ID: "B6:" + c.String(), Rule: "B6", Severity: 3, Zone: z, Nodes: nodes, Packets: firstN(packets, 10),
		Summary: fmt.Sprintf("%d paquets · %s", len(forged), c),
		Facts: []Fact{
			{"Chemins faux (30 min)", fmt.Sprintf("%d sur %d", len(forged), len(floods))},
			{"Faux relais", fmt.Sprint(distinct)},
			{"Type", c.String()},
			at.fact(),
		},
	}, true
}

func (e *Engine) surges(lately map[class][]*flood, peak map[class]int) []Alert {
	if peak == nil {
		return nil
	}
	limit := func(c class) int { return max(surgeMin, surgeFactor*peak[c]) }
	channel := map[uint8]bool{} // types with one channel over its limit
	for c, fs := range lately {
		if c.channel >= 0 && len(fs) >= limit(c) {
			channel[c.typ] = true
		}
	}
	var out []Alert
	for c, fs := range lately {
		if len(fs) < limit(c) || c.channel < 0 && channel[c.typ] {
			continue
		}
		at, z, ok := e.origin(fs)
		if !ok {
			continue
		}
		sev := Severity(2)
		if len(fs) >= 2*limit(c) {
			sev = 3
		}
		var packets []string
		for _, f := range fs {
			packets = append(packets, f.packet)
		}
		out = append(out, Alert{
			ID: "B7:" + c.String(), Rule: "B7", Severity: sev, Zone: z, Nodes: []NodeRef{at.ref},
			Packets: firstN(packets, 10),
			Summary: fmt.Sprintf("%d paquets en 10 min · %s", len(fs), c),
			Facts: []Fact{
				{"10 dernières min", fmt.Sprint(len(fs))},
				{"Pic habituel", fmt.Sprint(peak[c])},
				{"Type", c.String()},
				at.fact(),
			},
		})
	}
	return out
}

// source is where a set of floods seems to come from.
type source struct {
	ref   NodeRef
	share float64 // of the floods that went through it
}

func (s source) fact() Fact {
	return Fact{"Entrée", fmt.Sprintf("%s (%.0f %%)", firstNonEmpty(s.ref.Name, short(s.ref.Key)), 100*s.share)}
}

// origin finds the relay nearest to whoever sent the floods: of those at least
// half the floods went through, the one met earliest. Forged hops vary from
// packet to packet, the relay next to the sender does not. Observers count as
// the last hop of what they heard. Failing that, the relay most floods share.
func (e *Engine) origin(floods []*flood) (source, Zone, bool) {
	type tally struct {
		floods, depth int
	}
	seen := map[string]*tally{}
	for _, f := range floods {
		depth := map[string]int{}
		note := func(key string, d int) {
			if old, ok := depth[key]; !ok || d < old {
				depth[key] = d
			}
		}
		for _, c := range f.copies {
			path := hops(c.HashSize, c.Path)
			path = path[min(f.cut, len(path)):]
			for i, r := range e.resolveHops(path, c.Observer) {
				if r.Resolved() {
					note(r.Key, i)
				}
			}
			note(c.Observer, len(path))
		}
		for k, d := range depth {
			if seen[k] == nil {
				seen[k] = &tally{}
			}
			seen[k].floods++
			seen[k].depth += d
		}
	}
	best, bestDepth := "", math.Inf(1)
	for k, t := range seen {
		if _, lat, lon := e.node(k, ""); lat == nil || lon == nil {
			continue
		}
		depth := float64(t.depth) / float64(t.floods)
		if 2*t.floods < len(floods) {
			// Behind any relay half the floods share, by how few do.
			depth = 1000 + float64(len(floods)-t.floods)
		}
		if depth < bestDepth || depth == bestDepth && k < best {
			best, bestDepth = k, depth
		}
	}
	if best == "" {
		return source{}, Zone{}, false
	}
	ref, lat, lon := e.node(best, "entrée")
	var z zone
	z.add(lat, lon)
	return source{ref, float64(seen[best].floods) / float64(len(floods))}, z.box(), true
}

// influx raises C3: new nodes by the dozen, in one cell (~25 km), or over the
// whole network when they all came in through one relay. Fake nodes claim any
// position, but are sent from one.
func (e *Engine) influx(ctx context.Context, now time.Time, nodes []store.NodeRow) ([]Alert, error) {
	fresh := map[string]store.NodeRow{}
	settled := map[string]bool{}
	cells := map[[2]int][]store.NodeRow{}
	for _, n := range nodes {
		age := now.Sub(n.FirstSeen)
		if age >= influxSettle {
			settled[n.Key] = true
		}
		if age > time.Hour {
			continue
		}
		fresh[n.Key] = n
		if n.Latitude != nil && n.Longitude != nil {
			c := [2]int{int(math.Floor(*n.Latitude / 0.25)), int(math.Floor(*n.Longitude / 0.25))}
			cells[c] = append(cells[c], n)
		}
	}
	var err error
	if len(fresh) >= influxWide && len(settled) >= influxKnown {
		var copies []store.FloodCopy
		if copies, err = e.src.WatchFloods(ctx, now.Add(-time.Hour), now, []int16{int16(meshcore.PayloadAdvert)}); err == nil {
			if a, ok := e.wideInflux(gather(copies), fresh, settled); ok {
				return []Alert{a}, nil
			}
		}
	}
	var out []Alert
	for c, ns := range cells {
		if len(ns) < influxMin {
			continue
		}
		var z zone
		var refs []NodeRef
		for _, n := range ns {
			z.add(n.Latitude, n.Longitude)
			refs = append(refs, NodeRef{Key: n.Key, Name: n.Name, Role: "nouveau"})
		}
		out = append(out, Alert{
			ID: fmt.Sprintf("C3:%d,%d", c[0], c[1]), Rule: "C3", Severity: 2, Zone: z.box(), Nodes: firstRefs(refs, 20),
			Summary: fmt.Sprintf("%d nouveaux nœuds en 1 h", len(ns)),
			Facts:   []Fact{{"Nouveaux (1 h)", fmt.Sprint(len(ns))}},
		})
	}
	return out, err
}

func (e *Engine) wideInflux(adverts []*flood, fresh map[string]store.NodeRow, settled map[string]bool) (Alert, bool) {
	var theirs []*flood
	var refs []NodeRef
	var packets []string
	seen := map[string]bool{}
	for _, f := range adverts {
		n, ok := fresh[f.sender]
		if !ok || seen[f.sender] {
			continue
		}
		// An observer that just joined brings the nodes around it, all new.
		known := false
		for _, c := range f.copies {
			known = known || settled[c.Observer]
		}
		if !known {
			continue
		}
		seen[f.sender] = true
		theirs = append(theirs, f)
		packets = append(packets, f.packet)
		refs = append(refs, NodeRef{Key: n.Key, Name: n.Name, Role: "nouveau"})
	}
	if len(theirs) < influxWide {
		return Alert{}, false
	}
	at, z, ok := e.origin(theirs)
	if !ok || at.share < 0.5 {
		return Alert{}, false
	}
	return Alert{
		ID: "C3:*", Rule: "C3", Severity: 3, Zone: z, Nodes: append([]NodeRef{at.ref}, firstRefs(refs, 20)...),
		Packets: firstN(packets, 10),
		Summary: fmt.Sprintf("%d nouveaux nœuds en 1 h, même entrée", len(theirs)),
		Facts:   []Fact{{"Nouveaux (1 h)", fmt.Sprint(len(theirs))}, at.fact()},
	}, true
}
