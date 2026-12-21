package watch

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/store"
)

// An advert heard again hours later was sent again by someone, and the node
// it names is the one party not to blame. The paths of the late copies tell:
//
//   - A relay on all of them and on none of the first ones held the packet and
//     let it go late: a backlog, not an attack (D3).
//   - No such relay: the packet was put back on the air as captured (A3).
//
// What looks the same but is neither: a node without RTC starts every boot at
// the firmware's default date (VolatileRTCClock, May 2024), so it sends the
// very same adverts after each one; and a companion sharing a contact sends
// its stored advert again, direct and zero-hop.
const (
	lateAfter    = time.Hour        // a copy this long after the first is no slow flood
	waveGap      = 10 * time.Minute // copies further apart come from separate sendings
	lateMin      = 3                // distinct adverts from one source, in 24 h
	replayClock  = 10 * time.Minute // the advert was timed right when first sent
	lateZoneKm   = 40
	lateMaxNodes = 10
)

// sighting is one late sending of an advert.
type sighting struct {
	packet, origin string
	delay          time.Duration
	at             time.Time
	// held: relays on every late copy and no earlier one, by key.
	held []string
	// last: without any, the last relay the late copies share, "" if none.
	last      string
	observers []string
}

// reemissions raises D3 and A3 from the adverts flagged as replays.
func (e *Engine) reemissions(ctx context.Context, now time.Time, replays []store.AdvertRow) ([]Alert, error) {
	if len(replays) == 0 {
		return nil, nil
	}
	timed := map[string]int64{}
	for _, a := range replays {
		timed[a.PacketHash] = a.Timestamp
	}
	copies, err := e.src.WatchReheardAdverts(ctx, now.Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	var late, replayed []sighting
	for i := 0; i < len(copies); {
		j := i
		for j < len(copies) && copies[j].PacketHash == copies[i].PacketHash {
			j++
		}
		ts, ok := timed[copies[i].PacketHash]
		for _, s := range e.sightings(copies[i:j]) {
			switch {
			case len(s.held) > 0:
				late = append(late, s)
			case ok && s.at.Add(-s.delay).Sub(time.Unix(ts, 0)).Abs() <= replayClock:
				replayed = append(replayed, s)
			}
		}
		i = j
	}
	return append(e.lateRelays(late), e.replayedAdverts(replayed)...), nil
}

// sightings splits one advert's copies, oldest first, into sendings and
// returns the late ones. The largest is the original flood: what precedes it
// is an observer whose clock is slow.
func (e *Engine) sightings(copies []store.AdvertCopy) []sighting {
	var waves [][]store.AdvertCopy
	for i, c := range copies {
		if i == 0 || c.At.Sub(copies[i-1].At) > waveGap {
			waves = append(waves, nil)
		}
		waves[len(waves)-1] = append(waves[len(waves)-1], c)
	}
	first := 0
	for i, w := range waves {
		if len(w) > len(waves[first]) {
			first = i
		}
	}
	if len(waves) == 0 {
		return nil
	}
	early := map[string]bool{}
	note := func(w []store.AdvertCopy) {
		for _, c := range w {
			for _, h := range hops(c) {
				early[string(h)] = true
			}
		}
	}
	note(waves[first])
	var out []sighting
	for _, w := range waves[first+1:] {
		start := waves[first][0].At
		if s, ok := e.sighting(w, early); ok && w[0].At.Sub(start) > lateAfter {
			s.delay = w[0].At.Sub(start)
			out = append(out, s)
		}
		note(w)
	}
	return out
}

func (e *Engine) sighting(wave []store.AdvertCopy, early map[string]bool) (sighting, bool) {
	var floods []store.AdvertCopy
	s := sighting{packet: wave[0].PacketHash, origin: wave[0].Origin, at: wave[0].At}
	for _, c := range wave {
		if !c.Flood {
			continue // a contact shared, or a zero-hop advert
		}
		floods = append(floods, c)
		if c.Observer != "" && !contains(s.observers, c.Observer) {
			s.observers = append(s.observers, c.Observer)
		}
	}
	if len(floods) == 0 {
		return s, false
	}
	shared := hops(floods[0])
	for _, c := range floods[1:] {
		h, n := hops(c), 0
		for n < len(shared) && n < len(h) && bytes.Equal(shared[n], h[n]) {
			n++
		}
		shared = shared[:n]
	}
	var hashes []meshcore.Hash
	for _, h := range shared {
		hashes = append(hashes, meshcore.NewHash(h))
	}
	unseen := false
	for i, r := range ingest.ResolveHops(e.r, hashes, s.origin, "") {
		if !early[string(shared[i])] {
			unseen = true
			if r.Resolved() {
				s.held = append(s.held, r.Key)
			}
		}
		if r.Resolved() {
			s.last = r.Key
		}
	}
	// A relay held it, but nobody we can name.
	return s, !unseen || len(s.held) > 0
}

func hops(c store.AdvertCopy) [][]byte {
	var out [][]byte
	for i := 0; c.HashSize > 0 && i+c.HashSize <= len(c.Path); i += c.HashSize {
		out = append(out, c.Path[i:i+c.HashSize])
	}
	return out
}

// lateRelays names, again and again, the relay that explains the most late
// adverts still unexplained. Relays always seen together cannot be told
// apart: one alert, a reticle on each.
func (e *Engine) lateRelays(late []sighting) []Alert {
	var out []Alert
	for {
		by := map[string]map[string]bool{}
		for _, s := range late {
			for _, k := range s.held {
				if by[k] == nil {
					by[k] = map[string]bool{}
				}
				by[k][s.packet] = true
			}
		}
		best := 0
		for _, ps := range by {
			best = max(best, len(ps))
		}
		if best < lateMin {
			return out
		}
		var tops []string
		for k, ps := range by {
			if len(ps) == best {
				tops = append(tops, k)
			}
		}
		sort.Strings(tops)
		var suspects []string
		for _, k := range tops {
			if sameSet(by[k], by[tops[0]]) {
				suspects = append(suspects, k)
			}
		}
		var rest, mine []sighting
		for _, s := range late {
			if contains(s.held, suspects[0]) {
				mine = append(mine, s)
			} else {
				rest = append(rest, s)
			}
		}
		late = rest

		var zones []Zone
		var nodes []NodeRef
		var names []string
		for _, k := range suspects {
			ref, lat, lon := e.node(k, "relais")
			nodes = append(nodes, ref)
			names = append(names, e.nameOf(k))
			var z zone
			if z.add(lat, lon); z.ok() {
				zones = append(zones, z.box())
			}
		}
		if len(zones) == 0 {
			continue
		}
		packets, origins, delay := tally(mine)
		out = append(out, Alert{
			ID: "D3:" + strings.Join(suspects, ","), Rule: "D3", Severity: 1, Zone: zones[0], Zones: zones[1:],
			Nodes: nodes, Packets: firstN(packets, 10),
			Summary: fmt.Sprintf("%s · %d annonces", strings.Join(names, " ou "), len(packets)),
			Facts: []Fact{
				{"Relais", strings.Join(names, " ou ")},
				{"Annonces (24 h)", fmt.Sprint(len(packets))},
				{"Nœuds concernés", fmt.Sprint(len(origins))},
				{"Retard max", minutes(delay)},
			},
		})
	}
}

// replayedAdverts groups the others by where they came back from: the last
// relay their late copies share, or the observer that heard them.
func (e *Engine) replayedAdverts(replayed []sighting) []Alert {
	by := map[string][]sighting{}
	for _, s := range replayed {
		src := s.last
		if src == "" && len(s.observers) > 0 {
			src = s.observers[0]
		}
		if src != "" {
			by[src] = append(by[src], s)
		}
	}
	var out []Alert
	for src, ss := range by {
		packets, origins, delay := tally(ss)
		if len(packets) < lateMin {
			continue
		}
		role := "observateur"
		if ss[0].last != "" {
			role = "dernier relais"
		}
		ref, lat, lon := e.node(src, role)
		nodes := []NodeRef{ref}
		var z zone
		z.add(lat, lon)
		for _, s := range ss {
			for _, o := range s.observers {
				if _, la, lo := e.node(o, ""); z.within(la, lo, lateZoneKm) {
					z.add(la, lo)
				}
			}
		}
		if !z.ok() {
			continue
		}
		for _, o := range firstN(origins, lateMaxNodes) {
			r, _, _ := e.node(o, "annonce rejouée")
			nodes = append(nodes, r)
		}
		out = append(out, Alert{
			ID: "A3:" + src, Rule: "A3", Severity: 2, Zone: z.box(), Nodes: nodes, Packets: firstN(packets, 10),
			Summary: fmt.Sprintf("%d annonces · %d nœud%s", len(packets), len(origins), plural(len(origins))),
			Facts: []Fact{
				{"Annonces (24 h)", fmt.Sprint(len(packets))},
				{"Nœuds rejoués", fmt.Sprint(len(origins))},
				{"Écart max", minutes(delay)},
				{"Entendu via", e.nameOf(src)},
			},
		})
	}
	return out
}

func tally(ss []sighting) (packets, origins []string, delay time.Duration) {
	for _, s := range ss {
		if !contains(packets, s.packet) {
			packets = append(packets, s.packet)
		}
		if !contains(origins, s.origin) {
			origins = append(origins, s.origin)
		}
		delay = max(delay, s.delay)
	}
	return packets, origins, delay
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// forgery tells a forged advert from a corrupted reception. Both fail the
// signature, and bit errors hit the name or the position as easily as the
// key, so one bad copy proves nothing, nor does a key nobody has: there is no
// one to impersonate. A forgery claims a real node's key with a name or a
// place that node never signed, and says the same thing twice: noise does not
// repeat itself.
func (e *Engine) forgery(key string, rows, signed []store.AdvertRow) (Alert, bool) {
	n, known := e.r.Get(key)
	if !known {
		return Alert{}, false
	}
	names := map[string]bool{"": true, strings.TrimSpace(n.Name): true}
	type place struct{ lat, lon float64 }
	var places []place
	if n.Latitude != nil && n.Longitude != nil {
		places = append(places, place{*n.Latitude, *n.Longitude})
	}
	for _, a := range signed {
		names[strings.TrimSpace(a.Name)] = true
		if a.Latitude != nil && a.Longitude != nil {
			places = append(places, place{*a.Latitude, *a.Longitude})
		}
	}
	type claim struct {
		name  string // "" when the name is the node's own
		moved float64
		sent  int
		last  map[string]time.Time // per packet
		rows  []store.AdvertRow
	}
	claims := map[string]*claim{}
	var best *claim
	for _, a := range rows {
		c := claim{last: map[string]time.Time{}}
		if name := strings.TrimSpace(a.Name); !names[name] {
			c.name = name
		}
		id := c.name
		if a.Latitude != nil && a.Longitude != nil && len(places) > 0 {
			d := math.Inf(1)
			for _, p := range places {
				d = math.Min(d, distKm(p.lat, p.lon, *a.Latitude, *a.Longitude))
			}
			if d > forgeMovedKm {
				c.moved = d
				id += fmt.Sprintf("|%.3f,%.3f", *a.Latitude, *a.Longitude)
			}
		}
		if c.name == "" && c.moved == 0 {
			continue
		}
		g := claims[id]
		if g == nil {
			g = &c
			claims[id] = g
		}
		// Copies of one sending arrive within minutes of each other.
		if at, ok := g.last[a.PacketHash]; !ok || a.At.Sub(at) > waveGap {
			g.sent++
		}
		g.last[a.PacketHash] = a.At
		g.rows = append(g.rows, a)
		if best == nil || g.sent > best.sent {
			best = g
		}
	}
	if best == nil || best.sent < forgeMin {
		return Alert{}, false
	}
	// Nodes never relay a bad signature: the sender is within reach of those
	// that heard it, wherever the forged position says.
	ref, lat, lon := e.node(key, "nœud visé")
	nodes := []NodeRef{ref}
	var z zone
	seen := map[string]bool{}
	for _, a := range best.rows {
		if a.Observer == "" || seen[a.Observer] {
			continue
		}
		seen[a.Observer] = true
		r, la, lo := e.node(a.Observer, "observateur")
		nodes = append(nodes, r)
		if z.within(la, lo, lateZoneKm) {
			z.add(la, lo)
		}
	}
	if !z.ok() {
		z.add(lat, lon)
	}
	if !z.ok() {
		return Alert{}, false
	}
	facts := []Fact{{"Nœud visé", e.nameOf(key)}}
	what := ""
	if best.name != "" {
		what = "« " + best.name + " »"
		facts = append(facts, Fact{"Faux nom", best.name})
	}
	if best.moved > 0 {
		if what == "" {
			what = fmt.Sprintf("déplacé de %.0f km", best.moved)
		}
		facts = append(facts, Fact{"Fausse position", fmt.Sprintf("à %.0f km", best.moved)})
	}
	return Alert{
		ID: "F2:" + key, Rule: "F2", Severity: 3, Zone: z.box(), Nodes: nodes,
		Summary: fmt.Sprintf("%s · %s", e.nameOf(key), what),
		Facts: append(facts,
			Fact{"Émissions (24 h)", fmt.Sprint(best.sent)},
			Fact{"Observateurs", fmt.Sprint(len(seen))},
			Fact{"Dernière", best.rows[len(best.rows)-1].At.UTC().Format("02/01 15:04")}),
	}, true
}
