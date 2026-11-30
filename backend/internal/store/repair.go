package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
)

// RepairDirectName marks the direct-route repair done (maintenance table).
const RepairDirectName = "direct-route-snr-v1"

// RepairDirect re-attributes the measured samples of direct-routed copies,
// once.
//
// Until ingest.DirectTracker, a direct copy's SNR went to the last hash of its
// path, which is the relay before the destination (the path is the route
// still ahead), not the transmitter. The archived receptions (observations,
// with the packet hash and path) name the true transmitter whenever some
// observer heard the copy before: same packet, one hop longer, the heard
// path as its tail; its first hop sent the copy. Those samples move to the
// right pair. The others are left as they are: nothing better to put there.
//
// Returns how many samples moved and how many direct samples had no earlier
// copy on record or no single plausible node behind it.
func (p *Postgres) RepairDirect(ctx context.Context, r *ingest.Resolver) (moved, kept int, err error) {
	var done bool
	if err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM maintenance WHERE name = $1)`,
		RepairDirectName).Scan(&done); err != nil {
		return 0, 0, err
	}
	if done {
		return 0, 0, nil
	}

	// Only since the reception archive has packet hashes (008): before it, no
	// copy can be matched to another.
	var since *time.Time
	if err := p.pool.QueryRow(ctx, `SELECT min(time) FROM observations WHERE packet_hash IS NOT NULL`).
		Scan(&since); err != nil {
		return 0, 0, err
	}
	if since != nil {
		moved, kept, err = p.repairDirect(ctx, r, *since)
		if err != nil {
			return moved, kept, err
		}
		// The hourly rollup keeps what it had computed for the old pairs.
		if _, err := p.pool.Exec(ctx, `CALL refresh_continuous_aggregate('link_stats_1h', $1::timestamptz, now())`,
			since.Add(-time.Hour)); err != nil {
			p.log.Warn("link_stats_1h refresh after repair failed", "err", err)
		}
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO maintenance (name) VALUES ($1) ON CONFLICT DO NOTHING`, RepairDirectName)
	return moved, kept, err
}

func (p *Postgres) repairDirect(ctx context.Context, r *ingest.Resolver, since time.Time) (moved, kept int, err error) {
	var total int
	if err := p.pool.QueryRow(ctx, `
SELECT count(*) FROM link_samples
WHERE kind = 1 AND route_type IN (2, 3) AND payload_type NOT IN (4, 9) AND time >= $1`, since).Scan(&total); err != nil {
		return 0, 0, err
	}
	// Each direct measured sample, its reception, and the hop that sent it:
	// the first hop of an earlier copy of the same packet (2 min around).
	rows, err := p.pool.Query(ctx, `
SELECT s.time, s.a_key, s.b_key, s.observer_key, s.wire_hash, substring(e.path FROM 1 FOR o.hash_size)
FROM link_samples s
JOIN observations o
  ON o.time = s.time AND o.observer_key = s.observer_key AND o.wire_hash = s.wire_hash
JOIN LATERAL (
  SELECT o2.path FROM observations o2
  WHERE o2.packet_hash = o.packet_hash
    AND o2.time BETWEEN o.time - INTERVAL '2 minutes' AND o.time + INTERVAL '2 minutes'
    AND o2.route_type IN (2, 3) AND o2.hash_size = o.hash_size
    AND length(o2.path) = length(COALESCE(o.path, ''::bytea)) + o.hash_size
    AND substring(o2.path FROM o.hash_size + 1) = COALESCE(o.path, ''::bytea)
  LIMIT 1
) e ON true
WHERE s.kind = 1 AND s.route_type IN (2, 3) AND s.payload_type NOT IN (4, 9)
  AND s.time >= $1 AND o.packet_hash IS NOT NULL`, since)
	if err != nil {
		return 0, 0, err
	}
	type fix struct {
		at                  time.Time
		oldA, oldB, obs, wh []byte
		newA, newB          string
		forward             bool
	}
	var fixes []fix
	for rows.Next() {
		var f fix
		var hop []byte
		if err := rows.Scan(&f.at, &f.oldA, &f.oldB, &f.obs, &f.wh, &hop); err != nil {
			rows.Close()
			return 0, 0, err
		}
		res := r.Resolve(meshcore.NewHash(hop))
		observer := hexUpper(f.obs)
		if !res.Resolved() || res.Key == observer || !r.Plausible(res.Key, observer) {
			continue
		}
		id, fwd := ingest.NewLinkID(res.Key, observer)
		if id.A == hexUpper(f.oldA) && id.B == hexUpper(f.oldB) {
			continue // already the right pair
		}
		f.newA, f.newB, f.forward = id.A, id.B, fwd
		fixes = append(fixes, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	for start := 0; start < len(fixes); start += 1000 {
		batch := &pgx.Batch{}
		for _, f := range fixes[start:min(start+1000, len(fixes))] {
			batch.Queue(`
UPDATE link_samples SET a_key = $1, b_key = $2, forward = $3
WHERE time = $4 AND observer_key = $5 AND wire_hash = $6 AND kind = 1 AND a_key = $7 AND b_key = $8`,
				key(f.newA), key(f.newB), f.forward, f.at, f.obs, f.wh, f.oldA, f.oldB)
		}
		if err := p.pool.SendBatch(ctx, batch).Close(); err != nil {
			return moved, 0, fmt.Errorf("store: direct repair: %w", err)
		}
		moved += min(1000, len(fixes)-start)
	}
	return moved, total - moved, nil
}
