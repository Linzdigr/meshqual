package watch

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/store"
)

// Thresholds. Tuned to stay quiet on a healthy mesh: an alert must be worth
// a look.
const (
	replayGap        = 2 * time.Minute
	replayMin        = 3 // packets replayed through one entry
	replayZoneKm     = 40
	floodWindow      = 10 * time.Minute
	floodMin         = 60
	floodFactor      = 5.0
	advertStormMin   = 12 // distinct adverts of one node in an hour
	targetBurstMin   = 40 // packets to one destination in 10 min
	longFloodHops    = 30
	jamSilence       = 15 * time.Minute
	jamHeartbeat     = 5 * time.Minute // a live status this recent: the observer runs
	jamMinPerHour    = 20.0
	nameOverlap      = 48 * time.Hour
	nameMaxKeys      = 3 // more keys under one name: a default name
	nameNearKm       = 30
	cloneSpeedKmh    = 250.0
	cloneMinKm       = 20.0
	cloneBackKm      = 3.0 // back within this of the first place
	influxMin        = 10
	reboots          = 3
	corruptBits      = 24 // a key this close to a known one is that one, damaged
	loginBurstMin    = 10
	mappingMin       = 40
	echoMinFloods    = 50
	echoMaxShare     = 0.05
	echoNearKm       = 25
	squatEstablished = 14 * 24 * time.Hour
	squatNew         = 7 * 24 * time.Hour
	squatNearKm      = 30
	activeWithin     = 24 * time.Hour // both heard this recently
	overlapMin       = time.Hour      // the original heard this long after the newcomer appeared
	collisionKm      = 15             // one-byte twins this close share a zone
)

var payloadLabel = map[uint8]string{
	meshcore.PayloadReq: "requête", meshcore.PayloadResponse: "réponse", meshcore.PayloadTxtMsg: "message",
	meshcore.PayloadGrpTxt: "canal", meshcore.PayloadGrpData: "données canal", meshcore.PayloadAnonReq: "connexion",
	meshcore.PayloadPath: "chemin", meshcore.PayloadControl: "contrôle", meshcore.PayloadMultipart: "multipart",
}

func typeLabel(t uint8) string {
	if l, ok := payloadLabel[t]; ok {
		return l
	}
	return meshcore.PayloadName(t)
}

// A1: packets heard again well after their first reception. Copies of a
// flood arrive within seconds; one minutes later was sent again. An observer
// with a skewed clock could fake the gap, so the late copy must come from two
// observers, or from one that also heard the first.
func (e *Engine) replays(ctx context.Context, now time.Time) ([]Alert, error) {
	copies, err := e.src.WatchLateCopies(ctx, now.Add(-6*time.Hour), now.Add(-time.Hour), replayGap)
	if err != nil {
		return nil, fmt.Errorf("A1: %w", err)
	}
	type group struct {
		entry, observer string
		packets         []string
		types           map[uint8]bool
		maxGap          time.Duration
		observers       map[string]bool
	}
	groups := map[string]*group{}
	for i := 0; i < len(copies); {
		j := i
		for j < len(copies) && copies[j].PacketHash == copies[i].PacketHash {
			j++
		}
		pk := copies[i:j]
		i = j
		first := pk[0].At
		early, late := map[string]bool{}, map[string]bool{}
		var lateCopies []store.LateCopy
		for _, c := range pk {
			if c.At.Sub(first) > replayGap {
				late[c.Observer] = true
				lateCopies = append(lateCopies, c)
			} else {
				early[c.Observer] = true
			}
		}
		confirmed := len(late) >= 2
		for o := range late {
			confirmed = confirmed || early[o]
		}
		if !confirmed || len(lateCopies) == 0 || lateCopies[len(lateCopies)-1].At.Before(now.Add(-time.Hour)) {
			continue
		}
		entry, observer := "", lateCopies[0].Observer
		for _, c := range lateCopies {
			if k := e.entry(c.Entry); k != "" {
				entry = k
				break
			}
		}
		id := "obs:" + observer
		if entry != "" {
			id = "entry:" + entry
		}
		g := groups[id]
		if g == nil {
			g = &group{entry: entry, observer: observer, types: map[uint8]bool{}, observers: map[string]bool{}}
			groups[id] = g
		}
		g.packets = append(g.packets, pk[0].PacketHash)
		g.types[pk[0].PayloadType] = true
		g.maxGap = max(g.maxGap, lateCopies[len(lateCopies)-1].At.Sub(first))
		for o := range late {
			g.observers[o] = true
		}
	}
	var out []Alert
	for id, g := range groups {
		if len(g.packets) < replayMin {
			continue
		}
		sev := Severity(1)
		switch n := len(g.packets); {
		case n >= 20:
			sev = 3
		case n >= 5:
			sev = 2
		}
		var types []string
		for t := range g.types {
			types = append(types, typeLabel(t))
			// A replayed request can re-run a remote command; a path return
			// rewrites a route.
			if t == meshcore.PayloadReq || t == meshcore.PayloadAnonReq || t == meshcore.PayloadPath {
				sev = max(sev, 2)
			}
		}
		sort.Strings(types)
		var z zone
		var nodes []NodeRef
		if g.entry != "" {
			ref, lat, lon := e.node(g.entry, "entrée")
			nodes = append(nodes, ref)
			z.add(lat, lon)
		}
		for o := range g.observers {
			ref, lat, lon := e.node(o, "observateur")
			nodes = append(nodes, ref)
			// The zone is where the copy was sent again: observers far from
			// the entry heard it after more hops.
			if g.entry == "" || z.within(lat, lon, replayZoneKm) {
				z.add(lat, lon)
			}
		}
		if !z.ok() {
			continue
		}
		where := short(g.observer)
		if g.entry != "" {
			where = e.nameOf(g.entry)
		}
		out = append(out, Alert{
			ID: "A1:" + id, Rule: "A1", Severity: sev, Zone: z.box(), Nodes: nodes, Packets: firstN(g.packets, 10),
			Summary: fmt.Sprintf("%d paquet%s · %s", len(g.packets), plural(len(g.packets)), strings.Join(types, ", ")),
			Facts: []Fact{
				{"Paquets", fmt.Sprint(len(g.packets))},
				{"Écart max", minutes(g.maxGap)},
				{"Types", strings.Join(types, ", ")},
				{"Entrée", where},
				{"Observateurs", fmt.Sprint(len(g.observers))},
			},
		})
	}
	return out, nil
}

// B1: an entry point (first relay of floods, or the observer of zero-hop
// packets) suddenly carrying far more distinct packets than usual.
func (e *Engine) floods(ctx context.Context, now time.Time) ([]Alert, error) {
	rates, err := e.src.WatchEntryRates(ctx, now.Add(-24*time.Hour), now.Add(-floodWindow), nil)
	if err != nil {
		return nil, fmt.Errorf("B1: %w", err)
	}
	windows := float64(24*time.Hour-floodWindow) / float64(floodWindow)
	var out []Alert
	for _, r := range rates {
		base := float64(r.Before) / windows
		if r.Recent < floodMin || float64(r.Recent) < floodFactor*math.Max(base, 1) {
			continue
		}
		key, role := e.entry(r.Entry), "entrée"
		if key == "" && r.Observer != "" {
			key, role = r.Observer, "observateur"
		}
		if key == "" {
			continue
		}
		ref, lat, lon := e.node(key, role)
		var z zone
		z.add(lat, lon)
		if !z.ok() {
			continue
		}
		factor := float64(r.Recent) / math.Max(base, 1)
		sev := Severity(2)
		if factor >= 10 && r.Recent >= 150 {
			sev = 3
		}
		out = append(out, Alert{
			ID: "B1:" + key, Rule: "B1", Severity: sev, Zone: z.box(), Nodes: []NodeRef{ref},
			Summary: fmt.Sprintf("%d paquets en 10 min · ×%.0f", r.Recent, factor),
			Facts: []Fact{
				{"10 dernières min", fmt.Sprint(r.Recent)},
				{"Normale (10 min)", fmt.Sprintf("%.1f", base)},
				{"Facteur", fmt.Sprintf("×%.0f", factor)},
				{"Entrée", e.nameOf(key)},
			},
		})
	}
	return out, nil
}

// B2: one node sending adverts in a burst (boot loop, or on purpose).
func (e *Engine) advertStorms(ctx context.Context, now time.Time) ([]Alert, error) {
	counts, err := e.src.WatchOriginCounts(ctx, now.Add(-time.Hour), int16(meshcore.PayloadAdvert))
	if err != nil {
		return nil, fmt.Errorf("B2: %w", err)
	}
	var out []Alert
	for _, c := range counts {
		if c.Packets < advertStormMin {
			continue
		}
		ref, lat, lon := e.node(c.Origin, "émetteur")
		var z zone
		z.add(lat, lon)
		if !z.ok() {
			continue
		}
		sev := Severity(2)
		if c.Packets >= 30 {
			sev = 3
		}
		out = append(out, Alert{
			ID: "B2:" + c.Origin, Rule: "B2", Severity: sev, Zone: z.box(), Nodes: []NodeRef{ref},
			Summary: fmt.Sprintf("%d annonces en 1 h", c.Packets),
			Facts:   []Fact{{"Annonces (1 h)", fmt.Sprint(c.Packets)}, {"Nœud", e.nameOf(c.Origin)}},
		})
	}
	return out, nil
}

// B3: requests or private messages in bulk to one destination hash.
func (e *Engine) targetBursts(ctx context.Context, now time.Time) ([]Alert, error) {
	counts, err := e.src.WatchDestCounts(ctx, now.Add(-10*time.Minute),
		[]int16{int16(meshcore.PayloadReq), int16(meshcore.PayloadTxtMsg)})
	if err != nil {
		return nil, fmt.Errorf("B3: %w", err)
	}
	return e.destAlerts(counts, "B3", targetBurstMin, 100, "destinataire"), nil
}

// E1: anonymous login requests in bulk to one destination: a password being
// guessed.
func (e *Engine) loginBursts(ctx context.Context, now time.Time) ([]Alert, error) {
	counts, err := e.src.WatchDestCounts(ctx, now.Add(-10*time.Minute), []int16{int16(meshcore.PayloadAnonReq)})
	if err != nil {
		return nil, fmt.Errorf("E1: %w", err)
	}
	return e.destAlerts(counts, "E1", loginBurstMin, 30, "cible"), nil
}

func (e *Engine) destAlerts(counts []store.DestCount, rule string, minN, highN int, what string) []Alert {
	var out []Alert
	for _, c := range counts {
		if c.Packets < minN {
			continue
		}
		var z zone
		var nodes []NodeRef
		for _, h := range c.Entries {
			if k := e.entry(h); k != "" {
				ref, lat, lon := e.node(k, "entrée")
				nodes = append(nodes, ref)
				z.add(lat, lon)
			}
		}
		if !z.ok() {
			continue
		}
		sev := Severity(2)
		if c.Packets >= highN || (rule == "E1" && c.Senders >= 5) {
			sev = 3
		}
		dest := fmt.Sprintf("%02X", c.Dest)
		out = append(out, Alert{
			ID: rule + ":" + dest, Rule: rule, Severity: sev, Zone: z.box(), Nodes: nodes,
			Summary: fmt.Sprintf("%d paquets en 10 min → %s", c.Packets, dest),
			Facts: []Fact{
				{"Paquets (10 min)", fmt.Sprint(c.Packets)},
				{"Hash " + what, dest},
				{"Expéditeurs", fmt.Sprint(c.Senders)},
			},
		})
	}
	return out
}

// B4: floods heard after an abnormal number of hops (loops, flood limits off).
func (e *Engine) longFloods(ctx context.Context, now time.Time) ([]Alert, error) {
	floods, err := e.src.WatchLongFloods(ctx, now.Add(-30*time.Minute), longFloodHops)
	if err != nil {
		return nil, fmt.Errorf("B4: %w", err)
	}
	var out []Alert
	for _, f := range floods {
		if f.N < 3 {
			continue
		}
		key := e.entry(f.Entry)
		if key == "" {
			continue
		}
		ref, lat, lon := e.node(key, "entrée")
		var z zone
		z.add(lat, lon)
		if !z.ok() {
			continue
		}
		out = append(out, Alert{
			ID: "B4:" + key, Rule: "B4", Severity: 1, Zone: z.box(), Nodes: []NodeRef{ref},
			Summary: fmt.Sprintf("%d floods · jusqu'à %d sauts", f.N, f.Hops),
			Facts:   []Fact{{"Floods (30 min)", fmt.Sprint(f.N)}, {"Sauts max", fmt.Sprint(f.Hops)}, {"Entrée", e.nameOf(key)}},
		})
	}
	return out, nil
}

// B5: observers alive (a live status message lately) whose radio stopped
// receiving: its own reception counter has not moved for jamSilence, where
// it usually climbs. Proof the observer runs and its radio hears nothing; a
// broken MQTT link or a dead observer says nothing. Several nearby at once:
// the air, likely jamming.
func (e *Engine) jamming(_ context.Context, now time.Time) ([]Alert, error) {
	if e.presence == nil {
		return nil, nil
	}
	type obs struct {
		st       ingest.ObserverState
		lat, lon *float64
		ref      NodeRef
	}
	var hit []obs
	for _, st := range e.presence.Snapshot() {
		if !st.Online || now.Sub(st.LastStatus) > jamHeartbeat || st.RxSince.IsZero() ||
			now.Sub(st.RxChangedAt) < jamSilence || st.RxPerHour() < jamMinPerHour {
			continue
		}
		ref, lat, lon := e.node(st.Key, "observateur")
		if lat == nil {
			continue
		}
		hit = append(hit, obs{st, lat, lon, ref})
	}
	// Observers within 30 km of each other share one alert.
	used := map[int]bool{}
	var out []Alert
	for i := range hit {
		if used[i] {
			continue
		}
		group := []obs{hit[i]}
		used[i] = true
		for j := i + 1; j < len(hit); j++ {
			if !used[j] && distKm(*hit[i].lat, *hit[i].lon, *hit[j].lat, *hit[j].lon) <= 30 {
				group = append(group, hit[j])
				used[j] = true
			}
		}
		// One radio going deaf is its own trouble; several nearby at once is
		// the air.
		if len(group) < 2 {
			continue
		}
		var z zone
		var nodes []NodeRef
		var keys []string
		quiet, usual := time.Duration(0), 0.0
		for _, o := range group {
			z.add(o.lat, o.lon)
			nodes = append(nodes, o.ref)
			keys = append(keys, o.st.Key)
			quiet = max(quiet, now.Sub(o.st.RxChangedAt))
			usual += o.st.RxPerHour()
		}
		sort.Strings(keys)
		sev := Severity(2)
		if len(group) >= 3 {
			sev = 3
		}
		out = append(out, Alert{
			ID: "B5:" + strings.Join(keys, ","), Rule: "B5", Severity: sev, Zone: z.box(), Nodes: nodes,
			Summary: fmt.Sprintf("%d radios sourdes · %s", len(group), minutes(quiet)),
			Facts: []Fact{
				{"Observateurs actifs", fmt.Sprint(len(group))},
				{"Réception radio nulle", minutes(quiet)},
				{"Réception habituelle", fmt.Sprintf("%.0f /h", usual/float64(len(group)))},
			},
		})
	}
	return out, nil
}

// C1, C3, D1, D2: from the node table.
func (e *Engine) nodeRules(ctx context.Context, now time.Time) ([]Alert, error) {
	nodes, err := e.src.LoadNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("C1/C3/D1: %w", err)
	}
	var out []Alert

	// Keys with a signed advert lately: a newcomer must have one. Before
	// signatures were checked, a corrupted advert created a ghost node with a
	// near-copy of a real key and a garbled name; ghosts never advert again.
	adverts, err := e.src.WatchAdverts(ctx, now.Add(-squatNew))
	if err != nil {
		return nil, fmt.Errorf("C1/D1: %w", err)
	}
	signed := map[string]bool{}
	for _, a := range adverts {
		if a.SignatureOK {
			signed[a.Key] = true
		}
	}
	isNew := func(n store.NodeRow) bool { return now.Sub(n.FirstSeen) <= squatNew && signed[n.Key] }
	isEstablished := func(n store.NodeRow) bool {
		return now.Sub(n.FirstSeen) >= squatEstablished && now.Sub(n.LastSeen) <= nameOverlap
	}
	near := func(a, b store.NodeRow, km float64) bool {
		return a.Latitude != nil && b.Latitude != nil && distKm(*a.Latitude, *a.Longitude, *b.Latitude, *b.Longitude) <= km
	}
	// Both nodes on the air at once: the original still heard well after the
	// newcomer appeared, and both lately. An owner replacing a node (new
	// hardware, reflashed key, even a vanity key on the same hash) takes the
	// old one off the air: one at a time is a replacement, not a usurpation.
	concurrent := func(old, nw store.NodeRow) bool {
		lo, ln := e.lastHeard(old), e.lastHeard(nw)
		return now.Sub(lo) <= activeWithin && now.Sub(ln) <= activeWithin && lo.Sub(nw.FirstSeen) >= overlapMin
	}

	// C1: a newcomer taking the exact name of an established node of the same
	// kind, nearby. A name many keys share (a factory default) proves nothing.
	// Only real nodes count: ghosts (new, never signed) would hide a namesake
	// or inflate a name's count.
	byName := map[string][]store.NodeRow{}
	for _, n := range nodes {
		name := strings.TrimSpace(n.Name)
		if len(name) < 3 || defaultName(name) || !(isEstablished(n) || isNew(n)) {
			continue
		}
		byName[name] = append(byName[name], n)
	}
	for name, ns := range byName {
		if len(ns) < 2 || len(ns) > nameMaxKeys {
			continue
		}
		for _, old := range ns {
			if !isEstablished(old) {
				continue
			}
			for _, nw := range ns {
				if nw.Key == old.Key || !isNew(nw) || nw.NodeType != old.NodeType || !near(old, nw, nameNearKm) ||
					!concurrent(old, nw) {
					continue
				}
				var z zone
				z.add(old.Latitude, old.Longitude)
				z.add(nw.Latitude, nw.Longitude)
				out = append(out, Alert{
					ID: "C1:" + nw.Key, Rule: "C1", Severity: 2, Zone: z.box(),
					Nodes:   []NodeRef{{Key: old.Key, Name: old.Name, Role: "original"}, {Key: nw.Key, Name: nw.Name, Role: "homonyme"}},
					Summary: fmt.Sprintf("« %s » · nouvelle clé", name),
					Facts: []Fact{
						{"Nom", name},
						{"Original depuis", old.FirstSeen.UTC().Format("02/01/06")},
						{"Homonyme depuis", nw.FirstSeen.UTC().Format("02/01 15:04")},
						{"Original entendu", e.lastHeard(old).UTC().Format("02/01 15:04")},
						{"Distance", fmt.Sprintf("%.1f km", distKm(*old.Latitude, *old.Longitude, *nw.Latitude, *nw.Longitude))},
					},
				})
			}
		}
	}

	// C3: many new nodes in one cell (~25 km) within an hour.
	cells := map[[2]int][]store.NodeRow{}
	for _, n := range nodes {
		if now.Sub(n.FirstSeen) <= time.Hour && n.Latitude != nil && n.Longitude != nil {
			c := [2]int{int(math.Floor(*n.Latitude / 0.25)), int(math.Floor(*n.Longitude / 0.25))}
			cells[c] = append(cells[c], n)
		}
	}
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

	// D2: active repeaters in one zone, both on one-byte path hashes, answering
	// to the same byte
	// hash: a hop through either cannot be told apart. A collision, not an
	// attack, but it blinds the map and confuses direct routes there.
	var relays []store.NodeRow
	for _, n := range nodes {
		if (n.NodeType == meshcore.AdvTypeRepeater || n.NodeType == meshcore.AdvTypeRoom) &&
			now.Sub(n.LastSeen) <= nameOverlap && n.Latitude != nil && len(n.Key) >= 2 {
			relays = append(relays, n)
		}
	}
	byByte := map[string][]store.NodeRow{}
	for _, n := range relays {
		b := strings.ToUpper(n.Key[:2])
		byByte[b] = append(byByte[b], n)
	}
	for b, ns := range byByte {
		for i := 0; i < len(ns); i++ {
			for j := i + 1; j < len(ns); j++ {
				x, y := ns[i], ns[j]
				// Both known to identify on one byte: a wider hash on either side
				// tells them apart, and an unknown width proves nothing (0 until
				// an advert reveals it).
				if x.PathHashSize != 1 || y.PathHashSize != 1 {
					continue
				}
				d := distKm(*x.Latitude, *x.Longitude, *y.Latitude, *y.Longitude)
				if d > collisionKm {
					continue
				}
				if y.Key < x.Key {
					x, y = y, x
				}
				var z zone
				z.add(x.Latitude, x.Longitude)
				z.add(y.Latitude, y.Longitude)
				out = append(out, Alert{
					ID: "D2:" + x.Key + ":" + y.Key, Rule: "D2", Severity: 1, Zone: z.box(),
					Nodes:   []NodeRef{{Key: x.Key, Name: x.Name, Role: "relais"}, {Key: y.Key, Name: y.Name, Role: "relais"}},
					Summary: fmt.Sprintf("hash %s · %.1f km", b, d),
					Facts: []Fact{
						{"Hash", b},
						{"Distance", fmt.Sprintf("%.1f km", d)},
						{"Relais", firstNonEmpty(x.Name, short(x.Key)) + " · " + firstNonEmpty(y.Name, short(y.Key))},
					},
				})
			}
		}
	}

	// D1: a new node whose key starts like an established repeater's path
	// hash, two bytes or more of it (1 in 65 536 by chance), within radio
	// range. Repeaters on one-byte hashes are left out: their collisions are
	// routine.
	// Only within radio range: on a mesh of thousands, two-byte twins far
	// apart are chance, and harmless.
	var established, fresh []store.NodeRow
	for _, n := range nodes {
		switch {
		case (n.NodeType == meshcore.AdvTypeRepeater || n.NodeType == meshcore.AdvTypeRoom) && isEstablished(n):
			established = append(established, n)
		case isNew(n):
			fresh = append(fresh, n)
		}
	}
	for _, old := range established {
		w := max(int(old.PathHashSize), 1)
		for _, nw := range fresh {
			if len(nw.Key) < 2*w || !strings.EqualFold(nw.Key[:2*w], old.Key[:2*w]) {
				continue
			}
			// One byte is 256 values: a twin nearby is as likely chance as
			// intent, and the mesh lives with such collisions anyway.
			if w < 2 || !near(old, nw, squatNearKm) || !concurrent(old, nw) {
				continue
			}
			sev := Severity(3)
			var z zone
			z.add(old.Latitude, old.Longitude)
			z.add(nw.Latitude, nw.Longitude)
			if !z.ok() {
				continue
			}
			out = append(out, Alert{
				ID: "D1:" + nw.Key, Rule: "D1", Severity: sev, Zone: z.box(),
				Nodes:   []NodeRef{{Key: old.Key, Name: old.Name, Role: "répéteur"}, {Key: nw.Key, Name: nw.Name, Role: "nouveau"}},
				Summary: fmt.Sprintf("%s · préfixe %s", old.Name, old.Key[:2*w]),
				Facts: []Fact{
					{"Préfixe commun", old.Key[:2*w]},
					{"Répéteur", old.Name},
					{"Nouveau", firstNonEmpty(nw.Name, short(nw.Key))},
					{"Apparu", nw.FirstSeen.UTC().Format("02/01 15:04")},
				},
			})
		}
	}
	return out, nil
}

// A3, C2, D4, F2: from the advert history.
func (e *Engine) advertRules(ctx context.Context, now time.Time) ([]Alert, error) {
	rows, err := e.src.WatchAdverts(ctx, now.Add(-24*time.Hour))
	if err != nil {
		return nil, fmt.Errorf("A3/C2/D4/F2: %w", err)
	}
	type per struct {
		forged, replays, resets []store.AdvertRow
		signed                  []store.AdvertRow
	}
	byKey := map[string]*per{}
	for _, a := range rows {
		p := byKey[a.Key]
		if p == nil {
			p = &per{}
			byKey[a.Key] = p
		}
		switch {
		case !a.SignatureOK:
			p.forged = append(p.forged, a)
		case a.Replay:
			p.replays = append(p.replays, a)
		case a.Older:
			p.resets = append(p.resets, a)
		default:
			p.signed = append(p.signed, a)
		}
	}
	var out []Alert
	for key, p := range byKey {
		ref, lat, lon := e.node(key, "nœud visé")
		// F2: an advert with a bad signature that was really sent as such.
		if f, ok := e.forgery(key, p.forged); ok {
			out = append(out, f)
		}
		var z zone
		z.add(lat, lon)
		if !z.ok() {
			continue
		}
		// A3: an old advert of this node sent again.
		if len(p.replays) > 0 {
			out = append(out, Alert{
				ID: "A3:" + key, Rule: "A3", Severity: 2, Zone: z.box(), Nodes: []NodeRef{ref},
				Summary: fmt.Sprintf("%d annonce%s rejouée%s", len(p.replays), plural(len(p.replays)), plural(len(p.replays))),
				Facts: []Fact{
					{"Rejeux (24 h)", fmt.Sprint(len(p.replays))},
					{"Nœud", e.nameOf(key)},
					{"Dernier", p.replays[len(p.replays)-1].At.UTC().Format("02/01 15:04")},
				},
			})
		}
		// D4: the clock set back again and again: reboots (a crash loop, or a
		// node knocked over on purpose).
		if len(p.resets) >= reboots {
			out = append(out, Alert{
				ID: "D4:" + key, Rule: "D4", Severity: 1, Zone: z.box(), Nodes: []NodeRef{ref},
				Summary: fmt.Sprintf("%d redémarrages en 24 h", len(p.resets)),
				Facts:   []Fact{{"Remises à zéro (24 h)", fmt.Sprint(len(p.resets))}, {"Nœud", e.nameOf(key)}},
			})
		}
		// C2: two devices on one key show as a position flipping back and
		// forth, A → B → A, faster than anything travels. One jump alone is
		// an owner fixing the position, or a GPS losing its fix.
		if c, ok := e.clone(key, p.signed); ok {
			c.Nodes = []NodeRef{ref}
			out = append(out, c)
		}
	}
	return out, nil
}

// E2: traces and discovery requests in bulk from one entry point.
func (e *Engine) mapping(ctx context.Context, now time.Time) ([]Alert, error) {
	rates, err := e.src.WatchEntryRates(ctx, now.Add(-10*time.Minute), now.Add(-10*time.Minute),
		[]int16{int16(meshcore.PayloadTrace), int16(meshcore.PayloadControl)})
	if err != nil {
		return nil, fmt.Errorf("E2: %w", err)
	}
	var out []Alert
	for _, r := range rates {
		if r.Recent < mappingMin {
			continue
		}
		key, role := e.entry(r.Entry), "entrée"
		if key == "" && r.Observer != "" {
			key, role = r.Observer, "observateur"
		}
		if key == "" {
			continue
		}
		ref, lat, lon := e.node(key, role)
		var z zone
		z.add(lat, lon)
		if !z.ok() {
			continue
		}
		out = append(out, Alert{
			ID: "E2:" + key, Rule: "E2", Severity: 1, Zone: z.box(), Nodes: []NodeRef{ref},
			Summary: fmt.Sprintf("%d traces/découvertes en 10 min", r.Recent),
			Facts:   []Fact{{"Paquets (10 min)", fmt.Sprint(r.Recent)}, {"Entrée", e.nameOf(key)}},
		})
	}
	return out, nil
}

// F1: an observer reporting floods nobody else hears. A remote observer can
// be alone on local traffic, but multi-hop floods reach several.
func (e *Engine) observerEcho(ctx context.Context, now time.Time) ([]Alert, error) {
	echo, err := e.src.WatchObserverEcho(ctx, now.Add(-6*time.Hour))
	if err != nil {
		return nil, fmt.Errorf("F1: %w", err)
	}
	// Busy observers with a position: the neighbours that should confirm.
	type placed struct{ lat, lon float64 }
	var peers []placed
	pos := map[string]placed{}
	for _, o := range echo {
		if _, lat, lon := e.node(o.Observer, ""); lat != nil && o.Floods >= echoMinFloods {
			p := placed{*lat, *lon}
			peers = append(peers, p)
			pos[o.Observer] = p
		}
	}
	var out []Alert
	for _, o := range echo {
		if o.Floods < echoMinFloods {
			continue
		}
		share := float64(o.Corroborated) / float64(o.Floods)
		if share >= echoMaxShare {
			continue
		}
		// An observer alone in its area has nobody to confirm it: only one
		// with a busy neighbour within echoNearKm is out of line.
		me, ok := pos[o.Observer]
		if !ok {
			continue
		}
		neighbour := false
		for _, p := range peers {
			if p != me && distKm(me.lat, me.lon, p.lat, p.lon) <= echoNearKm {
				neighbour = true
				break
			}
		}
		if !neighbour {
			continue
		}
		ref, lat, lon := e.node(o.Observer, "observateur")
		var z zone
		z.add(lat, lon)
		nodes := []NodeRef{ref}
		out = append(out, Alert{
			ID: "F1:" + o.Observer, Rule: "F1", Severity: 2, Zone: z.box(), Nodes: nodes,
			Summary: fmt.Sprintf("%.0f %% confirmé sur %d floods", share*100, o.Floods),
			Facts: []Fact{
				{"Floods (6 h)", fmt.Sprint(o.Floods)},
				{"Confirmés", fmt.Sprintf("%d (%.0f %%)", o.Corroborated, share*100)},
				{"Observateur", e.nameOf(o.Observer)},
			},
		})
	}
	return out, nil
}

func plural(n int) string {
	if n > 1 {
		return "s"
	}
	return ""
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func firstRefs(s []NodeRef, n int) []NodeRef {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// clone looks for a key's position flipping back and forth: A, then B too far
// to reach in time, then A again. Two reticles, one alert.
func (e *Engine) clone(key string, rows []store.AdvertRow) (Alert, bool) {
	var placed []store.AdvertRow
	for _, r := range rows {
		if r.Latitude != nil && r.Longitude != nil {
			placed = append(placed, r)
		}
	}
	jump := func(a, b store.AdvertRow) (km, kmh float64, ok bool) {
		km = distKm(*a.Latitude, *a.Longitude, *b.Latitude, *b.Longitude)
		kmh = km / math.Max(b.At.Sub(a.At).Hours(), 1.0/60)
		return km, kmh, km >= cloneMinKm && kmh >= cloneSpeedKmh
	}
	for i := 0; i+2 < len(placed); i++ {
		a, b := placed[i], placed[i+1]
		km, kmh, ok := jump(a, b)
		if !ok {
			continue
		}
		// Back to A (within a few km) after B, too fast again.
		flips := 1
		for k := i + 2; k < len(placed); k++ {
			c := placed[k]
			if distKm(*a.Latitude, *a.Longitude, *c.Latitude, *c.Longitude) <= cloneBackKm {
				if _, _, fast := jump(placed[k-1], c); fast {
					flips++
				}
			}
		}
		if flips < 2 {
			continue
		}
		var za, zb zone
		za.add(a.Latitude, a.Longitude)
		zb.add(b.Latitude, b.Longitude)
		return Alert{
			ID: "C2:" + key, Rule: "C2", Severity: 3, Zone: za.box(), Zones: []Zone{zb.box()},
			Summary: fmt.Sprintf("%s · %.0f km · %d allers-retours", e.nameOf(key), km, flips),
			Facts: []Fact{
				{"Distance", fmt.Sprintf("%.0f km", km)},
				{"Allers-retours", fmt.Sprint(flips)},
				{"Vitesse impliquée", fmt.Sprintf("%.0f km/h", kmh)},
				{"1er saut", b.At.UTC().Format("02/01 15:04")},
			},
		}, true
	}
	return Alert{}, false
}

// forgery tells a forged advert from a corrupted reception. Both fail the
// signature, but corruption is one receiver's bit errors: a key a few bits off
// a known one, or the known node's own advert slightly damaged, heard by one
// observer. A forgery is sent on the air as is: several observers receive the
// very same packet, or it claims a real key with another name or position.
func (e *Engine) forgery(key string, rows []store.AdvertRow) (Alert, bool) {
	if len(rows) == 0 {
		return Alert{}, false
	}
	// A key a few bits from a known node's: that node's advert, damaged.
	if !e.known(key) && e.nearKey(key) != "" {
		return Alert{}, false
	}
	observers := map[string]map[string]bool{} // per packet
	var names []string
	airborne, divergent := false, false
	n, _ := e.r.Get(key)
	for _, a := range rows {
		if observers[a.PacketHash] == nil {
			observers[a.PacketHash] = map[string]bool{}
		}
		observers[a.PacketHash][a.Observer] = true
		airborne = airborne || len(observers[a.PacketHash]) >= 2
		if a.Name != "" && !contains(names, a.Name) {
			names = append(names, a.Name)
		}
		if e.known(key) {
			moved := n.Latitude != nil && a.Latitude != nil &&
				distKm(*n.Latitude, *n.Longitude, *a.Latitude, *a.Longitude) > 1
			renamed := a.Name != "" && a.Name != n.Name && editDistance(a.Name, n.Name) > 2
			divergent = divergent || moved || renamed
		}
	}
	if !airborne && !divergent {
		return Alert{}, false
	}
	ref, lat, lon := e.node(key, "nœud visé")
	var z zone
	z.add(lat, lon)
	nodes := []NodeRef{ref}
	seen := map[string]bool{}
	for _, a := range rows {
		z.add(a.Latitude, a.Longitude)
		if a.Observer != "" && !seen[a.Observer] {
			seen[a.Observer] = true
			r, olat, olon := e.node(a.Observer, "observateur")
			nodes = append(nodes, r)
			z.add(olat, olon)
		}
	}
	if !z.ok() {
		return Alert{}, false
	}
	why := "contenu divergent"
	if airborne {
		why = "émise sur les ondes"
	}
	return Alert{
		ID: "F2:" + key, Rule: "F2", Severity: 3, Zone: z.box(), Nodes: nodes,
		Summary: fmt.Sprintf("%s · %s", e.nameOf(key), why),
		Facts: []Fact{
			{"Annonces falsifiées", fmt.Sprint(len(rows))},
			{"Observateurs", fmt.Sprint(len(seen))},
			{"Clé visée", e.nameOf(key)},
			{"Noms annoncés", firstNonEmpty(strings.Join(names, ", "), "—")},
			{"Dernière", rows[len(rows)-1].At.UTC().Format("02/01 15:04")},
		},
	}, true
}

func (e *Engine) known(key string) bool {
	_, ok := e.r.Get(key)
	return ok
}

// nearKey is a known node's key within corruptBits bits of key, "" if none.
func (e *Engine) nearKey(key string) string {
	raw, err := hex.DecodeString(key)
	if err != nil {
		return ""
	}
	for _, n := range e.r.Nodes() {
		other, err := hex.DecodeString(n.Key)
		if err != nil || len(other) != len(raw) {
			continue
		}
		d := 0
		for i := range raw {
			d += bits.OnesCount8(raw[i] ^ other[i])
			if d > corruptBits {
				break
			}
		}
		if d <= corruptBits {
			return n.Key
		}
	}
	return ""
}

// editDistance is the Levenshtein distance between two strings, in runes.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}
