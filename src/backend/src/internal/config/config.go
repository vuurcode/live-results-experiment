// Package config holds the settings of the backend: the limits baked into the image (limits.conf) and what the
// environment says about the data source, the venue and the listener.
package config

import (
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/source"
)

// DataSourcePath is where the live results API serves a competition; BACKEND_LIVE_RESULTS_BASE_URL supplies the part before it.
const dataSourcePath = "/Competition"

// ListWatchInterval is how often the competitions list is checked for changes to tell the clients about.
const ListWatchInterval = 30 * time.Second

// Requests to the recordings API that do not carry the right key are limited per client address: requests per minute on
// average and how many back to back. Requests with the key are not limited.
const (
	RecordingsRequestsPerMinute = 20.0
	RecordingsBurst             = 10
)

// DefaultPingInterval keeps a quiet connection busy enough for proxies (nginx closes after 60s of silence).
const DefaultPingInterval = 25 * time.Second

// Config is everything the backend is configured with.
type Config struct {
	Upstreams           []source.Upstream // the primary upstream, then the extra one if BACKEND_EXTRA_BASE_URL is set
	DataSourceIntervals Intervals         // seconds between upstream fetches of a competition, by what it is doing
	ListenAddr          string
	RecordingsDir       string        // where the replies of the followed competitions are recorded; empty = nothing is recorded
	RecordingsRetention time.Duration // how long a recording is kept after its last snapshot
	RecordingsAPIKey    string        // bearer token for the recordings API; empty = the API is off
	MarathonAPIKey      string        // bearer token a marathon live results forwarder sends; empty = no marathon is received
	MaxCompetitions     int           // distinct competitions followed at once
	MaxClientsPerRoom   int           // clients following one competition at once
	MaxClients          int           // clients following all competitions together
	MaxClients30Days    int           // client connections accepted in any 30 days (see the hub's allowance check)
	MaxClientsPerIP     int           // connections one client address may hold at once
	ConnectsPerMinute   float64       // connection attempts per minute one client address may average
	ConnectBurst        int           // connection attempts one client address may make back to back
	ClientIPHeader      string        // request header naming the client address behind a proxy; empty = the connection's address
	CORSAllowedOrigins  []string      // origins whose pages may call the HTTP API from a browser; "*" = all, empty = none
	WebSocketOrigins    []string      // origins whose pages may open the websocket (the host of the request always may); "*" or empty = all
	IdleGrace           time.Duration // how long an empty competition keeps polling before it is closed
	HoldFor             time.Duration // the least time replies that go back on what was sent are held, see store.Store.HoldFor
	PingInterval        time.Duration // how often idle websocket clients are pinged, so proxies do not close a quiet connection

	CatalogTTL      time.Duration // how long the competitions list is cached; venues are refetched at most once a year
	DataRetention   time.Duration // how long after its start a competition's data is served; 0 = until the day after it ends
	VenueCountry    string        // only venues in this country (ISO 3166 alpha-3, as the upstream uses)
	VenueDiscipline string        // only venues and competitions of this discipline
}

// Intervals are the seconds between upstream fetches of one competition. Which one applies depends on what the
// competition is doing, and changes while it runs.
type Intervals struct {
	NotStarted float64 // no distance is live yet (or any more)
	MassStart  float64 // the live distance is a mass start
	Distance   float64 // any other live distance
	Quiet      float64 // a live distance that has not changed for QuietAfter seconds; ignored when it is not shorter than the live one
	QuietAfter float64 // seconds without a change before the quiet interval applies
}

// Duration converts seconds to a duration.
func Duration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

// Load reads the configuration from the environment and the baked limits. It exits when the base URL is set but empty or a
// baked value is invalid.
func Load() Config {
	base, baseSet := os.LookupEnv("BACKEND_LIVE_RESULTS_BASE_URL")
	if baseSet && base == "" {
		slog.Error("BACKEND_LIVE_RESULTS_BASE_URL is set but empty; set it to the base URL of the live results API")
		os.Exit(1)
	}
	if !baseSet {
		base = "http://localhost:8080"
	}
	cfg := Config{
		DataSourceIntervals: Intervals{
			NotStarted: number("BACKEND_LIVE_RESULTS_INTERVAL_NOT_STARTED", positive),
			MassStart:  number("BACKEND_LIVE_RESULTS_INTERVAL_MASS_START", positive),
			Distance:   number("BACKEND_LIVE_RESULTS_INTERVAL_DISTANCE", positive),
			Quiet:      number("BACKEND_LIVE_RESULTS_INTERVAL_QUIET", positive),
			QuietAfter: number("BACKEND_LIVE_RESULTS_QUIET_AFTER_SECONDS", positive),
		},
		ListenAddr:          getenv("BACKEND_LISTEN_ADDR", ":5000"),
		RecordingsDir:       os.Getenv("BACKEND_RECORDINGS_DIR"),
		RecordingsAPIKey:    os.Getenv("BACKEND_RECORDINGS_API_KEY"),
		MarathonAPIKey:      os.Getenv("BACKEND_MARATHON_LIVE_RESULTS_API_KEY"),
		RecordingsRetention: time.Duration(number("BACKEND_RECORDINGS_RETENTION_DAYS", positive) * float64(24*time.Hour)),

		MaxCompetitions:    int(number("BACKEND_MAX_COMPETITIONS", positive)),
		MaxClientsPerRoom:  int(number("BACKEND_MAX_CLIENTS_PER_ROOM", positive)),
		MaxClients:         int(number("BACKEND_MAX_CLIENTS", positive)),
		MaxClients30Days:   int(number("BACKEND_MAX_CLIENTS_30_DAYS", positive)),
		MaxClientsPerIP:    int(number("BACKEND_MAX_CLIENTS_PER_IP", positive)),
		ConnectsPerMinute:  number("BACKEND_CONNECTS_PER_MINUTE", positive),
		ConnectBurst:       int(number("BACKEND_CONNECT_BURST", positive)),
		ClientIPHeader:     os.Getenv("BACKEND_CLIENT_IP_HEADER"),
		CORSAllowedOrigins: splitList(os.Getenv("BACKEND_CORS_ALLOWED_ORIGINS")),
		WebSocketOrigins:   splitList(os.Getenv("BACKEND_WEBSOCKET_ALLOWED_ORIGINS")),
		IdleGrace:          time.Duration(number("BACKEND_IDLE_GRACE_SECONDS", nonNegative) * float64(time.Second)),
		HoldFor:            Duration(number("BACKEND_LIVE_RESULTS_HOLD_SECONDS", nonNegative)),
		PingInterval:       DefaultPingInterval,

		CatalogTTL:      time.Duration(number("BACKEND_CATALOG_TTL_SECONDS", positive) * float64(time.Second)),
		DataRetention:   time.Duration(number("BACKEND_DATA_RETENTION_HOURS", nonNegative) * float64(time.Hour)),
		VenueCountry:    getenv("BACKEND_VENUE_COUNTRY_CODE", "NED"),
		VenueDiscipline: getenv("BACKEND_VENUE_DISCIPLINE", "SpeedSkating.LongTrack"),
	}
	primary := upstream(base, os.Getenv("BACKEND_MATCH_INFO_BASE_URL"))
	cfg.Upstreams = []source.Upstream{primary}
	if extra := os.Getenv("BACKEND_EXTRA_BASE_URL"); extra != "" {
		cfg.Upstreams = append(cfg.Upstreams, upstream(extra, extra))
	}
	return cfg
}

// upstream builds an upstream from the base URL of its live results API and the one of its competitions list, which
// defaults to the origin of the live results URL.
func upstream(liveBase, catalogBase string) source.Upstream {
	u := source.Upstream{DataSourceURL: strings.TrimRight(liveBase, "/") + dataSourcePath, CatalogURL: catalogBase}
	if u.CatalogURL == "" {
		u.CatalogURL = originOf(u.DataSourceURL)
	}
	return u
}

// splitList parses a comma separated setting, dropping blanks and the trailing slash of each entry.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimRight(strings.TrimSpace(p), "/"); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// originOf returns scheme://host of a URL, or "" if it has none.
func originOf(raw string) string {
	u, err := url.Parse(strings.ReplaceAll(raw, "{id}", "x"))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
