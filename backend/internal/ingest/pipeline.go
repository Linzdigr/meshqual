package ingest

import (
	"context"
	"encoding/hex"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/hub"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/source"
)

// Sink is the subset of store.Store the pipeline writes through. Declaring it
// here keeps ingest independent of the storage package.
type Sink interface {
	WriteSamples(ctx context.Context, samples []Sample) error
	UpsertNodes(ctx context.Context, nodes []NodeUpsert) error
	// MarkRelayed records the latest time each node was seen relaying.
	MarkRelayed(ctx context.Context, at map[string]time.Time) error
	// WriteReceptions archives every reception, for /api/packets/{hash}.
	WriteReceptions(ctx context.Context, rows []Reception) error
	// WriteAdverts appends to the advert history.
	WriteAdverts(ctx context.Context, adverts []AdvertEvent) error
}

// Reception is one observer's copy of a packet, archived as received.
type Reception struct {
	At          time.Time
	SourceID    string
	ObserverKey string
	Region      string
	RouteType   uint8
	PayloadType uint8
	HopCount    int
	HashSize    int
	// Path is the raw path: hop hashes, or per-hop SNR for a TRACE.
	Path       []byte
	SNR        *float64
	RSSI       *int
	WireHash   string
	PacketHash string
	// OriginKey is the sender when the packet names it in full: an advert,
	// or an anonymous request (its sender's key travels in clear).
	OriginKey string
	// PayloadHead is the payload's cleartext header (payloadHead).
	PayloadHead []byte
	// TransportCode is a scoped flood's first transport code (its region).
	TransportCode *int
	FrameLen      int
}

// payloadHead is the cleartext start of a payload: destination and source
// hashes of a request, response, private message or path return; the channel
// hash of a group message; the destination of an anonymous request. Nothing
// encrypted.
func payloadHead(p *meshcore.Packet) []byte {
	n := 0
	switch p.PayloadType() {
	case meshcore.PayloadReq, meshcore.PayloadResponse, meshcore.PayloadTxtMsg, meshcore.PayloadPath:
		n = 2
	case meshcore.PayloadGrpTxt, meshcore.PayloadGrpData, meshcore.PayloadAnonReq:
		n = 1
	}
	if n == 0 || len(p.Payload) < n {
		return nil
	}
	return append([]byte(nil), p.Payload[:n]...)
}

// receptionOf archives a decoded observation.
func receptionOf(obs source.Observation, d *Decoded) Reception {
	r := Reception{
		At: obs.ReceivedAt, SourceID: obs.SourceID, ObserverKey: strings.ToUpper(obs.ObserverKey),
		Region: obs.Region, RouteType: d.Packet.RouteType(), PayloadType: d.Packet.PayloadType(),
		HopCount: d.Packet.HopCount(), HashSize: d.Packet.HashSize(), Path: d.Packet.Path,
		SNR: obs.SNR, RSSI: obs.RSSI, WireHash: d.WireHash, PacketHash: d.PacketHash,
		FrameLen: len(obs.Raw),
	}
	switch {
	case d.Advert != nil:
		r.OriginKey = d.Advert.PublicKeyHex()
	case d.AdvertEvent != nil: // forged: the key it claims
		r.OriginKey = d.AdvertEvent.Key
	case d.Packet.PayloadType() == meshcore.PayloadAnonReq && len(d.Packet.Payload) >= 1+meshcore.PubKeySize:
		r.OriginKey = strings.ToUpper(hex.EncodeToString(d.Packet.Payload[1 : 1+meshcore.PubKeySize]))
	}
	r.PayloadHead = payloadHead(d.Packet)
	if d.Packet.HasTransportCodes() {
		c := int(d.Packet.TransportCodes[0])
		r.TransportCode = &c
	}
	return r
}

// relaysOf is which ends of a sample were path hops, so relayed the packet
// (see Decode): both ends of a topology or trace sample, the non-observer end
// of a measured one past zero hops. At zero hops that end is the originator.
func relaysOf(s Sample) []string {
	// A companion's own report: a trace's hops relayed it, except the
	// companion at either end; a discovery proves no relaying at all.
	if s.SourceID == SourceCompanion {
		if s.PayloadType != meshcore.PayloadTrace {
			return nil
		}
		var out []string
		for _, k := range []string{s.AKey, s.BKey} {
			if k != s.ObserverKey {
				out = append(out, k)
			}
		}
		return out
	}
	switch {
	case s.Kind != KindMeasured:
		return []string{s.AKey, s.BKey}
	case s.HopCount == 0:
		return nil
	case s.AKey == s.ObserverKey:
		return []string{s.BKey}
	case s.BKey == s.ObserverKey:
		return []string{s.AKey}
	}
	return nil
}

// NodeUpsert is a node fact learned from an advert.
type NodeUpsert struct {
	Key             string
	Name            string
	NodeType        uint8
	Latitude        *float64
	Longitude       *float64
	AdvertTimestamp *int64
	PathHashSize    uint8
	RegionScope     RegionScope
	RegionName      string
	// ClockOffset and ClockAt: see Node; ClockAt zero when this advert was
	// not the first reception of its kind.
	ClockOffset time.Duration
	ClockAt     time.Time
}

// PipelineOptions configures the pipeline.
type PipelineOptions struct {
	FlushInterval time.Duration
	FlushSize     int
	PushInterval  time.Duration
	EvictInterval time.Duration
}

// Pipeline wires sources through decoding into the aggregator, the sink and the
// event hub.
type Pipeline struct {
	Resolver   *Resolver
	Aggregator *Aggregator
	// Presence: observers' status messages and last packets.
	Presence *Presence

	sink Sink
	hub  *hub.Hub
	log  *slog.Logger
	opt  PipelineOptions

	decoded   atomic.Uint64
	decodeErr atomic.Uint64
	dupes     atomic.Uint64
	forged    atomic.Uint64
	written   atomic.Uint64
	writeErr  atomic.Uint64

	mu        sync.Mutex
	sampleBuf []Sample
	recBuf    []Reception
	advBuf    []AdvertEvent
	nodeBuf   map[string]NodeUpsert

	traces *TraceDedup
	obs    *ObsDedup
	direct *DirectTracker
}

// NewPipeline builds a pipeline.
func NewPipeline(r *Resolver, a *Aggregator, sink Sink, h *hub.Hub, opt PipelineOptions, log *slog.Logger) *Pipeline {
	if opt.FlushInterval <= 0 {
		opt.FlushInterval = 2 * time.Second
	}
	if opt.FlushSize <= 0 {
		opt.FlushSize = 500
	}
	if opt.PushInterval <= 0 {
		opt.PushInterval = 2 * time.Second
	}
	if opt.EvictInterval <= 0 {
		opt.EvictInterval = time.Minute
	}
	return &Pipeline{
		Resolver: r, Aggregator: a, Presence: NewPresence(), sink: sink, hub: h, opt: opt, log: log,
		nodeBuf: make(map[string]NodeUpsert),
		traces:  NewTraceDedup(15 * time.Minute),
		obs:     NewObsDedup(time.Minute),
		direct:  NewDirectTracker(2 * time.Minute),
	}
}

// AddCompanionSamples records measurements a companion radio returned to the
// browser that drives it: the full result of a trace, or a discovery. Hops an
// observer already reported for the same trace (tag) are skipped, as are
// later observer reports of these. Returns how many were kept.
func (p *Pipeline) AddCompanionSamples(tag uint32, samples []Sample) int {
	kept := samples[:0:0]
	for _, s := range samples {
		if p.traces.First(tag, sampleFrom(s), sampleTo(s), time.Now()) {
			kept = append(kept, s)
		}
	}
	if len(kept) == 0 {
		return 0
	}
	for _, s := range kept {
		p.Resolver.Touch(s.AKey, s.At)
		p.Resolver.Touch(s.BKey, s.At)
		for _, k := range relaysOf(s) {
			p.Resolver.MarkRelay(k, s.At)
		}
	}
	p.Aggregator.Add(&Decoded{Samples: kept})
	p.mu.Lock()
	p.sampleBuf = append(p.sampleBuf, kept...)
	p.mu.Unlock()
	return len(kept)
}

// Stats reports pipeline counters for /api/health.
type Stats struct {
	Decoded      uint64 `json:"decoded"`
	DecodeErrors uint64 `json:"decodeErrors"`
	// Duplicates are observations delivered twice (two brokers bridged), dropped.
	Duplicates uint64 `json:"duplicates"`
	// ForgedAdverts are adverts whose signature failed, ignored.
	ForgedAdverts uint64 `json:"forgedAdverts"`
	Written       uint64 `json:"written"`
	WriteErrors   uint64 `json:"writeErrors"`
}

// Stats returns the counters.
func (p *Pipeline) Stats() Stats {
	return Stats{
		Decoded: p.decoded.Load(), DecodeErrors: p.decodeErr.Load(), Duplicates: p.dupes.Load(), ForgedAdverts: p.forged.Load(),
		Written: p.written.Load(), WriteErrors: p.writeErr.Load(),
	}
}

// Run consumes observations until in is closed or ctx is cancelled. It owns the
// flush, push and eviction timers.
func (p *Pipeline) Run(ctx context.Context, in <-chan source.Observation) {
	flush := time.NewTicker(p.opt.FlushInterval)
	push := time.NewTicker(p.opt.PushInterval)
	evict := time.NewTicker(p.opt.EvictInterval)
	defer flush.Stop()
	defer push.Stop()
	defer evict.Stop()

	for {
		select {
		case <-ctx.Done():
			p.flush(context.WithoutCancel(ctx))
			return

		case obs, ok := <-in:
			if !ok {
				p.flush(context.WithoutCancel(ctx))
				return
			}
			p.handle(obs)

		case <-flush.C:
			p.flush(ctx)

		case <-push.C:
			p.push()

		case <-evict.C:
			if n := p.Aggregator.Evict(time.Now().UTC()); n > 0 {
				p.log.Debug("evicted stale links", "count", n)
			}
		}
	}
}

func (p *Pipeline) handle(obs source.Observation) {
	if !p.obs.First(obs, time.Now()) {
		p.dupes.Add(1)
		return
	}
	if obs.Status != nil {
		if !obs.Status.Retained {
			p.Presence.Status(obs.ObserverKey, obs.Status.Online, obs.ReceivedAt, obs.Status.PacketsReceived)
		}
		return
	}
	d, err := Decode(obs, p.Resolver)
	if err != nil {
		p.decodeErr.Add(1)
		return
	}
	p.Presence.Packet(obs.ObserverKey, obs.ReceivedAt)
	if d.Forged {
		p.forged.Add(1)
	}
	p.decoded.Add(1)
	// An observer hears a trace at each retransmission, each carrying the
	// SNR of every hop before: keep each hop once per trace.
	if d.Trace != nil {
		kept := d.Samples[:0]
		for _, s := range d.Samples {
			if p.traces.First(d.Trace.Tag, sampleFrom(s), sampleTo(s), s.At) {
				kept = append(kept, s)
			}
		}
		d.Samples = kept
	}
	// A direct copy: its measured sample, and those of copies heard before
	// it, once the copy before names the transmitter (DirectTracker).
	if isDirect(d.Packet) && !d.Packet.IsTrace() && d.Advert == nil {
		var ready []DirectRx
		var hops [][]byte
		if d.Direct != nil {
			ready, hops = p.direct.Observe(*d.Direct, time.Now())
		} else {
			ready, hops = p.direct.Stage(d.PacketHash, d.Packet.Path, d.Packet.HashSize(), time.Now())
		}
		for i, rx := range ready {
			if s, ok := DirectSample(p.Resolver, rx, hops[i]); ok {
				// The transmitter relayed it; the other end is the observer.
				for _, k := range relaysOf(s) {
					p.Resolver.MarkRelay(k, s.At)
				}
				d.Samples = append(d.Samples, s)
			}
		}
	}
	p.Aggregator.Add(d)

	p.mu.Lock()
	p.sampleBuf = append(p.sampleBuf, d.Samples...)
	p.recBuf = append(p.recBuf, receptionOf(obs, d))
	if d.AdvertEvent != nil {
		p.advBuf = append(p.advBuf, *d.AdvertEvent)
	}
	if d.Advert != nil {
		ts := int64(d.Advert.Timestamp)
		k := d.Advert.PublicKeyHex()
		up := NodeUpsert{
			Key: k, Name: d.Advert.Name, NodeType: d.Advert.NodeType,
			Latitude: d.Advert.Latitude, Longitude: d.Advert.Longitude, AdvertTimestamp: &ts,
			PathHashSize: AdvertHashSize(d.Packet),
			RegionScope:  AdvertScope(d.Packet),
			RegionName:   p.Resolver.Regions.Match(d.Packet),
		}
		if prev, ok := p.nodeBuf[k]; ok && !prev.ClockAt.IsZero() {
			up.ClockOffset, up.ClockAt = prev.ClockOffset, prev.ClockAt
		}
		if d.Clock != nil {
			up.ClockOffset, up.ClockAt = d.Clock.Offset, d.Clock.At
		}
		p.nodeBuf[k] = up
	}
	full := len(p.sampleBuf) >= p.opt.FlushSize || len(p.recBuf) >= p.opt.FlushSize
	p.mu.Unlock()

	// Per-frame events go only to clients watching this exact link, so an idle
	// map never pays for a busy one.
	if p.hub != nil {
		for _, s := range d.Samples {
			id := s.ID()
			frames := p.Aggregator.Frames(id, 1)
			if len(frames) == 0 {
				continue
			}
			if e, err := hub.NewEvent("frame", map[string]any{
				"linkId": id.String(), "frame": frames[0],
			}); err == nil {
				p.hub.BroadcastTo(id.String(), e)
			}
		}
	}

	if full {
		go p.flush(context.Background())
	}
}

// flush writes the buffered samples and node facts.
func (p *Pipeline) flush(ctx context.Context) {
	p.mu.Lock()
	samples := p.sampleBuf
	p.sampleBuf = nil
	recs := p.recBuf
	p.recBuf = nil
	advs := p.advBuf
	p.advBuf = nil
	nodes := make([]NodeUpsert, 0, len(p.nodeBuf))
	for _, n := range p.nodeBuf {
		nodes = append(nodes, n)
	}
	p.nodeBuf = make(map[string]NodeUpsert)
	p.mu.Unlock()

	if len(samples) == 0 && len(nodes) == 0 && len(recs) == 0 && len(advs) == 0 {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	relayed := map[string]time.Time{}
	for _, s := range samples {
		for _, k := range relaysOf(s) {
			if s.At.After(relayed[k]) {
				relayed[k] = s.At
			}
		}
	}

	if len(nodes) > 0 {
		if err := p.sink.UpsertNodes(writeCtx, nodes); err != nil {
			p.writeErr.Add(1)
			p.log.Warn("node upsert failed", "count", len(nodes), "err", err)
		}
	}
	if len(relayed) > 0 {
		if err := p.sink.MarkRelayed(writeCtx, relayed); err != nil {
			p.writeErr.Add(1)
			p.log.Warn("relay mark failed", "count", len(relayed), "err", err)
		}
	}
	if len(advs) > 0 {
		if err := p.sink.WriteAdverts(writeCtx, advs); err != nil {
			p.writeErr.Add(1)
			p.log.Warn("advert history write failed", "count", len(advs), "err", err)
		}
	}
	if len(recs) > 0 {
		if err := p.sink.WriteReceptions(writeCtx, recs); err != nil {
			p.writeErr.Add(1)
			p.log.Warn("reception write failed", "count", len(recs), "err", err)
		}
	}
	if len(samples) > 0 {
		if err := p.sink.WriteSamples(writeCtx, samples); err != nil {
			p.writeErr.Add(1)
			p.log.Warn("sample write failed", "count", len(samples), "err", err)
			return
		}
		p.written.Add(uint64(len(samples)))
	}
}

// push tells clients which links changed, so the map patches those features
// instead of refetching the whole bbox.
func (p *Pipeline) push() {
	if p.hub == nil {
		return
	}
	dirty := p.Aggregator.TakeDirty()
	if len(dirty) == 0 {
		return
	}
	ids := make([]string, len(dirty))
	for i, id := range dirty {
		ids[i] = id.String()
	}
	if e, err := hub.NewEvent("links:changed", map[string]any{
		"at": time.Now().UTC(), "links": ids,
	}); err == nil {
		p.hub.Broadcast(e)
	}
}

// WarmFromSamples replays persisted samples into the aggregator at startup so a
// restart does not blank the map for a full window. It returns how many samples
// were dropped as implausible.
func (p *Pipeline) WarmFromSamples(samples []Sample) (dropped int) {
	// Oldest first, so the frame rings end up in the right order.
	for i := len(samples) - 1; i >= 0; i-- {
		// Stored samples predate any change to MaxHopKm, so check them again.
		if !p.Resolver.Plausible(samples[i].AKey, samples[i].BKey) {
			dropped++
			continue
		}
		// Both ends and the observer were heard when the sample was taken; the
		// ends that were path hops relayed.
		s := samples[i]
		p.Resolver.Touch(s.AKey, s.At)
		p.Resolver.Touch(s.BKey, s.At)
		for _, k := range relaysOf(s) {
			p.Resolver.MarkRelay(k, s.At)
		}
		p.Resolver.MarkObserver(s.ObserverKey, s.At)
		p.Aggregator.Add(&Decoded{Samples: []Sample{samples[i]}})
	}
	p.Aggregator.TakeDirty() // a warm-up is not a change to push
	return dropped
}
