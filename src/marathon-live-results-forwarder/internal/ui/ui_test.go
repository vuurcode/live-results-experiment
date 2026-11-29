package ui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/forwarder"
	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/settings"
)

func newUI(t *testing.T) (*httptest.Server, *UI) {
	t.Helper()
	u, err := New(forwarder.New(forwarder.Timing{}, nil), filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(u.Handler())
	t.Cleanup(ts.Close)
	return ts, u
}

func do(t *testing.T, method, url, body string, header map[string]string, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A user or program of this computer that knows only the port gets the page, which has nothing that opens the API.
func TestOnlyTheLinkGivesAccess(t *testing.T) {
	ts, u := newUI(t)
	if want := ts.URL + "/?key=" + u.key; u.Link(ts.URL) != want || len(u.key) != 32 {
		t.Fatalf("link = %s", u.Link(ts.URL))
	}
	for _, path := range []string{"/", "/?key=" + u.key, "/app.js", "/style.css"} {
		if code, body := do(t, http.MethodGet, ts.URL+path, "", nil, ""); code != http.StatusOK || strings.Contains(body, u.key) {
			t.Errorf("%s: %d, or it has the key", path, code)
		}
	}
	for _, path := range []string{"/api/state", "/api/state?key=" + u.key} {
		if code, _ := do(t, http.MethodGet, ts.URL+path, "", nil, ""); code != http.StatusForbidden {
			t.Errorf("%s without the header: %d", path, code)
		}
	}
	for _, path := range []string{"/api/connect", "/api/disconnect"} {
		if code, _ := do(t, http.MethodPost, ts.URL+path, "{}", nil, ""); code != http.StatusForbidden {
			t.Errorf("%s: %d", path, code)
		}
	}
	if code, _ := do(t, http.MethodGet, ts.URL+"/api/state", "", map[string]string{keyHeader: u.key}, ""); code != http.StatusOK {
		t.Errorf("state: %d", code)
	}
	if _, other := newUI(t); other.key == u.key {
		t.Error("the key is the same at the next start")
	}
}

func TestOtherPagesAreKeptOut(t *testing.T) {
	ts, u := newUI(t)
	good := map[string]string{keyHeader: u.key}
	for name, c := range map[string]struct {
		path, host string
		header     map[string]string
	}{
		"no key":               {"/api/state", "", nil},
		"wrong key":            {"/api/state", "", map[string]string{keyHeader: "x"}},
		"another origin":       {"/api/state", "", map[string]string{keyHeader: u.key, "Origin": "http://evil.example"}},
		"another name":         {"/api/state", "evil.example:50080", good},
		"page by another name": {"/", "evil.example:50080", nil},
	} {
		if code, body := do(t, http.MethodGet, ts.URL+c.path, "", c.header, c.host); code != http.StatusForbidden || strings.Contains(body, u.key) {
			t.Errorf("%s: %d", name, code)
		}
	}
}

func TestSettingsAreCheckedAndTheKeyStaysHere(t *testing.T) {
	ts, u := newUI(t)
	post := func(body string) (int, string) {
		return do(t, http.MethodPost, ts.URL+"/api/connect", body, map[string]string{keyHeader: u.key}, "")
	}
	for body, want := range map[string]string{
		`{"sourceHost":"","sourcePort":50000,"server":"localhost:1","apiKey":"k"}`:            "source",
		`{"sourceHost":"localhost","sourcePort":0,"server":"localhost:1","apiKey":"k"}`:       "port",
		`{"sourceHost":"localhost","sourcePort":50000,"server":"","apiKey":"k"}`:              "web server",
		`{"sourceHost":"localhost","sourcePort":50000,"server":"localhost:1","apiKey":""}`:    "API key",
		`{"sourceHost":"localhost","sourcePort":50000,"server":"http://a.test","apiKey":"k"}`: "https",
	} {
		if code, got := post(body); code != http.StatusUnprocessableEntity || !strings.Contains(got, want) {
			t.Errorf("%s: %d %s", body, code, got)
		}
	}
	// nothing listens on port 1: the settings are stored, connecting fails
	if code, got := post(`{"sourceHost":"localhost","sourcePort":50000,"server":"localhost:1","apiKey":"top-secret"}`); code != http.StatusBadGateway {
		t.Fatalf("%d %s", code, got)
	}
	if s, err := settings.Load(u.path); err != nil || s.APIKey != "top-secret" || s.Server != "http://localhost:1" {
		t.Errorf("stored %+v, %v", s, err)
	}
	_, state := do(t, http.MethodGet, ts.URL+"/api/state", "", map[string]string{keyHeader: u.key}, "")
	if strings.Contains(state, "top-secret") || !strings.Contains(state, `"hasApiKey":true`) {
		t.Errorf("state = %s", state)
	}
	// the stored key is used for the same server, and never sent to another one
	if code, _ := post(`{"sourceHost":"localhost","sourcePort":50000,"server":"localhost:1"}`); code != http.StatusBadGateway {
		t.Errorf("same server: %d", code)
	}
	if code, got := post(`{"sourceHost":"localhost","sourcePort":50000,"server":"localhost:2"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("other server: %d %s", code, got)
	}
}
