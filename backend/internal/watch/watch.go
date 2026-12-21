// Package watch is the attack monitor: rules over the recent receptions and
// adverts that flag what looks like an attack on the mesh, each placed in a
// zone of the map.
//
// The rules flag anomalies, not culprits: a misconfigured or broken node can
// trip most of them. Every alert carries the facts it rests on.
package watch

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/store"
)

// Source is what the rules read: store.Postgres.
type Source interface {
	WatchLateCopies(ctx context.Context, since, recent time.Time, gap time.Duration) ([]store.LateCopy, error)
	WatchEntryRates(ctx context.Context, since, recent time.Time, types []int16) ([]store.EntryRate, error)
	WatchOriginCounts(ctx context.Context, since time.Time, payloadType int16) ([]store.OriginCount, error)
	WatchDestCounts(ctx context.Context, since time.Time, types []int16) ([]store.DestCount, error)
	WatchLongFloods(ctx context.Context, since time.Time, minHops int) ([]store.LongFlood, error)
	WatchObserverEcho(ctx context.Context, since time.Time) ([]store.ObserverEcho, error)
	WatchAdverts(ctx context.Context, since time.Time) ([]store.AdvertRow, error)
	WatchReheardAdverts(ctx context.Context, since time.Time) ([]store.AdvertCopy, error)
	WatchFloods(ctx context.Context, since, until time.Time, types []int16) ([]store.FloodCopy, error)
	WatchFloodRates(ctx context.Context, since, until time.Time, slot time.Duration) ([]store.FloodRate, error)
	LoadNodes(ctx context.Context) ([]store.NodeRow, error)
}

// Severity: 1 low, 2 medium, 3 high.
type Severity int

// Zone is where an alert sits on the map.
type Zone struct {
	MinLat float64 `json:"minLat"`
	MinLon float64 `json:"minLon"`
	MaxLat float64 `json:"maxLat"`
	MaxLon float64 `json:"maxLon"`
}

// NodeRef is a node an alert involves.
type NodeRef struct {
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
	// Role: what the node is to the alert ("entrée", "cible", "observateur"…).
	Role string `json:"role"`
}

// Fact is one line of evidence.
type Fact struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Alert is one suspected attack.
type Alert struct {
	ID       string   `json:"id"`
	Rule     string   `json:"rule"`
	Title    string   `json:"title"`
	Severity Severity `json:"severity"`
	Summary  string   `json:"summary"`
	Zone     Zone     `json:"zone"`
	// Zones: more places of the same alert, each its own reticle (a cloned
	// key's other position).
	Zones     []Zone    `json:"zones,omitempty"`
	Nodes     []NodeRef `json:"nodes"`
	Packets   []string  `json:"packets,omitempty"`
	Facts     []Fact    `json:"facts"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
}

// Rule describes one rule for the panel.
type Rule struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	What  string `json:"what"`
}

// Rules is the catalog, in panel order.
var Rules = []Rule{
	{"A1", "Rejeu", "Paquet réémis plus de 2 min après sa 1re réception."},
	{"A3", "Rejeu d'annonce", "Annonces captées puis réémises."},
	{"B1", "Inondation", "Débit ≥ 5× la normale à un point d'entrée."},
	{"B2", "Tempête d'annonces", "Annonces en rafale d'un même nœud."},
	{"B3", "Rafale vers une cible", "Messages en masse vers un même destinataire."},
	{"B4", "Sauts excessifs", "Floods de 30 sauts ou plus."},
	{"B5", "Brouillage possible", "Observateurs actifs, radios sourdes."},
	{"B6", "Chemin forgé", "Faux relais en tête de chemin, en série."},
	{"B7", "Saturation", "Un trafic ≥ 3× son pic habituel, tout le réseau."},
	{"C1", "Nom usurpé", "Même nom, clés différentes."},
	{"C2", "Clé clonée", "Même clé, position en va-et-vient."},
	{"C3", "Afflux de nœuds", "Nouveaux nœuds en nombre, même zone ou même entrée."},
	{"D1", "Hash squatté", "Nouveau nœud au préfixe d'un répéteur établi."},
	{"D2", "Collision de hash", "Relais voisins en hash 1 octet, même octet."},
	{"D4", "Redémarrages répétés", "Horloge remise à zéro à répétition."},
	{"E1", "Mot de passe forcé", "Connexions anonymes en rafale."},
	{"E2", "Cartographie active", "Traces et découvertes en masse."},
	{"F1", "Observateur douteux", "Réceptions que nul autre ne confirme."},
	{"F2", "Annonce falsifiée", "Vraie clé, faux nom ou position, répété."},
}

var ruleTitle = func() map[string]string {
	m := map[string]string{}
	for _, r := range Rules {
		m[r.ID] = r.Title
	}
	return m
}()

// Engine evaluates the rules periodically and keeps the alerts.
type Engine struct {
	src      Source
	r        *ingest.Resolver
	presence *ingest.Presence
	log      *slog.Logger
	now      func() time.Time
	base     baseline // Evaluate only

	mu        sync.RWMutex
	alerts    map[string]*Alert
	evaluated time.Time
	lastErr   string
}

// Keep: an alert not raised again for this long is dropped.
const keep = 6 * time.Hour

// NewEngine returns an engine reading src.
func NewEngine(src Source, r *ingest.Resolver, presence *ingest.Presence, log *slog.Logger) *Engine {
	return &Engine{src: src, r: r, presence: presence, log: log, now: time.Now, alerts: map[string]*Alert{}}
}

// Run evaluates every interval until ctx ends.
func (e *Engine) Run(ctx context.Context, interval time.Duration) {
	e.Evaluate(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.Evaluate(ctx)
		}
	}
}

// Snapshot is the current alerts, most severe and newest first.
func (e *Engine) Snapshot() (alerts []Alert, evaluated time.Time, lastErr string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, a := range e.alerts {
		alerts = append(alerts, *a)
	}
	sort.Slice(alerts, func(i, j int) bool {
		if alerts[i].Severity != alerts[j].Severity {
			return alerts[i].Severity > alerts[j].Severity
		}
		return alerts[i].LastSeen.After(alerts[j].LastSeen)
	})
	return alerts, e.evaluated, e.lastErr
}

// Evaluate runs every rule once and merges what they raise.
func (e *Engine) Evaluate(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	now := e.now().UTC()
	var raised []Alert
	var errs []string
	for _, rule := range []func(context.Context, time.Time) ([]Alert, error){
		e.replays, e.floods, e.advertStorms, e.targetBursts, e.longFloods, e.jamming,
		e.flooding, e.nodeRules, e.advertRules, e.loginBursts, e.mapping, e.observerEcho,
	} {
		a, err := rule(ctx, now)
		// A rule file can fail halfway: keep what it found.
		raised = append(raised, a...)
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	dropped := 0
	for _, a := range raised {
		tooWide := a.Zone.spanKm() > maxZoneKm
		for _, z := range a.Zones {
			tooWide = tooWide || z.spanKm() > maxZoneKm
		}
		if tooWide {
			dropped++
			continue
		}
		a.Title = ruleTitle[a.Rule]
		if old := e.alerts[a.ID]; old != nil {
			a.FirstSeen = old.FirstSeen
		} else {
			a.FirstSeen = now
		}
		a.LastSeen = now
		cp := a
		e.alerts[a.ID] = &cp
	}
	for id, a := range e.alerts {
		if now.Sub(a.LastSeen) > keep {
			delete(e.alerts, id)
		}
	}
	if dropped > 0 {
		e.log.Debug("attack monitor: alerts too spread out to place", "dropped", dropped)
	}
	e.evaluated = now
	e.lastErr = strings.Join(errs, "; ")
	if len(errs) > 0 {
		e.log.Warn("attack monitor: some rules failed", "err", e.lastErr)
	}
}

// ---- helpers ---------------------------------------------------------------

// zone gathers points and pads them into a box at least ~3 km wide.
type zone struct{ lat, lon []float64 }

func (z *zone) add(lat, lon *float64) {
	if lat != nil && lon != nil {
		z.lat, z.lon = append(z.lat, *lat), append(z.lon, *lon)
	}
}

func (z *zone) ok() bool { return len(z.lat) > 0 }

// within: the point is within km of the first point added (true for the first).
func (z *zone) within(lat, lon *float64, km float64) bool {
	if lat == nil || lon == nil {
		return false
	}
	return len(z.lat) == 0 || distKm(z.lat[0], z.lon[0], *lat, *lon) <= km
}

// maxZoneKm: an alert framing more than this is not one place on the map.
const maxZoneKm = 60.0

// spanKm is the zone's diagonal.
func (b Zone) spanKm() float64 { return distKm(b.MinLat, b.MinLon, b.MaxLat, b.MaxLon) }

func (z *zone) box() Zone {
	b := Zone{MinLat: 90, MinLon: 180, MaxLat: -90, MaxLon: -180}
	for i := range z.lat {
		b.MinLat, b.MaxLat = math.Min(b.MinLat, z.lat[i]), math.Max(b.MaxLat, z.lat[i])
		b.MinLon, b.MaxLon = math.Min(b.MinLon, z.lon[i]), math.Max(b.MaxLon, z.lon[i])
	}
	// At least 3 km across, and a margin so the nodes sit inside the frame.
	padLat := math.Max(0.0135, (b.MaxLat-b.MinLat)*0.15)
	padLon := math.Max(0.02, (b.MaxLon-b.MinLon)*0.15)
	b.MinLat, b.MaxLat = b.MinLat-padLat, b.MaxLat+padLat
	b.MinLon, b.MaxLon = b.MinLon-padLon, b.MaxLon+padLon
	return b
}

func (e *Engine) node(key, role string) (NodeRef, *float64, *float64) {
	ref := NodeRef{Key: key, Role: role}
	if n, ok := e.r.Get(key); ok {
		ref.Name = n.Name
		return ref, n.Latitude, n.Longitude
	}
	return ref, nil, nil
}

// lastHeard is the latest sign of life of a node: its last advert or relay
// on record, or what the resolver has heard since (paths, adverts).
func (e *Engine) lastHeard(n store.NodeRow) time.Time {
	t := n.LastSeen
	if n.LastRelayed != nil && n.LastRelayed.After(t) {
		t = *n.LastRelayed
	}
	if live, ok := e.r.Get(n.Key); ok {
		if live.LastHeard.After(t) {
			t = live.LastHeard
		}
		if live.LastRelayed.After(t) {
			t = live.LastRelayed
		}
	}
	return t
}

// entry resolves a path hash to a node key, "" when ambiguous or unknown.
func (e *Engine) entry(hash []byte) string {
	if len(hash) == 0 {
		return ""
	}
	if res := e.r.Resolve(meshcore.NewHash(hash)); res.Resolved() {
		return res.Key
	}
	return ""
}

func short(key string) string {
	if len(key) > 8 {
		return key[:8]
	}
	return key
}

func (e *Engine) nameOf(key string) string {
	if n, ok := e.r.Get(key); ok && n.Name != "" {
		return n.Name
	}
	return short(key)
}

func minutes(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%.1f h", d.Hours())
	}
	return fmt.Sprintf("%d min", int(d.Minutes()+0.5))
}

func distKm(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp, dl := p2-p1, (lon2-lon1)*math.Pi/180
	h := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * r * math.Asin(math.Min(1, math.Sqrt(h)))
}
