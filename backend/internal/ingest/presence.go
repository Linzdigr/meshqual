package ingest

import (
	"strings"
	"sync"
	"time"
)

// ObserverState is what relayd knows of one observer's connection.
type ObserverState struct {
	Key string
	// LastStatus: its last status message; Online what it said.
	LastStatus time.Time
	Online     bool
	// LastPacket: the last packet it published.
	LastPacket time.Time

	// Its radio's reception counter, from status messages that carry one:
	// the latest value, when it last moved, and where counting began (for
	// its usual rate). Zero times until a status brings one.
	Rx          int64
	RxChangedAt time.Time
	RxStart     int64
	RxSince     time.Time
}

// Presence tracks observers' status messages and packets, so a zone gone
// silent can be told from an observer gone offline.
type Presence struct {
	mu sync.Mutex
	m  map[string]*ObserverState
}

// NewPresence returns an empty tracker.
func NewPresence() *Presence { return &Presence{m: map[string]*ObserverState{}} }

func (p *Presence) get(key string) *ObserverState {
	key = strings.ToUpper(key)
	st := p.m[key]
	if st == nil {
		st = &ObserverState{Key: key}
		p.m[key] = st
	}
	return st
}

// Status records a live status message (not the broker's retained copy),
// with the radio's reception counter when it has one.
func (p *Presence) Status(key string, online bool, at time.Time, rx *int64) {
	if key == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.get(key)
	if !at.After(st.LastStatus) {
		return
	}
	st.LastStatus, st.Online = at, online
	if rx == nil {
		return
	}
	switch {
	case st.RxSince.IsZero() || *rx < st.Rx: // first reading, or a reboot
		st.Rx, st.RxStart, st.RxSince, st.RxChangedAt = *rx, *rx, at, at
	case *rx > st.Rx:
		st.Rx, st.RxChangedAt = *rx, at
	}
}

// RxPerHour is the radio's usual reception rate, from the first counter
// reading to its last move; 0 with under 30 min of history.
func (st ObserverState) RxPerHour() float64 {
	span := st.RxChangedAt.Sub(st.RxSince)
	if span < 30*time.Minute {
		return 0
	}
	return float64(st.Rx-st.RxStart) / span.Hours()
}

// Packet records a packet the observer published.
func (p *Presence) Packet(key string, at time.Time) {
	if key == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.get(key); at.After(st.LastPacket) {
		st.LastPacket = at
	}
}

// Snapshot copies every observer's state.
func (p *Presence) Snapshot() []ObserverState {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ObserverState, 0, len(p.m))
	for _, st := range p.m {
		out = append(out, *st)
	}
	return out
}
