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
	obsRate []store.ObserverRate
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
func (f *fake) WatchObserverRates(context.Context, time.Time, time.Time) ([]store.ObserverRate, error) {
	return f.obsRate, nil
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
		// Packet 1: O heard it, then O again 10 min later via A: replayed.
		{PacketHash: "P1", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at, Entry: entryA},
		{PacketHash: "P1", PayloadType: meshcore.PayloadReq, Observer: k["O"], At: at.Add(10 * time.Minute), Entry: entryA},
		// Packet 2: only one observer, late, never early: maybe its clock.
		{PacketHash: "P2", PayloadType: meshcore.PayloadTxtMsg, Observer: k["O"], At: at, Entry: entryA},
		{PacketHash: "P2", PayloadType: meshcore.PayloadTxtMsg, Observer: k["P"], At: at.Add(10 * time.Minute), Entry: entryA},
	}
	a, ok := rules(e)["A1"]
	if !ok {
		t.Fatal("no replay alert")
	}
	if len(a.Packets) != 1 || a.Packets[0] != "P1" {
		t.Errorf("packets %v, want only P1", a.Packets)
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
		{At: now.Add(-time.Hour), Key: k["A"], Name: "Imposteur", SignatureOK: false, Observer: k["O"]},
		// B: Morlaix then Rennes (190 km) 20 minutes later.
		{At: now.Add(-2 * time.Hour), Key: k["B"], SignatureOK: true, Latitude: pos(48.58), Longitude: pos(-3.83)},
		{At: now.Add(-100 * time.Minute), Key: k["B"], SignatureOK: true, Latitude: pos(48.11), Longitude: pos(-1.68)},
	}
	got := rules(e)
	if a, ok := got["F2"]; !ok || a.Severity != 3 || a.Nodes[0].Key != k["A"] {
		t.Errorf("F2 = %+v", got["F2"])
	}
	if a, ok := got["C2"]; !ok || a.Severity != 3 {
		t.Errorf("C2 = %+v", got["C2"])
	}
}

func TestHashSquat(t *testing.T) {
	old := key(0x42)
	twin := "4242" + strings.Repeat("99", 30) // same two-byte prefix, far away
	near := "42" + strings.Repeat("77", 31)   // same first byte, next door
	far := "42" + strings.Repeat("55", 31)    // same first byte, far: routine
	f := &fake{nodes: []store.NodeRow{
		{Key: old, Name: "Relais", NodeType: meshcore.AdvTypeRepeater, PathHashSize: 1, FirstSeen: now.Add(-60 * 24 * time.Hour),
			LastSeen: now, Latitude: pos(48.58), Longitude: pos(-3.83)},
		{Key: near, FirstSeen: now.Add(-24 * time.Hour), LastSeen: now, Latitude: pos(48.581), Longitude: pos(-3.83)},
		{Key: far, FirstSeen: now.Add(-24 * time.Hour), LastSeen: now, Latitude: pos(47.0), Longitude: pos(-1.0)},
	}}
	e, _, _ := setup(f)
	e.Evaluate(context.Background())
	alerts, _, _ := e.Snapshot()
	var ids []string
	for _, a := range alerts {
		ids = append(ids, a.ID)
	}
	if len(ids) != 1 || ids[0] != "D1:"+near {
		t.Fatalf("alerts %v, want only the 1-byte neighbour", ids)
	}
	// Two bytes alike is flagged at any distance, and high.
	f.nodes[0].PathHashSize = 2
	f.nodes = append(f.nodes, store.NodeRow{Key: twin, FirstSeen: now.Add(-time.Hour), LastSeen: now,
		Latitude: pos(43.6), Longitude: pos(1.44)})
	e.Evaluate(context.Background())
	alerts, _, _ = e.Snapshot()
	found := false
	for _, a := range alerts {
		if a.ID == "D1:"+twin && a.Severity == 3 {
			found = true
		}
	}
	if !found {
		t.Errorf("two-byte twin not flagged high: %+v", alerts)
	}
}

func TestJammingNeedsAConnectedUsuallyBusyObserver(t *testing.T) {
	f := &fake{}
	e, p, k := setup(f)
	f.obsRate = []store.ObserverRate{{Observer: k["O"], PerHour: 120}, {Observer: k["P"], PerHour: 90}}
	for _, o := range []string{k["O"], k["P"]} {
		p.Packet(o, now.Add(-40*time.Minute))
		p.Status(o, true, now.Add(-2*time.Minute))
	}
	a, ok := rules(e)["B5"]
	if !ok || a.Severity != 3 || len(a.Nodes) != 2 {
		t.Fatalf("B5 = %+v", a)
	}
	// Offline (last will): not jamming.
	p.Status(k["O"], false, now.Add(-time.Minute))
	p.Status(k["P"], false, now.Add(-time.Minute))
	e.alerts = map[string]*Alert{}
	if _, ok := rules(e)["B5"]; ok {
		t.Error("offline observers flagged")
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
