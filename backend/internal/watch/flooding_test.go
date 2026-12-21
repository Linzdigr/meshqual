package watch

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/store"
)

// network adds 20 relays far apart (decoys, 350 km and more from the setup
// nodes) and a day of quiet message traffic.
func network(f *fake) (e *Engine, k map[string]string, decoys []string) {
	e, _, k = setup(f)
	for i := 0; i < 20; i++ {
		d := key(byte(0x30 + i))
		decoys = append(decoys, d)
		e.r.Upsert(ingest.Node{Key: d, Name: fmt.Sprintf("leurre %d", i), NodeType: meshcore.AdvTypeRepeater,
			Latitude: pos(43 + float64(i%2)*8), Longitude: pos(2 + float64(i)/10)})
	}
	for s := 0; s < 144; s++ {
		f.usual = append(f.usual, store.FloodRate{Slot: s, PayloadType: meshcore.PayloadTxtMsg, Channel: -1, Packets: 5})
	}
	return e, k, decoys
}

// path is the two-byte hashes of keys, in order.
func path(keys ...string) []byte {
	var out []byte
	for _, k := range keys {
		b, _ := hex.DecodeString(k[:4])
		out = append(out, b...)
	}
	return out
}

// send floods one message through hops, then to both observers.
func send(f *fake, id string, typ uint8, at time.Time, k map[string]string, hops ...string) {
	for _, o := range []string{k["O"], k["P"]} {
		f.floods = append(f.floods, store.FloodCopy{PacketHash: id, PayloadType: typ, Channel: -1, Observer: o, At: at,
			HashSize: 2, Path: path(hops...)})
	}
}

func TestSurgeBehindForgedPaths(t *testing.T) {
	f := &fake{}
	e, k, decoys := network(f)
	for i := 0; i < 60; i++ {
		// One to three made-up relays, then the real ones: A next to the sender, B.
		hops := []string{decoys[i%20], decoys[(i+7)%20], decoys[(i+13)%20]}[:1+i%3]
		send(f, fmt.Sprintf("M%02d", i), meshcore.PayloadTxtMsg, now.Add(-8*time.Minute), k, append(hops, k["A"], k["B"])...)
	}
	got := rules(e)
	for _, rule := range []string{"B6", "B7"} {
		if a, ok := got[rule]; !ok || a.Nodes[0].Key != k["A"] || a.Severity < 2 {
			t.Errorf("%s = %+v, want it at A", rule, got[rule])
		}
	}
}

func TestOrdinaryTrafficIsNoSurge(t *testing.T) {
	f := &fake{}
	e, k, _ := network(f)
	for i := 0; i < surgeMin-1; i++ {
		send(f, fmt.Sprintf("M%02d", i), meshcore.PayloadTxtMsg, now.Add(-8*time.Minute), k, k["A"], k["B"])
	}
	if got := rules(e); len(got) != 0 {
		t.Errorf("alerts %+v", got)
	}
	// A class that peaks at 20 as a rule has to reach 60.
	for i := range f.usual {
		f.usual[i].Packets = 20
	}
	send(f, "M99", meshcore.PayloadTxtMsg, now.Add(-8*time.Minute), k, k["A"], k["B"])
	e.base = baseline{}
	if a, ok := rules(e)["B7"]; ok {
		t.Errorf("usual peak flagged: %+v", a)
	}
	// Without enough history nothing is judged.
	f.usual = f.usual[:surgeSlots-1]
	e.base = baseline{}
	if a, ok := rules(e)["B7"]; ok {
		t.Errorf("flagged without history: %+v", a)
	}
}

// Messages spread over many channel hashes hide from each channel's count.
func TestSurgeOverManyChannels(t *testing.T) {
	f := &fake{}
	e, k, _ := network(f)
	for i := 0; i < 50; i++ {
		f.floods = append(f.floods, store.FloodCopy{PacketHash: fmt.Sprintf("G%02d", i), PayloadType: meshcore.PayloadGrpTxt,
			Channel: i, Observer: k["O"], At: now.Add(-5 * time.Minute), HashSize: 2, Path: path(k["A"])})
	}
	if a, ok := rules(e)["B7"]; !ok || a.ID != "B7:canal" {
		t.Errorf("B7 = %+v", a)
	}
}

// One node with a wrong position is in every impossible hop it causes.
func TestMisplacedRelayIsNoForgery(t *testing.T) {
	f := &fake{}
	e, k, decoys := network(f)
	for i := 0; i < 30; i++ {
		send(f, fmt.Sprintf("M%02d", i), meshcore.PayloadTxtMsg, now.Add(-20*time.Minute), k, decoys[0], k["A"], k["B"])
	}
	if a, ok := rules(e)["B6"]; ok {
		t.Errorf("misplaced relay flagged: %+v", a)
	}
}

// A relay that is an observer reports what it relays: silence means it never
// saw the packet, unless it often forgets.
func TestObserverDeniesTheHop(t *testing.T) {
	f := &fake{}
	e, k, _ := network(f)
	report := func(id, by string, at time.Time) {
		f.floods = append(f.floods, store.FloodCopy{PacketHash: id, PayloadType: meshcore.PayloadReq, Channel: -1,
			Observer: by, At: at, HashSize: 2, Path: path(k["B"])})
	}
	for i := 0; i < 10; i++ {
		at, id := now.Add(-3*time.Hour), fmt.Sprintf("OLD%d", i)
		send(f, id, meshcore.PayloadReq, at, k, k["A"], k["B"])
		report(id, k["A"], at) // A always reports; B, online too, never does
	}
	report("OTHER", k["B"], now.Add(-3*time.Hour))
	base, err := e.baseline(context.Background(), now)
	if err != nil || !base.honest[k["A"]] || base.honest[k["B"]] {
		t.Fatalf("honest %v %v", base.honest, err)
	}
	at := now.Add(-5 * time.Minute)
	send(f, "FORGED", meshcore.PayloadTxtMsg, at, k, k["A"], k["B"])
	report("ONLINE", k["A"], at)
	report("ONLINE2", k["B"], at)
	copies, _ := f.WatchFloods(context.Background(), now.Add(-hideWindow), now, nil)
	floods := gather(copies)
	clues := map[string][][]string{}
	for _, fl := range floods {
		clues[fl.packet] = e.forgedHops(fl, base.honest, reportsOf(floods))
	}
	if c := clues["FORGED"]; len(c) != 1 || c[0][0] != k["A"] {
		t.Errorf("clues %v, want A's denial alone", clues)
	}
}

func TestInfluxOverTheWholeNetwork(t *testing.T) {
	f := &fake{}
	e, k, _ := network(f)
	old := now.Add(-30 * 24 * time.Hour)
	for i := 0; i < influxKnown; i++ {
		f.nodes = append(f.nodes, store.NodeRow{Key: key(byte(0x60 + i)), FirstSeen: old, LastSeen: old})
	}
	f.nodes = append(f.nodes, store.NodeRow{Key: k["O"], FirstSeen: old, LastSeen: old})
	for i := 0; i < 25; i++ {
		// Positions strewn over 500 km, all sent from next to A.
		n := key(byte(0xC0 + i))
		f.nodes = append(f.nodes, store.NodeRow{Key: n, FirstSeen: now.Add(-20 * time.Minute), LastSeen: now,
			Latitude: pos(44 + float64(i)/5), Longitude: pos(2 + float64(i)/5)})
		f.floods = append(f.floods, store.FloodCopy{PacketHash: fmt.Sprintf("ADV%02d", i), PayloadType: meshcore.PayloadAdvert,
			Channel: -1, Origin: n, Observer: k["O"], At: now.Add(-20 * time.Minute), HashSize: 2, Path: path(k["A"], k["B"])})
	}
	if a, ok := rules(e)["C3"]; !ok || a.ID != "C3:*" || a.Nodes[0].Key != k["A"] {
		t.Fatalf("C3 = %+v, want it at A", a)
	}
	// The only observer just joined: it brings its own area.
	f.nodes[influxKnown].FirstSeen = now.Add(-time.Hour)
	e.alerts = map[string]*Alert{}
	if a, ok := rules(e)["C3"]; ok {
		t.Errorf("a new observer's area flagged: %+v", a)
	}
}
