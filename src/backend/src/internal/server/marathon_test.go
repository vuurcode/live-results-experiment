package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/vuurcode/live-results-experiment/backend/internal/config"
	"github.com/vuurcode/live-results-experiment/backend/internal/hub"
	"github.com/vuurcode/live-results-experiment/backend/internal/marathon"
	"github.com/vuurcode/live-results-experiment/backend/internal/source"
	"github.com/vuurcode/live-results-experiment/backend/internal/useragent"
)

const testSender = "0123456789abcdef0123456789abcdef"

func postBatch(t *testing.T, url, key, body string) (int, marathonReply) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/api/marathon-live-results", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var r marathonReply
	_ = json.Unmarshal(b, &r)
	return resp.StatusCode, r
}

func batch(messages ...string) string {
	b, _ := json.Marshal(marathon.Batch{Sender: testSender, Session: "s1", Messages: messages})
	return string(b)
}

func TestMarathonNeedsItsKey(t *testing.T) {
	mux := http.NewServeMux()
	(&MarathonAPI{Registry: marathon.New(), Key: "marathon-key"}).register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	for _, key := range []string{"", "wrong"} {
		if code, _ := postBatch(t, ts.URL, key, batch()); code != http.StatusUnauthorized {
			t.Errorf("key %q: %d", key, code)
		}
		if code, _, _ := call(t, http.MethodGet, ts.URL+"/api/marathon-live-results", key); code != http.StatusUnauthorized {
			t.Errorf("check with key %q: %d", key, code)
		}
	}
	if code, _, body := call(t, http.MethodGet, ts.URL+"/api/marathon-live-results", "marathon-key"); code != http.StatusOK || !strings.Contains(body, `"server":"`) {
		t.Errorf("check: %d %s", code, body)
	}
	for body, want := range map[string]int{
		"not json":                     http.StatusBadRequest,
		`{"sender":"x","session":"s"}`: http.StatusBadRequest,
		`{"messages":["` + strings.Repeat("a", maxBatchBytes) + `"]}`: http.StatusRequestEntityTooLarge,
		batch(): http.StatusOK,
	} {
		if code, _ := postBatch(t, ts.URL, "marathon-key", body); code != want {
			t.Errorf("body %.30q: %d, want %d", body, code, want)
		}
	}
}

func TestMarathonIsOffWithoutAKey(t *testing.T) {
	mux := http.NewServeMux()
	(&MarathonAPI{Registry: marathon.New()}).register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	if code, _ := postBatch(t, ts.URL, "", batch()); code != http.StatusNotFound {
		t.Errorf("code = %d", code)
	}
}

// A marathon is followed over the websocket like any competition, and the data source is never asked about it.
func TestMarathonReachesTheClients(t *testing.T) {
	asked := make(chan string, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { asked <- r.URL.String() }))
	defer upstream.Close()
	cfg := config.Config{
		Upstreams:           []source.Upstream{{DataSourceURL: upstream.URL}},
		DataSourceIntervals: config.Intervals{NotStarted: 3600, MassStart: 0.05, Distance: 3600, Quiet: 3600},
		MaxCompetitions:     2, MaxClientsPerRoom: 10, MaxClients: 10, MaxClients30Days: 10, IdleGrace: 50 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ua := useragent.New("")
	h := hub.New(ctx, cfg, source.NewSet(cfg.Upstreams...), ua)
	registry := marathon.New()
	h.Local = registry
	var logged []string
	api := &MarathonAPI{Registry: registry, Key: "marathon-key", Log: func(_, _ string, m []string) { logged = append(logged, m...) }}
	ts := httptest.NewServer(New(h, Options{PingInterval: time.Hour, Marathon: api}).Handler(ua, nil))
	defer ts.Close()
	defer h.CloseAll()

	code, r := postBatch(t, ts.URL, "marathon-key", batch("{WI,42,Mass Start Final,Mass Start,Test Cup,Testville,Women}", "{D,1,11,999999,Competitor 1,}"))
	if code != http.StatusOK || r.Server != registry.Instance() || r.CompetitionID == "" {
		t.Fatalf("%d %+v", code, r)
	}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws?competitionId="+r.CompetitionID, nil) //nolint:bodyclose // closed by Dial
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	waitFor := func(parts ...string) {
		t.Helper()
	next:
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %v: %v", parts, err)
			}
			for _, p := range parts {
				if !strings.Contains(string(b), p) {
					continue next
				}
			}
			return
		}
	}
	waitFor(`"competitor_update"`, `"Competitor 1"`)
	postBatch(t, ts.URL, "marathon-key", batch("{S,1,1,1,400,31000,31000,False,1,0}"))
	waitFor(`"competitor_update"`, `"laps_count":1`)

	if len(asked) != 0 {
		t.Errorf("the data source was asked for %s", <-asked)
	}
	if got := strings.Join(logged, "\n"); !strings.Contains(got, "{S,1,1,1") || strings.Contains(got, "999999") {
		t.Errorf("log = %s", got)
	}
}

// A forwarder's User-Agent is never sent on to the data source; a visitor's is.
func TestMarathonRoutesAreNotMirrored(t *testing.T) {
	ua := useragent.New("")
	api := &MarathonAPI{Registry: marathon.New(), Key: "marathon-key"}
	ts := httptest.NewServer(New(nil, Options{Marathon: api}).Handler(ua, nil))
	defer ts.Close()
	send := func(method, path, agent string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(batch()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer marathon-key")
		req.Header.Set("User-Agent", agent)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d", method, path, resp.StatusCode)
		}
	}
	send(http.MethodGet, "/healthcheck", "Browser/1.0")
	send(http.MethodGet, "/api/marathon-live-results", "marathon-live-results-forwarder")
	send(http.MethodPost, "/api/marathon-live-results", "marathon-live-results-forwarder")
	if got := ua.Get(); got != "Browser/1.0" {
		t.Errorf("mirrored = %q, want Browser/1.0", got)
	}
}
