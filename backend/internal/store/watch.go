package store

import (
	"context"
	"time"
)

// Queries behind the attack monitor (internal/watch). Each reads a recent
// window of observations or adverts; the rules themselves live in watch.

// LateCopy is one reception of a packet heard again well after its first.
type LateCopy struct {
	PacketHash  string
	PayloadType uint8
	Observer    string
	At          time.Time
	// Entry is the first hop of a flood copy's path (where it entered), nil at
	// zero hop or for a direct copy.
	Entry []byte
}

// WatchLateCopies returns every reception since `since` of the packets whose
// receptions spread over more than gap and of which one came after `recent`.
// Adverts, ACKs and traces are left out: repeated by design.
func (p *Postgres) WatchLateCopies(ctx context.Context, since, recent time.Time, gap time.Duration) ([]LateCopy, error) {
	rows, err := p.pool.Query(ctx, `
SELECT packet_hash, payload_type, observer_key, time,
       CASE WHEN route_type IN (0, 1) AND hop_count > 0 THEN substring(path FROM 1 FOR hash_size) END
FROM observations
WHERE time >= $1 AND packet_hash IN (
  SELECT packet_hash FROM observations
  WHERE time >= $1 AND packet_hash IS NOT NULL AND payload_type NOT IN (3, 4, 9)
  GROUP BY packet_hash
  HAVING max(time) - min(time) > make_interval(secs => $3) AND max(time) >= $2)
ORDER BY packet_hash, time
LIMIT 20000`, since, recent, gap.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LateCopy
	for rows.Next() {
		var (
			c       LateCopy
			ph, obs []byte
			pt      int16
		)
		if err := rows.Scan(&ph, &pt, &obs, &c.At, &c.Entry); err != nil {
			return nil, err
		}
		c.PacketHash, c.Observer, c.PayloadType = hexUpper(ph), hexUpper(obs), uint8(pt)
		out = append(out, c)
	}
	return out, rows.Err()
}

// EntryRate is how many distinct packets entered through one first hop.
type EntryRate struct {
	Entry []byte
	// Observer stands for the entry of zero-hop packets.
	Observer string
	Recent   int // since `recent`
	Before   int // between `since` and `recent`
}

// WatchEntryRates counts distinct packets per entry point (the first hop of
// a flood, or the observer for a zero-hop one), recently and before, for the
// payload types given (all when empty).
func (p *Postgres) WatchEntryRates(ctx context.Context, since, recent time.Time, types []int16) ([]EntryRate, error) {
	rows, err := p.pool.Query(ctx, `
SELECT CASE WHEN hop_count > 0 THEN substring(path FROM 1 FOR hash_size) END AS entry,
       CASE WHEN hop_count = 0 THEN observer_key END AS obs,
       count(DISTINCT packet_hash) FILTER (WHERE time >= $2),
       count(DISTINCT packet_hash) FILTER (WHERE time < $2)
FROM observations
WHERE time >= $1 AND packet_hash IS NOT NULL AND payload_type <> 4
  AND (route_type IN (0, 1) OR hop_count = 0)
  AND (COALESCE(cardinality($3::smallint[]), 0) = 0 OR payload_type = ANY($3))
GROUP BY 1, 2
HAVING count(DISTINCT packet_hash) FILTER (WHERE time >= $2) > 0`, since, recent, types)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EntryRate
	for rows.Next() {
		var (
			r   EntryRate
			obs []byte
		)
		if err := rows.Scan(&r.Entry, &obs, &r.Recent, &r.Before); err != nil {
			return nil, err
		}
		r.Observer = hexUpper(obs)
		out = append(out, r)
	}
	return out, rows.Err()
}

// OriginCount is how many distinct packets one sender key put out.
type OriginCount struct {
	Origin  string
	Packets int
}

// WatchOriginCounts counts distinct packets per sender key (adverts and
// anonymous requests name it) since `since`, for one payload type.
func (p *Postgres) WatchOriginCounts(ctx context.Context, since time.Time, payloadType int16) ([]OriginCount, error) {
	rows, err := p.pool.Query(ctx, `
SELECT origin_key, count(DISTINCT packet_hash)
FROM observations
WHERE time >= $1 AND payload_type = $2 AND origin_key IS NOT NULL
GROUP BY 1`, since, payloadType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OriginCount
	for rows.Next() {
		var (
			c OriginCount
			k []byte
		)
		if err := rows.Scan(&k, &c.Packets); err != nil {
			return nil, err
		}
		c.Origin = hexUpper(k)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DestCount is how many distinct packets went to one destination hash.
type DestCount struct {
	Dest    byte
	Packets int
	Senders int // distinct sender hashes or keys
	Entries [][]byte
}

// WatchDestCounts counts distinct packets per destination hash (the first
// cleartext payload byte) since `since`, for the payload types given.
func (p *Postgres) WatchDestCounts(ctx context.Context, since time.Time, types []int16) ([]DestCount, error) {
	rows, err := p.pool.Query(ctx, `
SELECT get_byte(payload_head, 0), count(DISTINCT packet_hash),
       count(DISTINCT COALESCE(origin_key, substring(payload_head FROM 2 FOR 1))),
       array_remove(array_agg(DISTINCT CASE WHEN hop_count > 0 AND route_type IN (0, 1)
         THEN substring(path FROM 1 FOR hash_size) END), NULL)
FROM observations
WHERE time >= $1 AND payload_type = ANY($2) AND length(payload_head) >= 1
GROUP BY 1`, since, types)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DestCount
	for rows.Next() {
		var (
			c    DestCount
			dest int32
		)
		if err := rows.Scan(&dest, &c.Packets, &c.Senders, &c.Entries); err != nil {
			return nil, err
		}
		c.Dest = byte(dest)
		out = append(out, c)
	}
	return out, rows.Err()
}

// LongFlood is a flood heard with a very long path.
type LongFlood struct {
	Entry []byte
	Hops  int
	N     int
}

// WatchLongFloods groups floods heard since `since` with at least minHops
// hops by entry point.
func (p *Postgres) WatchLongFloods(ctx context.Context, since time.Time, minHops int) ([]LongFlood, error) {
	rows, err := p.pool.Query(ctx, `
SELECT substring(path FROM 1 FOR hash_size), max(hop_count), count(DISTINCT packet_hash)
FROM observations
WHERE time >= $1 AND route_type IN (0, 1) AND hop_count >= $2 AND payload_type <> 9
GROUP BY 1`, since, minHops)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LongFlood
	for rows.Next() {
		var (
			f    LongFlood
			hops int16
		)
		if err := rows.Scan(&f.Entry, &hops, &f.N); err != nil {
			return nil, err
		}
		f.Hops = int(hops)
		out = append(out, f)
	}
	return out, rows.Err()
}

// ObserverEcho is how many floods of 3 hops or more an observer reported, and how
// many of those another observer heard too.
type ObserverEcho struct {
	Observer     string
	Floods       int
	Corroborated int
	// LastHops are the hashes of the relays it reported hearing last.
	LastHops [][]byte
}

// WatchObserverEcho checks each observer's floods since `since` against the
// other observers'.
func (p *Postgres) WatchObserverEcho(ctx context.Context, since time.Time) ([]ObserverEcho, error) {
	rows, err := p.pool.Query(ctx, `
WITH f AS (
  SELECT observer_key, packet_hash, substring(path FROM length(path) - hash_size + 1 FOR hash_size) AS last_hop
  FROM observations
  WHERE time >= $1 AND route_type IN (0, 1) AND hop_count >= 3 AND packet_hash IS NOT NULL AND observer_key IS NOT NULL
), c AS (
  SELECT packet_hash, count(DISTINCT observer_key) AS n FROM f GROUP BY 1
)
SELECT f.observer_key, count(*), count(*) FILTER (WHERE c.n > 1),
       (array_agg(DISTINCT f.last_hop))[1:20]
FROM f JOIN c USING (packet_hash)
GROUP BY 1`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ObserverEcho
	for rows.Next() {
		var (
			e   ObserverEcho
			obs []byte
		)
		if err := rows.Scan(&obs, &e.Floods, &e.Corroborated, &e.LastHops); err != nil {
			return nil, err
		}
		e.Observer = hexUpper(obs)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AdvertRow is one row of the advert history.
type AdvertRow struct {
	At          time.Time
	Key         string
	Timestamp   int64
	Name        string
	Latitude    *float64
	Longitude   *float64
	Older       bool
	SignatureOK bool
	Observer    string
	PacketHash  string
	// Replay: an advert first received over an hour before, sent again.
	Replay bool
}

// WatchAdverts returns the advert history since `since`, oldest first, with
// each row's replay flag.
func (p *Postgres) WatchAdverts(ctx context.Context, since time.Time) ([]AdvertRow, error) {
	rows, err := p.pool.Query(ctx, `
SELECT a.time, a.key, a.advert_ts, COALESCE(a.name, ''), a.latitude, a.longitude, a.older, a.signature_ok,
       a.observer_key, a.packet_hash,
       a.replay
FROM adverts a
WHERE a.time >= $1
ORDER BY a.time
LIMIT 50000`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdvertRow
	for rows.Next() {
		var (
			a          AdvertRow
			k, obs, ph []byte
		)
		if err := rows.Scan(&a.At, &k, &a.Timestamp, &a.Name, &a.Latitude, &a.Longitude, &a.Older,
			&a.SignatureOK, &obs, &ph, &a.Replay); err != nil {
			return nil, err
		}
		a.Key, a.Observer, a.PacketHash = hexUpper(k), hexUpper(obs), hexUpper(ph)
		out = append(out, a)
	}
	return out, rows.Err()
}

// AdvertCopy is one reception of an advert that was heard again later.
type AdvertCopy struct {
	PacketHash string
	Origin     string
	Observer   string
	At         time.Time
	Flood      bool
	HashSize   int
	Path       []byte
}

// WatchReheardAdverts returns every reception of the adverts flagged as
// replays since `since`, by packet, oldest first. It reads a day further
// back, where the first copies are (ingest remembers adverts for a day).
func (p *Postgres) WatchReheardAdverts(ctx context.Context, since time.Time) ([]AdvertCopy, error) {
	rows, err := p.pool.Query(ctx, `
SELECT packet_hash, origin_key, observer_key, time, route_type IN (0, 1), hash_size, path
FROM observations
WHERE time >= $1::timestamptz - INTERVAL '24 hours' AND payload_type = 4 AND packet_hash IN (
  SELECT packet_hash FROM adverts
  WHERE time >= $1 AND replay AND signature_ok AND packet_hash IS NOT NULL)
ORDER BY packet_hash, time
LIMIT 50000`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdvertCopy
	for rows.Next() {
		var (
			c               AdvertCopy
			ph, origin, obs []byte
			size            int16
		)
		if err := rows.Scan(&ph, &origin, &obs, &c.At, &c.Flood, &size, &c.Path); err != nil {
			return nil, err
		}
		c.PacketHash, c.Origin, c.Observer, c.HashSize = hexUpper(ph), hexUpper(origin), hexUpper(obs), int(size)
		out = append(out, c)
	}
	return out, rows.Err()
}

// FloodCopy is one reception of a flooded packet.
type FloodCopy struct {
	PacketHash  string
	PayloadType uint8
	// Channel is the channel hash of a group packet, -1 for the others.
	Channel  int
	Origin   string
	Observer string
	At       time.Time
	HashSize int
	Path     []byte
}

// channelSQL is the channel hash of a group text or data packet, else -1.
const channelSQL = `CASE WHEN payload_type IN (5, 6) AND length(payload_head) >= 1 THEN get_byte(payload_head, 0) ELSE -1 END`

// WatchFloods returns every reception of flooded packets in [since, until), by
// packet, oldest first, for the payload types given (all when empty).
func (p *Postgres) WatchFloods(ctx context.Context, since, until time.Time, types []int16) ([]FloodCopy, error) {
	rows, err := p.pool.Query(ctx, `
SELECT packet_hash, payload_type, `+channelSQL+`, origin_key, observer_key, time, hash_size, path
FROM observations
WHERE time >= $1 AND time < $2 AND route_type IN (0, 1)
  AND packet_hash IS NOT NULL AND observer_key IS NOT NULL
  AND (COALESCE(cardinality($3::smallint[]), 0) = 0 OR payload_type = ANY($3))
ORDER BY packet_hash, time
LIMIT 200000`, since, until, types)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FloodCopy
	for rows.Next() {
		var (
			c               FloodCopy
			ph, origin, obs []byte
			pt, size        int16
			channel         int32
		)
		if err := rows.Scan(&ph, &pt, &channel, &origin, &obs, &c.At, &size, &c.Path); err != nil {
			return nil, err
		}
		c.PacketHash, c.Origin, c.Observer = hexUpper(ph), hexUpper(origin), hexUpper(obs)
		c.PayloadType, c.Channel, c.HashSize = uint8(pt), int(channel), int(size)
		out = append(out, c)
	}
	return out, rows.Err()
}

// FloodRate is how many distinct packets of one type and channel (-1 outside
// group packets) were flooded in one time slot, counted from `since`.
type FloodRate struct {
	Slot        int
	PayloadType uint8
	Channel     int
	Packets     int
}

// WatchFloodRates counts flooded packets per slot in [since, until).
func (p *Postgres) WatchFloodRates(ctx context.Context, since, until time.Time, slot time.Duration) ([]FloodRate, error) {
	rows, err := p.pool.Query(ctx, `
SELECT floor(extract(epoch FROM time - $1::timestamptz) / $3::float8)::int, payload_type, `+channelSQL+`,
       count(DISTINCT packet_hash)
FROM observations
WHERE time >= $1 AND time < $2 AND route_type IN (0, 1) AND packet_hash IS NOT NULL
GROUP BY 1, 2, 3`, since, until, slot.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FloodRate
	for rows.Next() {
		var (
			r             FloodRate
			slot, channel int32
			pt            int16
		)
		if err := rows.Scan(&slot, &pt, &channel, &r.Packets); err != nil {
			return nil, err
		}
		r.Slot, r.PayloadType, r.Channel = int(slot), uint8(pt), int(channel)
		out = append(out, r)
	}
	return out, rows.Err()
}
