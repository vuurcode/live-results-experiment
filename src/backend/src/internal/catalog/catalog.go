// Package catalog lists the venues and competitions of the venue country and discipline, and says which are over.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // the scratch container has no zoneinfo; competitions carry their own time zone

	"github.com/vuurcode/live-results-experiment/backend/internal/config"
	"github.com/vuurcode/live-results-experiment/backend/internal/marathon"
	"github.com/vuurcode/live-results-experiment/backend/internal/source"
)

const maxBodyBytes = 64 << 20

// Ids end up in an outbound URL, so only a conservative charset is accepted.
var idRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidID reports whether id may be used as a competition id.
func ValidID(id string) bool { return idRe.MatchString(id) }

// UserAgent supplies the User-Agent header for outbound requests; an empty string sends none.
type UserAgent interface {
	Get() string
}

// A venue is kept by code only; venue codes repeat across disciplines, so the
// discipline filter is what makes the code unique.
type venue struct {
	Code string `json:"code"`
	Name string `json:"name"`
	City string `json:"city"`
}

// competition is one competition as shown to clients. Only these fields are decoded
// from the upstream, so nothing else (contacts, payment settings) is ever held.
type competition struct {
	ID              string `json:"id"`
	Code            string `json:"code"`
	Name            string `json:"name"`
	Start           string `json:"start"`
	End             string `json:"end,omitempty"`
	Extra           string `json:"extra,omitempty"`
	AllowToSendLive bool   `json:"allowToSendLive"`
	Venue           venue  `json:"venue"`
	Source          string `json:"source,omitempty"` // "marathon" for a competition the backend receives itself

	zone *time.Location
	from time.Time
	to   time.Time
}

type rawVenue struct {
	Address struct {
		City        string `json:"city"`
		CountryCode string `json:"countryCode"`
	} `json:"address"`
	Name       string `json:"name"`
	Code       string `json:"code"`
	Discipline string `json:"discipline"`
}

type rawCompetition struct {
	Venue struct {
		Code string `json:"code"`
	} `json:"venue"`
	Code            string    `json:"code"`
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Extra           *string   `json:"extra"`
	AllowToSendLive bool      `json:"allowToSendLive"`
	Discipline      string    `json:"discipline"`
	TimeZone        string    `json:"timeZone"`
	Starts          time.Time `json:"starts"`
	Ends            time.Time `json:"ends"`
}

// windowsZones maps the Windows zone names the upstream uses to IANA names.
// Names that are already IANA ids load directly.
var windowsZones = map[string]string{
	"UTC":                            "UTC",
	"GMT Standard Time":              "Europe/London",
	"W. Europe Standard Time":        "Europe/Amsterdam",
	"Central Europe Standard Time":   "Europe/Budapest",
	"Central European Standard Time": "Europe/Warsaw",
	"Romance Standard Time":          "Europe/Paris",
	"E. Europe Standard Time":        "Europe/Chisinau",
	"FLE Standard Time":              "Europe/Kiev",
	"GTB Standard Time":              "Europe/Bucharest",
	"Russian Standard Time":          "Europe/Moscow",
	"Mountain Standard Time":         "America/Denver",
	"Central Standard Time":          "America/Chicago",
	"Eastern Standard Time":          "America/New_York",
	"Pacific Standard Time":          "America/Los_Angeles",
}

func loadZone(competition, name string) *time.Location {
	if iana, ok := windowsZones[name]; ok {
		name = iana
	} else if name == "undefined" || strings.HasPrefix(name, "W. Europe") {
		// the upstream sends the text "undefined" for some competitions and may name the Dutch zone with another suffix;
		// the dashboard only lists Dutch venues
		name = "Europe/Amsterdam"
	}
	if loc, err := time.LoadLocation(name); err == nil && name != "" {
		return loc
	}
	slog.Warn("Unknown time zone, using UTC", "competition", competition, "zone", name)
	return time.UTC
}

// expired reports whether the competition started longer than retention ago, so its data is no longer served. A
// competition of several days counts from the start of its last day. A competition that has not ended yet and a zero
// retention never expire.
func (m *competition) expired(now time.Time, retention time.Duration) bool {
	if retention <= 0 || m.from.IsZero() || m.to.After(now) {
		return false
	}
	begin := m.from
	if lastDay := localDay(m.to, m.zone); lastDay.After(localDay(m.from, m.zone)) {
		begin = time.Date(lastDay.Year(), lastDay.Month(), lastDay.Day(), 0, 0, 0, 0, m.zone)
	}
	return now.After(begin.Add(retention))
}

func (m *competition) active(now time.Time) bool {
	return m.window(now) != windowPast
}

type window int

const (
	windowPast   window = iota // more than a day after the competition ended
	windowAfter                // the day after the competition ended (still kept)
	windowToday                // a day of the competition
	windowFuture               // before the competition
)

// window places the competition relative to now in the competition's own time zone. A competition
// is kept until the local day after it ends, then dropped.
func (m *competition) window(now time.Time) window {
	y, mo, d := now.In(m.zone).Date()
	today := time.Date(y, mo, d, 0, 0, 0, 0, time.UTC)
	first := localDay(m.from, m.zone)
	last := localDay(m.to, m.zone)
	switch {
	case today.After(last.AddDate(0, 0, 1)):
		return windowPast
	case today.After(last):
		return windowAfter
	case today.Before(first):
		return windowFuture
	default:
		return windowToday
	}
}

func localDay(t time.Time, loc *time.Location) time.Time {
	y, mo, d := t.In(loc).Date()
	return time.Date(y, mo, d, 0, 0, 0, 0, time.UTC)
}

// liveLookahead is how far ahead of its start a competition is still asked whether it is live, for a competition that
// goes live on another day than the list says.
const liveLookahead = 7 * 24 * time.Hour

// maxCacheAge caps how long competitions are kept before they are fetched again, whatever the TTL says.
const maxCacheAge = time.Hour

// venuesCacheAge is how long venues are kept: they practically never change.
const venuesCacheAge = 365 * 24 * time.Hour

// pushedSource marks the pushed competitions in the list.
const pushedSource = "marathon"

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// pushedCompetition is a competition the backend receives itself as the list has it.
func pushedCompetition(p marathon.Competition) *competition {
	city := p.Place
	if city == "" {
		city = "Marathon"
	}
	return &competition{
		ID: p.ID, Code: p.ID, Name: p.Name, Source: pushedSource,
		Start: p.Start.UTC().Format(time.RFC3339), zone: time.UTC, from: p.Start, to: p.Start,
		Venue: venue{Code: pushedSource + "-" + slugRe.ReplaceAllString(strings.ToLower(city), "-"), Name: city, City: city},
	}
}

func (c *Catalog) pushedList() []marathon.Competition {
	if c.Pushed == nil {
		return nil
	}
	return c.Pushed()
}

func (c *Catalog) findPushed(id string) (marathon.Competition, bool) {
	for _, p := range c.pushedList() {
		if p.ID == id {
			return p, true
		}
	}
	return marathon.Competition{}, false
}

// Catalog merges the competitions of the upstreams of a source set. Per upstream it fetches the venues at most once a
// year and the competitions at most once per TTL (never more than an hour), both lazily on first use. A failed
// refresh keeps serving the old data.
type Catalog struct {
	// Pushed gives the competitions the backend receives itself, which no upstream lists; each is in the list of today
	// as long as it is given. Nil means there are none. Set it before the catalog is used.
	Pushed func() []marathon.Competition

	set        *source.Set
	upstreams  []*upstream
	country    string
	discipline string
	ttl        time.Duration
	retention  time.Duration // see competition.expired
	ua         UserAgent
	client     *http.Client
	now        func() time.Time

	demoMu sync.Mutex // one start of the demo at a time, and its answer reused for demoCooldown
	demoID string
	demoAt time.Time

	liveMu sync.Mutex
	live   map[string]liveState // what the data source said last, per competition id
	asking map[string]*liveCall // the requests under way

	mu           sync.Mutex
	competitions []*competition
	known        map[string]*competition // every competition of the venues, also those no longer listed
	owners       map[string]int          // the upstream that lists each known competition
	pulled       map[string]*pulledCompetition
	fetchedAt    time.Time
	lastFailed   time.Time
}

// upstream is what the catalog holds of one upstream; a failed fetch leaves it as it was.
type upstream struct {
	base         *url.URL
	venues       map[string]venue
	venuesAt     time.Time
	competitions []*competition // every competition of the venues
}

const retryAfterFailure = 30 * time.Second

// pullGrace is how long a competition that the upstream stopped listing is still checked with the data source, counted
// from the last time it was live (or from the moment it was pulled), so a competition that is running does not vanish
// from the list because the upstream removed it or the data source answered badly once.
const pullGrace = time.Hour

// pulledCompetition is a competition that an upstream listed earlier and no longer does.
type pulledCompetition struct {
	*competition
	owner  int       // the upstream that listed it
	liveAt time.Time // when it was last live, else when it was pulled
	// injected marks a competition that was added by hand (see Inject); it is kept also while the list carries it, so
	// it is probed whatever day the list places it on.
	injected bool
}

// liveTTL is how long what the data source said about a competition is reused, so the list costs the data source at
// most one request per competition per period however often it is asked for.
const liveTTL = 30 * time.Second

// liveCall is a request for the live state that callers can wait for.
type liveCall struct {
	done chan struct{}
	live bool
}

type liveState struct {
	live bool
	at   time.Time
}

// New returns a catalog for the competitions lists of the set's upstreams.
func New(cfg config.Config, set *source.Set, ua UserAgent) (*Catalog, error) {
	c := &Catalog{
		set: set, country: cfg.VenueCountry, discipline: cfg.VenueDiscipline, ttl: min(cfg.CatalogTTL, maxCacheAge), retention: cfg.DataRetention,
		ua: ua, client: &http.Client{}, now: time.Now, live: map[string]liveState{}, pulled: map[string]*pulledCompetition{}, asking: map[string]*liveCall{},
	}
	for _, u := range set.Upstreams() {
		base, err := url.Parse(u.CatalogURL)
		if err != nil || base.Scheme == "" || base.Host == "" {
			return nil, fmt.Errorf("invalid match info base URL %q", u.CatalogURL)
		}
		c.upstreams = append(c.upstreams, &upstream{base: base})
	}
	set.SetLister(c.refresh)
	return c, nil
}

func (c *Catalog) getJSON(ctx context.Context, base *url.URL, path string, out any) error {
	u := *base
	u.Path = strings.TrimRight(u.Path, "/") + path
	return c.getURL(ctx, u.String(), path, out)
}

// getURL decodes the JSON at target; what names the request in errors.
func (c *Catalog) getURL(ctx context.Context, target, what string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	if ua := c.ua.Get(); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", what, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(out); err != nil {
		return fmt.Errorf("%s: decode: %w", what, err)
	}
	return nil
}

func (c *Catalog) loadVenues(ctx context.Context, u *upstream) error {
	var raw []rawVenue
	if err := c.getJSON(ctx, u.base, "/api/venues", &raw); err != nil {
		return err
	}
	venues := map[string]venue{}
	for _, v := range raw {
		if v.Code != "" && v.Address.CountryCode == c.country && v.Discipline == c.discipline {
			venues[v.Code] = venue{Code: v.Code, Name: v.Name, City: v.Address.City}
		}
	}
	u.venues = venues
	u.venuesAt = c.now()
	slog.Info("Venues loaded", "upstream", u.base.Host, "venues", len(venues), "country", c.country, "discipline", c.discipline)
	return nil
}

func (c *Catalog) loadCompetitions(ctx context.Context, u *upstream) error {
	var raw []rawCompetition
	if err := c.getJSON(ctx, u.base, "/api/competitions", &raw); err != nil {
		return err
	}
	var competitions []*competition
	for i := range raw {
		r := &raw[i]
		v, ok := u.venues[r.Venue.Code]
		if !ok || r.Discipline != c.discipline || !ValidID(r.ID) {
			continue
		}
		m := &competition{
			ID: r.ID, Code: r.Code, Name: r.Name, AllowToSendLive: r.AllowToSendLive, Venue: v,
			Start: r.Starts.UTC().Format(time.RFC3339), zone: loadZone(r.ID, r.TimeZone), from: r.Starts, to: r.Ends,
		}
		if r.Extra != nil {
			m.Extra = *r.Extra
		}
		if !r.Ends.IsZero() {
			m.End = r.Ends.UTC().Format(time.RFC3339)
		} else {
			m.to = r.Starts
		}
		competitions = append(competitions, m)
	}
	u.competitions = competitions
	slog.Info("Competitions loaded", "upstream", u.base.Host, "competitions", len(competitions), "of", len(raw))
	return nil
}

// refresh brings the cache up to date if needed. Callers hold no lock.
func (c *Catalog) refresh(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !c.fetchedAt.IsZero() && now.Sub(c.fetchedAt) < c.ttl {
		return nil
	}
	if !c.lastFailed.IsZero() && now.Sub(c.lastFailed) < retryAfterFailure {
		if c.fetchedAt.IsZero() {
			return errors.New("catalog unavailable, retrying shortly")
		}
		return nil // stale data is better than none
	}
	// the fetch is shared by every waiting caller, so one caller disconnecting must not cancel it
	err := c.reload(context.WithoutCancel(ctx))
	if err != nil {
		c.lastFailed = now
		slog.Error("Catalog refresh failed", "err", err)
		if c.fetchedAt.IsZero() {
			return err
		}
		return nil
	}
	c.lastFailed = time.Time{}
	return nil
}

// reload refreshes every upstream and merges their competitions; an upstream that fails keeps what it had. It fails
// when none could be refreshed.
func (c *Catalog) reload(ctx context.Context) error {
	var errs []error
	for _, u := range c.upstreams {
		err := c.loadUpstream(ctx, u)
		if err != nil {
			slog.Error("Upstream refresh failed", "upstream", u.base.Host, "err", err)
			errs = append(errs, err)
		}
	}
	if len(errs) == len(c.upstreams) {
		return errors.Join(errs...)
	}
	c.merge()
	return nil
}

func (c *Catalog) loadUpstream(ctx context.Context, u *upstream) error {
	if u.venues == nil || c.now().Sub(u.venuesAt) >= venuesCacheAge {
		if err := c.loadVenues(ctx, u); err != nil {
			if u.venues == nil {
				return err
			}
			slog.Warn("Venues refresh failed, keeping the earlier ones", "upstream", u.base.Host, "err", err)
		}
	}
	return c.loadCompetitions(ctx, u)
}

// merge combines the competitions of the upstreams, the first upstream winning when two list the same id, and tells the
// source set which upstream lists what.
func (c *Catalog) merge() {
	now := c.now()
	known := map[string]*competition{}
	owner := map[string]int{}
	var listed []*competition
	for i, u := range c.upstreams {
		for _, m := range u.competitions {
			if _, dup := known[m.ID]; dup {
				continue
			}
			known[m.ID] = m
			owner[m.ID] = i
			if m.active(now) {
				listed = append(listed, m)
			}
		}
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].from.Before(listed[j].from) })
	// a competition that was listed before and no longer is stays known while the data source says it is live
	for id, m := range c.known {
		if _, still := known[id]; !still && c.pulled[id] == nil {
			c.pulled[id] = &pulledCompetition{competition: m, owner: c.owners[id], liveAt: now}
		}
	}
	for id, p := range c.pulled {
		_, back := known[id]
		if (back && !p.injected) || now.Sub(p.liveAt) > pullGrace {
			delete(c.pulled, id)
			continue
		}
		if back {
			continue
		}
		known[id] = p.competition
		owner[id] = p.owner
	}
	c.competitions = listed
	c.known = known
	c.owners = owner
	c.fetchedAt = now
	c.set.SetOwners(owner)
}

// ended reports whether id is a competition that is over for good: it expired (see competition.expired) or ended more
// than a day ago. An id the catalog has never seen is not ended: it may be a competition the list does not carry.
// Ended reports whether a competition is over for good.
func (c *Catalog) Ended(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.known[id]
	if !ok || (m.window(c.now()) != windowPast && !m.expired(c.now(), c.retention)) {
		return false
	}
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	return !c.live[id].live // a competition the data source says is live is not over, whatever the list says
}

// Today is listToday plus the pushed competitions, which are listed also while no upstream list can be had.
func (c *Catalog) Today(ctx context.Context) ([]*competition, error) {
	out, err := c.listToday(ctx)
	pushed := c.pushedList()
	if err != nil && len(pushed) == 0 {
		return nil, err
	}
	if out == nil {
		out = []*competition{}
	}
	for _, p := range pushed {
		out = append(out, pushedCompetition(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].from.Before(out[j].from) })
	return out, nil
}

// listToday lists the competitions whose local days include today, including those that have not started yet, plus every
// competition of the list the data source says is live, also when the list places it on another day.
func (c *Catalog) listToday(ctx context.Context) ([]*competition, error) {
	if err := c.refresh(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	now := c.now()
	out := []*competition{}
	var others []*competition
	for _, m := range c.competitions {
		switch w := m.window(now); {
		case w == windowToday && !m.expired(now, c.retention):
			out = append(out, m)
		case w != windowFuture || m.from.Sub(now) <= liveLookahead:
			others = append(others, m)
		}
	}
	seen := map[string]bool{}
	for _, m := range out {
		seen[m.ID] = true
	}
	for _, m := range others {
		seen[m.ID] = true
	}
	for _, p := range c.pulled {
		if !seen[p.ID] {
			others = append(others, p.competition)
		}
	}
	c.mu.Unlock()

	live := make([]bool, len(others))
	var wg sync.WaitGroup
	for i, m := range others {
		wg.Add(1)
		go func() {
			defer wg.Done()
			live[i] = c.isLive(ctx, m.ID)
		}()
	}
	wg.Wait()
	c.mu.Lock()
	for i, m := range others {
		if live[i] {
			out = append(out, m)
			if p, ok := c.pulled[m.ID]; ok {
				p.liveAt = c.now()
			}
		}
	}
	c.mu.Unlock()
	sort.SliceStable(out, func(i, j int) bool { return out[i].from.Before(out[j].from) })
	return out, nil
}

// Period returns the start and end of a known competition, as the list gives them; ok is false for an id the catalog
// has not seen.
func (c *Catalog) Period(id string) (start, end string, ok bool) {
	if p, found := c.findPushed(id); found {
		return pushedCompetition(p).Start, "", true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m, found := c.known[id]
	if !found {
		return "", "", false
	}
	return m.Start, m.End, true
}

// TodayIDs lists the ids of the competitions of today, see Today.
func (c *Catalog) TodayIDs(ctx context.Context) ([]string, error) {
	list, err := c.Today(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(list))
	for _, m := range list {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// isLive asks the data source whether the competition is live: it answers and does not say otherwise. A failed
// request counts as not live. The answer is reused for liveTTL, and callers that arrive while it is being asked share
// that one request, so the data source sees one request per competition however many callers there are.
func (c *Catalog) isLive(ctx context.Context, id string) bool {
	if marathon.IsID(id) { // never asked of the data source, also when it is not or no longer listed
		p, ok := c.findPushed(id)
		return ok && p.Live
	}
	c.liveMu.Lock()
	if st, ok := c.live[id]; ok && c.now().Sub(st.at) < liveTTL {
		c.liveMu.Unlock()
		return st.live
	}
	if call, ok := c.asking[id]; ok {
		c.liveMu.Unlock()
		<-call.done
		return call.live
	}
	call := &liveCall{done: make(chan struct{})}
	c.asking[id] = call
	c.liveMu.Unlock()

	// the answer is shared by every caller, so one caller disconnecting must not turn it into "not live"
	call.live = c.probe(context.WithoutCancel(ctx), id)
	c.liveMu.Lock()
	c.live[id] = liveState{live: call.live, at: c.now()}
	delete(c.asking, id)
	c.liveMu.Unlock()
	close(call.done)
	return call.live
}

func (c *Catalog) probe(ctx context.Context, id string) bool {
	feed, err := c.set.FeedURL(id)
	if err != nil {
		return false
	}
	live, _, _ := c.probeURL(ctx, feed)
	return live
}

// probeURL asks the data source at feed whether its competition is live and what name it gives it. A failed request
// is an error, not an answer.
func (c *Catalog) probeURL(ctx context.Context, feed string) (live bool, name string, err error) {
	var raw struct {
		Success *bool   `json:"success"` // false when the competition is not live; absent in older payloads
		Name    *string `json:"name"`
	}
	if err := c.getURL(ctx, feed, "live results", &raw); err != nil {
		return false, "", err
	}
	if raw.Name != nil {
		name = *raw.Name
	}
	return raw.Success == nil || *raw.Success, name, nil
}

// ErrNotLive is returned by Inject for a competition the data source does not say is live.
var ErrNotLive = errors.New("the data source does not say that the competition is live")

// ErrBadID is returned by Inject for an id that is not a valid competition id.
var ErrBadID = errors.New("invalid competition id")

// Inject adds a competition to the list by its id, also one the list of the match source does not carry. The data
// source is asked right away (not from the cache) and the competition is only added when it says that it is live; a
// data source that cannot be reached is an error, not "not live". An id no list carries is looked up at each upstream
// in turn and belongs to the first that says it is live. An injected competition stays in the list while it is live
// and for pullGrace after it was last seen live.
func (c *Catalog) Inject(ctx context.Context, id string) error {
	if !ValidID(id) {
		return ErrBadID
	}
	if marathon.IsID(id) {
		return ErrNotLive // while it is live it is listed without being pulled in
	}
	if err := c.refresh(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	m, owner := c.known[id], c.owners[id]
	c.mu.Unlock()

	candidates := []int{owner}
	if m == nil {
		candidates = candidates[:0]
		for i := range c.set.Upstreams() {
			candidates = append(candidates, i)
		}
	}
	var live bool
	var name string
	var failed error
	for _, i := range candidates {
		feed, err := c.set.Upstreams()[i].FeedURL(id)
		if err == nil {
			var l bool
			var n string
			if l, n, err = c.probeURL(ctx, feed); err == nil && l {
				live, name, owner = true, n, i
				break
			}
		}
		failed = errors.Join(failed, err)
	}
	if !live {
		if failed != nil {
			return failed
		}
		c.liveMu.Lock()
		c.live[id] = liveState{live: false, at: c.now()}
		c.liveMu.Unlock()
		return ErrNotLive
	}
	c.liveMu.Lock()
	c.live[id] = liveState{live: true, at: c.now()}
	c.liveMu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if m == nil {
		if name == "" {
			name = id
		}
		m = &competition{ID: id, Code: id, Name: name, Start: now.UTC().Format(time.RFC3339), zone: time.UTC, from: now, to: now}
		c.known[id] = m
		owners := make(map[string]int, len(c.owners)+1)
		maps.Copy(owners, c.owners)
		owners[id] = owner
		c.owners = owners
		c.set.SetOwners(owners)
	}
	c.pulled[id] = &pulledCompetition{competition: m, owner: owner, liveAt: now, injected: true}
	return nil
}

// forgetLiveExcept drops the answers of competitions that are not in list, so the cache holds no more than the list.
func (c *Catalog) forgetLiveExcept(list []*competition) {
	keep := make(map[string]struct{}, len(list))
	for _, m := range list {
		keep[m.ID] = struct{}{}
	}
	for id := range c.pulled {
		keep[id] = struct{}{}
	}
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	for id := range c.live {
		if _, ok := keep[id]; !ok {
			delete(c.live, id)
		}
	}
}

// listed is a competition of the list with what the data source says about it.
type listed struct {
	*competition
	Live bool `json:"live"`
}

// listedBefore orders the list: live competitions first, then by start, then by name.
func listedBefore(a, b listed) bool {
	if a.Live != b.Live {
		return a.Live
	}
	if !a.from.Equal(b.from) {
		return a.from.Before(b.from)
	}
	return strings.ToLower(a.Name) < strings.ToLower(b.Name)
}

// ServeToday answers with the competitions of today, each saying whether it is live, live ones first.
func (c *Catalog) ServeToday(w http.ResponseWriter, r *http.Request) {
	list, err := c.Today(r.Context())
	if err != nil {
		http.Error(w, "competition list unavailable", http.StatusBadGateway)
		return
	}
	out := make([]listed, len(list))
	c.mu.Lock()
	c.forgetLiveExcept(c.competitions) // the competitions asked about but not listed keep their answers too
	c.mu.Unlock()
	var wg sync.WaitGroup
	for i, m := range list {
		out[i].competition = m
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i].Live = c.isLive(r.Context(), m.ID)
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return listedBefore(out[i], out[j]) })
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=30")
	_ = json.NewEncoder(w).Encode(out)
}

// Watch checks every `every` whether the list of today, or which of its competitions are live, changed since the
// previous check, and calls changed when it did. It only looks while active reports clients, so that nobody is
// polled for no one. It returns when ctx ends.
func (c *Catalog) Watch(ctx context.Context, every time.Duration, active func() int, changed func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	var last string
	seen := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if active() == 0 {
			seen = false // what was seen before nobody was there says nothing about what changed since
			continue
		}
		list, err := c.Today(ctx)
		if err != nil {
			continue
		}
		var sig strings.Builder
		for _, m := range list {
			fmt.Fprintf(&sig, "%s:%t,", m.ID, c.isLive(ctx, m.ID))
		}
		if seen && sig.String() != last {
			changed()
		}
		last, seen = sig.String(), true
	}
}

// demoCooldown is how long an answer of ServeDemo is reused, so that repeated requests cost the upstreams nothing.
const demoCooldown = 5 * time.Second

// ServeDemo starts the demo match of an extra upstream, unless it is running, and answers with its id. Only that
// upstream's list is fetched again, and only when the match is not in the catalog yet, so the backend knows where the
// match lives before the first viewer follows it; the primary upstream and its cache are left alone.
func (c *Catalog) ServeDemo(w http.ResponseWriter, r *http.Request) {
	if len(c.upstreams) < 2 {
		http.NotFound(w, r)
		return
	}
	id, err := c.startDemo(r.Context())
	if err != nil {
		http.Error(w, "demo unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
}

func (c *Catalog) startDemo(ctx context.Context) (string, error) {
	c.demoMu.Lock()
	defer c.demoMu.Unlock()
	if c.demoID != "" && c.now().Sub(c.demoAt) < demoCooldown {
		return c.demoID, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.upstreams[1].base.JoinPath("/api/start").String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var started struct {
		ID string `json:"id"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<10)).Decode(&started) != nil || !ValidID(started.ID) {
		return "", errors.New("the demo upstream did not start a match")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, known := c.known[started.ID]; !known {
		// the extra upstream alone is read again; the cache age of the whole list stays as it was
		fetchedAt := c.fetchedAt
		if err := c.loadUpstream(context.WithoutCancel(ctx), c.upstreams[1]); err != nil {
			return "", err
		}
		c.merge()
		c.fetchedAt = fetchedAt
	}
	c.demoID, c.demoAt = started.ID, c.now()
	return started.ID, nil
}
