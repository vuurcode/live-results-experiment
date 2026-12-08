package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/catalog"
	"github.com/vuurcode/live-results-experiment/backend/internal/ratelimit"
	"github.com/vuurcode/live-results-experiment/backend/internal/recorder"
)

// RecordingsAPI serves the stored recordings, protected by a bearer key:
//
//	GET    /api/recordings       list: [{id, state, snapshots, bytes, modified}]
//	GET    /api/recordings/{id}  download as a gzipped tar that extracts to <id>/<snapshot>.json
//	DELETE /api/recordings/{id}  delete, also a recording that is still going
//
// With Inject set it also serves, under the same key:
//
//	PUT    /api/competitions/today/{id}  add a competition to today's list by id, 204 when it is live, 422 when not
type RecordingsAPI struct {
	Store *recorder.Store
	// Inject adds the competition to the list when the data source says it is live; ErrBadID and ErrNotLive (from the
	// catalog package) map to 400 and 422. Nil leaves the route out.
	Inject func(ctx context.Context, id string) error
	// Key is the bearer token that is required. The API is not served when it is empty.
	Key string
	// Limiter limits the requests per client address that do not carry the right key; nil means no limit.
	Limiter *ratelimit.Limiter
	// ClientIPHeader names the request header that carries the client address behind a proxy; see clientKey.
	ClientIPHeader string
}

func (a *RecordingsAPI) register(mux *http.ServeMux) {
	if a == nil || a.Key == "" {
		return
	}
	guard := bearer{a.Key, a.Limiter, a.ClientIPHeader}.guard
	if a.Store != nil {
		mux.HandleFunc("GET /api/recordings", guard(a.list))
		mux.HandleFunc("GET /api/recordings/{id}", guard(a.download))
		mux.HandleFunc("DELETE /api/recordings/{id}", guard(a.remove))
	}
	if a.Inject != nil {
		mux.HandleFunc("PUT /api/competitions/today/{id}", guard(a.inject))
	}
}

func (a *RecordingsAPI) inject(w http.ResponseWriter, req *http.Request) {
	switch err := a.Inject(req.Context(), req.PathValue("id")); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, catalog.ErrBadID):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, catalog.ErrNotLive):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		http.Error(w, "cannot check the competition", http.StatusBadGateway)
	}
}

func (a *RecordingsAPI) list(w http.ResponseWriter, _ *http.Request) {
	infos, err := a.Store.List()
	if err != nil {
		http.Error(w, "cannot list the recordings", http.StatusInternalServerError)
		return
	}
	reply(w, infos)
}

func (a *RecordingsAPI) download(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id")
	if !a.exists(w, id) {
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.tar.gz"`)
	_ = a.Store.Write(w, id) // the status is out once the body starts; a broken download shows as a truncated archive
}

func (a *RecordingsAPI) remove(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id")
	if !a.exists(w, id) {
		return
	}
	remove := func() error { return a.Store.Delete(id) }
	if q := req.URL.Query(); q.Has("bytes") || q.Has("modified") {
		size, serr := strconv.ParseInt(q.Get("bytes"), 10, 64)
		modified, merr := time.Parse(time.RFC3339Nano, q.Get("modified"))
		if serr != nil || merr != nil {
			http.Error(w, "bytes and modified must be those of the list", http.StatusBadRequest)
			return
		}
		remove = func() error { return a.Store.DeleteUnchanged(id, size, modified) }
	}
	switch err := remove(); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, recorder.ErrChanged):
		http.Error(w, err.Error(), http.StatusPreconditionFailed)
	default:
		http.Error(w, "cannot delete the recording", http.StatusInternalServerError)
	}
}

// exists answers 400 or 404 and returns false when there is no recording under id.
func (a *RecordingsAPI) exists(w http.ResponseWriter, id string) bool {
	if err := a.Store.Exists(id); err != nil {
		if errors.Is(err, recorder.ErrBadID) {
			http.Error(w, err.Error(), http.StatusBadRequest)
		} else {
			http.Error(w, err.Error(), http.StatusNotFound)
		}
		return false
	}
	return true
}
