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

// Status records a status message.
func (p *Presence) Status(key string, online bool, at time.Time) {
	if key == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.get(key)
	if at.After(st.LastStatus) {
		st.LastStatus, st.Online = at, online
	}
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
