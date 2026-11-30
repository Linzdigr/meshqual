package ingest

import (
	"bytes"
	"sync"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/meshcore"
)

func isDirect(p *meshcore.Packet) bool {
	rt := p.RouteType()
	return rt == meshcore.RouteDirect || rt == meshcore.RouteTransportDirect
}

// DirectRx is a direct-routed reception with a signal value whose transmitter
// is still to be found. Sample is the measured sample, AKey holding the
// observer until the transmitter is known.
type DirectRx struct {
	PacketHash string
	// Path is the route still ahead when the observer heard it.
	Path     []byte
	HashSize int
	Sample   Sample
}

type directStage struct {
	path     []byte
	hashSize int
	at       time.Time
}

type directWait struct {
	rx DirectRx
	at time.Time
}

// DirectTracker finds who transmitted a direct-routed packet.
//
// Each relay on a direct route strips its own hash off the path before
// sending the packet on, so a copy heard with remaining route P was sent by
// the first hop of the copy before it: the same packet (same packet hash)
// with route [x] + P. Any observer that heard that earlier copy names x. The
// stages of each packet are kept for ttl; a reception heard before the stage
// that names its transmitter (MQTT can reorder a second or two) waits as long.
// Without one, the reception gets no measured sample: no value beats a value
// pinned on the wrong link.
type DirectTracker struct {
	mu      sync.Mutex
	ttl     time.Duration
	stages  map[string][]directStage
	waiting map[string][]directWait
	last    time.Time
}

// NewDirectTracker keeps stages and waiting receptions for ttl.
func NewDirectTracker(ttl time.Duration) *DirectTracker {
	return &DirectTracker{ttl: ttl, stages: map[string][]directStage{}, waiting: map[string][]directWait{}}
}

// follows reports whether prev is the stage just before cur: one hop longer,
// with cur as its tail.
func follows(prev, cur []byte, hs int) bool {
	return len(prev) == len(cur)+hs && bytes.Equal(prev[hs:], cur)
}

// Observe records rx's stage and returns the receptions whose transmitter is
// now known, with the transmitter's path hash: rx itself when an earlier
// stage is on record, and receptions that waited for this stage.
func (t *DirectTracker) Observe(rx DirectRx, now time.Time) (ready []DirectRx, hops [][]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expire(now)
	hs := rx.HashSize
	stage := directStage{path: rx.Path, hashSize: hs, at: now}

	found := false
	for _, s := range t.stages[rx.PacketHash] {
		if s.hashSize == hs && follows(s.path, rx.Path, hs) {
			ready, hops = append(ready, rx), append(hops, s.path[:hs])
			found = true
			break
		}
	}
	// This stage names the transmitter of the ones after it.
	if len(rx.Path) >= hs {
		kept := t.waiting[rx.PacketHash][:0]
		for _, w := range t.waiting[rx.PacketHash] {
			if w.rx.HashSize == hs && follows(rx.Path, w.rx.Path, hs) {
				ready, hops = append(ready, w.rx), append(hops, rx.Path[:hs])
				continue
			}
			kept = append(kept, w)
		}
		t.waiting[rx.PacketHash] = kept
	}
	t.stages[rx.PacketHash] = append(t.stages[rx.PacketHash], stage)
	if !found {
		t.waiting[rx.PacketHash] = append(t.waiting[rx.PacketHash], directWait{rx: rx, at: now})
	}
	return ready, hops
}

// Stage records a direct copy heard without a signal value: it still names
// the transmitter of the copy after it.
func (t *DirectTracker) Stage(packetHash string, path []byte, hs int, now time.Time) (ready []DirectRx, hops [][]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expire(now)
	kept := t.waiting[packetHash][:0]
	for _, w := range t.waiting[packetHash] {
		if len(path) >= hs && w.rx.HashSize == hs && follows(path, w.rx.Path, hs) {
			ready, hops = append(ready, w.rx), append(hops, path[:hs])
			continue
		}
		kept = append(kept, w)
	}
	t.waiting[packetHash] = kept
	t.stages[packetHash] = append(t.stages[packetHash], directStage{path: path, hashSize: hs, at: now})
	return ready, hops
}

// expire drops what is older than ttl, at most once a second. Caller holds mu.
func (t *DirectTracker) expire(now time.Time) {
	if now.Sub(t.last) < time.Second {
		return
	}
	t.last = now
	cut := now.Add(-t.ttl)
	for h, ss := range t.stages {
		if len(ss) == 0 || ss[len(ss)-1].at.Before(cut) {
			delete(t.stages, h)
		}
	}
	for h, ws := range t.waiting {
		kept := ws[:0]
		for _, w := range ws {
			if !w.at.Before(cut) {
				kept = append(kept, w)
			}
		}
		if len(kept) == 0 {
			delete(t.waiting, h)
		} else {
			t.waiting[h] = kept
		}
	}
}

// DirectSample is rx's measured sample once its transmitter's path hash is
// known: transmitter -> observer, when the hash names one plausible node.
func DirectSample(r *Resolver, rx DirectRx, hop []byte) (Sample, bool) {
	res := r.Resolve(meshcore.NewHash(hop))
	observer := rx.Sample.AKey
	if !res.Resolved() || res.Key == observer || !r.Plausible(res.Key, observer) {
		return Sample{}, false
	}
	s := rx.Sample
	s.AKey, s.BKey, s.Forward = order(res.Key, observer)
	return s, true
}
