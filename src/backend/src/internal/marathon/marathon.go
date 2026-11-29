// Package marathon receives the live timing stream of a marathon, as a forwarder sends it on, and turns it into the competition
// document of the live results API. From there it is a competition like any other: it is diffed, broadcast and
// recorded by the same code.
//
// Each marathon (one forwarder) is one competition and each race selected in it is one distance, shown as a mass start.
// The state is kept in memory: after a restart the forwarder connects to its source again to get the current state,
// which comes without the times of earlier laps.
package marathon

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// IDPrefix starts the competition id of every marathon. Such ids belong to this package and are never asked of the data
// source.
const IDPrefix = "marathon-"

const (
	// LiveFor is how long a marathon stays live after the forwarder was last heard from; it sends at least every few seconds.
	LiveFor = time.Minute
	// KeepFor is how long a marathon that is not heard from stays in the list. Its recording outlives it.
	KeepFor = 12 * time.Hour

	maxEvents   = 8
	maxRaces    = 100  // per marathon
	maxRiders   = 200  // per race
	maxLaps     = 1000 // per rider
	maxText     = 120  // runes of a name
	maxMessage  = 1024 // bytes
	maxMessages = 2000 // per batch
)

var (
	// ErrBadBatch means the batch cannot be from a forwarder.
	ErrBadBatch = errors.New("invalid batch")
	// ErrTooMany means that as many marathons as are allowed are live.
	ErrTooMany = errors.New("too many marathons are live")

	senderRe  = regexp.MustCompile(`^[A-Za-z0-9]{16,64}$`)
	sessionRe = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	raceIDRe  = regexp.MustCompile(`[^A-Za-z0-9]+`)
)

// Batch is what a forwarder sends: the messages of the timing stream since the previous batch, in order. An empty batch says
// that the forwarder is still connected.
type Batch struct {
	Sender   string   `json:"sender"`  // identifies the forwarder installation; random
	Session  string   `json:"session"` // identifies one connection of the forwarder to its source; random
	Messages []string `json:"messages"`
	End      bool     `json:"end"` // the forwarder disconnects
}

// Competition is a marathon as the competitions list shows it.
type Competition struct {
	ID    string
	Name  string
	Place string
	Start time.Time
	Live  bool
}

type event struct {
	id      string
	started time.Time
	seen    time.Time
	ended   bool
	races   []*race // in the order they first appeared
	current *race

	// what was recorded of the marathon before it was new here, see Registry.Restore
	restored     []distance
	restoredName string
}

type race struct {
	key         string // the id the timing stream gives the race
	fullName    string
	name        string
	competition string
	place       string
	category    string
	totalLaps   int
	riders      []*rider // in the order they first appeared
	byBib       map[string]*rider
}

type rider struct {
	bib     string
	display string
	name    string
	laps    []lap
}

type lap struct {
	Time    string `json:"time"`    // race time at the end of the lap
	LapTime string `json:"lapTime"` // empty, like Time, for a lap that was not seen
}

// Registry holds the marathons.
type Registry struct {
	// Now is the clock; tests replace it.
	Now func() time.Time
	// Restore gives the latest recorded document of a competition, nil when there is none; nil restores nothing. A
	// marathon that is new here takes the races of that document, so that those of before a restart stay in it. Set it
	// before the registry is used.
	Restore func(competitionID string) []byte

	instance string

	mu     sync.Mutex
	events map[string]*event // by competition id
	ids    map[string]string // competition id per sender
	lost   map[string]int    // how often the marathon of a sender was removed
}

// New returns an empty registry.
func New() *Registry {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return &Registry{Now: time.Now, instance: hex.EncodeToString(b), events: map[string]*event{}, ids: map[string]string{}, lost: map[string]int{}}
}

// Instance identifies this registry. A forwarder that sees it change knows that the state was lost, and connects to
// its source again to get the current state.
func (r *Registry) Instance() string { return r.instance }

// InstanceFor is Instance as one sender is told it: it also changes when the marathon of that sender was removed, which
// loses its state just as a restart does.
func (r *Registry) InstanceFor(sender string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := r.lost[sender]; n > 0 {
		return r.instance + "-" + strconv.Itoa(n)
	}
	return r.instance
}

// IsID reports whether a competition id is that of a marathon.
func IsID(id string) bool { return strings.HasPrefix(id, IDPrefix) }

// Claims reports whether a competition id belongs to the marathons.
func (r *Registry) Claims(id string) bool { return IsID(id) }

// Ingest applies a batch to the marathon of its sender. It returns the competition id of the marathon and the messages of
// the batch as they may be stored: without member numbers.
func (r *Registry) Ingest(b Batch) (id string, messages []string, err error) {
	if !senderRe.MatchString(b.Sender) || !sessionRe.MatchString(b.Session) || len(b.Messages) > maxMessages {
		return "", nil, ErrBadBatch
	}
	for _, m := range b.Messages {
		if len(m) > maxMessage {
			return "", nil, ErrBadBatch
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.Now()
	r.expireLocked(now)

	f := r.events[r.ids[b.Sender]]
	if f == nil {
		if f, err = r.openLocked(b.Sender, now); err != nil {
			return "", nil, err
		}
	}
	f.seen, f.ended = now, b.End
	messages = make([]string, len(b.Messages))
	for i, m := range b.Messages {
		messages[i] = Strip(m)
		f.apply(messages[i])
	}
	return f.id, messages, nil
}

func (r *Registry) openLocked(sender string, now time.Time) (*event, error) {
	if len(r.events) >= maxEvents {
		oldest := ""
		for id, f := range r.events {
			if !f.live(now) && (oldest == "" || f.seen.Before(r.events[oldest].seen)) {
				oldest = id
			}
		}
		if oldest == "" {
			return nil, ErrTooMany
		}
		r.removeLocked(oldest)
	}
	sum := sha256.Sum256([]byte(sender))
	f := &event{id: IDPrefix + now.UTC().Format("20060102") + "-" + hex.EncodeToString(sum[:4]), started: now}
	r.restoreLocked(f)
	r.events[f.id] = f
	r.ids[sender] = f.id
	return f, nil
}

func (r *Registry) restoreLocked(f *event) {
	if r.Restore == nil {
		return
	}
	var doc document
	if json.Unmarshal(r.Restore(f.id), &doc) != nil || len(doc.Distances) > maxRaces {
		return
	}
	f.restored, f.restoredName = doc.Distances, doc.Name
}

func (r *Registry) removeLocked(id string) {
	delete(r.events, id)
	for sender, of := range r.ids {
		if of == id {
			delete(r.ids, sender)
			r.lost[sender]++
		}
	}
}

func (r *Registry) expireLocked(now time.Time) {
	for id, f := range r.events {
		if now.Sub(f.seen) > KeepFor {
			r.removeLocked(id)
		}
	}
}

func (f *event) live(now time.Time) bool { return !f.ended && now.Sub(f.seen) < LiveFor }

// apply takes one message into the state. Messages that are not understood, and those that say nothing the dashboard
// shows, are ignored.
func (f *event) apply(msg string) {
	parts, ok := split(msg)
	if !ok || !known(parts) {
		return
	}
	v := parts[1:]
	if parts[0] == "WI" {
		f.selectRace(v)
		return
	}
	if f.current == nil {
		return
	}
	switch parts[0] {
	case "WL":
		if n, ok := count(v[0]); ok {
			f.current.totalLaps = n
		}
	case "D":
		if p := f.current.rider(v[0]); p != nil {
			p.display, p.name = clean(v[1]), clean(v[3])
		}
	case "S":
		n, ok := count(v[2])
		if p := f.current.rider(v[0]); p != nil && ok {
			p.standing(n, timeText(v[4]), timeText(v[5]))
		}
	}
}

// selectRace makes the race of a race information message the current one. A race that was selected before keeps what
// is known of it.
func (f *event) selectRace(v []string) {
	key := v[0]
	i := slices.IndexFunc(f.races, func(r *race) bool { return r.key == key })
	if i < 0 {
		if key == "" || len(f.races) >= maxRaces {
			f.current = nil
			return
		}
		i = len(f.races)
		f.races = append(f.races, &race{key: key, byBib: map[string]*rider{}})
		f.seed(f.races[i])
	}
	c := f.races[i]
	c.fullName, c.name, c.competition, c.place, c.category = clean(v[1]), clean(v[2]), clean(v[3]), clean(v[4]), clean(v[5])
	f.current = c
}

// distanceID is the id of a race in the document.
func (f *event) distanceID(key string) string {
	return f.id + "-" + raceIDRe.ReplaceAllString(key, "-")
}

// seed gives a race that is new here the riders and laps recorded of it. What the timing stream sends then adds to them
// as it does to what is known of any race: a lap it contradicts is dropped, one it does not mention stays.
func (f *event) seed(c *race) {
	id := f.distanceID(c.key)
	i := slices.IndexFunc(f.restored, func(d distance) bool { return d.ID == id })
	if i < 0 {
		return
	}
	c.totalLaps = f.restored[i].TotalLaps
	for _, e := range f.restored[i].Races {
		bib, ok := strings.CutPrefix(e.ID, id+"-")
		if p := c.rider(bib); ok && p != nil {
			p.display, p.name = e.Competitor.StartNumber, e.Competitor.Name
			p.laps = slices.Clone(e.Laps[:min(len(e.Laps), maxLaps)])
		}
	}
}

// rider returns the rider with a bib, adding one that is new; nil for a bib that cannot be used.
func (c *race) rider(bib string) *rider {
	if !bibRe.MatchString(bib) {
		return nil
	}
	if p := c.byBib[bib]; p != nil {
		return p
	}
	if len(c.riders) >= maxRiders {
		return nil
	}
	p := &rider{bib: bib}
	c.byBib[bib] = p
	c.riders = append(c.riders, p)
	return p
}

// standing takes the number of laps of a rider with the race time and the time of the latest of them. A standing that
// repeats a lap only fills in what was missing: the first times of a lap are the ones at its end.
//
// The race time only goes forward within a race, so a stored time that a standing contradicts (not earlier for an
// earlier lap, or later for the same lap) is out of date: the race was started again or the time was corrected.
func (p *rider) standing(laps int, total, last string) {
	p.forget(laps, total)
	switch {
	case laps < len(p.laps):
		p.laps = p.laps[:laps]
		if laps > 0 { // what the message gives replaces what was known; a time it lacks stays
			l := &p.laps[laps-1]
			l.Time, l.LapTime = cmp.Or(total, l.Time), cmp.Or(last, l.LapTime)
		}
	case laps > len(p.laps):
		for len(p.laps) < laps-1 {
			p.laps = append(p.laps, lap{})
		}
		p.laps = append(p.laps, lap{total, last})
	case laps > 0:
		l := &p.laps[laps-1]
		if l.Time == "" {
			l.Time = total
		}
		if l.LapTime == "" {
			l.LapTime = last
		}
	}
}

// forget blanks the stored laps that cannot go with a race time of total after the given number of laps.
func (p *rider) forget(laps int, total string) {
	now, ok := duration(total)
	if !ok {
		return
	}
	for i := range min(laps, len(p.laps)) {
		if then, ok := duration(p.laps[i].Time); ok && (then > now || then == now && i < laps-1) {
			p.laps[i] = lap{}
		}
	}
}

func count(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0 && n <= maxLaps
}

// clean drops control characters from a text and cuts it off at a sensible length.
func clean(s string) string {
	out := make([]rune, 0, len(s))
	for _, c := range strings.TrimSpace(s) {
		if unicode.IsPrint(c) && len(out) < maxText {
			out = append(out, c)
		}
	}
	return string(out)
}

func (c *race) distanceName() string {
	name := cmp.Or(c.name, c.fullName, "Marathon")
	if c.category != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(c.category)) {
		name += " " + c.category
	}
	return name
}

// Competitions lists the marathons that have a race, ordered by id.
func (r *Registry) Competitions() []Competition {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.Now()
	r.expireLocked(now)
	var out []Competition
	for _, f := range r.events {
		if len(f.races) == 0 {
			continue
		}
		latest := f.current
		if latest == nil {
			latest = f.races[len(f.races)-1]
		}
		out = append(out, Competition{
			ID: f.id, Name: cmp.Or(latest.competition, latest.fullName, "Marathon"), Place: latest.place,
			Start: f.started, Live: f.live(now),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// withRestored puts the restored races before the ones that are new since, each in its old place. A race that is known
// again replaces the restored one, once it has riders to show.
func withRestored(restored, current []distance) []distance {
	if len(restored) == 0 {
		return current
	}
	out := make([]distance, 0, len(restored)+len(current))
	for _, old := range restored {
		old.IsLive = false
		if i := slices.IndexFunc(current, func(d distance) bool { return d.ID == old.ID }); i >= 0 {
			if len(current[i].Races) > 0 {
				old = current[i]
			}
			current = slices.Delete(current, i, i+1)
		}
		out = append(out, old)
	}
	out = append(out, current...)
	for i := range out {
		out[i].EventNumber = i + 1
	}
	return out
}

// The document has the shape of the reply of the live results API; massStart and totalLaps are only set for marathons,
// where neither follows from the races and the name.
type document struct {
	Success   bool       `json:"success"`
	Name      string     `json:"name"`
	Distances []distance `json:"distances"`
}

type distance struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	EventNumber int     `json:"eventNumber"`
	IsLive      bool    `json:"isLive"`
	MassStart   bool    `json:"massStart"`
	TotalLaps   int     `json:"totalLaps,omitempty"`
	Races       []entry `json:"races"`
}

type entry struct {
	ID         string     `json:"id"`
	Heat       int        `json:"heat"`
	Competitor competitor `json:"competitor"`
	Laps       []lap      `json:"laps"`
}

type competitor struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	StartNumber string `json:"startNumber"`
}

// Document renders the competition of a marathon. The same state renders to the same bytes. A marathon that is unknown, such
// as one of before a restart, renders as not live, so that the recorded final results are served for it.
func (r *Registry) Document(id string) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.events[id]
	if f == nil || len(f.races) == 0 && len(f.restored) == 0 {
		return []byte(`{"success":false,"errorMessage":"","name":"","distances":[]}`)
	}
	doc := document{Success: true, Name: f.restoredName}
	live := f.live(r.Now())
	for i, c := range f.races {
		doc.Name = cmp.Or(c.competition, c.fullName, doc.Name)
		d := distance{
			ID: f.distanceID(c.key), Name: c.distanceName(), EventNumber: i + 1, IsLive: live && c == f.current,
			MassStart: true, TotalLaps: c.totalLaps, Races: []entry{},
		}
		for _, p := range c.riders {
			if p.name == "" && len(p.laps) == 0 {
				continue // a rider is first shown with a name or a time: a later name alone would not be passed on
			}
			eid := d.ID + "-" + p.bib
			d.Races = append(d.Races, entry{
				ID: eid, Heat: 1, Laps: append([]lap{}, p.laps...),
				Competitor: competitor{ID: eid, Name: p.name, StartNumber: cmp.Or(p.display, p.bib)},
			})
		}
		doc.Distances = append(doc.Distances, d)
	}
	doc.Distances = withRestored(f.restored, doc.Distances)
	if c := f.current; c != nil {
		doc.Name = cmp.Or(c.competition, c.fullName, doc.Name)
	}
	b, _ := json.Marshal(doc) // only strings, numbers and booleans
	return b
}
