package watch

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/store"
)

type fake struct {
	late    []store.LateCopy
	rates   []store.EntryRate
	origins []store.OriginCount
	dests   map[int16][]store.DestCount
	long    []store.LongFlood
	echo    []store.ObserverEcho
	adverts []store.AdvertRow
	nodes   []store.NodeRow
}

func (f *fake) WatchLateCopies(context.Context, time.Time, time.Time, time.Duration) ([]store.LateCopy, error) {
	return f.late, nil
}
func (f *fake) WatchEntryRates(_ context.Context, _, _ time.Time, types []int16) ([]store.EntryRate, error) {
	if len(types) > 0 {
		return nil, nil
	}
	return f.rates, nil
}
func (f *fake) WatchOriginCounts(context.Context, time.Time, int16) ([]store.OriginCount, error) {
	return f.origins, nil
}
func (f *fake) WatchDestCounts(_ context.Context, _ time.Time, types []int16) ([]store.DestCount, error) {
	return f.dests[types[0]], nil
}
func (f *fake) WatchLongFloods(context.Context, time.Time, int) ([]store.LongFlood, error) {
	return f.long, nil
}
func (f *fake) WatchObserverEcho(context.Context, time.Time) ([]store.ObserverEcho, error) {
	return f.echo, nil
}
func (f *fake) WatchAdverts(context.Context, time.Time) ([]store.AdvertRow, error) {
	return f.adverts, nil
}
func (f *fake) LoadNodes(context.Context) ([]store.NodeRow, error) { return f.nodes, nil }

func key(b byte) string { return strings.Repeat(fmt.Sprintf("%02X", b), 32) }

func pos(v float64) *float64 { return &v }

var now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// Three placed repeaters around Morlaix and an observer.
func setup(f *fake) (*Engine, *ingest.Presence, map[string]string) {
	r := ingest.NewResolver()
	k := map[string]string{"A": key(0xA1), "B": key(0xB2), "O": key(0x0C), "P": key(0x0D)}
	for name, lat := range map[string]float64{"A": 48.58, "B": 48.60, "O": 48.57, "P": 48.59} {
		r.Upsert(ingest.Node{Key: k[name], Name: "n" + name, NodeType: meshcore.AdvTypeRepeater,
			Latitude: pos(lat), Longitude: pos(-3.83)})
	}
	p := ingest.NewPresence()
	e := NewEngine(f, r, p, slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.now = func() time.Time { return now }
	return e, p, k
}

func rules(e *Engine) map[string]Alert {
	e.Evaluate(context.Background())
	alerts, _, _ := e.Snapshot()
	out := map[string]Alert{}
	for _, a := range alerts {
		out[a.Rule] = a
	}
	return out
}

func TestReplayNeedsTwoObserversOrOneThatHeardBoth(t *testing.T) {
	f := &fake{}
	e, _, k := setup(f)
	entryA := []byte{0xA1}
	at := now.Add(-20 * time.Minute)
	f.late = []store.LateCopy{
		// Packets 1, 1b, 1c: O heard each, then O again 10 min later via A: replayed.
		{PacketHash: "P1", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at, Entry: entryA},
		{PacketHash: "P1", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at.Add(10 * time.Minute), Entry: entryA},
		{PacketHash: "P1b", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at, Entry: entryA},
		{PacketHash: "P1b", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at.Add(11 * time.Minute), Entry: entryA},
		{PacketHash: "P1c", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at, Entry: entryA},
		{PacketHash: "P1c", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at.Add(12 * time.Minute), Entry: entryA},
		// Packet 2: only one observer, late, never early: maybe its clock.
		{PacketHash: "P2", PayloadType: meshcore.PayloadTxtMsg, Observer: k["O"], At: at, Entry: entryA},
		{PacketHash: "P2", PayloadType: meshcore.PayloadTxtMsg, Observer: k["P"], At: at.Add(10 * time.Minute), Entry: entryA},
	}
	a, ok := rules(e)["A1"]
	if !ok {
		t.Fatal("no replay alert")
	}
	if len(a.Packets) != 3 || strings.Join(a.Packets, ",") == "" || contains(a.Packets, "P2") {
		t.Errorf("packets %v, want P1, P1b, P1c", a.Packets)
	}
	// A replayed request can re-run a command: medium at least.
	if a.Severity < 2 || a.Nodes[0].Key != k["A"] || a.Zone.MinLat >= 48.58 || a.Zone.MaxLat <= 48.58 {
		t.Errorf("alert %+v", a)
	}
}

func TestFloodAgainstItsOwnBaseline(t *testing.T) {
	f := &fake{rates: []store.EntryRate{
		{Entry: []byte{0xA1}, Recent: 200, Before: 1430}, // usual 10/10 min: ×20
		{Entry: []byte{0xB2}, Recent: 90, Before: 14300}, // usual 100: nothing new
	}}
	e, _, k := setup(f)
	a, ok := rules(e)["B1"]
	if !ok || a.Nodes[0].Key != k["A"] || a.Severity != 3 {
		t.Fatalf("B1 = %+v", a)
	}
	if strings.Contains(a.ID, k["B"]) {
		t.Error("B flagged at its usual rate")
	}
}

func TestForgedAdvertAndClone(t *testing.T) {
	f := &fake{}
	e, _, k := setup(f)
	f.adverts = []store.AdvertRow{
		{At: now.Add(-time.Hour), Key: k["A"], Name: "Imposteur", SignatureOK: false, Observer: k["O"], PacketHash: "F1"},
		// B: Morlaix, Rennes (190 km) 20 minutes later, Morlaix again.
		{At: now.Add(-2 * time.Hour), Key: k["B"], SignatureOK: true, Latitude: pos(48.58), Longitude: pos(-3.83)},
		{At: now.Add(-100 * time.Minute), Key: k["B"], SignatureOK: true, Latitude: pos(48.11), Longitude: pos(-1.68)},
		{At: now.Add(-80 * time.Minute), Key: k["B"], SignatureOK: true, Latitude: pos(48.581), Longitude: pos(-3.83)},
	}
	got := rules(e)
	if a, ok := got["F2"]; !ok || a.Severity != 3 || a.Nodes[0].Key != k["A"] {
		t.Errorf("F2 = %+v", got["F2"])
	}
	// A clone is one alert with a reticle on each place, never one box over both.
	var clones []Alert
	alerts, _, _ := e.Snapshot()
	for _, a := range alerts {
		if a.Rule == "C2" {
			clones = append(clones, a)
		}
	}
	if len(clones) != 1 || len(clones[0].Zones) != 1 || clones[0].Zone.spanKm() > maxZoneKm {
		t.Errorf("C2 = %+v", clones)
	}
}

// One jump and no way back: the owner moved the node, or fixed its position.
func TestOneJumpIsNoClone(t *testing.T) {
	f := &fake{}
	e, _, k := setup(f)
	f.adverts = []store.AdvertRow{
		{At: now.Add(-2 * time.Hour), Key: k["B"], SignatureOK: true, Latitude: pos(48.58), Longitude: pos(-3.83)},
		{At: now.Add(-115 * time.Minute), Key: k["B"], SignatureOK: true, Latitude: pos(48.11), Longitude: pos(-1.68)},
		{At: now.Add(-time.Hour), Key: k["B"], SignatureOK: true, Latitude: pos(48.11), Longitude: pos(-1.68)},
	}
	if _, ok := rules(e)["C2"]; ok {
		t.Error("a single move flagged as a clone")
	}
}

func TestHashSquat(t *testing.T) {
	old := key(0x42)
	twin := "4242" + strings.Repeat("99", 30)  // two-byte twin within 30 km
	far := "4242" + strings.Repeat("55", 30)   // two-byte twin far away: chance
	oneByte := "42" + strings.Repeat("77", 31) // next door, one byte: collision
	f := &fake{nodes: []store.NodeRow{
		{Key: old, Name: "Relais", NodeType: meshcore.AdvTypeRepeater, PathHashSize: 2, FirstSeen: now.Add(-60 * 24 * time.Hour),
			LastSeen: now, Latitude: pos(48.58), Longitude: pos(-3.83)},
		{Key: twin, FirstSeen: now.Add(-24 * time.Hour), LastSeen: now, Latitude: pos(48.7), Longitude: pos(-3.9)},
		{Key: far, FirstSeen: now.Add(-24 * time.Hour), LastSeen: now, Latitude: pos(43.6), Longitude: pos(1.44)},
	}}
	for _, k := range []string{twin, far, oneByte} {
		f.adverts = append(f.adverts, store.AdvertRow{At: now.Add(-time.Hour), Key: k, SignatureOK: true})
	}
	e, _, _ := setup(f)
	e.Evaluate(context.Background())
	alerts, _, _ := e.Snapshot()
	if len(alerts) != 1 || alerts[0].ID != "D1:"+twin || alerts[0].Severity != 3 {
		t.Fatalf("alerts %+v, want only the nearby two-byte twin", alerts)
	}
	// A repeater on one-byte hashes: a twin next door is a collision.
	f.nodes[0].PathHashSize = 1
	f.nodes = append(f.nodes, store.NodeRow{Key: oneByte, FirstSeen: now.Add(-time.Hour), LastSeen: now,
		Latitude: pos(48.581), Longitude: pos(-3.83)})
	e.alerts = map[string]*Alert{}
	e.Evaluate(context.Background())
	if alerts, _, _ := e.Snapshot(); len(alerts) != 0 {
		t.Errorf("one-byte collision flagged: %+v", alerts)
	}
}

func TestJammingNeedsLiveObserversWithDeafRadios(t *testing.T) {
	f := &fake{}
	e, p, k := setup(f)
	n := func(v int64) *int64 { return &v }
	// Two observers counting ~120 packets/h for an hour, then nothing for
	// 30 min, their status still coming every 2 min.
	for _, o := range []string{k["O"], k["P"]} {
		p.Status(o, true, now.Add(-90*time.Minute), n(1000))
		p.Status(o, true, now.Add(-30*time.Minute), n(1120))
		for m := 28; m >= 2; m -= 2 {
			p.Status(o, true, now.Add(-time.Duration(m)*time.Minute), n(1120))
		}
	}
	a, ok := rules(e)["B5"]
	if !ok || a.Severity != 2 || len(a.Nodes) != 2 {
		t.Fatalf("B5 = %+v", a)
	}
	// Radios still counting: their packets just do not reach us. Not jamming.
	f2 := &fake{}
	e2, p2, k2 := setup(f2)
	for _, o := range []string{k2["O"], k2["P"]} {
		p2.Status(o, true, now.Add(-90*time.Minute), n(1000))
		p2.Status(o, true, now.Add(-2*time.Minute), n(1180))
	}
	if _, ok := rules(e2)["B5"]; ok {
		t.Error("counting radios flagged")
	}
	// No live status for 20 min: the observer is down, not the air.
	f3 := &fake{}
	e3, p3, k3 := setup(f3)
	for _, o := range []string{k3["O"], k3["P"]} {
		p3.Status(o, true, now.Add(-90*time.Minute), n(1000))
		p3.Status(o, true, now.Add(-30*time.Minute), n(1120))
		p3.Status(o, true, now.Add(-20*time.Minute), n(1120))
	}
	if _, ok := rules(e3)["B5"]; ok {
		t.Error("silent observers flagged")
	}
}

func TestAlertsKeepFirstSeenAndExpire(t *testing.T) {
	f := &fake{origins: []store.OriginCount{{Origin: key(0xA1), Packets: 40}}}
	e, _, _ := setup(f)
	first := rules(e)["B2"].FirstSeen
	now = now.Add(3 * time.Minute)
	defer func() { now = now.Add(-3 * time.Minute) }()
	a := rules(e)["B2"]
	if !a.FirstSeen.Equal(first) || !a.LastSeen.After(first) {
		t.Errorf("first %v last %v", a.FirstSeen, a.LastSeen)
	}
	f.origins = nil
	e.now = func() time.Time { return now.Add(7 * time.Hour) }
	if _, ok := rules(e)["B2"]; ok {
		t.Error("stale alert kept")
	}
}

// A ghost node (no signed advert: a corrupted copy of a real key, before
// signatures were checked) and a namesake far away are not usurpers.
func TestNamesakeMustBeNewSignedAndNear(t *testing.T) {
	old := store.NodeRow{Key: key(0x31), Name: "Fr29_Relais", NodeType: meshcore.AdvTypeRepeater,
		FirstSeen: now.Add(-60 * 24 * time.Hour), LastSeen: now, Latitude: pos(48.58), Longitude: pos(-3.83)}
	nb := func(b byte, lat float64) store.NodeRow {
		return store.NodeRow{Key: key(b), Name: "Fr29_Relais", NodeType: meshcore.AdvTypeRepeater,
			FirstSeen: now.Add(-24 * time.Hour), LastSeen: now, Latitude: pos(lat), Longitude: pos(-3.83)}
	}
	ghost, far, close := nb(0x32, 48.59), nb(0x33, 46.0), nb(0x34, 48.6)
	f := &fake{nodes: []store.NodeRow{old, ghost, far, close}, adverts: []store.AdvertRow{
		{At: now.Add(-time.Hour), Key: far.Key, SignatureOK: true},
		{At: now.Add(-time.Hour), Key: close.Key, SignatureOK: true},
	}}
	e, _, _ := setup(f)
	e.Evaluate(context.Background())
	alerts, _, _ := e.Snapshot()
	if len(alerts) != 1 || alerts[0].ID != "C1:"+close.Key {
		t.Fatalf("alerts %+v, want only the close signed namesake", alerts)
	}
	// A slightly different name is not the same name.
	f.nodes[3].Name = "Fr29 Relais"
	e.alerts = map[string]*Alert{}
	e.Evaluate(context.Background())
	if alerts, _, _ := e.Snapshot(); len(alerts) != 0 {
		t.Errorf("near-namesake flagged: %+v", alerts)
	}
}

func TestDefaultNamesAreNoUsurpation(t *testing.T) {
	for _, n := range []string{"RAK4631 Repeater", "Heltec Room", "repeater", "NONAME", "A1B2C3D4E5F60718"} {
		if !defaultName(n) {
			t.Errorf("%q not taken for a default", n)
		}
	}
	for _, n := range []string{"Fr29_Morlaix-centre", "Big Easy 650", "CAFE"} {
		if defaultName(n) {
			t.Errorf("%q taken for a default", n)
		}
	}
}

// D2: active relays within 15 km on the same one-byte hash; two-byte hashes
// on both sides, or far apart, are fine.
func TestOneByteCollisionInOneZone(t *testing.T) {
	relay := func(k string, size uint8, lat float64) store.NodeRow {
		return store.NodeRow{Key: k, Name: k[:4], NodeType: meshcore.AdvTypeRepeater, PathHashSize: size,
			FirstSeen: now.Add(-60 * 24 * time.Hour), LastSeen: now, Latitude: pos(lat), Longitude: pos(-3.83)}
	}
	a := relay("A4"+strings.Repeat("01", 31), 1, 48.58)
	b := relay("A4"+strings.Repeat("02", 31), 1, 48.62) // 4 km
	c := relay("A4"+strings.Repeat("03", 31), 1, 47.0)  // far
	d := relay("B7"+strings.Repeat("01", 31), 2, 48.58)
	e2 := relay("B7"+strings.Repeat("02", 31), 2, 48.59) // both two-byte
	// Next door to a on the same byte, but on two bytes, or width unknown.
	wide := relay("A4"+strings.Repeat("04", 31), 2, 48.585)
	unknown := relay("A4"+strings.Repeat("05", 31), 0, 48.575)
	f := &fake{nodes: []store.NodeRow{a, b, c, d, e2, wide, unknown}}
	e, _, _ := setup(f)
	e.Evaluate(context.Background())
	alerts, _, _ := e.Snapshot()
	if len(alerts) != 1 || alerts[0].Rule != "D2" || alerts[0].Severity != 1 {
		t.Fatalf("alerts %+v, want the A4 pair only", alerts)
	}
}

// An owner replacing a node (new key, same name, even a vanity key on the
// same hash): the old one goes off the air when the new one comes on. Not a
// usurpation, unless both stay on the air together.
func TestReplacementIsNoUsurpation(t *testing.T) {
	old := store.NodeRow{Key: "4242" + strings.Repeat("11", 30), Name: "Fr29_Relais", NodeType: meshcore.AdvTypeRepeater,
		PathHashSize: 2, FirstSeen: now.Add(-90 * 24 * time.Hour), Latitude: pos(48.58), Longitude: pos(-3.83)}
	nw := store.NodeRow{Key: "4242" + strings.Repeat("22", 30), Name: "Fr29_Relais", NodeType: meshcore.AdvTypeRepeater,
		PathHashSize: 2, FirstSeen: now.Add(-20 * time.Hour), LastSeen: now, Latitude: pos(48.581), Longitude: pos(-3.83)}
	signed := []store.AdvertRow{{At: now.Add(-time.Hour), Key: nw.Key, SignatureOK: true}}

	// Old one last heard 30 min after the new one appeared: a swap.
	old.LastSeen = nw.FirstSeen.Add(30 * time.Minute)
	f := &fake{nodes: []store.NodeRow{old, nw}, adverts: signed}
	e, _, _ := setup(f)
	e.Evaluate(context.Background())
	if alerts, _, _ := e.Snapshot(); len(alerts) != 0 {
		t.Fatalf("replacement flagged: %+v", alerts)
	}

	// Both still on the air: name and hash taken while the original runs.
	f.nodes[0].LastSeen = now.Add(-10 * time.Minute)
	e.Evaluate(context.Background())
	alerts, _, _ := e.Snapshot()
	got := map[string]bool{}
	for _, a := range alerts {
		got[a.Rule] = true
	}
	if !got["C1"] || !got["D1"] {
		t.Errorf("concurrent usurpation missed: %+v", alerts)
	}
}

// A bad signature heard by one observer, on a key a few bits off a real one
// with the same name: that node's advert, damaged on the way. Not a forgery.
// The same packet heard by two observers was sent as is: a forgery.
func TestCorruptionIsNoForgery(t *testing.T) {
	f := &fake{}
	e, _, k := setup(f)
	damaged := []byte(k["A"])
	damaged[30] = 'F' // a few bits off A's key
	f.adverts = []store.AdvertRow{{At: now.Add(-time.Hour), Key: string(damaged), Name: "nA", Observer: k["O"], PacketHash: "C1"}}
	if _, ok := rules(e)["F2"]; ok {
		t.Fatal("corrupted reception flagged as forgery")
	}
	// A's own key, its own name, one observer: a damaged copy too.
	f.adverts = []store.AdvertRow{{At: now.Add(-time.Hour), Key: k["A"], Name: "nA", Observer: k["O"], PacketHash: "C2"}}
	e.alerts = map[string]*Alert{}
	if _, ok := rules(e)["F2"]; ok {
		t.Fatal("damaged copy of a real advert flagged")
	}
	// The same bad packet received by two observers: on the air as is.
	f.adverts = []store.AdvertRow{
		{At: now.Add(-time.Hour), Key: k["A"], Name: "nA", Observer: k["O"], PacketHash: "C3"},
		{At: now.Add(-time.Hour), Key: k["A"], Name: "nA", Observer: k["P"], PacketHash: "C3"},
	}
	e.alerts = map[string]*Alert{}
	if a, ok := rules(e)["F2"]; !ok || a.Severity != 3 {
		t.Fatalf("airborne forgery missed: %+v", a)
	}
}
