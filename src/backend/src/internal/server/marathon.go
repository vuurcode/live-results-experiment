package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/vuurcode/live-results-experiment/backend/internal/marathon"
	"github.com/vuurcode/live-results-experiment/backend/internal/ratelimit"
)

const (
	marathonPath  = "/api/marathon-live-results"
	maxBatchBytes = 1 << 20
)

// MarathonAPI receives marathon timing streams from forwarders, protected by a bearer key of its own:
//
//	GET  /api/marathon-live-results  check the server and the key: {server}
//	POST /api/marathon-live-results  a batch of messages (see marathon.Batch): {competitionId, server}
//
// server identifies the running backend: a forwarder that sees it change sends the current state again.
type MarathonAPI struct {
	Registry *marathon.Registry
	// Log keeps the messages of a batch for debugging, without member numbers; nil keeps nothing.
	Log func(competitionID, session string, messages []string)
	// Key is the bearer token that is required. No marathon is received when it is empty.
	Key string
	// Limiter and ClientIPHeader are as in RecordingsAPI.
	Limiter        *ratelimit.Limiter
	ClientIPHeader string
}

type marathonReply struct {
	CompetitionID string `json:"competitionId,omitempty"`
	Server        string `json:"server"`
}

func (a *MarathonAPI) register(mux *http.ServeMux) {
	if a == nil || a.Key == "" {
		return
	}
	guard := bearer{a.Key, a.Limiter, a.ClientIPHeader}.guard
	mux.HandleFunc("GET "+marathonPath, guard(a.check))
	mux.HandleFunc("POST "+marathonPath, guard(a.receive))
}

func (a *MarathonAPI) check(w http.ResponseWriter, _ *http.Request) {
	reply(w, marathonReply{Server: a.Registry.Instance()})
}

func (a *MarathonAPI) receive(w http.ResponseWriter, req *http.Request) {
	var b marathon.Batch
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxBatchBytes)).Decode(&b); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "batch too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, marathon.ErrBadBatch.Error(), http.StatusBadRequest)
		}
		return
	}
	id, messages, err := a.Registry.Ingest(b)
	switch {
	case errors.Is(err, marathon.ErrTooMany):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		if a.Log != nil {
			a.Log(id, b.Session, messages)
		}
		reply(w, marathonReply{CompetitionID: id, Server: a.Registry.InstanceFor(b.Sender)})
	}
}

func reply(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
