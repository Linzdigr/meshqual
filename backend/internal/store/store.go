// Package store persists observations, link samples and nodes in TimescaleDB.
//
// The live map is NOT served from here: that comes from the in-memory aggregator,
// because a bbox query against a hypertable every few seconds is the one thing
// that would make this expensive. Postgres owns durability, history and the
// per-link time series.
package store

import (
	"context"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
)

// NodeRow is a persisted node.
type NodeRow struct {
	Key             string
	Name            string
	NodeType        uint8
	Latitude        *float64
	Longitude       *float64
	AdvertTimestamp *int64
	PathHashSize    uint8 // 0: unknown
	RegionScope     uint8 // ingest.RegionScope; 0: unknown
	RegionName      string
	// ClockOffsetSec and ClockAt: see ingest.Node; nil when never timed.
	ClockOffsetSec *int64
	ClockAt        *time.Time
	LastRelayed    *time.Time
	FirstSeen      time.Time
	LastSeen       time.Time
}

// ObservationRow is a persisted reception.
type ObservationRow struct {
	At          time.Time
	SourceID    string
	ObserverKey string
	Region      string
	RouteType   uint8
	PayloadType uint8
	HopCount    int
	HashSize    int
	Path        []byte
	SNR         *float64
	RSSI        *int
	WireHash    string
	PacketHash  string
	OriginKey   string
	PayloadHead []byte
	// TransportCode: a scoped flood's first transport code; nil otherwise.
	TransportCode *int
	FrameLen      int
}

// Bucket is one point of a link's SNR history.
type Bucket struct {
	Bucket     time.Time `json:"bucket"`
	Kind       string    `json:"kind"`
	Samples    int64     `json:"samples"`
	SNRSamples int64     `json:"snrSamples"`
	SNRAvg     *float64  `json:"snrAvg"`
	SNRMin     *float64  `json:"snrMin"`
	SNRMax     *float64  `json:"snrMax"`
	RSSIAvg    *float64  `json:"rssiAvg"`
}

// Store is what the rest of the service needs from persistence. Keeping it an
// interface means the API and ingest can run against a no-op store, which is how
// the scaffold boots with no database at all.
type Store interface {
	Migrate(ctx context.Context) error
	UpsertNodes(ctx context.Context, nodes []NodeRow) error
	MarkRelayed(ctx context.Context, at map[string]time.Time) error
	LoadNodes(ctx context.Context) ([]NodeRow, error)
	WriteObservations(ctx context.Context, rows []ObservationRow) error
	WriteAdverts(ctx context.Context, adverts []ingest.AdvertEvent) error
	// PacketReceptions returns the receptions of one packet (its firmware
	// hash) since `since`, oldest first, at most limit.
	PacketReceptions(ctx context.Context, packetHash string, since time.Time, limit int) ([]ObservationRow, error)
	WriteSamples(ctx context.Context, samples []ingest.Sample) error
	LoadRecentSamples(ctx context.Context, since, measuredSince time.Time, framesPerLink, signalPerDirection int) ([]ingest.Sample, error)
	LoadLinkCounts(ctx context.Context, since, measuredSince time.Time) ([]ingest.LinkCount, error)
	// LoadLinkHours counts each link's samples per clock hour since `since`.
	LoadLinkHours(ctx context.Context, since time.Time) ([]ingest.HourCount, error)
	LinkHistory(ctx context.Context, a, b string, since time.Time, bucket time.Duration) ([]Bucket, error)
	Ping(ctx context.Context) error
	Close()
}

// Noop is a Store that discards everything. It lets the service run without a
// database: the live map still works, nothing survives a restart.
type Noop struct{}

func (Noop) Migrate(context.Context) error                             { return nil }
func (Noop) UpsertNodes(context.Context, []NodeRow) error              { return nil }
func (Noop) MarkRelayed(context.Context, map[string]time.Time) error   { return nil }
func (Noop) LoadNodes(context.Context) ([]NodeRow, error)              { return nil, nil }
func (Noop) WriteObservations(context.Context, []ObservationRow) error { return nil }
func (Noop) WriteAdverts(context.Context, []ingest.AdvertEvent) error  { return nil }
func (Noop) PacketReceptions(context.Context, string, time.Time, int) ([]ObservationRow, error) {
	return nil, nil
}
func (Noop) WriteSamples(context.Context, []ingest.Sample) error { return nil }
func (Noop) Ping(context.Context) error                          { return nil }
func (Noop) Close()                                              {}
func (Noop) LoadRecentSamples(context.Context, time.Time, time.Time, int, int) ([]ingest.Sample, error) {
	return []ingest.Sample{}, nil
}
func (Noop) LoadLinkCounts(context.Context, time.Time, time.Time) ([]ingest.LinkCount, error) {
	return nil, nil
}
func (Noop) LoadLinkHours(context.Context, time.Time) ([]ingest.HourCount, error) {
	return nil, nil
}
func (Noop) LinkHistory(context.Context, string, string, time.Time, time.Duration) ([]Bucket, error) {
	return []Bucket{}, nil
}
