// Package fetch polls the live results API for one competition and hands what it gets to a sink.
package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/results"
)

const (
	maxBodyBytes = 64 << 20
	timeout      = 10 * time.Second
)

// Sink receives the data a fetcher gets; a room is one.
type Sink interface {
	// Apply takes the data and reports whether it was held back: a reply that goes back on what was sent is looked at
	// again, even when it is the same as the one before.
	Apply(*results.Processed) (held bool)
	// SetFeed reports what the data source says: "ok", "not_live" or "unavailable".
	SetFeed(state, message string)
}

// UserAgent supplies the User-Agent header for outbound requests; an empty string sends none.
type UserAgent interface {
	Get() string
}

// Fetcher polls the upstream for one competition and feeds its sink.
type Fetcher struct {
	URL string
	// Read, when set, gives the reply instead of a request to URL: the document of a marathon the backend receives itself.
	Read     func() []byte
	Interval func() time.Duration // asked before every wait, so the pace can follow the competition
	Sink     Sink
	UA       UserAgent
	Client   *http.Client
	Log      *slog.Logger
	// Record, when set, gets the replies of a live competition, as the data source sent them.
	Record func([]byte)
	// Final, when set, gives the last results stored for the competition. They are applied when the data source says
	// the competition is not live and sends no results, which is how a competition that is over answers.
	Final func() []byte

	wasLive    bool // whether the previous reply had a live distance
	finalAsked bool // whether the stored final results were looked up, which is done once
	hasData    bool // whether results of this competition were applied, which a reply that says the competition is not live does not replace

	// The reply that was processed last, by hash: the replies are large and mostly unchanged between two polls, so a
	// reply that hashes the same is not decoded, processed or recorded again.
	last     [sha256.Size]byte
	haveLast bool
	feed     feedState
}

type feedState struct{ state, message string }

// reply asks the data source for the competition.
func (f *Fetcher) reply(ctx context.Context) (body []byte, contentType string, err error) {
	if f.Read != nil {
		return f.Read(), "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return nil, "", err
	}
	if ua := f.UA.Get(); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", &statusError{code: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header)}
	}

	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	return body, resp.Header.Get("Content-Type"), err
}

func (f *Fetcher) once(ctx context.Context) error {
	body, contentType, err := f.reply(ctx)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	if f.haveLast && sum == f.last {
		// only the feed state needs restoring, for when failures in between had marked the feed unavailable
		f.Sink.SetFeed(f.feed.state, f.feed.message)
		return nil
	}
	var raw results.RawData
	if err := json.Unmarshal(body, &raw); err != nil {
		return fmt.Errorf("decode (content type %q): %w", contentType, err)
	}
	// A recording holds what is live, plus the reply that follows the last live one, which has the final results.
	live := raw.Live()
	if f.Record != nil && (live || f.wasLive) {
		f.Record(body)
	}
	f.wasLive = live
	f.feed = feedState{"ok", ""}
	held := false
	if raw.Success != nil && !*raw.Success {
		// once the competition is over the source answers without results; the last results stay for those who look afterwards
		f.feed = feedState{"not_live", raw.ErrorMessage}
		if !f.hasData {
			held = f.Sink.Apply(results.Process(f.withFinal(&raw)))
		}
	} else {
		held = f.Sink.Apply(results.Process(&raw))
		f.hasData = true
	}
	f.Sink.SetFeed(f.feed.state, f.feed.message)
	f.last, f.haveLast = sum, !held
	return nil
}

// withFinal returns raw, or the stored final results when raw has none and there are any.
func (f *Fetcher) withFinal(raw *results.RawData) *results.RawData {
	if len(raw.Distances) > 0 || f.Final == nil || f.finalAsked {
		return raw
	}
	f.finalAsked = true
	var stored results.RawData
	if b := f.Final(); b == nil || json.Unmarshal(b, &stored) != nil || len(stored.Distances) == 0 {
		return raw
	}
	stored.Success, stored.ErrorMessage = raw.Success, raw.ErrorMessage
	f.hasData = true
	return &stored
}

// Run fetches until ctx ends, waiting Interval() between fetches and longer while the data source keeps failing.
func (f *Fetcher) Run(ctx context.Context) {
	f.Log.Debug("Fetch loop started", "url", f.URL, "interval", f.Interval())
	defer f.Log.Debug("Fetch loop stopped")
	failures := 0
	for {
		var retryAfter time.Duration
		if err := f.once(ctx); err == nil {
			failures = 0
		} else if !errors.Is(err, context.Canceled) {
			// a data source that keeps failing is asked less and less often, and its failures are not logged every time
			if failures%logEveryFailures == 0 {
				f.Log.Error("Error fetching data", "err", err, "failures", failures+1)
			}
			failures++
			var se *statusError
			if errors.As(err, &se) {
				retryAfter = se.retryAfter
			}
			f.Sink.SetFeed("unavailable", "") // details stay in the log: they can name the data source
		}
		wait := time.NewTimer(fetchDelay(f.Interval(), failures, retryAfter, randomJitter()))
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
	}
}
