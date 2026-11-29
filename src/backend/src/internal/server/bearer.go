package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/vuurcode/live-results-experiment/backend/internal/ratelimit"
)

// bearer protects routes with a bearer key.
type bearer struct {
	key            string
	limiter        *ratelimit.Limiter // of requests without the right key; nil means no limit
	clientIPHeader string             // see clientKey
}

// guard checks the key; a request without the right one is rate limited per client address, so guessing the key is slow
// while a client with the key is never refused for asking too often.
func (b bearer) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !b.authorized(req) {
			if b.limiter != nil {
				release, wait, ok := b.limiter.Acquire(clientKey(req, b.clientIPHeader))
				if !ok {
					w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
					http.Error(w, "too many requests", http.StatusTooManyRequests)
					return
				}
				release()
			}
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, req)
	}
}

// authorized compares the bearer token with the key in constant time (over hashes, so the length does not leak).
func (b bearer) authorized(req *http.Request) bool {
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	got, want := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(b.key))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}
