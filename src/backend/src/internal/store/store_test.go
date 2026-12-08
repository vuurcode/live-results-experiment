package store

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/results"
)

// snapshot is a distance with two competitors; the first has the given number of laps when withTime is set.
func snapshot(laps int, withTime bool) *results.Processed {
	first := results.Competitor{ID: "1", Name: "C1", DistanceID: "d1", Heat: 1, Lane: "white"}
	if withTime {
		first.LapsCount = laps
		first.TotalTime = "00:00:10.000"
	}
	return &results.Processed{Name: "E", Distances: []results.Distance{{
		Meta:        results.DistanceMeta{ID: "d1", Name: "1000 meter"},
		Competitors: []results.Competitor{first, {ID: "2", Name: "C2", DistanceID: "d1", Heat: 1, Lane: "white"}},
	}}}
}

func TestACorrectionBeforeTheFirstTimeIsSent(t *testing.T) {
	for what, change := range map[string]func(c *results.Competitor){
		"name":         func(c *results.Competitor) { c.Name = "C1 corrected" },
		"start number": func(c *results.Competitor) { c.StartNumber = "99" },
		"laps":         func(c *results.Competitor) { c.LapsCount = 3 },
	} {
		s := New(slog.Default())
		s.Update(snapshot(0, false))
		changed := snapshot(0, false)
		change(&changed.Distances[0].Competitors[0])
		if res := s.Update(changed); len(res.CompUpdates) != 1 {
			t.Errorf("a new %s was not sent", what)
		}
	}
	// a reply without times does not take away the times that are shown
	s := New(slog.Default())
	s.Update(snapshot(2, true))
	gone := snapshot(2, false)
	gone.Distances[0].Competitors[0].Name = "C1 corrected"
	if res := s.Update(gone); len(res.CompUpdates) != 0 {
		t.Errorf("times were taken away: %+v", res.CompUpdates)
	}
}

// holdFor is the time the tests that set Store.HoldFor hold replies for.
const holdFor = 12 * time.Second

// steppingClock is a clock for a store that is two seconds further each time it is read, so that HoldReplies replies
// that go back also take longer than holdFor.
func steppingClock() func() time.Time {
	at := time.Unix(0, 0)
	return func() time.Time {
		at = at.Add(2 * time.Second)
		return at
	}
}

// repeat updates the store with the same reply n times and returns the last result.
func repeat(s *Store, curr *results.Processed, n int) Result {
	var res Result
	for range n {
		res = s.Update(curr)
	}
	return res
}

func types(msgs [][]byte) string {
	var out []string
	for _, m := range msgs {
		var v struct{ Type string }
		_ = json.Unmarshal(m, &v)
		out = append(out, v.Type)
	}
	return strings.Join(out, ",")
}

func TestSettingNoTimeStatusDoesNotResetTheCache(t *testing.T) {
	s := New(slog.Default())
	s.Update(snapshot(2, true))
	curr := snapshot(0, false)
	remark := "DQ"
	curr.Distances[0].Competitors[0].Remark = &remark
	res := s.Update(curr)
	if res.Reset {
		t.Error("a race that stops showing its times is not a reset")
	}
	if len(res.CompUpdates) != 1 || res.CompUpdates[0].LapsCount != 0 {
		t.Errorf("expected one update without laps, got %+v", res.CompUpdates)
	}
}

func TestStoreDiff(t *testing.T) {
	s := New(slog.Default())
	s.HoldFor, s.Now = holdFor, steppingClock()

	res := s.Update(snapshot(0, false))
	if got := types(res.Messages); got != "event_name,distance_meta,competitor_update,competitor_update" {
		t.Fatalf("first update = %s (start list must be sent even without times)", got)
	}
	if res := s.Update(snapshot(0, false)); len(res.Messages) != 0 {
		t.Errorf("unchanged data produced %s", types(res.Messages))
	}

	res = s.Update(snapshot(3, true))
	if got := types(res.Messages); got != "competitor_update" {
		t.Errorf("lap update = %s, want one competitor_update", got)
	}

	// Replay carries every competitor, with their latest state.
	replay := s.Replay()
	if got := types(replay); got != "event_name,distance_meta,competitor_update,competitor_update" {
		t.Errorf("replay = %s", got)
	}
	if !strings.Contains(string(replay[2]), `"laps_count":3`) {
		t.Errorf("replay is stale: %s", replay[2])
	}

	// Laps going backwards means the source restarted, once that has been the answer long enough.
	res = repeat(s, snapshot(0, false), HoldReplies)
	if !res.Reset || types(res.Messages) != "reset,event_name,distance_meta,competitor_update,competitor_update" {
		t.Errorf("reset update = %v %s", res.Reset, types(res.Messages))
	}
}

func TestSuppressNoTimeUpdates(t *testing.T) {
	s := New(slog.Default())
	s.Update(snapshot(0, false))
	changed := snapshot(0, false)
	changed.Distances[0].Competitors[0].Heat = 9 // changes, but still has no time
	if res := s.Update(changed); len(res.CompUpdates) != 0 {
		t.Errorf("no-time change was broadcast")
	}
	if got := len(s.Replay()); got != 4 {
		t.Errorf("suppressed competitor dropped from replay: %d messages", got)
	}
}

func TestRaceRemovedFromItsDistanceResetsTheCache(t *testing.T) {
	s := New(slog.Default())
	s.HoldFor, s.Now = holdFor, steppingClock()
	s.Update(snapshot(0, false))
	curr := snapshot(0, false)
	curr.Distances[0].Competitors = curr.Distances[0].Competitors[:1]
	res := repeat(s, curr, HoldReplies)
	if !res.Reset || !strings.HasPrefix(types(res.Messages), "reset,") {
		t.Fatalf("messages %q (reset %v), want a reset first", types(res.Messages), res.Reset)
	}
	if got := len(s.Replay()); got != 3 { // event name, distance, the one race left
		t.Errorf("replay holds %d messages, want 3", got)
	}
}

func TestMissingDistanceIsNotAChangedDraw(t *testing.T) {
	s := New(slog.Default())
	s.Update(snapshot(0, false))
	res := s.Update(&results.Processed{Name: "E"})
	if res.Reset {
		t.Error("an answer without the distance is not a change of its races")
	}
}

// The data source now and then answers with an older version of the results. Replaying such a sequence must neither
// reset the cache nor send anything for the stale replies, however often they come back.
func TestReplayOfAFlickeringSourceNeverResets(t *testing.T) {
	// laps of the first competitor per reply; a lower number is a stale reply between fresh ones
	laps := []int{3, 4, 3, 4, 5, 4, 5, 5, 3, 3, 6, 7, 6, 7, 8}
	s := New(slog.Default())
	sent := 0
	for i, n := range laps {
		res := s.Update(snapshot(n, true))
		if res.Reset {
			t.Fatalf("reply %d (%d laps) reset the cache", i, n)
		}
		for _, c := range res.CompUpdates {
			if c.ID != "1" {
				continue
			}
			if c.LapsCount < sent {
				t.Fatalf("reply %d sent %d laps after %d", i, c.LapsCount, sent)
			}
			sent = c.LapsCount
		}
	}
	if sent != 8 {
		t.Errorf("last laps sent %d, want 8", sent)
	}
}

func TestRacesVanishingForAMomentDoNotReset(t *testing.T) {
	s := New(slog.Default())
	s.Update(snapshot(1, true))
	empty := snapshot(1, true)
	empty.Distances[0].Competitors = nil // the distance is there, its races are not
	for i, curr := range []*results.Processed{empty, snapshot(1, true), empty, empty, snapshot(2, true)} {
		if res := s.Update(curr); res.Reset {
			t.Fatalf("reply %d reset the cache", i)
		}
	}
	if got := len(s.Replay()); got != 4 {
		t.Errorf("replay holds %d messages, want 4", got)
	}
}

func TestLapsThatStayDownAreAccepted(t *testing.T) {
	s := New(slog.Default())
	s.HoldFor, s.Now = holdFor, steppingClock()
	s.Update(snapshot(26, true))
	for i := 1; i < HoldReplies; i++ {
		if res := s.Update(snapshot(25, true)); !res.Held || len(res.Messages) != 0 {
			t.Fatalf("reply %d should be held, got %+v", i, res)
		}
	}
	if res := s.Update(snapshot(25, true)); !res.Reset {
		t.Error("laps that stay down for good are a reset in the end")
	}
	if !strings.Contains(string(s.Replay()[2]), `"laps_count":25`) {
		t.Errorf("replay still holds the old laps: %s", s.Replay()[2])
	}
}

func TestExtraLapTakenBackAtTheFinishIsNoReset(t *testing.T) {
	meters := 1000
	with := func(laps int) *results.Processed {
		p := snapshot(laps, true)
		p.Distances[0].Meta.DistanceMeters = &meters
		return p
	}
	s := New(slog.Default())
	s.Update(with(5))
	if res := s.Update(with(4)); !res.Held {
		t.Errorf("4 laps of 1000 m is no finish, got %+v", res)
	}
	s.Update(with(4))
	res := s.Update(with(3))
	if res.Held || res.Reset || !strings.Contains(types(res.Messages), "competitor_update") {
		t.Errorf("3 laps of 1000 m is a correction, got %+v", res)
	}
	if res := s.Update(with(1)); !res.Held {
		t.Errorf("a drop below the laps needed is held, got %+v", res)
	}
}

func TestFewerLapsWithARemarkIsNoReset(t *testing.T) {
	s := New(slog.Default())
	s.Update(snapshot(4, true))
	curr := snapshot(2, true)
	remark := "DNF"
	curr.Distances[0].Competitors[0].Remark = &remark
	if res := s.Update(curr); res.Held || res.Reset {
		t.Errorf("a race marked DNF explains its laps, got %+v", res)
	}
}

func TestInvalidReasonThatFlickersOffIsHeld(t *testing.T) {
	withReason := func(reason string) *results.Processed {
		p := snapshot(2, true)
		if reason != "" {
			p.Distances[0].Competitors[0].InvalidReason = &reason
		}
		return p
	}
	s := New(slog.Default())
	s.Update(withReason("DNS"))
	for i := 1; i < HoldReplies; i++ {
		res := s.Update(withReason(""))
		if len(res.CompUpdates) != 0 || !res.Pending {
			t.Fatalf("reply %d without the reason should be pending and unsent: %+v", i, res)
		}
	}
	if res := s.Update(withReason("DNS")); len(res.CompUpdates) != 0 {
		t.Errorf("the reason coming back changes nothing, got %+v", res.CompUpdates)
	}
	for range HoldReplies {
		s.Update(withReason(""))
	}
	if got := s.Replay(); !strings.Contains(string(got[2]), `"invalid_reason":null`) {
		t.Errorf("a reason that stays away is taken back in the end: %s", got[2])
	}
}

// A stale answer can last longer than HoldReplies polls of a live distance: it is believed only after Store.HoldFor as well,
// and at a slow pace only after HoldReplies replies.
func TestRepliesThatGoBackAreHeldByCountAndByTime(t *testing.T) {
	at := time.Unix(0, 0)
	s := New(slog.Default())
	s.HoldFor, s.Now = holdFor, func() time.Time { return at }
	s.Update(snapshot(3, true))
	for waited := time.Duration(0); waited < holdFor; waited += 500 * time.Millisecond {
		if res := s.Update(snapshot(2, true)); !res.Held {
			t.Fatalf("a reply %v after the first that went back was believed: %+v", waited, res)
		}
		at = at.Add(500 * time.Millisecond)
	}
	if res := s.Update(snapshot(2, true)); !res.Reset {
		t.Errorf("laps that stay down for holdFor are a reset, got %+v", res)
	}

	// a fresh reply in between starts the wait anew
	s.Update(snapshot(1, true))
	at = at.Add(holdFor)
	s.Update(snapshot(2, true))
	if res := repeat(s, snapshot(1, true), HoldReplies); !res.Held {
		t.Errorf("the wait did not start anew: %+v", res)
	}

	s.Update(snapshot(2, true))
	for i := 1; i < HoldReplies; i++ {
		if res := s.Update(snapshot(1, true)); !res.Held {
			t.Fatalf("slow reply %d was believed: %+v", i, res)
		}
		at = at.Add(15 * time.Second)
	}
	if res := s.Update(snapshot(1, true)); !res.Reset {
		t.Errorf("HoldReplies slow replies are a reset, got %+v", res)
	}
}

func TestATrustedStoreResetsAtOnce(t *testing.T) {
	s := New(slog.Default())
	s.Trusted = true
	s.Update(snapshot(3, true))
	if res := s.Update(snapshot(2, true)); res.Held || !res.Reset {
		t.Errorf("held %v, reset %v", res.Held, res.Reset)
	}
}

// contested is a reply with the laps and times of the first competitor of snapshot, with the lap times given.
func contested(total string, laps ...string) *results.Processed {
	p := snapshot(len(laps), true)
	p.Distances[0].Competitors[0].TotalTime = total
	p.Distances[0].Competitors[0].LapTimes = laps
	return p
}

// The data source alternates between two versions of a race now and then; neither is sent in turn.
func TestAlternatingVersionsOfARaceAreHeld(t *testing.T) {
	at := time.Unix(0, 0)
	s := New(slog.Default())
	s.HoldFor, s.Now = holdFor, func() time.Time { return at }
	a, b := contested("00:00:50.000", "15.000", "35.000"), contested("00:01:04.000", "15.000", "49.000")
	s.Update(a)
	for range 4 * HoldReplies {
		at = at.Add(500 * time.Millisecond)
		if res := s.Update(b); len(res.CompUpdates) != 0 {
			t.Fatalf("the other version was sent: %+v", res.CompUpdates)
		}
		if res := s.Update(a); len(res.CompUpdates) != 0 || res.Pending {
			t.Fatalf("the version that was sent is sent again: %+v", res)
		}
	}
}

func TestAVersionThatStaysIsBelievedInTheEnd(t *testing.T) {
	at := time.Unix(0, 0)
	s := New(slog.Default())
	s.HoldFor, s.Now = holdFor, func() time.Time { return at }
	s.Update(contested("00:00:50.000", "15.000", "35.000"))
	b := contested("00:00:49.000", "15.000", "34.000")
	var res Result
	waited := time.Duration(0)
	for ; waited < 2*holdFor; waited += 500 * time.Millisecond {
		at = at.Add(500 * time.Millisecond)
		if res = s.Update(b); len(res.CompUpdates) == 1 {
			break
		}
		if !res.Pending {
			t.Fatalf("the next reply is not looked at: %+v", res)
		}
	}
	if len(res.CompUpdates) != 1 || waited < holdFor {
		t.Errorf("sent after %v: %+v", waited, res.CompUpdates)
	}
}

func TestTimesThatWereNotThereYetAreNoContradiction(t *testing.T) {
	s := New(slog.Default())
	s.Update(contested("", "15.000", ""))
	if res := s.Update(contested("00:00:50.000", "15.000", "35.000")); len(res.CompUpdates) != 1 {
		t.Errorf("a time that fills in was held: %+v", res)
	}
	s.Trusted = true
	if res := s.Update(contested("00:00:49.000", "15.000", "34.000")); len(res.CompUpdates) != 1 {
		t.Errorf("a trusted store held a change: %+v", res)
	}
}

// The source adds a lap beyond the distance at the finish and takes it back, in some races over and over: it is sent
// only when it stays.
func TestAnExtraLapThatComesAndGoesIsNotSent(t *testing.T) {
	meters := 1000
	with := func(laps int) *results.Processed {
		p := snapshot(laps, true)
		p.Distances[0].Meta.DistanceMeters = &meters
		p.Distances[0].Competitors[0].LapTimes = make([]string, laps)
		return p
	}
	at := time.Unix(0, 0)
	s := New(slog.Default())
	s.HoldFor, s.Now = holdFor, func() time.Time { return at }
	s.Update(with(3))
	for range 4 * HoldReplies {
		at = at.Add(500 * time.Millisecond)
		if res := s.Update(with(4)); len(res.CompUpdates) != 0 {
			t.Fatalf("the extra lap was sent: %+v", res.CompUpdates)
		}
		if res := s.Update(with(3)); len(res.CompUpdates) != 0 || res.Pending {
			t.Fatalf("the laps that were sent are sent again: %+v", res)
		}
	}
	for waited := time.Duration(0); ; waited += 500 * time.Millisecond {
		at = at.Add(500 * time.Millisecond)
		if res := s.Update(with(4)); len(res.CompUpdates) == 1 {
			if waited < holdFor {
				t.Errorf("an extra lap that stays was sent after %v", waited)
			}
			break
		}
		if waited > 2*holdFor {
			t.Fatal("an extra lap that stays is never sent")
		}
	}
}
