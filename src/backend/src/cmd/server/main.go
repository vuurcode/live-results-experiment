// Live Results Experiment - Proof of Concept — Backend
//
// Clients connect to /ws?competitionId=<id>. For each competition that has at
// least one client, the backend fetches raw race data from the live results API on
// each interval (one fetch loop per competition, however many clients follow
// it), processes it (sorting, ranking, heat grouping), then pushes
// per-competitor and per-distance update messages to that competition's clients.
// With a key configured the backend also receives the timing streams of marathons on /api/marathon-live-results (see package marathon). Such a
// competition is processed and sent like any other; its raw data is read from that package instead of fetched.
//
// Every live message carries a per-room sequence number "seq". A client that reconnects passes the "epoch" of the
// status message and the last "seq" it saw (epoch and lastSeq query parameters) and then receives only what it missed.
//
// WebSocket message types (backend → frontend):
//
//	status            — sent on connect: { competition_id, data_source_url, data_source_interval, seq, epoch }
//	feed_status       — { state, message }: whether the data source has the competition live
//	event_name        — { name }
//	reset             — the source restarted; the frontend should drop its state
//	distance_meta     — scalar fields for one distance (sent when any field changes)
//	competitor_update — one message per changed competitor
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/catalog"
	"github.com/vuurcode/live-results-experiment/backend/internal/config"
	"github.com/vuurcode/live-results-experiment/backend/internal/hub"
	"github.com/vuurcode/live-results-experiment/backend/internal/marathon"
	"github.com/vuurcode/live-results-experiment/backend/internal/ratelimit"
	"github.com/vuurcode/live-results-experiment/backend/internal/recorder"
	"github.com/vuurcode/live-results-experiment/backend/internal/server"
	"github.com/vuurcode/live-results-experiment/backend/internal/source"
	"github.com/vuurcode/live-results-experiment/backend/internal/useragent"
	"github.com/vuurcode/live-results-experiment/backend/internal/wire"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	cfg := config.Load()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ua := useragent.New(os.Getenv("BACKEND_USER_AGENT"))
	set := source.NewSet(cfg.Upstreams...)
	h := hub.New(ctx, cfg, set, ua)

	recordings := startRecordings(ctx, cfg, h)
	registry, marathonAPI := startMarathon(cfg, h)

	limiter := ratelimit.New(cfg.ConnectsPerMinute, cfg.ConnectBurst, cfg.MaxClientsPerIP)

	var today, demo http.HandlerFunc
	if cat, err := catalog.New(cfg, set, ua); err != nil {
		slog.Error("Competition list disabled", "err", err)
	} else {
		today = cat.ServeToday
		if registry != nil {
			cat.Pushed = registry.Competitions
		}
		demo = cat.ServeDemo
		if recordings != nil {
			recordings.Inject = cat.Inject
		}
		h.Ended = cat.Ended
		h.Period = cat.Period
		go h.WatchEnded(ctx, time.Minute)
		go h.WatchFollow(ctx, config.ListWatchInterval, cat.TodayIDs)
		go cat.Watch(ctx, config.ListWatchInterval, h.ClientCount, func() {
			h.Announce(wire.Wrap("competitions_changed", nil))
		})
	}
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           server.New(h, server.Options{PingInterval: cfg.PingInterval, Limiter: limiter, ClientIPHeader: cfg.ClientIPHeader, CORSAllowedOrigins: cfg.CORSAllowedOrigins, WebSocketOrigins: cfg.WebSocketOrigins, Recordings: recordings, Marathon: marathonAPI, Demo: demo}).Handler(ua, today),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// On SIGTERM the websocket clients are closed first (Shutdown does not wait for hijacked connections), then
	// in-flight requests are given a few seconds; main waits for all of it before returning.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		h.CloseAll()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	slog.Info("Listening", "addr", cfg.ListenAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("Server failed", "err", err)
		os.Exit(1)
	}
	<-shutdownDone
}

// startMarathon switches the receiving of marathons on when a key is configured; both results are nil without one.
// Call it after startRecordings, as the messages are logged with the recordings.
func startMarathon(cfg config.Config, h *hub.Hub) (*marathon.Registry, *server.MarathonAPI) {
	if cfg.MarathonAPIKey == "" {
		slog.Warn("Marathons off: BACKEND_MARATHON_LIVE_RESULTS_API_KEY is not set")
		return nil, nil
	}
	registry := marathon.New()
	h.Local = registry
	api := &server.MarathonAPI{
		Registry: registry, Key: cfg.MarathonAPIKey, ClientIPHeader: cfg.ClientIPHeader,
		Limiter: ratelimit.New(config.RecordingsRequestsPerMinute, config.RecordingsBurst, config.RecordingsBurst),
	}
	if store := h.Recorder; store != nil {
		registry.Restore = store.Latest
		api.Log = func(id, session string, messages []string) { store.Open(id).AddMessages(session, messages) }
	}
	return registry, api
}

// startRecordings switches recording on for the hub when a folder is configured and returns the key protected API,
// which is nil without an API key. Without a recordings folder the API has no store and serves no recordings.
func startRecordings(ctx context.Context, cfg config.Config, h *hub.Hub) *server.RecordingsAPI {
	api := &server.RecordingsAPI{
		Key: cfg.RecordingsAPIKey, ClientIPHeader: cfg.ClientIPHeader,
		Limiter: ratelimit.New(config.RecordingsRequestsPerMinute, config.RecordingsBurst, config.RecordingsBurst),
	}
	if cfg.RecordingsAPIKey == "" {
		slog.Warn("Recordings API off: BACKEND_RECORDINGS_API_KEY is not set")
		api = nil
	}
	if cfg.RecordingsDir == "" {
		return api
	}
	store, err := recorder.New(cfg.RecordingsDir, cfg.RecordingsRetention)
	if err != nil {
		slog.Error("Recording disabled", "dir", cfg.RecordingsDir, "err", err)
		return api
	}
	h.Recorder = store
	go func() {
		for {
			store.Sweep()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	if api != nil {
		api.Store = store
	}
	return api
}
