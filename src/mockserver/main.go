// Mock server for live-results-experiment.
//
// MOCKSERVER_DATA_SAMPLE_DIRECTORY is a base directory with one subdirectory per competition. A
// competition's id is its subdirectory name. The first GET /Competition?competitionId=<id>
// starts that competition's replay: its JSON samples are served in ascending filename
// order, MOCKSERVER_DATA_SAMPLE_INTERVAL seconds apart, holding the last sample at the end.
// A competition whose last sample has been held for MOCKSERVER_DATA_EXPIRE_AFTER seconds (default 300) is dropped,
// so the next request replays it from the start.
// Competitions replay independently of each other.
//
// Three matches, each at its own venue, are generated (see generate.go) when MOCKSERVER_DATA_SAMPLE_DIRECTORY does
// not exist, or when MOCKSERVER_DATA_GENERATE=true; their live data unfolds one lap per interval.
//
//	GET  /api/matches                    ids of the available competitions (also a health check)
//	GET  /api/venues                     synthetic venues (DEV: a Dutch long-track venue that hosts every sample competition, plus distractors)
//	GET  /api/competitions               one competition per competition, running today, plus synthetic ones
//	                                     (tomorrow, last week, other venue) to exercise filtering
//	GET  /Competition?competitionId=<id> current sample of a competition; starts its replay on first use
//	POST /api/reset[?competitionId=<id>] restart one started competition, or all of them
//	POST /api/start[?competitionId=<id>] start the replay of a generated match (the first one without an id) unless it is
//	                                     running; answers {"id": ...}
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // the scratch container has no zoneinfo
)

var competitionIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type config struct {
	baseDir     string
	interval    time.Duration
	lapInterval time.Duration // how long the leader of a generated mass start takes for its first lap, the race clock is scaled to it; 0 replays the race clock in real time
	expireAfter time.Duration // how long the last sample is held before the competition is dropped; 0 never
	listenAddr  string
	generate    bool     // serve the generated matches next to the sample directory
	matches     int      // how many of the generated matches are served
	only        []string // ids of the generated matches to serve, in place of the first matches; empty serves the first matches
	onRequest   bool     // list a generated match only while its replay runs, which POST /api/start begins
}

func loadConfig() config {
	cfg := config{baseDir: "data", interval: 5 * time.Second, expireAfter: 5 * time.Minute, listenAddr: ":8080", matches: maxGeneratedMatches}
	if v := os.Getenv("MOCKSERVER_DATA_SAMPLE_DIRECTORY"); v != "" {
		cfg.baseDir = v
	}
	// Without a sample directory the server is self-contained and generates its own matches.
	_, err := os.Stat(cfg.baseDir) //nolint:gosec // the directory is the operator's own setting
	cfg.generate = err != nil
	if v := os.Getenv("MOCKSERVER_DATA_GENERATE"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.generate = b
		} else {
			slog.Warn("Ignoring invalid MOCKSERVER_DATA_GENERATE", "value", v)
		}
	}
	if v := os.Getenv("MOCKSERVER_DATA_GENERATED_MATCHES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= cfg.matches {
			cfg.matches = n
		} else {
			slog.Warn("Ignoring invalid MOCKSERVER_DATA_GENERATED_MATCHES", "value", v, "max", cfg.matches)
		}
	}
	if v := os.Getenv("MOCKSERVER_DATA_GENERATED_IDS"); v != "" {
		for id := range strings.SplitSeq(v, ",") {
			cfg.only = append(cfg.only, strings.TrimSpace(id))
		}
	}
	if v := os.Getenv("MOCKSERVER_DATA_GENERATED_ON_REQUEST"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.onRequest = b
		} else {
			slog.Warn("Ignoring invalid MOCKSERVER_DATA_GENERATED_ON_REQUEST", "value", v)
		}
	}
	if v := os.Getenv("MOCKSERVER_LISTEN_ADDR"); v != "" {
		cfg.listenAddr = v
	}
	if v := os.Getenv("MOCKSERVER_DATA_SAMPLE_INTERVAL"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			cfg.interval = time.Duration(f * float64(time.Second))
		} else {
			slog.Warn("Ignoring invalid MOCKSERVER_DATA_SAMPLE_INTERVAL", "value", v)
		}
	}
	if v := os.Getenv("MOCKSERVER_DATA_MASS_START_LAP_INTERVAL"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			cfg.lapInterval = time.Duration(f * float64(time.Second))
		} else {
			slog.Warn("Ignoring invalid MOCKSERVER_DATA_MASS_START_LAP_INTERVAL", "value", v)
		}
	}
	if v := os.Getenv("MOCKSERVER_DATA_EXPIRE_AFTER"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			cfg.expireAfter = time.Duration(f * float64(time.Second))
		} else {
			slog.Warn("Ignoring invalid MOCKSERVER_DATA_EXPIRE_AFTER", "value", v)
		}
	}
	return cfg
}

// replay serves one competition: the current sample, advanced by a background goroutine.
type replay struct {
	id     string
	cancel context.CancelFunc

	mu      sync.RWMutex
	current []byte
}

func (r *replay) get() []byte {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.current
}

func (r *replay) set(b []byte) {
	r.mu.Lock()
	r.current = b
	r.mu.Unlock()
}

type server struct {
	cfg config
	ctx context.Context

	generated map[string]*genMatch // by competition id; empty unless cfg.generate
	genOrder  []*genMatch

	mu         sync.Mutex
	replays    map[string]*replay
	startLists sync.Map // competition id -> *cachedStartList, so a restart of a replay does not read every sample again
}

// withGenerated adds the generated matches named in cfg.only, else the first cfg.matches, to the server.
func (s *server) withGenerated() *server {
	s.generated = map[string]*genMatch{}
	count := s.cfg.matches
	if len(s.cfg.only) > 0 {
		count = maxGeneratedMatches
	}
	for _, m := range generatedMatches(count) {
		if len(s.cfg.only) > 0 && !slices.Contains(s.cfg.only, m.id) {
			continue
		}
		s.generated[m.id] = m
		s.genOrder = append(s.genOrder, m)
	}
	for _, id := range s.cfg.only {
		if _, ok := s.generated[id]; !ok {
			slog.Warn("MOCKSERVER_DATA_GENERATED_IDS names no generated match", "id", id)
		}
	}
	return s
}

var (
	errUnknownCompetition = errors.New("unknown competition")
	errNoSamples          = errors.New("competition has no valid samples")
)

// announceDivisor shortens the wait for a frame that only announces the next heat or distance.
const announceDivisor = 4

// sample is one step of a competition's replay.
type sample struct {
	name string
	load func() []byte // nil when the sample is unusable
	wait time.Duration // how long the replay waits before this sample; 0 is the sample interval
}

// samples lists a competition's replay steps: the generated frames of a generated match, else the
// JSON files of its sample directory in ascending filename order.
func (s *server) samples(id string) ([]sample, error) {
	if m, ok := s.generated[id]; ok {
		out := make([]sample, len(m.frames))
		scale := 1.0               // wall seconds per race clock second
		var previous time.Duration // when the previous mass start update is due
		for i, f := range m.frames {
			out[i] = sample{name: fmt.Sprintf("frame-%03d", i), load: func() []byte { return f }}
			if p := m.massPass[i]; p.short {
				out[i].wait = s.cfg.interval / announceDivisor
			} else if p.lap >= 0 {
				if previous == 0 && s.cfg.lapInterval > 0 {
					scale = s.cfg.lapInterval.Seconds() / p.at // the first update is the leader's first lap
				}
				due := max(time.Duration(p.at*scale*float64(time.Second)), previous) // never before an earlier update
				out[i].wait = max(due-previous, time.Millisecond)
				previous = due
			}
		}
		return out, nil
	}
	files, err := s.sampleFiles(id)
	if err != nil {
		return nil, err
	}
	list := s.startList(id, files)
	out := make([]sample, len(files))
	for i, f := range files {
		out[i] = sample{name: filepath.Base(f), load: func() []byte {
			data := readSample(f)
			if data == nil {
				return nil
			}
			return list.complete(i, data)
		}}
	}
	return out, nil
}

// sampleFiles lists a competition's JSON samples in ascending filename order.
func (s *server) sampleFiles(id string) ([]string, error) {
	if !competitionIDRe.MatchString(id) {
		return nil, errUnknownCompetition
	}
	dir := filepath.Join(s.cfg.baseDir, id)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() { //nolint:gosec // id is validated against competitionIDRe above
		return nil, errUnknownCompetition
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// readSample returns a file's bytes, or nil if it is unreadable or not valid JSON.
func readSample(path string) []byte {
	b, err := os.ReadFile(path) //nolint:gosec // path comes from a glob under the validated competition directory
	if err != nil || !json.Valid(b) {
		slog.Error("Replay: skipping unparseable sample", "file", filepath.Base(path), "err", err)
		return nil
	}
	return b
}

// start (re)starts a competition's replay. The first valid sample is loaded before
// returning, so the caller can serve it immediately.
func (s *server) start(id string) (*replay, error) {
	files, err := s.samples(id)
	if err != nil {
		return nil, err
	}
	first := -1
	var firstData []byte
	for i, f := range files {
		if firstData = f.load(); firstData != nil {
			first = i
			break
		}
	}
	if first < 0 {
		return nil, errNoSamples
	}

	ctx, cancel := context.WithCancel(s.ctx)
	r := &replay{id: id, cancel: cancel, current: firstData}
	slog.Info("Replay started", "competition", id, "files", len(files), "interval", s.cfg.interval)
	slog.Info("Replay: loaded", "competition", id, "file", files[first].name, "n", first+1, "of", len(files))

	go func() {
		for i := first + 1; i < len(files); i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(cmp.Or(files[i].wait, s.cfg.interval)):
			}
			if data := files[i].load(); data != nil {
				r.set(data)
				slog.Info("Replay: loaded", "competition", id, "file", files[i].name, "n", i+1, "of", len(files))
			}
		}
		slog.Info("Replay complete, holding last sample", "competition", id)
		if s.cfg.expireAfter <= 0 {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(s.cfg.expireAfter):
			s.expire(id, r)
		}
	}()
	return r, nil
}

// replayFor returns the competition's running replay, starting it on first use.
func (s *server) replayFor(id string) (*replay, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.replays[id]; ok {
		return r, nil
	}
	r, err := s.start(id)
	if err != nil {
		return nil, err
	}
	s.replays[id] = r
	return r, nil
}

// expire drops a replay that has not changed for a while, unless it was replaced in the meantime;
// the next request for the competition starts it over.
func (s *server) expire(id string, r *replay) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replays[id] != r {
		return
	}
	r.cancel()
	delete(s.replays, id)
	slog.Info("Replay expired", "competition", id, "after", s.cfg.expireAfter)
}

func (s *server) reset(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.replays[id]; ok {
		old.cancel()
	}
	r, err := s.start(id)
	if err != nil {
		delete(s.replays, id)
		return err
	}
	s.replays[id] = r
	slog.Info("Replay reset", "competition", id)
	return nil
}

// running reports whether a competition has a replay under way (or held at its last sample).
func (s *server) running(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.replays[id]
	return ok
}

// handleStart begins the replay of a generated match, unless it is running, so that every viewer of it sees the same one.
func (s *server) handleStart(w http.ResponseWriter, req *http.Request) {
	id := req.URL.Query().Get("competitionId")
	if id == "" && len(s.genOrder) > 0 {
		id = s.genOrder[0].id
	}
	if _, ok := s.generated[id]; !ok {
		http.Error(w, "not a generated match", http.StatusNotFound)
		return
	}
	if _, err := s.replayFor(id); err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, errUnknownCompetition), errors.Is(err, errNoSamples):
		code = http.StatusNotFound
	}
	http.Error(w, err.Error(), code)
}

func (s *server) handleMatches(w http.ResponseWriter, _ *http.Request) {
	entries, _ := os.ReadDir(s.cfg.baseDir)
	ids := []string{}
	for _, m := range s.genOrder {
		ids = append(ids, m.id)
	}
	for _, e := range entries {
		if e.IsDir() && competitionIDRe.MatchString(e.Name()) {
			if files, _ := s.sampleFiles(e.Name()); len(files) > 0 {
				ids = append(ids, e.Name())
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ids)
}

// notLiveIDs are the competitions of the list that are still to come today; their feed says that they are not live.
var notLiveIDs = []string{"mock-later-1", "mock-later-2"}

// finishedFrom names the generated match whose final results a finished competition of the list serves.
var finishedFrom = map[string]string{"mock-done-1": "mock-match-1", "mock-done-2": "mock-match-2"}

// finishedFeeds holds the final results of the finished competitions: the last reply of the generated match, as a
// source answers once the competition is over, that is "not live" with the results of the day still in it.
var finishedFeeds = sync.OnceValue(func() map[string][]byte {
	byID := map[string][]byte{}
	for _, m := range generatedMatches(maxGeneratedMatches) {
		byID[m.id] = m.frames[len(m.frames)-1]
	}
	out := map[string][]byte{}
	for id, from := range finishedFrom {
		var doc map[string]any
		if err := json.Unmarshal(byID[from], &doc); err != nil {
			continue
		}
		doc["success"] = false
		doc["errorMessage"] = "Deze demo-wedstrijd is afgelopen."
		if ds, ok := doc["distances"].([]any); ok {
			for _, d := range ds {
				if dm, ok := d.(map[string]any); ok {
					dm["isLive"] = false
				}
			}
		}
		if b, err := json.Marshal(doc); err == nil {
			out[id] = b
		}
	}
	return out
})

const notLiveFeed = `{"id":null,"name":null,"isInternational":false,"distances":[],"success":false,"errorMessage":"Deze demo-wedstrijd is niet live.","errorMode":0,"resultUrl":null}`

func (s *server) handleData(w http.ResponseWriter, req *http.Request) {
	id := req.URL.Query().Get("competitionId")
	if !competitionIDRe.MatchString(id) {
		http.Error(w, "competitionId is required", http.StatusBadRequest)
		return
	}
	if b, ok := finishedFeeds()[id]; ok {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
		return
	}
	if slices.Contains(notLiveIDs, id) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(notLiveFeed))
		return
	}
	r, err := s.replayFor(id)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(r.get()) //nolint:gosec // served as application/json, bytes are validated JSON sample files
}

func (s *server) handleReset(w http.ResponseWriter, req *http.Request) {
	var ids []string
	if id := req.URL.Query().Get("competitionId"); id != "" {
		ids = []string{id}
	} else {
		s.mu.Lock()
		for id := range s.replays {
			ids = append(ids, id)
		}
		s.mu.Unlock()
	}
	for _, id := range ids {
		if err := s.reset(id); err != nil {
			fail(w, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"reset": true, "matches": ids})
}

// eventName reads the event name from a competition's samples (the first ones may be error
// responses without a name), falling back to its id.
func (s *server) eventName(id string) string {
	files, _ := s.sampleFiles(id)
	for i, f := range files {
		if i == 10 {
			break
		}
		var head struct {
			Name string `json:"name"`
		}
		if b := readSample(f); b != nil && json.Unmarshal(b, &head) == nil && head.Name != "" {
			return head.Name
		}
	}
	return id
}

func (s *server) handleVenues(w http.ResponseWriter, _ *http.Request) {
	venue := func(code, name, city, country, discipline string) map[string]any {
		return map[string]any{
			"address":    map[string]any{"city": city, "countryCode": country},
			"name":       name,
			"code":       code,
			"discipline": discipline,
		}
	}
	list := []any{
		venue("DEV", "Mock Ice Rink", "Mockville", "NED", "SpeedSkating.LongTrack"),
		venue("DEV", "Mock Inline Track", "Mockville", "NED", "SpeedSkating.Inline"),
		venue("OTH", "Other Rink", "Elsewhere", "GER", "SpeedSkating.LongTrack"),
	}
	for _, m := range s.genOrder {
		list = append(list, venue(m.venue.code, m.venue.name, m.venue.city, "NED", "SpeedSkating.LongTrack"))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
}

// listZone is the time zone the competitions of the list are in, which decides on what day they are.
var listZone = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		return time.UTC
	}
	return loc
}()

// withinToday moves t to the day of now in listZone when it falls on another one, to a minute from its edge, so that the
// competitions that are to be of today stay so at any hour.
func withinToday(t, now time.Time) time.Time {
	y, m, d := now.In(listZone).Date()
	first := time.Date(y, m, d, 0, 1, 0, 0, listZone)
	last := time.Date(y, m, d+1, 0, 0, 0, 0, listZone).Add(-time.Minute)
	switch {
	case t.Before(first):
		return first
	case t.After(last):
		return last
	}
	return t
}

// handleCompetitions lists every available competition as running today, plus a few
// synthetic ones that the backend's filters must drop or keep out of "today".
func (s *server) handleCompetitions(w http.ResponseWriter, _ *http.Request) {
	entries, _ := os.ReadDir(s.cfg.baseDir)
	now := time.Now().UTC()
	comp := func(id, name, venue string, start, end time.Time) map[string]any {
		return map[string]any{
			"id": id, "code": "MOCK-" + id, "name": name,
			"venue":           map[string]any{"code": venue},
			"discipline":      "SpeedSkating.LongTrack",
			"timeZone":        "W. Europe Standard Time",
			"extra":           "Synthetic mock data",
			"allowToSendLive": true,
			"starts":          start.Format(time.RFC3339),
			"ends":            end.Format(time.RFC3339),
			"settings":        map[string]any{"paymentProviderKey": "mock-secret-never-exposed"},
		}
	}
	list := []any{}
	for _, m := range s.genOrder {
		if s.cfg.onRequest && !s.running(m.id) {
			continue
		}
		list = append(list, comp(m.id, m.name, m.venue.code, now.Add(-time.Hour), now.Add(3*time.Hour)))
	}
	for _, e := range entries {
		if e.IsDir() && competitionIDRe.MatchString(e.Name()) {
			if files, _ := s.sampleFiles(e.Name()); len(files) > 0 {
				list = append(list, comp(e.Name(), s.eventName(e.Name()), "DEV", now.Add(-time.Hour), now.Add(3*time.Hour)))
			}
		}
	}
	day := 24 * time.Hour
	list = append(list,
		comp("mock-tomorrow", "Mock competition tomorrow", "DEV", now.Add(day), now.Add(day+3*time.Hour)),
		comp("mock-last-week", "Mock competition last week", "DEV", now.Add(-7*day), now.Add(-7*day+3*time.Hour)),
		comp("mock-other-venue", "Mock competition elsewhere", "OTH", now.Add(-time.Hour), now.Add(3*time.Hour)),
		comp("mock-later-1", "Mock competition later today", "DEV", withinToday(now.Add(90*time.Minute), now), now.Add(3*time.Hour)),
		comp("mock-later-2", "Mock competition this evening", "DEV", withinToday(now.Add(2*time.Hour), now), now.Add(4*time.Hour)),
		comp("mock-done-1", "Mock competition finished this morning", "DEV", withinToday(now.Add(-5*time.Hour), now), withinToday(now.Add(-3*time.Hour), now)),
		comp("mock-done-2", "Mock competition finished earlier", "DEV", withinToday(now.Add(-4*time.Hour), now), withinToday(now.Add(-2*time.Hour), now)),
	)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/venues", s.handleVenues)
	mux.HandleFunc("GET /api/competitions", s.handleCompetitions)
	mux.HandleFunc("GET /api/matches", s.handleMatches)
	mux.HandleFunc("GET /Competition", s.handleData)
	mux.HandleFunc("POST /api/reset", s.handleReset)
	mux.HandleFunc("POST /api/start", s.handleStart)
	return mux
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	cfg := loadConfig()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s := &server{cfg: cfg, ctx: ctx, replays: map[string]*replay{}}
	if cfg.generate {
		s.withGenerated()
	}
	srv := &http.Server{Addr: cfg.listenAddr, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	slog.Info("Listening", "addr", cfg.listenAddr, "dir", cfg.baseDir, "interval", cfg.interval)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("Server failed", "err", err)
		os.Exit(1)
	}
}

// cachedStartList is a start list with the files it was built from.
type cachedStartList struct {
	files string
	list  *startList
}

// startList returns the start list of a recording, built once for as long as its files stay the same.
func (s *server) startList(id string, files []string) *startList {
	signature := strings.Join(files, "\n")
	if c, ok := s.startLists.Load(id); ok && c.(*cachedStartList).files == signature {
		return c.(*cachedStartList).list
	}
	list := newStartList(len(files), func(i int) []byte { return readSample(files[i]) })
	s.startLists.Store(id, &cachedStartList{files: signature, list: list})
	return list
}
