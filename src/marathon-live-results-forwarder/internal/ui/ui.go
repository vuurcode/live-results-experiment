// Package ui is the window of the forwarder: a web page that is served to this computer only.
//
// Any web page the user has open can send requests to this computer, so two things protect it. The Host header must
// name this computer, which a page that reaches it under another name (DNS rebinding) cannot arrange. And every
// request of the API carries a key that is new each time the program starts and that the page does not contain: it is
// in the link the program shows and opens, so that other users and programs of this computer, which can load the page,
// cannot use it.
package ui

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/forwarder"
	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/settings"
)

//go:embed static
var static embed.FS

const keyHeader = "X-Key"

// UI serves the page and its API.
type UI struct {
	forwarder *forwarder.Forwarder
	path      string // of the settings file
	key       string // of the API

	mu       sync.Mutex
	settings settings.Settings
}

// New returns the UI for a forwarder, with the settings kept at path.
func New(f *forwarder.Forwarder, path string) (*UI, error) {
	s, err := settings.Load(path)
	if err != nil {
		return nil, err
	}
	return &UI{forwarder: f, path: path, key: settings.Random(), settings: s}, nil
}

// Link is the address of the page with the key, for the page served at base. Whoever has it controls the forwarder.
func (u *UI) Link(base string) string { return base + "/?key=" + u.key }

// form is what the page shows and sends. The API key goes one way: the page is only told whether there is one.
type form struct {
	SourceHost string `json:"sourceHost"`
	SourcePort int    `json:"sourcePort"`
	Server     string `json:"server"`
	APIKey     string `json:"apiKey,omitempty"` // empty keeps the stored one
	HasAPIKey  bool   `json:"hasApiKey"`
}

type state struct {
	Settings form             `json:"settings"`
	Status   forwarder.Status `json:"status"`
}

// Handler routes the page and the API.
func (u *UI) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", u.file("static/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /app.js", u.file("static/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /style.css", u.file("static/style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /api/state", u.api(u.state))
	mux.HandleFunc("POST /api/connect", u.api(u.connect))
	mux.HandleFunc("POST /api/disconnect", u.api(u.disconnect))
	return protect(mux)
}

// protect refuses requests that are not addressed to this computer by name or address.
func protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = strings.Trim(r.Host, "[]")
		}
		if !settings.IsLoopback(host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (u *UI) api(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(keyHeader)), []byte(u.key)) != 1 ||
			origin != "" && origin != "http://"+r.Host {
			// also what a page opened with the link of before a restart of the forwarder gets
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (u *UI) file(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		b, err := static.ReadFile(name)
		if err != nil {
			http.NotFound(w, nil)
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(b)
	}
}

func (u *UI) state(w http.ResponseWriter, _ *http.Request) {
	u.mu.Lock()
	s := u.settings
	u.mu.Unlock()
	writeJSON(w, http.StatusOK, state{
		Settings: form{SourceHost: s.SourceHost, SourcePort: s.SourcePort, Server: s.Server, HasAPIKey: s.APIKey != ""},
		Status:   u.forwarder.Status(),
	})
}

func (u *UI) connect(w http.ResponseWriter, r *http.Request) {
	var in form
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, "invalid request")
		return
	}
	s, problem := u.apply(in)
	if problem != "" {
		fail(w, http.StatusUnprocessableEntity, problem)
		return
	}
	if err := u.forwarder.Connect(s); err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	u.state(w, r)
}

// apply checks what the user entered and stores it. Nothing changes while the forwarder is not disconnected.
func (u *UI) apply(in form) (settings.Settings, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.forwarder.Status().Phase != forwarder.Disconnected {
		return settings.Settings{}, "disconnect first"
	}
	s := u.settings
	s.SourceHost, s.SourcePort = strings.TrimSpace(in.SourceHost), in.SourcePort
	if s.SourceHost == "" || strings.ContainsAny(s.SourceHost, "/ ") {
		return s, "enter the host name of the source"
	}
	if s.SourcePort < 1 || s.SourcePort > 65535 {
		return s, "the source port must be between 1 and 65535"
	}
	server, err := settings.ServerURL(in.Server)
	if err != nil {
		return s, err.Error()
	}
	key := strings.TrimSpace(in.APIKey)
	switch {
	case key != "":
		s.APIKey = key
	case s.APIKey == "":
		return s, "enter the API key"
	case server != s.Server:
		return s, "enter the API key of this web server" // a stored key goes to the server it was entered for only
	}
	s.Server = server
	if err := settings.Save(u.path, s); err != nil {
		return s, "the settings cannot be saved: " + err.Error()
	}
	u.settings = s
	return s, ""
}

func (u *UI) disconnect(w http.ResponseWriter, r *http.Request) {
	u.forwarder.Disconnect()
	u.state(w, r)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, problem string) {
	writeJSON(w, code, map[string]string{"error": problem})
}
