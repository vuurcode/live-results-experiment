package results

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

func TestFormatTime(t *testing.T) {
	cases := map[string]string{
		"":                "",
		"00:00:05.123456": "5.123",
		"00:01:05.5":      "1:05.5",
		"0:00:00.000":     "0.000",
		"01:02:03.004":    "1:2:03.004", // inner parts are not re-padded (same as the Python original)
		"12.3456":         "12.345",
		"007":             "7",
	}
	for in, want := range cases {
		if got := formatTime(in); got != want {
			t.Errorf("formatTime(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseSeconds(t *testing.T) {
	cases := map[string]float64{"": 0, "5.5": 5.5, "1:05.5": 65.5, "1:01:05": 3665, "x": 0}
	for in, want := range cases {
		if got := parseSeconds(in); got != want {
			t.Errorf("parseSeconds(%q) = %v, want %v", in, got, want)
		}
	}
}

func lap(total, lapTime string) rawLap { return rawLap{Time: total, LapTime: lapTime} }

func race(id string, heat int, laps ...rawLap) rawRace {
	return rawRace{ID: id, Heat: heat, Competitor: rawCompetitor{Name: "C" + id, StartNumber: flexString(id)}, Laps: laps}
}

func TestProcessMassStart(t *testing.T) {
	raw := &RawData{Name: "Event", Distances: []rawDistance{{
		ID: "d1", Name: "Elimination 3 laps", Races: []rawRace{
			race("1", 1, lap("00:00:09.000", "00:00:09.000"), lap("00:00:19.000", "00:00:10.000"), lap("00:00:29.000", "00:00:10.000"), lap("00:00:39.000", "00:00:10.000")),
			race("2", 1, lap("00:00:09.500", "00:00:09.500"), lap("00:00:19.500", "00:00:10.000")),
			race("3", 1),
		},
	}}}
	p := Process(raw)
	d := p.Distances[0]
	if !d.Meta.IsMassStart || d.Meta.TotalLaps == nil || *d.Meta.TotalLaps != 3 || !d.Meta.AnyFinished {
		t.Fatalf("unexpected meta: %+v", d.Meta)
	}
	if d.Meta.HeatGroups == nil || len(d.Meta.HeatGroups) != 0 {
		t.Errorf("mass start heat_groups must be an empty list, got %#v", d.Meta.HeatGroups)
	}
	ids := []string{d.Competitors[0].ID, d.Competitors[1].ID, d.Competitors[2].ID}
	if strings.Join(ids, ",") != "1,2,3" {
		t.Errorf("order = %v, want 1,2,3 (laps desc, no-time last)", ids)
	}
	first := d.Competitors[0]
	if first.LapsCount != 3 || first.FinishedRank == nil || *first.FinishedRank != 1 || *first.LapsRemaining != 0 {
		t.Errorf("leader wrong: %+v", first)
	}
	if first.Lane != "black" || first.TotalTime != "00:00:39.000" || first.FormattedTotalTime != "39.000" {
		t.Errorf("leader time/lane wrong: %+v", first)
	}
	if rem := d.Competitors[1].LapsRemaining; rem == nil || *rem != 2 || d.Competitors[1].FinishedRank != nil {
		t.Errorf("second place wrong: %+v", d.Competitors[1])
	}
}

func TestProcessIndividualHeats(t *testing.T) {
	a, b := race("1", 2, lap("00:00:20.000", "00:00:20.000")), race("2", 1)
	a.Lane, a.InvalidReason, a.PersonalRecord = "white", "DQ", "00:00:19.123456"
	raw := &RawData{Distances: []rawDistance{{ID: "d1", Name: "500 meter", EventNumber: 2, Races: []rawRace{a, b}}}}
	d := Process(raw).Distances[0]
	if d.Meta.IsMassStart || d.Meta.DistanceMeters == nil || *d.Meta.DistanceMeters != 500 {
		t.Fatalf("unexpected meta: %+v", d.Meta)
	}
	if len(d.Meta.HeatGroups) != 2 || d.Meta.HeatGroups[0].Heat != 1 {
		t.Errorf("heat groups not sorted by heat: %+v", d.Meta.HeatGroups)
	}
	c := d.Competitors[0]
	if c.Lane != "white" || c.InvalidReason == nil || *c.InvalidReason != "DQ" || c.PersonalRecord == nil || *c.PersonalRecord != "19.123" {
		t.Errorf("competitor wrong: %+v", c)
	}
	if d.Competitors[1].Lane != "black" || d.Competitors[1].Remark != nil {
		t.Errorf("empty lane/remark handling wrong: %+v", d.Competitors[1])
	}
}

func TestTimesOfRacesThatMustNotShowThemAreNotSent(t *testing.T) {
	for _, code := range []string{"DNS", "DQ", "WDR", "dq"} {
		for _, inInvalid := range []bool{true, false} {
			r := race("1", 1, lap("00:00:10.000", "00:00:10.000"), lap("00:00:20.000", "00:00:10.000"))
			if inInvalid {
				r.InvalidReason = code
			} else {
				r.Remark = "PR " + code
			}
			raw := &RawData{Distances: []rawDistance{{ID: "d1", Name: "1000 meter", Races: []rawRace{r, race("2", 1)}}}}
			c := Process(raw).Distances[0].Competitors
			for _, comp := range c {
				if comp.ID == r.ID && (comp.LapsCount != 0 || len(comp.LapTimes) != 0 || comp.TotalTime != "" || comp.FormattedTotalTime != "") {
					t.Errorf("%s (invalid reason: %v): times were sent: %+v", code, inInvalid, comp)
				}
			}
		}
	}
	shown := race("1", 1, lap("00:00:10.000", "00:00:10.000"))
	shown.Remark = "DNF"
	if c := Process(&RawData{Distances: []rawDistance{{ID: "d1", Name: "1000 meter", Races: []rawRace{shown, race("2", 1)}}}}).Distances[0].Competitors[0]; c.LapsCount != 1 {
		t.Errorf("a did-not-finish keeps its times: %+v", c)
	}
}

func TestStartNumberAcceptsNumbers(t *testing.T) {
	var r rawRace
	if err := json.Unmarshal([]byte(`{"competitor":{"startNumber":12}}`), &r); err != nil || r.Competitor.StartNumber != "12" {
		t.Fatalf("got %q, err %v", r.Competitor.StartNumber, err)
	}
}

func TestProcessReadsTheDistanceOfAPairedEventFromItsFirstNumber(t *testing.T) {
	for name, want := range map[string]int{"500 meter - omloop 1": 500, "500 bij 1000 meter": 500, "1500 meter": 1500, "100m": 100} {
		raw := &RawData{Distances: []rawDistance{{ID: "d1", Name: name, Races: []rawRace{race("1", 1), race("2", 1)}}}}
		got := Process(raw).Distances[0].Meta.DistanceMeters
		if got == nil || *got != want {
			t.Errorf("%q: distance %v, want %d", name, got, want)
		}
	}
}

func TestDistanceComplete(t *testing.T) {
	meters, none := 1000, 0
	individual := func(laps ...int) Distance {
		d := Distance{Meta: DistanceMeta{DistanceMeters: &meters}}
		for _, n := range laps {
			d.Competitors = append(d.Competitors, Competitor{LapsCount: n})
		}
		return d
	}
	if individual().Complete() {
		t.Fatal("a distance without skaters is not complete")
	}
	if individual(3, 3, 0).Complete() || !individual(3, 3, 3).Complete() { // 1000 m is three laps of the 400 m track
		t.Fatal("an individual distance is complete when everyone has skated all laps")
	}
	dnf := "DNF"
	d := individual(3, 1)
	d.Competitors[1].InvalidReason = &dnf
	if !d.Complete() {
		t.Fatal("a skater with an invalid result counts as done")
	}
	mass := Distance{Meta: DistanceMeta{IsMassStart: true}, Competitors: []Competitor{{LapsRemaining: &none}, {LapsRemaining: &meters}}}
	if mass.Complete() {
		t.Fatal("a mass start with laps to go is not complete")
	}
	mass.Competitors[1].LapsRemaining = &none
	if !mass.Complete() {
		t.Fatal("a mass start where everyone finished is complete")
	}
}

func TestProcessDropsRacesSupersededByAChangedDraw(t *testing.T) {
	entry := func(id, comp string, heat int, laps ...rawLap) rawRace {
		r := race(id, heat, laps...)
		r.Competitor.ID = comp
		return r
	}
	done := lap("00:00:30.000", "00:00:30.000")
	build := func(races ...rawRace) []Competitor {
		raw := &RawData{Name: "E", Distances: []rawDistance{{ID: "d1", Name: "Men 5000m", Races: races}}}
		return Process(raw).Distances[0].Competitors
	}
	ids := func(cs []Competitor) string {
		var out []string
		for _, c := range cs {
			out = append(out, c.ID)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}

	// the entry without an outcome goes once the competitor's other entry has one
	if got := ids(build(entry("old", "a", 2), entry("new", "a", 4, done), entry("b", "b", 4))); got != "b,new" {
		t.Errorf("kept %q, want b,new", got)
	}
	// while neither has one, which of them counts is not known
	if got := ids(build(entry("x", "a", 2), entry("y", "a", 4))); got != "x,y" {
		t.Errorf("kept %q, want x,y", got)
	}
	// a race that explains why it has no laps is an outcome
	dns := entry("dns", "a", 2)
	dns.Remark = "DNS"
	if got := ids(build(dns, entry("other", "a", 4))); got != "dns" {
		t.Errorf("kept %q, want dns", got)
	}
}

func TestADistanceCanSayItIsAMassStart(t *testing.T) {
	var raw RawData
	body := `{"distances":[{"id":"d","name":"Final","massStart":true,"totalLaps":16,"races":[
		{"id":"r1","heat":1,"competitor":{"name":"A","startNumber":"1"},"laps":[{"time":"00:00:31.000","lapTime":"00:00:31.000"}]}]}]}`
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	d := Process(&raw).Distances[0]
	if !d.Meta.IsMassStart || d.Meta.TotalLaps == nil || *d.Meta.TotalLaps != 16 || d.Competitors[0].LapsCount != 1 {
		t.Errorf("distance = %+v", d)
	}
}

// The data source can list one crossing of the line twice.
func TestProcessDropsRepeatedLaps(t *testing.T) {
	processed := func(distance rawDistance) Competitor {
		return Process(&RawData{Distances: []rawDistance{distance}}).Distances[0].Competitors[0]
	}
	check := func(what string, c Competitor, total string, lapTimes ...string) {
		t.Helper()
		if c.TotalTime != total || c.LapsCount != len(lapTimes) || strings.Join(c.LapTimes, " ") != strings.Join(lapTimes, " ") {
			t.Errorf("%s: total %q, laps %d %v, want %q %v", what, c.TotalTime, c.LapsCount, c.LapTimes, total, lapTimes)
		}
	}
	individual := func(laps ...rawLap) rawDistance {
		return rawDistance{ID: "d1", Name: "1000 meter", Races: []rawRace{race("1", 1, laps...)}}
	}

	check("the opening lap twice", processed(individual(
		lap("00:00:15.3900000", "00:00:15.3900000"), lap("00:00:15.3900000", "00:00:15.3900000"),
	)), "00:00:15.3900000", "15.390")

	// each passing twice, a fraction apart: the lap after a left out one counts from the passing that stays
	check("every passing twice", processed(individual(
		lap("00:00:23.7500000", "00:00:23.7500000"), lap("00:00:23.8100000", "00:00:23.8100000"),
		lap("00:01:04.3300000", "00:00:40.5200000"), lap("00:01:04.3400000", "00:00:40.5900000"),
		lap("00:01:44.8700000", "00:00:40.5300000"),
	)), "00:01:44.8700000", "23.750", "40.580", "40.540")

	check("a passing 4.5 s later", processed(individual(
		lap("00:00:20.0000000", "00:00:20.0000000"), lap("00:00:24.5000000", "00:00:24.5000000"),
	)), "00:00:20.0000000", "20.000")

	check("short laps are laps", processed(individual(
		lap("00:00:20.0000000", "00:00:20.0000000"), lap("00:00:35.0000000", "00:00:15.0000000"),
	)), "00:00:35.0000000", "20.000", "15.000")

	// a marathon has laps without times for those that were not seen
	check("laps that were not seen", processed(rawDistance{ID: "m", Name: "Marathon", MassStart: true, TotalLaps: 4, Races: []rawRace{
		race("1", 1, lap("", ""), lap("", ""), lap("00:01:30.0000000", "00:00:30.0000000")),
	}}), "00:01:30.0000000", "", "", "30.000")

	check("a repeat before a lap that was not seen", processed(rawDistance{ID: "m", Name: "Marathon", MassStart: true, TotalLaps: 4, Races: []rawRace{
		race("1", 1, lap("00:00:30.0000000", "00:00:30.0000000"), lap("00:00:33.0000000", "00:00:03.0000000"), lap("", ""), lap("00:01:35.0000000", "00:00:31.0000000")),
	}}), "00:01:35.0000000", "30.000", "", "31.000")

	// the warm-up lap is dropped after the repeats, which would else leave one of them as the first lap
	check("a repeated warm-up lap", processed(rawDistance{ID: "m", Name: "Mass Start (4 ronden)", Races: []rawRace{
		race("1", 1, lap("00:00:50.0000000", "00:00:50.0000000"), lap("00:00:50.0000000", "00:00:50.0000000"), lap("00:01:20.0000000", "00:00:30.0000000")),
		race("2", 1), race("3", 1),
	}}), "00:01:20.0000000", "30.000")
}
