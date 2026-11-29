package marathon

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vuurcode/live-results-experiment/backend/internal/results"
)

const source = "0123456789abcdef0123456789abcdef"

func registry(now *time.Time) *Registry {
	r := New()
	r.Now = func() time.Time { return *now }
	return r
}

func ingest(t *testing.T, r *Registry, messages ...string) string {
	t.Helper()
	id, _, err := r.Ingest(Batch{Sender: source, Session: "s1", Messages: messages})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func process(t *testing.T, body []byte) *results.Processed {
	t.Helper()
	var raw results.RawData
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	return results.Process(&raw)
}

var start = []string{
	"{WI,42,Mass Start Women Final,Mass Start,Test Cup,Testville,Women}",
	"{WL,16,400}",
	"{D,1,11,123456,Competitor 1,Sponsor}",
	"{D,2,12,234567,Competitor 2,}",
}

// Commas are not escaped, and the fields before the texts have none, so the name is where it always is.
func TestARiderWithACommaInATextIsKept(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	r := registry(&now)
	id := ingest(t, r, start[0], "{D,7,17,123456,Competitor 7,Foo, Inc}")
	got := string(r.Document(id))
	if !strings.Contains(got, `"name":"Competitor 7"`) || !strings.Contains(got, `"startNumber":"17"`) || strings.Contains(got, "123456") {
		t.Errorf("document = %s", got)
	}
}

func TestMarathonBecomesAMassStart(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	r := registry(&now)
	id := ingest(t, r, start...)
	if !strings.HasPrefix(id, "marathon-20260102-") || !r.Claims(id) {
		t.Fatalf("id = %q", id)
	}
	ingest(t, r, "{S,1,1,1,400,31000,31000,False,1,0}", "{S,2,1,1,400,31500,31500,False,1,0}")
	// a repeat with other times fills in nothing and changes nothing
	ingest(t, r, "{S,1,1,1,800,45000,14000,False,1,5}", "{S,1,2,2,800,61250,30250,False,1,0}")

	body := r.Document(id)
	var doc document
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	d := doc.Distances[0]
	if doc.Name != "Test Cup" || d.Name != "Mass Start Women" || !d.IsLive || !d.MassStart || d.TotalLaps != 16 || len(d.Races) != 2 {
		t.Fatalf("document = %s", body)
	}
	want := []lap{{"00:00:31.000", "00:00:31.000"}, {"00:01:01.250", "00:00:30.250"}}
	if got := d.Races[0].Laps; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("laps = %+v", got)
	}
	if d.Races[0].Competitor.StartNumber != "11" || d.Races[0].Competitor.Name != "Competitor 1" {
		t.Errorf("competitor = %+v", d.Races[0].Competitor)
	}
	if strings.Contains(string(body), "123456") || strings.Contains(string(body), "Sponsor") {
		t.Errorf("personal data in %s", body)
	}

	data := process(t, body)
	got := data.Distances[0]
	if m := got.Meta; !m.IsMassStart || m.TotalLaps == nil || *m.TotalLaps != 16 || len(got.Competitors) != 2 {
		t.Fatalf("processed = %+v", got)
	}
	// two riders are still a mass start, and the first lap is not taken for a warm-up
	if n := got.Competitors[0].LapsCount; n != 2 {
		t.Errorf("laps count = %d", n)
	}
}

func TestMemberNumbersAreNotPassedOn(t *testing.T) {
	now := time.Now()
	_, messages, err := registry(&now).Ingest(Batch{Sender: source, Session: "s", Messages: []string{
		"{D,1,11,123456,Competitor 1,Sponsor}", "{D,1,11,123456,Name, with comma,Sponsor}", "{D,1,11,123456", "{ZZ,1,2,3}\r\n",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if strings.Contains(m, "123456") || strings.ContainsAny(m, "\r\n") {
			t.Errorf("message %q", m)
		}
	}
}

func TestLapsThatWereNotSeenStayEmpty(t *testing.T) {
	now := time.Now()
	r := registry(&now)
	id := ingest(t, r, append(start, "{S,1,3,3,1200,95000,31000,False,1,0}")...)
	var doc document
	_ = json.Unmarshal(r.Document(id), &doc)
	laps := doc.Distances[0].Races[0].Laps
	if len(laps) != 3 || laps[0] != (lap{}) || laps[2] != (lap{"00:01:35.000", "00:00:31.000"}) {
		t.Errorf("laps = %+v", laps)
	}
	// a lower number of laps is a correction
	ingest(t, r, "{S,1,1,1,400,31000,31000,False,1,0}")
	_ = json.Unmarshal(r.Document(id), &doc)
	if laps := doc.Distances[0].Races[0].Laps; len(laps) != 1 || laps[0].Time != "00:00:31.000" {
		t.Errorf("laps after correction = %+v", laps)
	}
}

func TestEachRaceIsADistance(t *testing.T) {
	now := time.Now()
	r := registry(&now)
	id := ingest(t, r, append(start, "{S,1,1,1,400,31000,31000,False,1,0}")...)
	ingest(t, r, "{WI,43,Mass Start Men Final,Mass Start Men,Test Cup,Testville,Men}", "{D,1,1,1,Competitor 9,}")
	var doc document
	_ = json.Unmarshal(r.Document(id), &doc)
	if len(doc.Distances) != 2 || doc.Distances[0].IsLive || !doc.Distances[1].IsLive || doc.Distances[1].EventNumber != 2 {
		t.Fatalf("document = %+v", doc)
	}
	// going back to a race keeps what is known of it
	ingest(t, r, start[0])
	_ = json.Unmarshal(r.Document(id), &doc)
	if len(doc.Distances) != 2 || !doc.Distances[0].IsLive || len(doc.Distances[0].Races[0].Laps) != 1 {
		t.Errorf("document = %+v", doc)
	}
}

func TestMessagesThatCannotBeUsedAreIgnored(t *testing.T) {
	now := time.Now()
	r := registry(&now)
	id := ingest(t, r, "{S,1,1,1,400,31000,31000,False,1,0}", "junk", "{}", "{WI,1,too,few}")
	if got := r.Competitions(); len(got) != 0 {
		t.Errorf("competitions = %+v", got)
	}
	ingest(t, r, start[0], "{S,x,1,1,400,31000,31000,False,1,0}", "{S,1,1,100000,400,31000,31000,False,1,0}", "{D,3,13,1,Competitor 3}")
	var doc document
	_ = json.Unmarshal(r.Document(id), &doc)
	if len(doc.Distances) != 1 || len(doc.Distances[0].Races) != 0 {
		t.Errorf("document = %+v", doc)
	}
}

func TestMarathonIsLiveWhileHeardFrom(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	r := registry(&now)
	id := ingest(t, r, start...)
	live := func() bool { return r.Competitions()[0].Live }
	if c := r.Competitions()[0]; !c.Live || c.ID != id || c.Name != "Test Cup" || c.Place != "Testville" || !c.Start.Equal(now) {
		t.Fatalf("competition = %+v", c)
	}
	now = now.Add(LiveFor)
	var doc document
	_ = json.Unmarshal(r.Document(id), &doc)
	if live() || !doc.Success || doc.Distances[0].IsLive {
		t.Errorf("silent marathon: live %v, %+v", live(), doc)
	}
	ingest(t, r) // a heartbeat
	if !live() {
		t.Error("not live after a heartbeat")
	}
	if _, _, err := r.Ingest(Batch{Sender: source, Session: "s1", End: true}); err != nil {
		t.Fatal(err)
	}
	if live() {
		t.Error("live after the end")
	}
	now = now.Add(KeepFor + time.Second)
	if got := r.Competitions(); len(got) != 0 {
		t.Errorf("competitions = %+v", got)
	}
	if data := process(t, r.Document(id)); len(data.Distances) != 0 || !strings.Contains(string(r.Document(id)), `"success":false`) {
		t.Errorf("unknown marathon = %s", r.Document(id))
	}
}

func TestMarathonsAreLimited(t *testing.T) {
	now := time.Now()
	r := registry(&now)
	add := func(i int) error {
		_, _, err := r.Ingest(Batch{Sender: strings.Repeat(string(rune('a'+i)), 32), Session: "s"})
		return err
	}
	for i := range maxEvents {
		if err := add(i); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	if err := add(maxEvents); !errors.Is(err, ErrTooMany) {
		t.Errorf("err = %v", err)
	}
	now = now.Add(LiveFor) // a marathon that went quiet makes room
	if err := add(maxEvents); err != nil {
		t.Errorf("err = %v", err)
	}
}

func TestBadBatches(t *testing.T) {
	r := New()
	for _, b := range []Batch{
		{Sender: "short", Session: "s"},
		{Sender: source, Session: ""},
		{Sender: source, Session: "a\tb"},
		{Sender: source, Session: "s", Messages: []string{strings.Repeat("x", maxMessage+1)}},
		{Sender: source, Session: "s", Messages: make([]string, maxMessages+1)},
	} {
		if _, _, err := r.Ingest(b); !errors.Is(err, ErrBadBatch) {
			t.Errorf("batch %.40v: err = %v", b, err)
		}
	}
}

func TestAnonymize(t *testing.T) {
	for in, want := range map[string]string{
		"{D,1,11,,Jane Doe,Acme}":                "{D,1,11,,Competitor 1,}",
		"{D,1,11,5,Doe, Jane,Acme}":              "{D,1,11,,Competitor 1,}",
		"{D,Jane Doe}":                           "{D}",
		"{S,1,1,1,400,1,1,False,1,0}":            "{S,1,1,1,400,1,1,False,1,0}",
		"{WI,42,Final,Mass,Cup,Testville,Women}": "{WI,42,Final,Mass,Cup,Testville,Women}",
		"{ZZ,Jane Doe,5}":                        "{ZZ,xxxx xxx,5}",
		"{S,Jane,1}":                             "{S,xxxx,1}",
		"Jane Doe 12":                            "xxxx xxx 12",
		"{Jane Doe}":                             "{xxxx xxx}",
		"{jane,True}":                            "{xxxx,xxxx}",
		"{Jane Doe,True,False}":                  "{xxxx xxx,xxxx,xxxxx}",
		"{ZZ,Bo}":                                "{ZZ,xx}",
		"{S,Bo}":                                 "{S,xx}",
		"{ZR}":                                   "{ZR}",
	} {
		if got := Anonymize(in); got != want {
			t.Errorf("Anonymize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTimeText(t *testing.T) {
	for in, want := range map[string]string{
		"31000": "00:00:31.000", "3723004": "01:02:03.004", "0": "", "-5": "", "": "", "abc": "",
		"1:02.345": "1:02.345", "31.5": "",
	} {
		if got := timeText(in); got != want {
			t.Errorf("timeText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestARestartKeepsTheRacesThatWereRecorded(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	before := registry(&now)
	id := ingest(t, before, append(start, "{S,1,1,1,400,31000,31000,False,1,0}")...)
	ingest(t, before, "{WI,43,Mass Start Men Final,Mass Start,Test Cup,Testville,Men}", "{D,3,3,,Competitor 3,}",
		"{S,3,1,1,400,30000,30000,False,1,0}")
	recorded := before.Document(id)

	// the server restarts during the second race: the source sends the state of that race only
	after := registry(&now)
	after.Restore = func(of string) []byte {
		if of != id {
			t.Errorf("restore of %q", of)
		}
		return recorded
	}
	if got := ingest(t, after); got != id {
		t.Fatalf("id = %q, want %q", got, id)
	}
	var doc document
	if err := json.Unmarshal(after.Document(id), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Success || len(doc.Distances) != 2 || doc.Distances[0].IsLive || doc.Distances[1].IsLive {
		t.Fatalf("before the state of the source: %+v", doc)
	}

	ingest(t, after, "{WI,43,Mass Start Men Final,Mass Start,Test Cup,Testville,Men}", "{D,3,3,,Competitor 3,}",
		"{S,3,2,2,800,59000,29000,False,1,0}")
	doc = document{}
	if err := json.Unmarshal(after.Document(id), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Distances) != 2 {
		t.Fatalf("distances = %+v", doc.Distances)
	}
	women, men := doc.Distances[0], doc.Distances[1]
	if women.EventNumber != 1 || women.IsLive || len(women.Races) != 2 || women.Races[0].Laps[0].LapTime != "00:00:31.000" {
		t.Errorf("recorded race = %+v", women)
	}
	if men.EventNumber != 2 || !men.IsLive || len(men.Races) != 1 || len(men.Races[0].Laps) != 2 {
		t.Errorf("current race = %+v", men)
	}
}

// A race that is started again keeps its id: a time that is earlier than a stored one shows that the stored one is not
// of this start.
func TestAnEarlierTimeReplacesWhatCannotComeBeforeIt(t *testing.T) {
	for name, c := range map[string]struct {
		before []lap
		laps   int
		total  string
		want   []lap
	}{
		"same lap, started again":    {[]lap{{"00:00:36.000", "a"}}, 1, "00:00:35.000", []lap{{"00:00:35.000", "n"}}},
		"corrected, earlier kept":    {[]lap{{"00:00:35.000", "a"}, {"00:01:10.000", "b"}}, 2, "00:01:09.000", []lap{{"00:00:35.000", "a"}, {"00:01:09.000", "n"}}},
		"lap skipped, started again": {[]lap{{"00:05:00.000", "a"}}, 3, "00:01:45.000", []lap{{}, {}, {"00:01:45.000", "n"}}},
		"next lap, started again":    {[]lap{{"00:05:00.000", "a"}, {"00:05:35.000", "b"}}, 3, "00:01:45.000", []lap{{}, {}, {"00:01:45.000", "n"}}},
		"a later time of a lap":      {[]lap{{"00:00:35.000", "a"}}, 1, "00:00:52.000", []lap{{"00:00:35.000", "a"}}},
		"a time without hours":       {[]lap{{"00:00:36.000", "a"}}, 1, "0:35.5", []lap{{"0:35.5", "n"}}},
		"no time":                    {[]lap{{"00:00:36.000", "a"}}, 1, "", []lap{{"00:00:36.000", "a"}}},
	} {
		p := &rider{laps: slices.Clone(c.before)}
		p.standing(c.laps, c.total, "n")
		if !slices.Equal(p.laps, c.want) {
			t.Errorf("%s: laps = %v, want %v", name, p.laps, c.want)
		}
	}
}

func TestTakingBackALapKeepsTheTimesOfTheOneThatRemains(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	r := registry(&now)
	id := ingest(t, r, start...)
	ingest(t, r, "{S,1,1,1,400,31000,31000,False,1,0}", "{S,1,2,2,800,61000,30000,False,1,0}", "{S,1,3,3,1200,92000,31000,False,1,0}",
		"{S,1,2,2,800,0,0,False,1,0}")
	c := process(t, r.Document(id)).Distances[0].Competitors[0]
	if c.LapsCount != 2 || c.LapTimes[1] != "30.000" || c.TotalTime == "" || !strings.HasPrefix(c.TotalTime, "00:01:01") {
		t.Errorf("laps %d %v, total %q", c.LapsCount, c.LapTimes, c.TotalTime)
	}
}

// A sender whose marathon made room for another has to send the current state again, as after a restart.
func TestARemovedMarathonChangesTheInstanceOfItsSender(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	r := registry(&now)
	ingest(t, r, start...)
	before := r.InstanceFor(source)
	if before != r.Instance() {
		t.Errorf("instance = %q", before)
	}
	now = now.Add(KeepFor + time.Second)
	ingest(t, r, "{S,1,1,1,400,31000,31000,False,1,0}")
	if after := r.InstanceFor(source); after == before {
		t.Errorf("instance stays %q", after)
	}
	if got := r.InstanceFor("ffffffffffffffffffffffffffffffff"); got != r.Instance() {
		t.Errorf("another sender is told %q", got)
	}
}

// What a resent race does not mention stays as it was recorded; what it contradicts goes.
func TestAResentRaceStartsFromWhatWasRecorded(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	before := registry(&now)
	id := ingest(t, before, append(slices.Clone(start), "{S,1,1,1,400,31000,31000,False,1,0}", "{S,1,2,2,800,61000,30000,False,1,0}",
		"{S,2,1,1,400,31500,31500,False,1,0}")...)
	recorded := before.Document(id)
	resent := func(messages ...string) []results.Competitor {
		after := registry(&now)
		after.Restore = func(string) []byte { return recorded }
		ingest(t, after, append([]string{start[0], start[2]}, messages...)...)
		return process(t, after.Document(id)).Distances[0].Competitors
	}
	laps := func(all []results.Competitor, number string) string {
		for _, c := range all {
			if c.StartNumber == number {
				return strings.Join(c.LapTimes, ",")
			}
		}
		return "missing"
	}

	// before any standing, nothing goes back
	if got := resent(); laps(got, "11") != "31.000,30.000" || laps(got, "12") != "31.500" {
		t.Errorf("names only: %+v", got)
	}
	// a later lap leaves the earlier ones, with a gap for the one in between; the rider not resent stays
	if got := resent("{S,1,4,4,1600,122000,31000,False,1,0}"); laps(got, "11") != "31.000,30.000,,31.000" || laps(got, "12") != "31.500" {
		t.Errorf("a later lap: %+v", got)
	}
	// a race that was started again drops the times it contradicts
	if got := resent("{S,1,2,2,800,59000,29000,False,1,0}", "{S,2,0,0,0,0,0,False,1,0}"); laps(got, "11") != "31.000,29.000" || laps(got, "12") != "" {
		t.Errorf("another run: %+v", got)
	}
}
