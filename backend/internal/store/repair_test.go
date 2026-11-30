package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
)

func testKey(b byte) string { return strings.Repeat(fmt.Sprintf("%02X", b), 32) }

// Needs a TimescaleDB: MESHQUAL_TEST_DSN=postgres://… go test ./internal/store/
func TestRepairDirect(t *testing.T) {
	dsn := os.Getenv("MESHQUAL_TEST_DSN")
	if dsn == "" {
		t.Skip("MESHQUAL_TEST_DSN not set")
	}
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pg, err := Open(ctx, dsn, log)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if err := pg.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	c, d, o, x := testKey(0x3C), testKey(0x4D), testKey(0x9E), testKey(0xAF)
	r := ingest.NewResolver()
	for _, k := range []string{c, d, o, x} {
		r.Upsert(ingest.Node{Key: k})
	}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	obs := func(observer, wire, ph string, path []byte, dt time.Duration) ObservationRow {
		return ObservationRow{At: at.Add(dt), SourceID: "t", ObserverKey: observer, RouteType: meshcore.RouteDirect,
			PayloadType: meshcore.PayloadTxtMsg, HopCount: len(path), HashSize: 1, Path: path,
			WireHash: wire, PacketHash: ph, FrameLen: 20}
	}
	snr := 5.0
	// Packet 1: X heard C's input (route C D left), O heard C's output (D left).
	// Packet 2: O heard a copy nobody heard the copy before of.
	if err := pg.WriteObservations(ctx, []ObservationRow{
		obs(x, "1111111111111111", "AAAAAAAAAAAAAAAA", []byte{0x3C, 0x4D}, 0),
		obs(o, "2222222222222222", "AAAAAAAAAAAAAAAA", []byte{0x4D}, time.Second),
		obs(o, "3333333333333333", "BBBBBBBBBBBBBBBB", []byte{0x4D}, 2*time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	wrong, fwd := ingest.NewLinkID(d, o) // the old last-hash rule
	sample := func(wire string, dt time.Duration) ingest.Sample {
		return ingest.Sample{At: at.Add(dt), AKey: wrong.A, BKey: wrong.B, Forward: fwd, Kind: ingest.KindMeasured,
			SNR: &snr, ObserverKey: o, PayloadType: meshcore.PayloadTxtMsg, RouteType: meshcore.RouteDirect,
			HopIndex: 1, HopCount: 1, SourceID: "t", WireHash: wire}
	}
	if err := pg.WriteSamples(ctx, []ingest.Sample{sample("2222222222222222", time.Second), sample("3333333333333333", 2*time.Second)}); err != nil {
		t.Fatal(err)
	}

	moved, kept, err := pg.RepairDirect(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if moved != 1 || kept != 1 {
		t.Fatalf("moved %d kept %d, want 1 and 1", moved, kept)
	}
	pair := func(wire string) string {
		var a, b []byte
		if err := pg.pool.QueryRow(ctx, `SELECT a_key, b_key FROM link_samples WHERE wire_hash = $1`, key(wire)).Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		return hexUpper(a) + ":" + hexUpper(b)
	}
	right, _ := ingest.NewLinkID(c, o)
	if got := pair("2222222222222222"); got != right.String() {
		t.Errorf("packet 1 sample on %s, want C-O", got[:4])
	}
	if got := pair("3333333333333333"); got != wrong.String() {
		t.Errorf("packet 2 sample moved to %s with nothing to go on", got[:4])
	}
	// Once only.
	if moved, kept, err := pg.RepairDirect(ctx, r); err != nil || moved+kept != 0 {
		t.Fatalf("second run: %d %d %v", moved, kept, err)
	}
}
