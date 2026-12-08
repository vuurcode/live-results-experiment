// Package store keeps the last state broadcast for one competition, diffs fresh data against it and replays it to
// clients that join.
package store

import (
	"bytes"
	"fmt"
	"log/slog"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/results"
	"github.com/vuurcode/live-results-experiment/backend/internal/wire"
)

type distEntry struct {
	data []byte
	msg  []byte
}

type compEntry struct {
	comp results.Competitor
	data []byte
	msg  []byte
}

// Store holds the last broadcast state per distance and race, diffs new data
// against it, and replays it to newly connected clients. Not safe for
// concurrent use; the hub serialises access.
type Store struct {
	eventName *string
	dists     map[string]distEntry
	comps     map[string]compEntry
	distOrder []string
	raceOrder []string
	held      int                // how many replies in a row went back on what was sent, and were held
	heldSince time.Time          // when the first of those replies came
	cleared   map[string]int     // per race, how many replies in a row lacked the invalid reason that was sent, and were held
	contested map[string]contest // per race, the replies in a row that took back times that were sent, and were held
	log       *slog.Logger       // carries the competition the store belongs to
	// Trusted says that no reply is ever stale, as those the backend builds itself, so one that goes back on what was
	// sent resets the cache at once.
	Trusted bool
	// HoldFor is the least time replies that go back are held, see HoldReplies; zero leaves it to their number.
	HoldFor time.Duration
	// Now is the clock that times how long replies are held.
	Now func() time.Time
}

// contest is a run of replies that contradict the times of a race that were sent.
type contest struct {
	held  int
	since time.Time
}

func New(log *slog.Logger) *Store {
	s := &Store{log: log, Now: time.Now}
	s.clear()
	return s
}

func (s *Store) clear() {
	s.eventName = nil
	s.dists = map[string]distEntry{}
	s.comps = map[string]compEntry{}
	s.distOrder = nil
	s.raceOrder = nil
	s.cleared = map[string]int{}
	s.contested = map[string]contest{}
}

// HoldReplies is how many replies in a row have to go back on what was sent before the cache is reset, and the first of
// them has to be at least Store.HoldFor ago. The data source now and then answers with an older version of the results,
// for up to about ten seconds, and acting on one of those would make every client step back and forward again. The time
// decides at the pace of a live distance, the number at the slower paces. HoldReplies replies in a row also have to
// leave out an invalid reason (DNS, DQ, ...) that was sent before it is taken back, and the same goes for replies that
// give a race, with the laps it had, other times than were sent.
const HoldReplies = 8

// Result is what an update changed.
type Result struct {
	Held        bool // the reply goes back on what was sent: it is held, and nothing changed
	Pending     bool // part of the reply is held (an invalid reason that is left out), so the next reply has to be looked at even when it is the same
	Reset       bool
	NameChanged bool
	DistUpdates int
	NewLaps     int // laps completed since the previous update, over all changed competitors
	CompUpdates []results.Competitor
	Messages    [][]byte // in broadcast order: reset, event_name, distance_meta..., competitor_update...
}

// Update diffs curr against the cached state, updates the cache, and returns
// the messages to broadcast.
//
// A reply goes back on the cache when a competitor's lap count is lower than the cached value (laps never go
// backwards in a normal race) or when a race that was sent is no longer in its distance, as when the draw changed: a
// client cannot undo those by any other message than a reset. Such a reply is held until it is to be believed, see
// HoldReplies, so that stale ones in between change nothing.
func (s *Store) Update(curr *results.Processed) Result {
	var res Result

	if why := s.regression(curr); why != "" {
		now := s.Now()
		if s.held == 0 {
			s.heldSince = now
		}
		if s.held++; !s.Trusted && (s.held < HoldReplies || now.Sub(s.heldSince) < s.HoldFor) {
			res.Held = true
			return res
		}
		s.log.Warn("Reset detected, clearing cache", "why", why)
		res.Reset = true
	}
	s.held = 0

	if res.Reset {
		s.clear()
		res.Messages = append(res.Messages, wire.Wrap("reset", nil))
	}

	if s.eventName == nil || *s.eventName != curr.Name {
		name := curr.Name
		s.eventName = &name
		res.NameChanged = true
		res.Messages = append(res.Messages, wire.Wrap("event_name", wire.Marshal(map[string]string{"name": name})))
	}

	var compMessages [][]byte
	distOrder := make([]string, 0, len(curr.Distances))
	raceOrder := make([]string, 0, len(s.raceOrder))

	for _, d := range curr.Distances {
		distOrder = append(distOrder, d.Meta.ID)
		data := wire.Marshal(d.Meta)
		if prev, ok := s.dists[d.Meta.ID]; !ok || !bytes.Equal(prev.data, data) {
			entry := distEntry{data: data, msg: wire.Wrap("distance_meta", data)}
			s.dists[d.Meta.ID] = entry
			res.Messages = append(res.Messages, entry.msg)
			res.DistUpdates++
		}

		for _, c := range d.Competitors {
			prev, seen := s.comps[c.ID]
			if seen && (s.holdsClearedReason(prev.comp, c) || s.holdsDoubted(d.Meta, prev.comp, c)) {
				raceOrder = append(raceOrder, c.ID)
				continue
			}
			data := wire.Marshal(c)
			if seen && bytes.Equal(prev.data, data) {
				raceOrder = append(raceOrder, c.ID) // unchanged — still tracked for replay
				continue
			}
			// Suppress no-time updates after the initial appearance (start list is always sent), except for what changes
			// about a competitor who has no time yet: who they are, or the laps they have skated.
			if seen && c.TotalTime == "" && ptrEq(c.InvalidReason, prev.comp.InvalidReason) && ptrEq(c.Remark, prev.comp.Remark) &&
				(prev.comp.TotalTime != "" || sameEntry(prev.comp, c)) {
				raceOrder = append(raceOrder, c.ID)
				continue
			}
			entry := compEntry{comp: c, data: data, msg: wire.Wrap("competitor_update", data)}
			res.NewLaps += c.LapsCount
			if seen {
				res.NewLaps -= prev.comp.LapsCount
			}
			s.comps[c.ID] = entry
			compMessages = append(compMessages, entry.msg)
			res.CompUpdates = append(res.CompUpdates, c)
			raceOrder = append(raceOrder, c.ID)
		}
	}

	s.distOrder = distOrder
	s.raceOrder = raceOrder
	res.Pending = len(s.cleared) > 0 || len(s.contested) > 0
	res.Messages = append(res.Messages, compMessages...)
	return res
}

func sameEntry(a, b results.Competitor) bool {
	return a.Name == b.Name && a.StartNumber == b.StartNumber && a.LapsCount == b.LapsCount
}

// regression says what in curr goes back on the cache, or is empty when nothing does.
func (s *Store) regression(curr *results.Processed) string {
	now := make(map[string]struct{}, len(s.raceOrder))
	dists := make(map[string]struct{}, len(curr.Distances))
	for _, d := range curr.Distances {
		dists[d.Meta.ID] = struct{}{}
		for _, c := range d.Competitors {
			now[c.ID] = struct{}{}
			if prev, ok := s.comps[c.ID]; ok && c.LapsCount < prev.comp.LapsCount && !dropsExtraLap(d.Meta, prev.comp.LapsCount, c.LapsCount) && !hasOutcome(c) {
				return fmt.Sprintf("laps of race %s from %d to %d", c.ID, prev.comp.LapsCount, c.LapsCount)
			}
		}
	}
	// a distance missing as a whole is an answer without results, not a change of the draw
	for _, id := range s.raceOrder {
		if _, ok := now[id]; ok {
			continue
		}
		if _, ok := dists[s.comps[id].comp.DistanceID]; ok {
			return "race " + id + " removed from its distance"
		}
	}
	return ""
}

// holdsClearedReason tells whether the reply leaves out the invalid reason sent before and is not yet believed: the data
// source flips such a reason on and off for a moment, and a client would show the badge, the laps and the badge again.
func (s *Store) holdsClearedReason(prev, curr results.Competitor) bool {
	if deref(prev.InvalidReason) == "" || deref(curr.InvalidReason) != "" {
		delete(s.cleared, curr.ID)
		return false
	}
	if s.cleared[curr.ID]++; s.cleared[curr.ID] < HoldReplies {
		return true
	}
	delete(s.cleared, curr.ID)
	return false
}

// holdsDoubted tells whether the reply changes a race that was sent in a way the data source takes back now and then,
// and is not yet believed: it gives other times for the laps than were sent, or adds a lap beyond the distance. A client
// would show the versions in turn when the source alternates between them; one that stays is believed after HoldReplies
// replies in a row and Store.HoldFor.
func (s *Store) holdsDoubted(m results.DistanceMeta, prev, curr results.Competitor) bool {
	if s.Trusted || !contradicts(prev, curr) && !addsExtraLap(m, prev, curr) {
		delete(s.contested, curr.ID)
		return false
	}
	c := s.contested[curr.ID]
	if c.held == 0 {
		c.since = s.Now()
	}
	if c.held++; c.held < HoldReplies || s.Now().Sub(c.since) < s.HoldFor {
		s.contested[curr.ID] = c
		return true
	}
	delete(s.contested, curr.ID)
	return false
}

// contradicts tells whether curr has the laps of prev with another total time or another time for a lap; a time that
// was not there yet is no contradiction.
func contradicts(prev, curr results.Competitor) bool {
	if curr.LapsCount != prev.LapsCount {
		return false
	}
	if differs(prev.TotalTime, curr.TotalTime) {
		return true
	}
	for i := range min(len(prev.LapTimes), len(curr.LapTimes)) {
		if differs(prev.LapTimes[i], curr.LapTimes[i]) {
			return true
		}
	}
	return false
}

// addsExtraLap tells whether curr goes past the laps that an individual distance needs, which the source does at the
// finish and takes back, now and then over and over, see dropsExtraLap.
func addsExtraLap(m results.DistanceMeta, prev, curr results.Competitor) bool {
	needed, known := m.LapsNeeded()
	return known && prev.LapsCount <= needed && curr.LapsCount > needed
}

func differs(a, b string) bool { return a != "" && b != "" && a != b }

// hasOutcome tells whether the race carries a remark or invalid reason (DNF, DQ, ...) that explains its laps.
func hasOutcome(c results.Competitor) bool {
	return deref(c.InvalidReason) != "" || deref(c.Remark) != ""
}

// dropsExtraLap tells whether a drop in laps is the source taking back the lap it adds at the finish of an
// individual distance: it lands on exactly the laps the distance needs, so the race is corrected, not restarted.
// A drop to any other count is as likely a stale reply and is not accepted at once.
func dropsExtraLap(m results.DistanceMeta, from, to int) bool {
	needed, known := m.LapsNeeded()
	return known && from > to && to == needed
}

// Replay returns the latest state as messages: event_name, one distance_meta per
// distance, then every competitor_update including those without a total time.
func (s *Store) Replay() [][]byte {
	if s.eventName == nil {
		return nil
	}
	msgs := [][]byte{wire.Wrap("event_name", wire.Marshal(map[string]string{"name": *s.eventName}))}
	for _, id := range s.distOrder {
		if d, ok := s.dists[id]; ok {
			msgs = append(msgs, d.msg)
		}
	}
	for _, id := range s.raceOrder {
		if c, ok := s.comps[id]; ok {
			msgs = append(msgs, c.msg)
		}
	}
	return msgs
}

func ptrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
