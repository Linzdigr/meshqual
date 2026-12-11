package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/source"
)

// ClockReading is how far a node's clock was from ours, and when.
type ClockReading struct {
	Offset time.Duration
	At     time.Time
}

// Decoded is everything one observation yields.
type Decoded struct {
	Packet *meshcore.Packet
	Advert *meshcore.Advert
	// Clock is set when this advert was the first of its kind to reach us:
	// how far the sender's clock is from ours.
	Clock   *ClockReading
	Trace   *meshcore.Trace
	Samples []Sample
	// Direct is set for a direct-routed reception carrying a signal value:
	// its transmitter is not in the packet (see DirectTracker), so the
	// measured sample waits for the pipeline to find it.
	Direct *DirectRx

	// AdvertEvent is set for an advert worth keeping in the advert history:
	// the first copy of each new advert of a node, or any forged one.
	AdvertEvent *AdvertEvent

	// Attribution counters, so the API can state how much of the traffic could
	// not be pinned to a pair of known nodes instead of quietly dropping it.
	HopsTotal      int
	HopsUnresolved int
	HopsAmbiguous  int
	// LinksImplausible counts hop pairs dropped because their ends are too far
	// apart to be one radio hop (see Resolver.Plausible).
	LinksImplausible int
	WireHash         string
	// Forged: an advert whose signature fails, ignored but for AdvertEvent.
	Forged bool
	// PacketHash is the firmware's packet hash (meshcore.Packet.PacketHash),
	// uppercase hex: the same on every copy of the packet.
	PacketHash string
}

// VerifyAdvertSignatures: adverts whose Ed25519 signature fails are ignored.
// Only tests that build unsigned adverts turn it off.
var VerifyAdvertSignatures = true

// AdvertEvent is one advert as received, for the advert history (positions
// over time, replays, clock resets, forged signatures).
type AdvertEvent struct {
	At          time.Time
	Key         string
	Timestamp   uint32
	Name        string
	NodeType    uint8
	Latitude    *float64
	Longitude   *float64
	ClockOffset *time.Duration
	// Older: its timestamp is before the node's latest advert (a clock set
	// back, or a replay). Replay: an advert first received over an hour ago.
	Older       bool
	Replay      bool
	SignatureOK bool
	Observer    string
	Hops        int
	PacketHash  string
}

// Decode attributes one observation to zero or more link samples.
//
// SNR attribution is the crux. The firmware path field carries routing hashes
// only, so the observer's SNR describes exactly one link -- the last hop to the
// observer -- and nothing else. Adjacent hops therefore become topology samples
// with no signal value, and the only other real per-hop measurements come from
// TRACE packets. Spreading the observer's SNR across the whole path would
// produce a confident, wrong map.
func Decode(obs source.Observation, r *Resolver) (*Decoded, error) {
	pkt, err := meshcore.Decode(obs.Raw)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(obs.Raw)
	ph := pkt.PacketHash()
	d := &Decoded{
		Packet:     pkt,
		WireHash:   strings.ToUpper(hex.EncodeToString(sum[:8])),
		PacketHash: strings.ToUpper(hex.EncodeToString(ph[:])),
	}

	observer := strings.ToUpper(obs.ObserverKey)
	// An observer publishing is itself alive.
	r.MarkObserver(observer, obs.ReceivedAt)

	// An ADVERT is the only passive source of identity and position.
	if pkt.PayloadType() == meshcore.PayloadAdvert {
		if adv, err := pkt.DecodeAdvert(); err == nil {
			ev := &AdvertEvent{
				At: obs.ReceivedAt, Key: adv.PublicKeyHex(), Timestamp: adv.Timestamp, Name: adv.Name,
				NodeType: adv.NodeType, Latitude: adv.Latitude, Longitude: adv.Longitude,
				Observer: observer, Hops: pkt.HopCount(), PacketHash: d.PacketHash, SignatureOK: true,
			}
			// Nodes drop an advert whose signature fails and never relay it:
			// one that reaches us was forged (or injected over MQTT) and must
			// not move or rename the node it claims to be. Kept as evidence.
			if VerifyAdvertSignatures && !adv.Verify() {
				ev.SignatureOK = false
				d.AdvertEvent = ev
				d.Forged = true
				return d, nil
			}
			d.Advert = adv
			r.Upsert(Node{
				Key: adv.PublicKeyHex(), Name: adv.Name, NodeType: adv.NodeType,
				Latitude: adv.Latitude, Longitude: adv.Longitude,
				PathHashSize: AdvertHashSize(pkt),
				RegionScope:  AdvertScope(pkt),
				RegionName:   r.Regions.Match(pkt),
				LastHeard:    obs.ReceivedAt,
			})
			// Our own clock, not the observer's: observers drift too.
			now := time.Now().UTC()
			switch off, kind := r.NoteClock(adv.PublicKeyHex(), adv.Timestamp, now); kind {
			case AdvertNew, AdvertReset:
				d.Clock = &ClockReading{Offset: off, At: now}
				ev.ClockOffset, ev.Older = &off, kind == AdvertReset
				d.AdvertEvent = ev
			case AdvertReplay:
				// An old advert sent again: on record, the clock left alone.
				ev.Older, ev.Replay = true, true
				d.AdvertEvent = ev
			}
		}
	}

	base := Sample{
		At: obs.ReceivedAt, ObserverKey: observer,
		PayloadType: pkt.PayloadType(), RouteType: pkt.RouteType(),
		SourceID: obs.SourceID, WireHash: d.WireHash,
	}

	// TRACE: each forwarding node appended its own SNR, so every hop after the
	// first is a genuine per-link measurement.
	if pkt.IsTrace() {
		tr, err := pkt.DecodeTrace()
		if err != nil {
			return d, nil
		}
		d.Trace = tr
		hashes := make([]meshcore.Hash, len(tr.Hops))
		for i, h := range tr.Hops {
			hashes[i] = h.Hash
		}
		keys := ResolveHops(r, hashes, "", "")
		for i := range tr.Hops {
			// Every hop of a trace forwarded it.
			if keys[i].Resolved() {
				r.MarkRelay(keys[i].Key, obs.ReceivedAt)
			}
			d.HopsTotal++
			switch {
			case keys[i].Ambiguous:
				d.HopsAmbiguous++
			case keys[i].Key == "":
				d.HopsUnresolved++
			}
		}
		// Hop 0's SNR describes the originator -> hop0 link, and a trace's path
		// does not name the originator, so it cannot be attributed.
		for i := 1; i < len(tr.Hops); i++ {
			if tr.Hops[i].SNR == nil || !keys[i-1].Resolved() || !keys[i].Resolved() {
				continue
			}
			if !r.Plausible(keys[i-1].Key, keys[i].Key) {
				d.LinksImplausible++
				continue
			}
			s := base
			s.Kind = KindTrace
			s.SNR = tr.Hops[i].SNR
			s.HopIndex, s.HopCount = i, len(tr.Hops)
			s.AKey, s.BKey, s.Forward = order(keys[i-1].Key, keys[i].Key)
			d.Samples = append(d.Samples, s)
		}
		return d, nil
	}

	hops := pkt.Hops()

	// A flood's path runs from the originator (named by an advert) to the
	// relay the observer heard; a direct one is the route still ahead, next
	// to neither.
	var before, after string
	if pkt.IsFlood() {
		after = observer
		if d.Advert != nil {
			before = d.Advert.PublicKeyHex()
		}
	}
	res := ResolveHops(r, hops, before, after)
	// A direct packet's path is the route still ahead, learnt earlier (maybe
	// days ago): its hops have relayed nothing yet, and may be long gone. No
	// sign of life, no link: only a flood's path is what just happened.
	ahead := isDirect(pkt)
	for i := range hops {
		// A relay named unambiguously in a flood's path was heard relaying.
		if res[i].Resolved() && !ahead {
			r.MarkRelay(res[i].Key, obs.ReceivedAt)
		}
		d.HopsTotal++
		switch {
		case res[i].Ambiguous:
			d.HopsAmbiguous++
		case res[i].Key == "":
			d.HopsUnresolved++
		}
	}

	// Adjacent hops of a flood: topology only.
	for i := 0; i+1 < len(hops) && !ahead; i++ {
		if !res[i].Resolved() || !res[i+1].Resolved() {
			continue
		}
		if res[i].Key == res[i+1].Key {
			continue // a loop in the path is not a link
		}
		if !r.Plausible(res[i].Key, res[i+1].Key) {
			d.LinksImplausible++
			continue
		}
		s := base
		s.Kind = KindTopology
		s.HopIndex, s.HopCount = i, len(hops)
		s.AKey, s.BKey, s.Forward = order(res[i].Key, res[i+1].Key)
		d.Samples = append(d.Samples, s)
	}

	// The measured link: whoever transmitted last -> the observer.
	if observer == "" || obs.SNR == nil {
		return d, nil
	}
	// A direct packet's path is the route still ahead: each relay strips
	// itself off before sending it on (Mesh::removeSelfFromPath). The last
	// hash is the relay before the destination, not the transmitter, which
	// only an earlier copy of the packet names (DirectTracker). A zero-hop
	// advert is direct too, but sent by its originator, named in the payload.
	if isDirect(pkt) && d.Advert == nil {
		s := base
		s.Kind = KindMeasured
		s.SNR, s.RSSI = obs.SNR, obs.RSSI
		// The transmitter stripped itself off: one hop more than the path
		// shows, and never the originator (relaysOf).
		s.HopIndex, s.HopCount = len(hops)+1, len(hops)+1
		s.AKey = observer // the transmitter end is filled in by DirectTracker
		d.Direct = &DirectRx{PacketHash: d.PacketHash, Path: pkt.Path, HashSize: pkt.HashSize(), Sample: s}
		return d, nil
	}
	var lastKey string
	switch {
	case len(hops) > 0:
		if res[len(res)-1].Resolved() {
			lastKey = res[len(res)-1].Key
		}
	case d.Advert != nil:
		// Zero hops and an advert: heard straight from the originator, whose key
		// is in the payload.
		lastKey = d.Advert.PublicKeyHex()
	}
	if lastKey == "" || lastKey == observer {
		return d, nil
	}
	if !r.Plausible(lastKey, observer) {
		d.LinksImplausible++
		return d, nil
	}
	s := base
	s.Kind = KindMeasured
	s.SNR, s.RSSI = obs.SNR, obs.RSSI
	s.HopIndex, s.HopCount = len(hops), len(hops)
	s.AKey, s.BKey, s.Forward = order(lastKey, observer)
	d.Samples = append(d.Samples, s)
	return d, nil
}

// AdvertHashSize is the path hash width an advert reveals about its originator,
// or 0 when it reveals nothing. A flood advert is sent with the node's
// path.hash.mode (+1), and relays keep that width. A zero-hop advert is sent
// DIRECT with path_len 0, which would read as 1 byte whatever the setting.
func AdvertHashSize(pkt *meshcore.Packet) uint8 {
	if !pkt.IsFlood() {
		return 0
	}
	return uint8(pkt.HashSize())
}

// RegionScope is whether a node sends its flood packets under a default region
// (MeshCore v1.10+ `region default <name>`).
type RegionScope uint8

const (
	ScopeUnknown RegionScope = iota
	// ScopeNone: floods go out unscoped, which repeaters set to `region denyf *`
	// drop, and `flood.max.unscoped` cuts short.
	ScopeNone
	ScopeSet
)

// String is the API form: "none" or "set", empty when unknown.
func (s RegionScope) String() string {
	switch s {
	case ScopeNone:
		return "none"
	case ScopeSet:
		return "set"
	}
	return ""
}

// AdvertScope is what an advert reveals about its originator's default region.
// Repeaters, room servers and companions all send their flood adverts through
// sendFloodScoped(default_scope, ...): TRANSPORT_FLOOD with a transport code
// when a default region is set, plain FLOOD otherwise. Relays keep the route
// type. A zero-hop advert (DIRECT) reveals nothing.
func AdvertScope(pkt *meshcore.Packet) RegionScope {
	switch pkt.RouteType() {
	case meshcore.RouteTransportFlood:
		return ScopeSet
	case meshcore.RouteFlood:
		return ScopeNone
	}
	return ScopeUnknown
}

func order(from, to string) (a, b string, forward bool) {
	id, fwd := NewLinkID(from, to)
	return id.A, id.B, fwd
}

// ResolveHops resolves a path's hashes in order, then settles the ambiguous
// ones by geography (Resolver.Disambiguate), anchored on the hops either side
// once known, and at the ends on before (the originator) and after (the
// observer that heard the last hop) when given. A hop settled this way can
// anchor the next, so it runs until nothing more settles.
func ResolveHops(r *Resolver, hashes []meshcore.Hash, before, after string) []Resolution {
	res := make([]Resolution, len(hashes))
	for i, h := range hashes {
		res[i] = r.Resolve(h)
	}
	for settled := true; settled; {
		settled = false
		for i := range res {
			if !res[i].Ambiguous || len(res[i].Keys) == 0 {
				continue
			}
			var anchors []string
			switch {
			case i > 0 && res[i-1].Resolved():
				anchors = append(anchors, res[i-1].Key)
			case i == 0 && before != "":
				anchors = append(anchors, before)
			}
			switch {
			case i+1 < len(res) && res[i+1].Resolved():
				anchors = append(anchors, res[i+1].Key)
			case i+1 == len(res) && after != "":
				anchors = append(anchors, after)
			}
			if k := r.Disambiguate(res[i].Keys, anchors...); k != "" {
				res[i] = Resolution{Key: k, Candidates: res[i].Candidates}
				settled = true
			}
		}
	}
	return res
}
