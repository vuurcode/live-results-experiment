package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSamples(t *testing.T, base, competition string, samples ...string) {
	t.Helper()
	dir := filepath.Join(base, competition)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, s := range samples {
		name := filepath.Join(dir, fmt.Sprintf("%03d.json", i))
		if err := os.WriteFile(name, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newTestServer(t *testing.T, interval time.Duration, expireAfter ...time.Duration) (*httptest.Server, string) {
	t.Helper()
	base := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := config{baseDir: base, interval: interval}
	if len(expireAfter) > 0 {
		cfg.expireAfter = expireAfter[0]
	}
	s := &server{cfg: cfg, ctx: ctx, replays: map[string]*replay{}}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return ts, base
}

func do(t *testing.T, method, url string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), method, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func waitForBody(t *testing.T, url, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, body := do(t, "GET", url); body == want {
			return
		}
		if time.Now().After(deadline) {
			_, body := do(t, "GET", url)
			t.Fatalf("timed out waiting for %q, last body %q", want, body)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReplayStartsOnFirstRequestAndAdvances(t *testing.T) {
	ts, base := newTestServer(t, 30*time.Millisecond)
	writeSamples(t, base, "m1", `{"s":1}`, `{"s":2}`, `{"s":3}`)

	if code, body := do(t, "GET", ts.URL+"/Competition?competitionId=m1"); code != 200 || body != `{"s":1}` {
		t.Fatalf("first request: %d %q, want the first sample", code, body)
	}
	waitForBody(t, ts.URL+"/Competition?competitionId=m1", `{"s":3}`)
	time.Sleep(100 * time.Millisecond)
	if _, body := do(t, "GET", ts.URL+"/Competition?competitionId=m1"); body != `{"s":3}` {
		t.Errorf("last sample not held: %q", body)
	}
}

func TestCompetitionsReplayIndependently(t *testing.T) {
	ts, base := newTestServer(t, time.Hour)
	writeSamples(t, base, "a", `{"m":"a1"}`, `{"m":"a2"}`)
	writeSamples(t, base, "b", `{"m":"b1"}`)

	// Nothing is replayed until a competition is requested; others stay idle.
	if _, body := do(t, "GET", ts.URL+"/Competition?competitionId=a"); body != `{"m":"a1"}` {
		t.Errorf("a: %q", body)
	}
	if _, body := do(t, "GET", ts.URL+"/Competition?competitionId=b"); body != `{"m":"b1"}` {
		t.Errorf("b: %q", body)
	}
	if _, body := do(t, "GET", ts.URL+"/api/matches"); body != `["a","b"]` {
		t.Errorf("competitions: %q", body)
	}
}

func TestRejectsBadAndUnknownCompetitions(t *testing.T) {
	ts, base := newTestServer(t, time.Hour)
	writeSamples(t, base, "ok", `{}`)
	if err := os.MkdirAll(filepath.Join(base, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := map[string]int{
		"":                         400,
		"?competitionId=":          400,
		"?competitionId=..":        400,
		"?competitionId=a/b":       400,
		"?competitionId=%2e%2e%2f": 400,
		"?competitionId=nope":      404,
		"?competitionId=empty":     404,
		"?competitionId=ok":        200,
	}
	for q, want := range cases {
		if code, _ := do(t, "GET", ts.URL+"/Competition"+q); code != want {
			t.Errorf("%q: %d, want %d", q, code, want)
		}
	}
	if _, body := do(t, "GET", ts.URL+"/api/matches"); body != `["ok"]` {
		t.Errorf("competitions should list only competitions with samples: %q", body)
	}
}

func TestSkipsUnparseableSamples(t *testing.T) {
	ts, base := newTestServer(t, 20*time.Millisecond)
	writeSamples(t, base, "m", `not json`, `{"ok":1}`, `{broken`, `{"ok":2}`)
	if _, body := do(t, "GET", ts.URL+"/Competition?competitionId=m"); body != `{"ok":1}` {
		t.Errorf("first valid sample = %q", body)
	}
	waitForBody(t, ts.URL+"/Competition?competitionId=m", `{"ok":2}`)
}

func TestReset(t *testing.T) {
	ts, base := newTestServer(t, 20*time.Millisecond)
	writeSamples(t, base, "m", `{"s":1}`, `{"s":2}`)
	do(t, "GET", ts.URL+"/Competition?competitionId=m")
	waitForBody(t, ts.URL+"/Competition?competitionId=m", `{"s":2}`)

	if code, body := do(t, "POST", ts.URL+"/api/reset?competitionId=m"); code != 200 || !strings.Contains(body, `"reset":true`) {
		t.Fatalf("reset: %d %q", code, body)
	}
	if _, body := do(t, "GET", ts.URL+"/Competition?competitionId=m"); body != `{"s":1}` {
		t.Errorf("after reset: %q, want the first sample", body)
	}
	if code, _ := do(t, "POST", ts.URL+"/api/reset"); code != 200 {
		t.Errorf("reset all: %d", code)
	}
	if code, _ := do(t, "POST", ts.URL+"/api/reset?competitionId=nope"); code != 404 {
		t.Errorf("reset unknown: %d, want 404", code)
	}
}

func TestCatalogEndpoints(t *testing.T) {
	ts, base := newTestServer(t, time.Hour)
	writeSamples(t, base, "m1", `{"name":"Event One"}`)
	_ = os.MkdirAll(filepath.Join(base, "empty"), 0o755) // no samples: not listed

	code, body := do(t, "GET", ts.URL+"/api/venues")
	if code != 200 || !strings.Contains(body, `"SpeedSkating.LongTrack"`) || !strings.Contains(body, `"NED"`) {
		t.Fatalf("venues: %d %s", code, body)
	}
	code, body = do(t, "GET", ts.URL+"/api/competitions")
	if code != 200 {
		t.Fatalf("competitions: %d %s", code, body)
	}
	for _, want := range []string{`"id":"m1"`, `"name":"Event One"`, `"code":"DEV"`, `"id":"mock-tomorrow"`, `"id":"mock-last-week"`, `"id":"mock-other-venue"`, `"id":"mock-later-1"`, `"id":"mock-done-1"`} {
		if !strings.Contains(body, want) {
			t.Errorf("competitions missing %s", want)
		}
	}
	if strings.Contains(body, `"id":"empty"`) {
		t.Error("competition without samples must not be listed")
	}
}

func TestCompetitionExpiresAfterItsLastUpdate(t *testing.T) {
	ts, base := newTestServer(t, 10*time.Millisecond)
	writeSamples(t, base, "m", `{"s":1}`, `{"s":2}`)
	url := ts.URL + "/Competition?competitionId=m"
	do(t, "GET", url)
	waitForBody(t, url, `{"s":2}`)
	time.Sleep(300 * time.Millisecond)
	if _, body := do(t, "GET", url); body != `{"s":2}` {
		t.Fatalf("without an expiry the last sample is held, got %q", body)
	}

	ts2, base2 := newTestServer(t, 10*time.Millisecond, 100*time.Millisecond)
	writeSamples(t, base2, "m", `{"s":1}`, `{"s":2}`)
	url2 := ts2.URL + "/Competition?competitionId=m"
	do(t, "GET", url2)
	waitForBody(t, url2, `{"s":2}`)
	waitForBody(t, url2, `{"s":1}`) // dropped after 100ms without an update: the replay starts over
}

func TestAGeneratedMatchOnRequestIsListedOnceStarted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &server{cfg: config{baseDir: t.TempDir(), interval: time.Hour, matches: 1, generate: true, onRequest: true}, ctx: ctx, replays: map[string]*replay{}}
	s.withGenerated()
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)

	_, body := do(t, "GET", ts.URL+"/api/competitions")
	if strings.Contains(body, `"id":"mock-match-1"`) {
		t.Fatalf("listed before it was started: %s", body)
	}
	code, body := do(t, "POST", ts.URL+"/api/start")
	if code != 200 || body != `{"id":"mock-match-1"}` {
		t.Fatalf("start: %d %s", code, body)
	}
	_, body = do(t, "GET", ts.URL+"/api/competitions")
	if !strings.Contains(body, `"id":"mock-match-1"`) {
		t.Fatalf("not listed once started: %s", body)
	}
	if code, _ = do(t, "POST", ts.URL+"/api/start?competitionId=mock-tomorrow"); code != 404 {
		t.Fatalf("starting a match that is not generated: %d", code)
	}
}

func TestFinishedCompetitionsServeTheirFinalResults(t *testing.T) {
	ts, _ := newTestServer(t, time.Second)
	for _, id := range []string{"mock-done-1", "mock-done-2"} {
		code, body := do(t, "GET", ts.URL+"/Competition?competitionId="+id)
		if code != 200 || !strings.Contains(body, `"success":false`) || !strings.Contains(body, `"races"`) || strings.Contains(body, `"isLive":true`) {
			t.Errorf("%s: %d %.200s", id, code, body)
		}
	}
	if _, body := do(t, "GET", ts.URL+"/Competition?competitionId=mock-later-1"); strings.Contains(body, `"races"`) {
		t.Error("a competition still to come has no results")
	}
}

func TestTheCompetitionsOfTodayStayOnTodayAtAnyHour(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tc := range []struct{ name, now, later, done string }{
		{"midday", "2026-12-01T10:00:00Z", "2026-12-01T11:30:00Z", "2026-12-01T07:00:00Z"},
		{"23:50 in Amsterdam: a start 90 minutes on is moved back", "2026-12-01T22:50:00Z", "2026-12-01T22:59:00Z", "2026-12-01T19:50:00Z"},
		{"00:30 in Amsterdam: an end 3 hours back is moved on", "2026-12-01T23:30:00Z", "2026-12-02T01:00:00Z", "2026-12-01T23:01:00Z"},
	} {
		now := at(tc.now)
		if got := withinToday(now.Add(90*time.Minute), now); !got.Equal(at(tc.later)) {
			t.Errorf("%s: later %s, want %s", tc.name, got.UTC().Format(time.RFC3339), tc.later)
		}
		if got := withinToday(now.Add(-3*time.Hour), now); !got.Equal(at(tc.done)) {
			t.Errorf("%s: done %s, want %s", tc.name, got.UTC().Format(time.RFC3339), tc.done)
		}
	}
}
