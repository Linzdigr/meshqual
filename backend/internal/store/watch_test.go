package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
)

// Every attack-monitor query against a real TimescaleDB.
func TestWatchQueries(t *testing.T) {
	dsn := os.Getenv("MESHQUAL_TEST_DSN")
	if dsn == "" {
		t.Skip("MESHQUAL_TEST_DSN not set")
	}
	ctx := context.Background()
	pg, err := Open(ctx, dsn, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if err := pg.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	o1, o2, a := testKey(0x01), testKey(0x02), testKey(0xA1)
	rec := func(observer, ph string, pt uint8, path []byte, head []byte, origin string, at time.Time) ObservationRow {
		return ObservationRow{At: at, SourceID: "t", ObserverKey: observer, RouteType: meshcore.RouteFlood,
			PayloadType: pt, HopCount: len(path), HashSize: 1, Path: path, WireHash: ph[:8] + "00000000",
			PacketHash: ph, OriginKey: origin, PayloadHead: head, FrameLen: 30}
	}
	var rows []ObservationRow
	// A request first heard 40 min ago, again 30 min ago.
	rows = append(rows,
		rec(o1, "1111111111111111", meshcore.PayloadReq, []byte{0xA1}, []byte{0x42, 0x17}, "", now.Add(-40*time.Minute)),
		rec(o1, "1111111111111111", meshcore.PayloadReq, []byte{0xA1}, []byte{0x42, 0x17}, "", now.Add(-30*time.Minute)))
	// 12 anonymous logins to 0x42 in the last 5 min, and a flood heard by both observers.
	for i := 0; i < 12; i++ {
		ph := fmt.Sprintf("22222222222222%02X", i)
		rows = append(rows, rec(o2, ph, meshcore.PayloadAnonReq, []byte{0xA1, 0xB2}, []byte{0x42}, a, now.Add(-5*time.Minute)))
	}
	rows = append(rows,
		rec(o1, "3333333333333333", meshcore.PayloadGrpTxt, []byte{0xA1, 0xB2, 0xD4}, []byte{0x07}, "", now.Add(-2*time.Minute)),
		rec(o2, "3333333333333333", meshcore.PayloadGrpTxt, []byte{0xA1, 0xC3, 0xD5}, []byte{0x07}, "", now.Add(-2*time.Minute)))
	if err := pg.WriteObservations(ctx, rows); err != nil {
		t.Fatal(err)
	}
	lat, lon := 48.5, -3.8
	off := time.Second
	ts := uint32(now.Unix())
	if err := pg.WriteAdverts(ctx, []ingest.AdvertEvent{
		{At: now.Add(-3 * time.Hour), Key: a, Timestamp: ts, SignatureOK: true, Latitude: &lat, Longitude: &lon, ClockOffset: &off},
		{At: now.Add(-2 * time.Hour), Key: a, Timestamp: ts + 3600, SignatureOK: true},
		{At: now.Add(-time.Hour), Key: a, Timestamp: ts, SignatureOK: true, Older: true, Replay: true},
		{At: now.Add(-time.Minute), Key: a, Timestamp: 5, SignatureOK: false, Name: "Imposteur", Observer: o1},
	}); err != nil {
		t.Fatal(err)
	}

	late, err := pg.WatchLateCopies(ctx, now.Add(-6*time.Hour), now.Add(-time.Hour), 2*time.Minute)
	if err != nil || len(late) != 2 || late[0].PacketHash != "1111111111111111" || len(late[0].Entry) != 1 {
		t.Errorf("late copies %+v %v", late, err)
	}
	if rates, err := pg.WatchEntryRates(ctx, now.Add(-24*time.Hour), now.Add(-10*time.Minute), nil); err != nil || len(rates) == 0 {
		t.Errorf("entry rates %+v %v", rates, err)
	}
	if rates, err := pg.WatchEntryRates(ctx, now.Add(-10*time.Minute), now.Add(-10*time.Minute), []int16{9, 11}); err != nil || len(rates) != 0 {
		t.Errorf("typed entry rates %+v %v", rates, err)
	}
	if c, err := pg.WatchOriginCounts(ctx, now.Add(-time.Hour), int16(meshcore.PayloadAnonReq)); err != nil || len(c) != 1 || c[0].Packets != 12 {
		t.Errorf("origin counts %+v %v", c, err)
	}
	d, err := pg.WatchDestCounts(ctx, now.Add(-10*time.Minute), []int16{int16(meshcore.PayloadAnonReq)})
	if err != nil || len(d) != 1 || d[0].Dest != 0x42 || d[0].Packets != 12 || d[0].Senders != 1 || len(d[0].Entries) != 1 {
		t.Errorf("dest counts %+v %v", d, err)
	}
	if l, err := pg.WatchLongFloods(ctx, now.Add(-time.Hour), 2); err != nil || len(l) == 0 {
		t.Errorf("long floods %+v %v", l, err)
	}
	echo, err := pg.WatchObserverEcho(ctx, now.Add(-6*time.Hour))
	if err != nil || len(echo) != 2 {
		t.Errorf("echo %+v %v", echo, err)
	}
	floods, err := pg.WatchFloods(ctx, now.Add(-10*time.Minute), now, nil)
	if err != nil || len(floods) != 14 || floods[0].Channel != -1 || floods[0].Origin != a || floods[13].Channel != 7 ||
		len(floods[13].Path) != 3 || floods[13].PayloadType != meshcore.PayloadGrpTxt {
		t.Errorf("floods %+v %v", floods, err)
	}
	if fl, err := pg.WatchFloods(ctx, now.Add(-10*time.Minute), now, []int16{int16(meshcore.PayloadGrpTxt)}); err != nil || len(fl) != 2 {
		t.Errorf("typed floods %+v %v", fl, err)
	}
	// The request twice (40 and 30 min ago), the logins and the channel message.
	slots, err := pg.WatchFloodRates(ctx, now.Add(-time.Hour), now, 10*time.Minute)
	byType := map[uint8]FloodRate{}
	for _, s := range slots {
		byType[s.PayloadType] = s
	}
	if err != nil || len(slots) != 4 || byType[meshcore.PayloadAnonReq] != (FloodRate{5, meshcore.PayloadAnonReq, -1, 12}) ||
		byType[meshcore.PayloadGrpTxt] != (FloodRate{5, meshcore.PayloadGrpTxt, 7, 1}) {
		t.Errorf("flood rates %+v %v", slots, err)
	}
	// The replayed advert's receptions, first copy included; no other packet's.
	ph := "4444444444444444"
	if err := pg.WriteObservations(ctx, []ObservationRow{
		rec(o1, ph, meshcore.PayloadAdvert, []byte{0xA1}, nil, a, now.Add(-30*time.Hour)),
		rec(o2, ph, meshcore.PayloadAdvert, []byte{0xA1, 0xB2}, nil, a, now.Add(-time.Hour)),
		rec(o2, "5555555555555555", meshcore.PayloadAdvert, []byte{0xA1}, nil, a, now.Add(-time.Hour)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := pg.WriteAdverts(ctx, []ingest.AdvertEvent{{At: now.Add(-time.Hour), Key: o1, Timestamp: ts,
		SignatureOK: true, Older: true, Replay: true, PacketHash: ph}}); err != nil {
		t.Fatal(err)
	}
	again, err := pg.WatchReheardAdverts(ctx, now.Add(-24*time.Hour))
	if err != nil || len(again) != 2 || again[0].Observer != o1 || !again[0].Flood || again[0].HashSize != 1 || len(again[1].Path) != 2 {
		t.Errorf("reheard adverts %+v %v", again, err)
	}
	adv, err := pg.WatchAdverts(ctx, now.Add(-24*time.Hour))
	if err != nil || len(adv) != 5 || !adv[2].Replay || adv[4].SignatureOK || adv[1].Replay {
		t.Errorf("adverts %+v %v", adv, err)
	}
}
