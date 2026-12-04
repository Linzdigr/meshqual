// Command relayd ingests MeshCore observer traffic and serves the link-quality API.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/api"
	"github.com/yvanferez/meshqual/backend/internal/config"
	"github.com/yvanferez/meshqual/backend/internal/hub"
	"github.com/yvanferez/meshqual/backend/internal/ingest"
	"github.com/yvanferez/meshqual/backend/internal/los"
	"github.com/yvanferez/meshqual/backend/internal/meshcore"
	"github.com/yvanferez/meshqual/backend/internal/source"
	"github.com/yvanferez/meshqual/backend/internal/store"
	"github.com/yvanferez/meshqual/backend/internal/watch"
)

// version is overridden at build time: -ldflags "-X main.version=$(git describe)".
var version = "dev"

func main() {
	cfgPath := flag.String("config", os.Getenv("MESHQUAL_CONFIG"), "path to config JSON")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	log := newLogger(cfg.LogLevel)
	if err != nil {
		log.Error("configuration error", "err", err)
		os.Exit(1)
	}

	if err := run(cfg, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

func run(cfg config.Config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Storage is optional: with no DSN the service runs entirely in memory. The
	// map still works; nothing survives a restart.
	var st store.Store = store.Noop{}
	if cfg.DSN != "" {
		pg, err := store.Open(ctx, cfg.DSN, log)
		if err != nil {
			return err
		}
		defer pg.Close()
		if err := pg.Migrate(ctx); err != nil {
			return err
		}
		st = pg
	} else {
		log.Warn("no DSN configured: running in memory only, nothing is persisted")
	}

	resolver := ingest.NewResolver()
	resolver.MaxHopKm = cfg.MaxHopKm
	resolver.MinPathHashBytes = cfg.MinPathHashBytes
	resolver.Regions = meshcore.NewRegionBook(cfg.RegionNames)
	log.Info("region names", "candidates", resolver.Regions.Len())
	aggregator := ingest.NewAggregator(cfg.FramesPerLink, cfg.SNRSamplesPerLink, cfg.LiveWindow.D())
	aggregator.MeasureRetention = cfg.MeasureRetention.D()
	aggregator.MinDirectionSamples = cfg.MinDirectionSamples
	events := hub.New(64)

	// Warm up from storage so a restart does not blank the map for a full window.
	if nodes, err := st.LoadNodes(ctx); err != nil {
		log.Warn("could not load nodes", "err", err)
	} else if len(nodes) > 0 {
		for _, n := range nodes {
			node := ingest.Node{
				Key: n.Key, Name: n.Name, NodeType: n.NodeType,
				Latitude: n.Latitude, Longitude: n.Longitude, PathHashSize: n.PathHashSize,
				RegionScope: ingest.RegionScope(n.RegionScope),
				RegionName:  n.RegionName,
				LastHeard:   n.LastSeen,
			}
			if n.LastRelayed != nil {
				node.LastRelayed = *n.LastRelayed
			}
			if n.ClockOffsetSec != nil && n.ClockAt != nil {
				node.ClockOffset, node.ClockAt = time.Duration(*n.ClockOffsetSec)*time.Second, *n.ClockAt
			}
			resolver.Upsert(node)
		}
		log.Info("resolver warmed", "nodes", len(nodes))
	}

	// Once: direct-routed SNR moved to the relay that really sent it, where the
	// archived receptions tell (store.RepairDirect). Before the warm-up reads it.
	if pg, ok := st.(*store.Postgres); ok {
		if moved, kept, err := pg.RepairDirect(ctx, resolver); err != nil {
			log.Warn("direct-route repair failed; will retry at next start", "err", err)
		} else if moved+kept > 0 {
			log.Info("direct-route SNR repaired", "moved", moved, "left", kept)
		}
	}

	pipeline := ingest.NewPipeline(resolver, aggregator, store.Sink{S: st}, events,
		ingest.PipelineOptions{
			FlushInterval: cfg.FlushInterval.D(),
			FlushSize:     cfg.FlushSize,
			PushInterval:  cfg.PushInterval.D(),
		}, log)

	now := time.Now().UTC()
	since, measuredSince := now.Add(-cfg.LiveWindow.D()), now.Add(-cfg.MeasureRetention.D())
	frames, signal := aggregator.RingSizes()
	if samples, err := st.LoadRecentSamples(ctx, since, measuredSince, frames, signal); err != nil {
		log.Warn("could not warm link table", "err", err)
	} else if len(samples) > 0 {
		dropped := pipeline.WarmFromSamples(samples)
		if counts, err := st.LoadLinkCounts(ctx, since, measuredSince); err != nil {
			log.Warn("could not restore link counters", "err", err)
		} else {
			aggregator.RestoreCounts(counts)
		}
		if hours, err := st.LoadLinkHours(ctx, now.Add(-ingest.ActivityHours*time.Hour)); err != nil {
			log.Warn("could not restore link activity", "err", err)
		} else {
			aggregator.RestoreActivity(hours)
		}
		log.Info("link table warmed", "samples", len(samples), "implausible", dropped,
			"links", aggregator.Health().Links)
	}

	sources, err := buildSources(cfg, log)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		log.Warn("no sources configured: the API will serve an empty map")
	}

	// One shared channel: the pipeline is the single writer to the aggregator, so
	// nothing downstream needs its own locking for ordering.
	obs := make(chan source.Observation, 8192)

	var wg sync.WaitGroup
	for _, src := range sources {
		wg.Add(1)
		go func(s source.Source) {
			defer wg.Done()
			if err := s.Run(ctx, obs); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("source stopped", "source", s.ID(), "err", err)
			}
		}(src)
	}

	pipelineDone := make(chan struct{})
	go func() {
		defer close(pipelineDone)
		pipeline.Run(ctx, obs)
	}()

	// The attack monitor reads the reception archive: a database is needed.
	var monitor *watch.Engine
	if pg, ok := st.(*store.Postgres); ok {
		monitor = watch.NewEngine(pg, resolver, pipeline.Presence, log)
		go monitor.Run(ctx, 3*time.Minute)
	}

	handler := api.New(api.Deps{
		Watch:    monitor,
		Resolver: resolver, Aggregator: aggregator, Pipeline: pipeline,
		Store: st, Hub: events, Sources: sources, Log: log,
		CORSOrigins: cfg.CORSOrigins, PushInterval: cfg.PushInterval.D(),
		LiveWindow: cfg.LiveWindow.D(), FramesMax: cfg.FramesPerLink,
		MeasureRetention:     cfg.MeasureRetention.D(),
		AsymmetryThresholdDb: cfg.AsymmetryThresholdDb,
		BusyMinHours:         cfg.BusyMinHours,
		BusyMinSamples:       cfg.BusyMinSamples,
		NodeMaxAge:           cfg.NodeMaxAge.D(),
		RelayWindow:          cfg.RelayWindow.D(),
		ClockOffsetMax:       cfg.ClockOffsetMax.D(),
		SubmitToken:          cfg.SubmitToken,
		Profiles:             profiler(cfg),
		LosParams:            los.Params{FreqMHz: cfg.LosFreqMHz, AntennaM: cfg.LosAntennaM, K: 4.0 / 3.0},
		Version:              version, StartedAt: time.Now().UTC(),
	})

	srv := &http.Server{
		Addr:    cfg.Addr,
		Handler: handler,
		// No WriteTimeout: it would cut the SSE stream. ReadHeaderTimeout still
		// protects against a slow-header client.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		return err
	case <-ctx.Done():
		log.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("http shutdown", "err", err)
	}

	// Let the sources drain before closing the channel the pipeline reads.
	wg.Wait()
	close(obs)
	<-pipelineDone
	log.Info("stopped")
	return nil
}

func buildSources(cfg config.Config, log *slog.Logger) ([]source.Source, error) {
	var out []source.Source
	for _, mc := range cfg.Sources {
		if !mc.IsEnabled() {
			log.Info("source disabled", "source", mc.ID)
			continue
		}
		s, err := source.NewMQTT(mc, log)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if cfg.ReplayFile != "" {
		r := source.NewReplay("replay", cfg.ReplayFile)
		r.Speed, r.Loop = cfg.ReplaySpeed, cfg.ReplayLoop
		out = append(out, r)
	}
	return out, nil
}

// profiler is the elevation source for the line-of-sight check, or nil (the
// API then answers 404) when no service is configured.
func profiler(cfg config.Config) api.Profiler {
	if cfg.LosAltimetryURL == "" {
		return nil
	}
	return los.NewIGN(cfg.LosAltimetryURL, cfg.LosResource)
}
