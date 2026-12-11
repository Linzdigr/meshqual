package ingest

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/source"
)

func pk(b byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = b
	}
	// Make the first two bytes distinctive so 1- and 2-byte hashes differ per node.
	raw[0], raw[1] = b, b^0xA5
	return hexUp(raw)
}

func hexUp(b []byte) string {
	s := hex.EncodeToString(b)
	out := []byte(s)
	for i, c := range out {
		if c >= 'a' && c <= 'f' {
			out[i] = c - 32
		}
	}
	return string(out)
}

func hashOf(key string, width int) []byte { return decodeHex(key)[:width] }

func seedResolver(t *testing.T, keys ...string) *Resolver {
	t.Helper()
	r := NewResolver()
	for i, k := range keys {
		lat, lon := 48.0+float64(i)*0.1, -1.6+float64(i)*0.1
		r.Upsert(Node{Key: k, Name: "n" + string(rune('A'+i)), NodeType: meshcore.AdvTypeRepeater,
			Latitude: &lat, Longitude: &lon})
	}
	return r
}

func hdr(route, payload uint8) byte { return (route & 0x03) | ((payload & 0x0F) << 2) }

func plen(hops, size int) byte { return byte(hops&63) | byte((size-1)&0x03)<<6 }

func f64(v float64) *float64 { return &v }
func iptr(v int) *int        { return &v }

// buildFlood assembles a FLOOD frame whose path is the given node keys.
func buildFlood(keys []string, width int, payloadType uint8, body []byte) []byte {
	raw := []byte{hdr(meshcore.RouteFlood, payloadType), plen(len(keys), width)}
	for _, k := range keys {
		raw = append(raw, hashOf(k, width)...)
	}
	return append(raw, body...)
}

// TestObserverSNRGoesToLastHopOnly is the core claim of the whole model: the
// observer measured one link, so exactly one measured sample may come out, and
// every other pair in the path must be topology with no SNR.
func TestObserverSNRGoesToLastHopOnly(t *testing.T) {
	a, b, c, obs := pk(0x01), pk(0x02), pk(0x03), pk(0x09)
	r := seedResolver(t, a, b, c, obs)

	raw := buildFlood([]string{a, b, c}, 2, meshcore.PayloadGrpTxt, []byte("payload"))
	d, err := Decode(source.Observation{
		SourceID: "s1", ObserverKey: obs, ReceivedAt: time.Now().UTC(),
		SNR: f64(12.75), RSSI: iptr(-20), Raw: raw,
	}, r)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	var measured, topo int
	for _, s := range d.Samples {
		switch s.Kind {
		case KindMeasured:
			measured++
			if s.SNR == nil || *s.SNR != 12.75 {
				t.Errorf("measured sample SNR = %v, want 12.75", s.SNR)
			}
			// must be the C <-> observer pair
			if !pairIs(s, c, obs) {
				t.Errorf("measured pair = %s/%s, want last hop %s and observer %s", s.AKey, s.BKey, c, obs)
			}
		case KindTopology:
			topo++
			if s.SNR != nil {
				t.Errorf("topology sample carries SNR %v: adjacent hops have no measurement", *s.SNR)
			}
			if s.RSSI != nil {
				t.Errorf("topology sample carries RSSI %v", *s.RSSI)
			}
		default:
			t.Errorf("unexpected kind %s", s.Kind)
		}
	}
	if measured != 1 {
		t.Errorf("measured samples = %d, want exactly 1", measured)
	}
	if topo != 2 {
		t.Errorf("topology samples = %d, want 2 (A-B, B-C)", topo)
	}
}

func pairIs(s Sample, x, y string) bool {
	return (s.AKey == x && s.BKey == y) || (s.AKey == y && s.BKey == x)
}

func TestCanonicalOrderingAndDirection(t *testing.T) {
	lo, hi := pk(0x01), pk(0x02)
	if lo > hi {
		lo, hi = hi, lo
	}
	r := seedResolver(t, lo, hi)
	// path lo -> hi
	raw := buildFlood([]string{lo, hi}, 2, meshcore.PayloadTxtMsg, []byte("x"))
	d, _ := Decode(source.Observation{ObserverKey: "", Raw: raw, ReceivedAt: time.Now()}, r)
	if len(d.Samples) != 1 {
		t.Fatalf("samples = %d, want 1", len(d.Samples))
	}
	s := d.Samples[0]
	if s.AKey != lo || s.BKey != hi {
		t.Errorf("not canonically ordered: %s/%s", s.AKey, s.BKey)
	}
	if !s.Forward {
		t.Error("lo -> hi must be Forward")
	}

	// Reverse direction yields the same link id with Forward false.
	raw2 := buildFlood([]string{hi, lo}, 2, meshcore.PayloadTxtMsg, []byte("x"))
	d2, _ := Decode(source.Observation{Raw: raw2, ReceivedAt: time.Now()}, r)
	s2 := d2.Samples[0]
	if s2.ID() != s.ID() {
		t.Errorf("reverse traffic produced a different link id: %s vs %s", s2.ID(), s.ID())
	}
	if s2.Forward {
		t.Error("hi -> lo must not be Forward")
	}
}

func TestAmbiguousHashIsNotAttributed(t *testing.T) {
	// Two nodes sharing a 1-byte prefix: a 1-byte path hash cannot tell them apart.
	k1 := "AB" + hexUp(make([]byte, 31))
	k2raw := make([]byte, 32)
	k2raw[0], k2raw[1] = 0xAB, 0x01
	k2 := hexUp(k2raw)
	other := pk(0x44)
	r := seedResolver(t, k1, k2, other)

	h1 := meshcore.NewHash([]byte{0xAB})
	if res := r.Resolve(h1); !res.Ambiguous || res.Candidates != 2 {
		t.Fatalf("Resolve(AB) = %+v, want ambiguous with 2 candidates", res)
	}
	// 2-byte hashes separate them again.
	if res := r.Resolve(meshcore.NewHash([]byte{0xAB, 0x00})); !res.Resolved() {
		t.Errorf("2-byte hash should resolve uniquely, got %+v", res)
	}

	raw := append([]byte{hdr(meshcore.RouteFlood, meshcore.PayloadTxtMsg), plen(2, 1), 0xAB}, hashOf(other, 1)...)
	raw = append(raw, 'x')
	d, err := Decode(source.Observation{Raw: raw, ReceivedAt: time.Now()}, r)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(d.Samples) != 0 {
		t.Errorf("samples = %d, want 0: an ambiguous hop must not create an edge", len(d.Samples))
	}
	if d.HopsAmbiguous != 1 {
		t.Errorf("HopsAmbiguous = %d, want 1", d.HopsAmbiguous)
	}
	if d.HopsTotal != 2 {
		t.Errorf("HopsTotal = %d, want 2", d.HopsTotal)
	}
}

func TestUnknownHopIsCountedNotInvented(t *testing.T) {
	known := pk(0x01)
	r := seedResolver(t, known)
	// The second hop is one nobody has ever advertised.
	raw := []byte{hdr(meshcore.RouteFlood, meshcore.PayloadTxtMsg), plen(2, 2)}
	raw = append(raw, hashOf(known, 2)...)
	raw = append(raw, 0xFE, 0xED)
	raw = append(raw, 'x')

	d, _ := Decode(source.Observation{Raw: raw, ReceivedAt: time.Now()}, r)
	if len(d.Samples) != 0 {
		t.Errorf("samples = %d, want 0", len(d.Samples))
	}
	if d.HopsUnresolved != 1 {
		t.Errorf("HopsUnresolved = %d, want 1", d.HopsUnresolved)
	}
}

func TestLoopInPathIsNotALink(t *testing.T) {
	a := pk(0x01)
	r := seedResolver(t, a)
	raw := buildFlood([]string{a, a}, 2, meshcore.PayloadTxtMsg, []byte("x"))
	d, _ := Decode(source.Observation{Raw: raw, ReceivedAt: time.Now()}, r)
	for _, s := range d.Samples {
		if s.AKey == s.BKey {
			t.Error("a node linked to itself")
		}
	}
}

func TestAdvertSeedsNodeAndMeasuresDirectLink(t *testing.T) {
	obs := pk(0x09)
	r := seedResolver(t, obs)

	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(0xC0 + i%16)
	}
	var payload []byte
	payload = append(payload, pub...)
	payload = binary.LittleEndian.AppendUint32(payload, 1789825821)
	payload = append(payload, make([]byte, 64)...)
	payload = append(payload, meshcore.AdvTypeRepeater|0x10|0x80)
	payload = binary.LittleEndian.AppendUint32(payload, uint32(int32(48000550)))
	lonRaw := int32(-2253870)
	payload = binary.LittleEndian.AppendUint32(payload, uint32(lonRaw))
	payload = append(payload, []byte("fr35_Rpt-Broceliande")...)

	// Zero hops: heard straight from the advertiser.
	raw := append([]byte{hdr(meshcore.RouteFlood, meshcore.PayloadAdvert), plen(0, 1)}, payload...)

	d, err := Decode(source.Observation{
		ObserverKey: obs, Raw: raw, ReceivedAt: time.Now().UTC(), SNR: f64(-7.5), RSSI: iptr(-110),
	}, r)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if d.Advert == nil {
		t.Fatal("advert not decoded")
	}
	n, ok := r.Get(d.Advert.PublicKeyHex())
	if !ok {
		t.Fatal("advertiser was not added to the resolver")
	}
	if n.Name != "fr35_Rpt-Broceliande" || !n.HasPosition() {
		t.Errorf("node = %+v, want name and position", n)
	}
	if len(d.Samples) != 1 || d.Samples[0].Kind != KindMeasured {
		t.Fatalf("samples = %+v, want one measured sample", d.Samples)
	}
	if *d.Samples[0].SNR != -7.5 {
		t.Errorf("SNR = %v, want -7.5", *d.Samples[0].SNR)
	}
}

func TestTraceYieldsPerHopSNR(t *testing.T) {
	a, b, c := pk(0x01), pk(0x02), pk(0x03)
	r := seedResolver(t, a, b, c)

	snrs := []float64{9.5, -3.25} // hops a and b have forwarded
	raw := []byte{hdr(meshcore.RouteDirect, meshcore.PayloadTrace), plen(len(snrs), 1)}
	for _, s := range snrs {
		raw = append(raw, byte(int8(s*4)))
	}
	raw = binary.LittleEndian.AppendUint32(raw, 0x11223344)
	raw = binary.LittleEndian.AppendUint32(raw, 0)
	raw = append(raw, 0x01) // hash size 2
	for _, k := range []string{a, b, c} {
		raw = append(raw, hashOf(k, 2)...)
	}

	d, err := Decode(source.Observation{Raw: raw, ReceivedAt: time.Now().UTC(), ObserverKey: pk(0x09)}, r)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if d.Trace == nil {
		t.Fatal("trace not decoded")
	}
	if len(d.Samples) != 1 {
		t.Fatalf("samples = %d, want 1 (only hop 1 has both an SNR and a known predecessor)", len(d.Samples))
	}
	s := d.Samples[0]
	if s.Kind != KindTrace {
		t.Errorf("kind = %s, want trace", s.Kind)
	}
	if !pairIs(s, a, b) {
		t.Errorf("pair = %s/%s, want %s/%s", s.AKey, s.BKey, a, b)
	}
	if s.SNR == nil || *s.SNR != -3.25 {
		t.Errorf("SNR = %v, want -3.25 (the value hop b measured)", s.SNR)
	}
}

func TestNoObserverKeyMeansNoMeasuredSample(t *testing.T) {
	a, b := pk(0x01), pk(0x02)
	r := seedResolver(t, a, b)
	raw := buildFlood([]string{a, b}, 2, meshcore.PayloadTxtMsg, []byte("x"))
	d, _ := Decode(source.Observation{Raw: raw, ReceivedAt: time.Now(), SNR: f64(5)}, r)
	for _, s := range d.Samples {
		if s.Kind == KindMeasured {
			t.Error("measured sample emitted with no observer key: the SNR cannot be attributed")
		}
	}
}

func TestPositionIsNotErasedByLaterAdvert(t *testing.T) {
	r := NewResolver()
	lat, lon := 48.1, -1.7
	r.Upsert(Node{Key: pk(0x01), Name: "rpt", Latitude: &lat, Longitude: &lon})
	// A later advert without the lat/lon flag must not wipe the known position.
	r.Upsert(Node{Key: pk(0x01), Name: "rpt renamed"})
	n, _ := r.Get(pk(0x01))
	if !n.HasPosition() {
		t.Error("position erased by a positionless advert")
	}
	if n.Name != "rpt renamed" {
		t.Errorf("name = %q, want updated", n.Name)
	}
}

// TestDistantHopIsNotALink covers a hash that resolves uniquely to a node on
// another continent because the real local hop never advertised: the pair must
// be dropped and counted, for topology and for the measured link alike.
func TestDistantHopIsNotALink(t *testing.T) {
	local, remote, obs := pk(0x01), pk(0x02), pk(0x09)
	r := NewResolver()
	r.MaxHopKm = 300
	for _, n := range []struct {
		key      string
		lat, lon float64
	}{
		{local, 48.11, -1.68},   // Rennes
		{obs, 48.20, -1.60},     // Rennes area
		{remote, 32.90, -97.04}, // Dallas
	} {
		r.Upsert(Node{Key: n.key, Latitude: f64(n.lat), Longitude: f64(n.lon)})
	}

	raw := buildFlood([]string{local, remote}, 1, meshcore.PayloadGrpData, []byte("x"))
	d, err := Decode(source.Observation{
		ObserverKey: obs, ReceivedAt: time.Now().UTC(), SNR: f64(4), Raw: raw,
	}, r)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(d.Samples) != 0 {
		t.Errorf("got %d samples, want none: %+v", len(d.Samples), d.Samples)
	}
	if d.LinksImplausible != 2 {
		t.Errorf("LinksImplausible = %d, want 2 (topology + measured)", d.LinksImplausible)
	}

	// The same path stays valid once the check is off.
	r.MaxHopKm = 0
	d, _ = Decode(source.Observation{ObserverKey: obs, ReceivedAt: time.Now().UTC(), SNR: f64(4), Raw: raw}, r)
	if len(d.Samples) != 2 {
		t.Errorf("with MaxHopKm=0 got %d samples, want 2", len(d.Samples))
	}
}

// An advert carries the path hash width its originator uses: the resolver
// keeps it per node, and a later advert with another width replaces it.
func TestAdvertRecordsPathHashSize(t *testing.T) {
	r := NewResolver()
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(0x40 + i)
	}
	advert := func(width int) []byte {
		var payload []byte
		payload = append(payload, pub...)
		payload = binary.LittleEndian.AppendUint32(payload, 1789825821)
		payload = append(payload, make([]byte, 64)...)
		payload = append(payload, meshcore.AdvTypeRepeater|0x80)
		payload = append(payload, []byte("rpt")...)
		// One relay already in the path, at the advertiser's width.
		raw := []byte{hdr(meshcore.RouteFlood, meshcore.PayloadAdvert), plen(1, width)}
		raw = append(raw, make([]byte, width)...)
		return append(raw, payload...)
	}
	key := hexUp(pub)

	for _, width := range []int{1, 2} {
		if _, err := Decode(source.Observation{Raw: advert(width), ReceivedAt: time.Now()}, r); err != nil {
			t.Fatalf("width %d: %v", width, err)
		}
		n, _ := r.Get(key)
		if int(n.PathHashSize) != width {
			t.Errorf("after a %d-byte advert, PathHashSize = %d", width, n.PathHashSize)
		}
	}

	// A path hash on a non-advert packet says nothing about any one node.
	if _, err := Decode(source.Observation{Raw: buildFlood([]string{key}, 3, meshcore.PayloadGrpTxt, []byte("x")), ReceivedAt: time.Now()}, r); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.Get(key); n.PathHashSize != 2 {
		t.Errorf("a relayed message changed PathHashSize to %d", n.PathHashSize)
	}
}

// A zero-hop advert is sent DIRECT with path_len 0, which reads as a 1-byte
// width whatever the node's path.hash.mode: it must not overwrite what a flood
// advert revealed. A flood advert heard before any relay (0 hops) still carries
// the originator's width.
func TestZeroHopAdvertDoesNotRevealHashSize(t *testing.T) {
	r := NewResolver()
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(0x80 + i)
	}
	var payload []byte
	payload = append(payload, pub...)
	payload = binary.LittleEndian.AppendUint32(payload, 1789825821)
	payload = append(payload, make([]byte, 64)...)
	payload = append(payload, meshcore.AdvTypeRepeater|0x80)
	payload = append(payload, []byte("rpt")...)
	key := hexUp(pub)

	flood := append([]byte{hdr(meshcore.RouteFlood, meshcore.PayloadAdvert), plen(0, 2)}, payload...)
	zeroHop := append([]byte{hdr(meshcore.RouteDirect, meshcore.PayloadAdvert), 0x00}, payload...)

	for _, raw := range [][]byte{flood, zeroHop} {
		if _, err := Decode(source.Observation{Raw: raw, ReceivedAt: time.Now()}, r); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := r.Get(key); n.PathHashSize != 2 {
		t.Errorf("PathHashSize = %d, want 2 from the flood advert, untouched by the zero-hop one", n.PathHashSize)
	}

	r2 := NewResolver()
	if _, err := Decode(source.Observation{Raw: zeroHop, ReceivedAt: time.Now()}, r2); err != nil {
		t.Fatal(err)
	}
	if n, _ := r2.Get(key); n.PathHashSize != 0 {
		t.Errorf("a zero-hop advert alone gave PathHashSize = %d, want 0 (unknown)", n.PathHashSize)
	}
}

// A node is heard when an unambiguous path names it as a relay, or when it
// publishes as an observer. Ambiguous hashes touch nobody; time never goes back.
func TestDecodeRecordsWhenNodesWereHeard(t *testing.T) {
	a, b, obs := pk(0x01), pk(0x02), pk(0x09)
	r := seedResolver(t, a, b, obs)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	raw := buildFlood([]string{a, b}, 2, meshcore.PayloadGrpTxt, []byte("x"))
	if _, err := Decode(source.Observation{ObserverKey: obs, ReceivedAt: at, SNR: f64(3), Raw: raw}, r); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{a, b, obs} {
		if n, _ := r.Get(k); !n.LastHeard.Equal(at) {
			t.Errorf("%s LastHeard = %v, want %v", k[:4], n.LastHeard, at)
		}
	}

	r.Touch(a, at.Add(-time.Hour))
	if n, _ := r.Get(a); !n.LastHeard.Equal(at) {
		t.Errorf("an older touch moved LastHeard back to %v", n.LastHeard)
	}
	r.Touch(pk(0x77), at) // unknown: ignored, not created
	if _, ok := r.Get(pk(0x77)); ok {
		t.Error("Touch created an unknown node")
	}
}

func TestResolverDropsImpossiblePositions(t *testing.T) {
	r := NewResolver()
	r.Upsert(Node{Key: pk(0x31), Latitude: f64(1988.49), Longitude: f64(-1845.19)})
	if n, _ := r.Get(pk(0x31)); n.HasPosition() {
		t.Errorf("kept an impossible position: %v, %v", *n.Latitude, *n.Longitude)
	}
	r.Upsert(Node{Key: pk(0x32), Latitude: f64(48.1), Longitude: f64(-1.6)})
	if n, _ := r.Get(pk(0x32)); !n.HasPosition() {
		t.Error("dropped a valid position")
	}
}

// A flood advert tells whether its originator has a default region: scoped
// adverts go out as TRANSPORT_FLOOD, unscoped ones as plain FLOOD. A zero-hop
// advert says nothing and leaves what is known.
func TestAdvertRecordsRegionScope(t *testing.T) {
	r := NewResolver()
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(0x20 + i)
	}
	var payload []byte
	payload = append(payload, pub...)
	payload = binary.LittleEndian.AppendUint32(payload, 1789825821)
	payload = append(payload, make([]byte, 64)...)
	payload = append(payload, meshcore.AdvTypeRepeater|0x80)
	payload = append(payload, []byte("rpt")...)
	key := hexUp(pub)

	unscoped := append([]byte{hdr(meshcore.RouteFlood, meshcore.PayloadAdvert), plen(0, 2)}, payload...)
	// TRANSPORT_FLOOD carries two 2-byte transport codes before path_len.
	scoped := append([]byte{hdr(meshcore.RouteTransportFlood, meshcore.PayloadAdvert), 0x34, 0x12, 0, 0, plen(0, 2)}, payload...)
	zeroHop := append([]byte{hdr(meshcore.RouteDirect, meshcore.PayloadAdvert), 0x00}, payload...)

	for _, step := range []struct {
		raw  []byte
		want RegionScope
	}{
		{zeroHop, ScopeUnknown},
		{unscoped, ScopeNone},
		{zeroHop, ScopeNone},
		{scoped, ScopeSet},
	} {
		if _, err := Decode(source.Observation{Raw: step.raw, ReceivedAt: time.Now()}, r); err != nil {
			t.Fatal(err)
		}
		if n, _ := r.Get(key); n.RegionScope != step.want {
			t.Fatalf("RegionScope = %v, want %v", n.RegionScope, step.want)
		}
	}
}

// A scoped advert names its region when the name is among the candidates:
// the transport code is keyed by it (meshcore.RegionBook).
func TestAdvertNamesItsRegion(t *testing.T) {
	r := NewResolver()
	r.Regions = meshcore.NewRegionBook([]string{"eu", "fr", "fr-bre", "fr-35", "bzh"})
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(0x60 + i)
	}
	var payload []byte
	payload = append(payload, pub...)
	payload = binary.LittleEndian.AppendUint32(payload, 1789825821)
	payload = append(payload, make([]byte, 64)...)
	payload = append(payload, meshcore.AdvTypeRepeater|0x80)
	payload = append(payload, []byte("rpt")...)
	key := hexUp(pub)

	scoped := func(region string) []byte {
		code := meshcore.TransportCode(meshcore.RegionKey(region), meshcore.PayloadAdvert, payload)
		raw := []byte{hdr(meshcore.RouteTransportFlood, meshcore.PayloadAdvert), byte(code), byte(code >> 8), 0, 0, plen(0, 2)}
		return append(raw, payload...)
	}
	for _, step := range []struct {
		raw  []byte
		want string
	}{
		{scoped("fr-bre"), "fr-bre"},
		{scoped("$private"), ""}, // scoped, but not a name we can know
		{scoped("bzh"), "bzh"},
	} {
		if _, err := Decode(source.Observation{Raw: step.raw, ReceivedAt: time.Now()}, r); err != nil {
			t.Fatal(err)
		}
		n, _ := r.Get(key)
		if n.RegionScope != ScopeSet || n.RegionName != step.want {
			t.Errorf("scope %v, region %q; want set, %q", n.RegionScope, n.RegionName, step.want)
		}
	}
}

type nopSink struct{}

func (nopSink) WriteSamples(context.Context, []Sample) error            { return nil }
func (nopSink) UpsertNodes(context.Context, []NodeUpsert) error         { return nil }
func (nopSink) MarkRelayed(context.Context, map[string]time.Time) error { return nil }
func (nopSink) WriteReceptions(context.Context, []Reception) error      { return nil }
func (nopSink) WriteAdverts(context.Context, []AdvertEvent) error       { return nil }

// An observer hears a trace at each retransmission, each one carrying the SNR
// of every hop before: each hop of a trace is recorded once.
func TestTraceHopsCountOncePerTrace(t *testing.T) {
	r := NewResolver()
	a, b := pk(0x01), pk(0x02)
	for _, k := range []string{a, b} {
		r.Upsert(Node{Key: k})
	}
	ag := NewAggregator(10, 64, time.Hour)
	p := NewPipeline(r, ag, nopSink{}, nil, PipelineOptions{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Trace A B A (1-byte hashes), heard after B relayed (2 SNRs), then after
	// A relayed back (3 SNRs).
	payload := []byte{7, 0, 0, 0, 0, 0, 0, 0, 0}
	payload = append(payload, mustHex(a)[0], mustHex(b)[0], mustHex(a)[0])
	heard := func(snrs ...int8) []byte {
		raw := []byte{hdr(meshcore.RouteDirect, meshcore.PayloadTrace), byte(len(snrs))}
		for _, s := range snrs {
			raw = append(raw, byte(s))
		}
		return append(raw, payload...)
	}
	p.handle(source.Observation{Raw: heard(20, 16), ReceivedAt: time.Now(), ObserverKey: pk(0x09)})
	p.handle(source.Observation{Raw: heard(20, 16, 8), ReceivedAt: time.Now(), ObserverKey: pk(0x09)})

	v, ok := ag.Get(LinkID{A: a, B: b})
	if !ok || v.SNRAB == nil || v.SNRBA == nil {
		t.Fatalf("link = %+v, want both directions", v)
	}
	if v.SNRAB.Count != 1 || v.SNRBA.Count != 1 {
		t.Errorf("counts AB %d BA %d, want 1 each: the A->B hop was heard twice", v.SNRAB.Count, v.SNRBA.Count)
	}
}

func mustHex(k string) []byte {
	b, err := hex.DecodeString(k)
	if err != nil {
		panic(err)
	}
	return b
}

// With MinPathHashBytes 2, a 1-byte path names no relay: no topology link and
// no measured last hop. A 2-byte path is attributed as before.
func TestNarrowPathHashesAreNotAttributed(t *testing.T) {
	a, b, obs := pk(0x01), pk(0x02), pk(0x09)
	r := NewResolver()
	r.MinPathHashBytes = 2
	for _, k := range []string{a, b, obs} {
		r.Upsert(Node{Key: k})
	}
	decode := func(width int) *Decoded {
		d, err := Decode(source.Observation{
			ObserverKey: obs, ReceivedAt: time.Now(), SNR: f64(5),
			Raw: buildFlood([]string{a, b}, width, meshcore.PayloadGrpTxt, []byte("x")),
		}, r)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := decode(1); len(d.Samples) != 0 || d.HopsUnresolved != 2 {
		t.Errorf("1-byte path: %d samples, %d unresolved; want 0 and 2", len(d.Samples), d.HopsUnresolved)
	}
	if d := decode(2); len(d.Samples) != 2 {
		t.Errorf("2-byte path: %d samples, want a topology link and the measured last hop", len(d.Samples))
	}
}

func TestNoteClockTimesEachAdvertOnce(t *testing.T) {
	r := NewResolver()
	r.Upsert(Node{Key: "AB", Name: "n"})
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

	// A clock set back to May 2024: a reboot without RTC.
	ts := uint32(time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC).Unix())
	off, kind := r.NoteClock("ab", ts, now)
	if kind != AdvertNew || off > -2*365*24*time.Hour { // about 2.5 years behind
		t.Fatalf("offset = %v, %v", off, kind)
	}
	// The same advert again, later: a copy, not re-timed.
	if _, kind := r.NoteClock("AB", ts, now.Add(time.Minute)); kind != AdvertCopy {
		t.Errorf("second reception = %v", kind)
	}
	// A new advert from a synced clock, 3 s in transit.
	off, kind = r.NoteClock("AB", uint32(now.Unix()), now.Add(3*time.Second))
	if kind != AdvertNew || off != -3*time.Second {
		t.Errorf("offset = %v, %v, want -3s", off, kind)
	}
	n, _ := r.Get("AB")
	if n.ClockOffset != -3*time.Second || !n.ClockAt.Equal(now.Add(3*time.Second)) {
		t.Errorf("node clock = %v at %v", n.ClockOffset, n.ClockAt)
	}
	if _, kind := r.NoteClock("CD", ts, now); kind != AdvertCopy {
		t.Error("an unknown node was timed")
	}
}

// Adverts sent seconds apart, their copies interleaved over a minute: all
// copies, no replay, and the clock does not step back. The same advert again
// two hours on is a replay; a clock set back a day is a reset.
func TestAdvertCopiesReplaysAndResets(t *testing.T) {
	r := NewResolver()
	r.Upsert(Node{Key: "AB", Name: "n"})
	now := time.Date(2026, 12, 9, 5, 11, 0, 0, time.UTC)
	t0 := uint32(now.Unix())
	seq := []struct {
		ts   uint32
		at   time.Duration
		want AdvertKind
	}{
		{t0, 0, AdvertNew},
		{t0 + 20, 20 * time.Second, AdvertNew},
		{t0, 40 * time.Second, AdvertCopy}, // a late copy of the first
		{t0 + 40, 45 * time.Second, AdvertNew},
		{t0 + 20, 70 * time.Second, AdvertCopy},
		{t0 + 30, 75 * time.Second, AdvertCopy}, // never seen, just before the latest
		{t0, 2 * time.Hour, AdvertReplay},
		{t0 - 86400, 3 * time.Hour, AdvertReset},
	}
	for i, s := range seq {
		if _, kind := r.NoteClock("AB", s.ts, now.Add(s.at)); kind != s.want {
			t.Errorf("step %d: %v, want %v", i, kind, s.want)
		}
		if i == 5 {
			if n, _ := r.Get("AB"); n.advertTS != t0+40 {
				t.Errorf("clock stepped back to %d", n.advertTS-t0)
			}
		}
	}
}

// buildDirect assembles a DIRECT frame whose path is the route still ahead.
func buildDirect(keys []string, width int, payloadType uint8, body []byte) []byte {
	raw := []byte{hdr(meshcore.RouteDirect, payloadType), plen(len(keys), width)}
	for _, k := range keys {
		raw = append(raw, hashOf(k, width)...)
	}
	return append(raw, body...)
}

// A direct packet's path is the route ahead: the last hash is not the
// transmitter. The copy before (one hop longer) names it.
func TestDirectSNRGoesToTheRelayThatSentIt(t *testing.T) {
	b, c, d, o, o2 := pk(0x02), pk(0x03), pk(0x04), pk(0x09), pk(0x0A)
	r := seedResolver(t, b, c, d, o, o2)
	ag := NewAggregator(10, 64, time.Hour)
	p := NewPipeline(r, ag, nopSink{}, nil, PipelineOptions{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	body := []byte{0xAB, 0xCD, 1, 2, 3, 4, 5, 6}
	heard := func(route []string, observer string, snr *float64) {
		p.handle(source.Observation{Raw: buildDirect(route, 1, meshcore.PayloadTxtMsg, body),
			ReceivedAt: time.Now(), ObserverKey: observer, SNR: snr})
	}

	// O hears B's copy (route C D left): nobody heard the copy before, the
	// transmitter is unknown and no SNR is pinned anywhere.
	heard([]string{c, d}, o, f64(10))
	// O hears C's copy (route D left): the copy before names C.
	heard([]string{d}, o, f64(5))
	if v, ok := ag.Get(lid(c, o)); !ok || v.SNR == nil || v.SNR.Median != 5 {
		t.Fatalf("C-O = %+v, want the 5 dB C sent", v)
	}
	for _, wrong := range []string{d, b} {
		if v, ok := ag.Get(lid(wrong, o)); ok && v.SNR != nil {
			t.Errorf("%s-O got SNR %v: the old last-hash rule", wrong[:2], v.SNR.Median)
		}
	}

	// Another packet, reordered: O2 hears D's copy (nothing left) before any
	// observer reports C's copy; that one, even with no SNR, resolves it.
	body = []byte{0xEF, 9, 8, 7, 6, 5, 4, 3}
	heard([]string{}, o2, f64(-3))
	if _, ok := ag.Get(lid(d, o2)); ok {
		t.Fatal("resolved before the copy naming the transmitter")
	}
	heard([]string{d}, pk(0x0B), nil)
	if v, ok := ag.Get(lid(d, o2)); !ok || v.SNR == nil || v.SNR.Median != -3 {
		t.Fatalf("D-O2 = %+v, want the late -3 dB", v)
	}
}

func lid(x, y string) LinkID {
	id, _ := NewLinkID(x, y)
	return id
}

// A forged advert (bad signature) moves nothing and is kept as evidence; a
// signed one goes through.
func TestForgedAdvertIsIgnored(t *testing.T) {
	VerifyAdvertSignatures = true
	defer func() { VerifyAdvertSignatures = false }()
	pub, priv, _ := ed25519.GenerateKey(nil)
	build := func(name string, sign bool) []byte {
		a := append([]byte{meshcore.AdvTypeRepeater | 0x80}, []byte(name)...)
		ts := binary.LittleEndian.AppendUint32(nil, 1_800_000_000)
		msg := append(append(append([]byte{}, pub...), ts...), a...)
		sig := make([]byte, 64)
		if sign {
			sig = ed25519.Sign(priv, msg)
		}
		payload := append(append(append(append([]byte{}, pub...), ts...), sig...), a...)
		return append([]byte{hdr(meshcore.RouteFlood, meshcore.PayloadAdvert), plen(0, 1)}, payload...)
	}
	r := NewResolver()
	d, err := Decode(source.Observation{Raw: build("Genuine", true), ReceivedAt: time.Now()}, r)
	if err != nil || d.Forged || d.AdvertEvent == nil || !d.AdvertEvent.SignatureOK {
		t.Fatalf("signed advert: %+v %v", d, err)
	}
	// The same key, renamed without the private key.
	d, _ = Decode(source.Observation{Raw: build("Imposter", false), ReceivedAt: time.Now()}, r)
	if !d.Forged || d.AdvertEvent == nil || d.AdvertEvent.SignatureOK {
		t.Fatalf("forged advert not flagged: %+v", d)
	}
	if n, _ := r.Get(hexUp(pub)); n.Name != "Genuine" {
		t.Fatalf("forged advert renamed the node to %q", n.Name)
	}
}

// Two nodes on one 2-byte hash: a silent one (a ghost, a node gone) is no
// candidate; between live ones, the one within a hop of the path's known
// neighbours wins; two that both fit stay ambiguous.
func TestAmbiguousHashSettledByLivenessAndGeography(t *testing.T) {
	now := time.Now()
	place := func(r *Resolver, key string, lat, lon float64, heard time.Time) {
		r.Upsert(Node{Key: key, NodeType: meshcore.AdvTypeRepeater, Latitude: &lat, Longitude: &lon, LastHeard: heard})
	}
	twin := func(prefix byte, tail byte) string {
		raw := make([]byte, 32)
		for i := range raw {
			raw[i] = tail
		}
		raw[0], raw[1] = prefix, prefix^0x5A
		return hexUp(raw)
	}
	rennes, texas, ghost := twin(0x96, 0x01), twin(0x96, 0x02), twin(0x96, 0x03)
	b, obs := pk(0x31), pk(0x32)

	// Liveness: the ghost was last heard 30 days ago.
	r := NewResolver()
	r.MaxHopKm = 300
	place(r, rennes, 48.11, -1.68, now)
	place(r, ghost, 48.11, -1.68, now.Add(-30*24*time.Hour))
	if res := r.Resolve(meshcore.NewHash(hashOf(rennes, 2))); !res.Resolved() || res.Key != rennes {
		t.Fatalf("silent twin still competes: %+v", res)
	}

	// Geography: Rennes and Texas both live; the path's next hop and the
	// observer are in Brittany.
	r = NewResolver()
	r.MaxHopKm = 300
	place(r, rennes, 48.11, -1.68, now)
	place(r, texas, 32.75, -97.33, now)
	place(r, b, 48.2, -1.7, now)
	place(r, obs, 48.3, -1.6, now)
	raw := buildFlood([]string{rennes, b}, 2, meshcore.PayloadGrpTxt, []byte{1, 2, 3})
	d, err := Decode(source.Observation{Raw: raw, ObserverKey: obs, ReceivedAt: now, SNR: f64(4)}, r)
	if err != nil {
		t.Fatal(err)
	}
	if d.HopsAmbiguous != 0 {
		t.Fatalf("%d hops left ambiguous", d.HopsAmbiguous)
	}
	found := false
	for _, s := range d.Samples {
		if s.Kind == KindTopology && pairIs(s, rennes, b) {
			found = true
		}
	}
	if !found {
		t.Errorf("Rennes-B link missing: %+v", d.Samples)
	}

	// Both candidates within a hop: no guess.
	r = NewResolver()
	r.MaxHopKm = 300
	place(r, rennes, 48.11, -1.68, now)
	place(r, texas, 48.0, -2.2, now) // a second Breton twin
	place(r, b, 48.2, -1.7, now)
	place(r, obs, 48.3, -1.6, now)
	d, _ = Decode(source.Observation{Raw: raw, ObserverKey: obs, ReceivedAt: now, SNR: f64(4)}, r)
	if d.HopsAmbiguous != 1 {
		t.Errorf("two fitting twins resolved: %d ambiguous", d.HopsAmbiguous)
	}
}

// A direct packet's route ahead is no sign of life: its hops relayed nothing
// yet, and the route may be days old. Neither relay marks nor links.
func TestDirectRouteAheadIsNoSignOfLife(t *testing.T) {
	b, c, o := pk(0x41), pk(0x42), pk(0x43)
	r := seedResolver(t, b, c, o)
	raw := buildDirect([]string{b, c}, 1, meshcore.PayloadReq, []byte{9, 9, 9, 9})
	d, err := Decode(source.Observation{Raw: raw, ObserverKey: o, ReceivedAt: time.Now()}, r)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range d.Samples {
		if s.Kind == KindTopology {
			t.Errorf("topology link from a route ahead: %+v", s)
		}
	}
	for _, k := range []string{b, c} {
		if n, _ := r.Get(k); !n.LastRelayed.IsZero() {
			t.Errorf("%s marked relaying from a route ahead", k[:4])
		}
	}
}
