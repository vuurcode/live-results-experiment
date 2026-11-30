// Package results turns the raw competition document of the live results API into the state the dashboard shows:
// sorted, ranked and grouped per distance.
package results

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ── raw source data ───────────────────────────────────────────────────────────

// RawData is the competition document as the data source serves it.
type RawData struct {
	Success      *bool         `json:"success"` // false when the competition is not live; absent in older payloads
	ErrorMessage string        `json:"errorMessage"`
	Name         string        `json:"name"`
	Distances    []rawDistance `json:"distances"`
}

// Live reports whether the source flags a distance as live: a competition that is not live has none, nor has a
// competition between its distances.
func (r *RawData) Live() bool {
	if r.Success != nil && !*r.Success {
		return false
	}
	for _, d := range r.Distances {
		if d.IsLive {
			return true
		}
	}
	return false
}

type rawDistance struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	EventNumber float64   `json:"eventNumber"`
	IsLive      bool      `json:"isLive"`
	Races       []rawRace `json:"races"`
	// MassStart and TotalLaps are not part of the live results API. A source that knows them (see package marathon) sets
	// them: its distance is then a mass start whatever its races look like, without a warm-up lap among the laps.
	MassStart bool `json:"massStart"`
	TotalLaps int  `json:"totalLaps"`
}

type rawRace struct {
	ID             string        `json:"id"`
	Heat           int           `json:"heat"`
	Lane           string        `json:"lane"`
	Competitor     rawCompetitor `json:"competitor"`
	Laps           []rawLap      `json:"laps"`
	PersonalRecord string        `json:"personalRecord"`
	InvalidReason  string        `json:"invalidReason"`
	Remark         string        `json:"remark"`
}

type rawCompetitor struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	StartNumber flexString `json:"startNumber"`
	Category    string     `json:"category"`
	ClubCode    string     `json:"clubCode"`
}

type rawLap struct {
	Time    string `json:"time"`
	LapTime string `json:"lapTime"`
}

// flexString accepts a JSON string or number (start numbers are strings today).
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flexString(n.String())
	return nil
}

// ── processed state (sent to the frontend) ────────────────────────────────────

type HeatGroup struct {
	Heat    int      `json:"heat"`
	RaceIDs []string `json:"race_ids"`
}

type DistanceMeta struct {
	ID             string      `json:"id"`
	Name           string      `json:"name"`
	EventNumber    float64     `json:"event_number"`
	IsLive         bool        `json:"is_live"`
	IsMassStart    bool        `json:"is_mass_start"`
	DistanceMeters *int        `json:"distance_meters"`
	TotalLaps      *int        `json:"total_laps"`
	AnyFinished    bool        `json:"any_finished"`
	HeatGroups     []HeatGroup `json:"heat_groups"`
}

type Competitor struct {
	StartNumber        string   `json:"start_number"`
	Name               string   `json:"name"`
	LapsCount          int      `json:"laps_count"`
	TotalTime          string   `json:"total_time"`
	ID                 string   `json:"id"`
	DistanceID         string   `json:"distance_id"`
	Category           *string  `json:"category"`
	ClubCode           *string  `json:"club_code"`
	Heat               int      `json:"heat"`
	Lane               string   `json:"lane"`
	FormattedTotalTime string   `json:"formatted_total_time"`
	LapTimes           []string `json:"lap_times"`
	PersonalRecord     *string  `json:"personal_record"`
	LapsRemaining      *int     `json:"laps_remaining"`
	FinishedRank       *int     `json:"finished_rank"`
	InvalidReason      *string  `json:"invalid_reason"`
	Remark             *string  `json:"remark"`
}

// Distance is one processed distance with its competitors.
type Distance struct {
	Meta        DistanceMeta
	Competitors []Competitor // stable broadcast order: laps desc, time asc, no-time last
}

// LapsNeeded is the number of laps of an individual distance on a 400 m track (the first one takes the remainder),
// or false when the distance is a mass start or its length is unknown.
func (m DistanceMeta) LapsNeeded() (int, bool) {
	if m.IsMassStart || m.DistanceMeters == nil || *m.DistanceMeters <= 0 {
		return 0, false
	}
	return (*m.DistanceMeters + 399) / 400, true
}

// Complete tells whether every skater of the distance has skated it out: all laps of a mass start, or the laps of an
// individual distance on a 400 m track (the first one takes the remainder). Skaters with an invalid result count as
// done, and a distance without skaters is not complete.
func (d Distance) Complete() bool {
	if len(d.Competitors) == 0 {
		return false
	}
	lapsNeeded, known := d.Meta.LapsNeeded()
	if !d.Meta.IsMassStart && !known {
		return false
	}
	for _, c := range d.Competitors {
		if c.InvalidReason != nil {
			continue
		}
		if d.Meta.IsMassStart && (c.LapsRemaining == nil || *c.LapsRemaining > 0) {
			return false
		}
		if !d.Meta.IsMassStart && c.LapsCount < lapsNeeded {
			return false
		}
	}
	return true
}

// Processed is the processed state of one competition.
type Processed struct {
	Name      string
	Distances []Distance
}

var (
	lapsRe = regexp.MustCompile(`(?i)(\d+)\s*(?:laps?|ronden?|rondes?)`)
	// "500 bij 1000 meter" is a 500m skated in the 1000m event: the first number is the distance
	metersRe = regexp.MustCompile(`(?i)(\d+)\s*(?:m\b|meter|bij\b)`)
)

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func extractInt(re *regexp.Regexp, s string) *int {
	m := re.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}
	return &n
}

// Codes in a race's remark or invalid reason for which the data source may hold times that are not allowed to be shown:
// did not start, disqualified, withdrawn. A did-not-finish keeps its times.
var timeHidingCodes = map[string]bool{"DNS": true, "DQ": true, "WDR": true}

// HidesTimes reports whether the invalid reason or remark (space separated codes) marks a race whose times must not be shown.
func HidesTimes(invalidReason, remark string) bool {
	for _, code := range strings.Fields(invalidReason + " " + remark) {
		if timeHidingCodes[strings.ToUpper(code)] {
			return true
		}
	}
	return false
}

// hasOutcome reports whether a race has anything of a result: laps, or a reason or remark that explains why not.
func (r *rawRace) hasOutcome() bool {
	return len(r.Laps) > 0 || r.InvalidReason != "" || r.Remark != ""
}

// dropSupersededRaces removes the races of a competitor that were replaced by a change of the draw. The data source
// keeps the original entry beside the new one, so a competitor can be listed twice in a distance; once one of the
// entries has an outcome the others are leftovers. While none has, they all stay: it is not known which one counts.
func dropSupersededRaces(races []rawRace) []rawRace {
	withOutcome := map[string]bool{}
	for i := range races {
		if id := races[i].Competitor.ID; id != "" && races[i].hasOutcome() {
			withOutcome[id] = true
		}
	}
	if len(withOutcome) == 0 {
		return races
	}
	kept := make([]rawRace, 0, len(races))
	for i := range races {
		if withOutcome[races[i].Competitor.ID] && !races[i].hasOutcome() {
			continue
		}
		kept = append(kept, races[i])
	}
	return kept
}

// minLapSeconds is the shortest time between two passings that makes them two laps. No lap is skated this fast (the
// shortest ones, of a team sprint, take about three times as long).
const minLapSeconds = 5

// dropRepeatedLaps leaves out the laps that are a passing already listed: the data source can list one crossing of the
// line twice, with the same race time or one a fraction apart, which would count as a lap skated. The first of them
// stays, and the lap after a left out one gets its lap time from the laps that stay. A lap without a race time (one of
// a marathon that was not seen) is a lap of its own.
func dropRepeatedLaps(laps []rawLap) []rawLap {
	kept := make([]rawLap, 0, len(laps))
	previous := "" // the race time of the latest kept lap that has one
	dropped := false
	for _, lap := range laps {
		if lap.Time != "" && previous != "" && math.Abs(parseSeconds(lap.Time)-parseSeconds(previous)) < minLapSeconds {
			dropped = true
			continue
		}
		if dropped && lap.Time != "" && lap.LapTime != "" {
			lap.LapTime = timeBetween(previous, lap.Time)
		}
		if lap.Time != "" {
			previous = lap.Time
		}
		dropped = false // only the lap right after a left out one counts from further back
		kept = append(kept, lap)
	}
	return kept
}

// Process turns raw source data into fully computed dashboard state.
func Process(raw *RawData) *Processed {
	out := &Processed{Name: raw.Name}

	for _, dist := range raw.Distances {
		races := dist.Races

		heats := make(map[int]struct{})
		for _, r := range races {
			heats[r.Heat] = struct{}{}
		}
		isMassStart := dist.MassStart || len(races) > 2 && len(heats) == 1

		var totalLaps, distanceMeters *int
		if isMassStart {
			totalLaps = extractInt(lapsRe, dist.Name)
			if n := dist.TotalLaps; n > 0 {
				totalLaps = &n
			}
		} else {
			distanceMeters = extractInt(metersRe, dist.Name)
			races = dropSupersededRaces(races)
		}

		type sortable struct {
			comp Competitor
			secs float64
		}
		processed := make([]sortable, 0, len(races))
		for _, race := range races {
			laps := dropRepeatedLaps(race.Laps)
			if HidesTimes(race.InvalidReason, race.Remark) {
				laps = nil // the laps are never sent, so the viewer cannot show them
			}
			if isMassStart && !dist.MassStart && len(laps) > 0 {
				laps = laps[1:] // omit warmup
			}

			totalTime, formattedTotal := "", ""
			if len(laps) > 0 {
				best, bestSecs := 0, parseSeconds(laps[0].Time)
				for i := 1; i < len(laps); i++ {
					if s := parseSeconds(laps[i].Time); s > bestSecs {
						best, bestSecs = i, s
					}
				}
				totalTime = laps[best].Time
				formattedTotal = formatTime(totalTime)
			}

			lane := "black"
			if !isMassStart && race.Lane != "" {
				lane = race.Lane
			}

			lapTimes := make([]string, len(laps))
			for i, lap := range laps {
				lapTimes[i] = formatTime(lap.LapTime)
			}

			var personalRecord *string
			if race.PersonalRecord != "" {
				pr := formatTime(race.PersonalRecord)
				personalRecord = &pr
			}

			secs := math.Inf(1)
			if totalTime != "" {
				secs = parseSeconds(totalTime)
			}

			processed = append(processed, sortable{
				comp: Competitor{
					StartNumber:        string(race.Competitor.StartNumber),
					Name:               race.Competitor.Name,
					LapsCount:          len(laps),
					TotalTime:          totalTime,
					ID:                 race.ID,
					DistanceID:         dist.ID,
					Category:           strPtr(race.Competitor.Category),
					ClubCode:           strPtr(race.Competitor.ClubCode),
					Heat:               race.Heat,
					Lane:               lane,
					FormattedTotalTime: formattedTotal,
					LapTimes:           lapTimes,
					PersonalRecord:     personalRecord,
					InvalidReason:      strPtr(race.InvalidReason),
					Remark:             strPtr(race.Remark),
				},
				secs: secs,
			})
		}

		// Stable ordering for the broadcast sequence only; the frontend computes positions itself.
		sort.SliceStable(processed, func(i, j int) bool {
			a, b := processed[i], processed[j]
			if a.comp.LapsCount != b.comp.LapsCount {
				return a.comp.LapsCount > b.comp.LapsCount
			}
			return a.secs < b.secs
		})

		comps := make([]Competitor, len(processed))
		for i := range processed {
			comps[i] = processed[i].comp
		}

		anyFinished := false
		if isMassStart && totalLaps != nil && *totalLaps != 0 {
			rank := 1
			for i := range comps {
				remaining := max(0, *totalLaps-comps[i].LapsCount)
				comps[i].LapsRemaining = &remaining
				if remaining == 0 {
					r := rank
					comps[i].FinishedRank = &r
					rank++
					anyFinished = true
				}
			}
		}

		heatGroups := []HeatGroup{}
		if !isMassStart {
			byHeat := make(map[int][]string)
			for _, c := range comps {
				byHeat[c.Heat] = append(byHeat[c.Heat], c.ID)
			}
			keys := make([]int, 0, len(byHeat))
			for h := range byHeat {
				keys = append(keys, h)
			}
			sort.Ints(keys)
			for _, h := range keys {
				heatGroups = append(heatGroups, HeatGroup{Heat: h, RaceIDs: byHeat[h]})
			}
		}

		out.Distances = append(out.Distances, Distance{
			Meta: DistanceMeta{
				ID:             dist.ID,
				Name:           dist.Name,
				EventNumber:    dist.EventNumber,
				IsLive:         dist.IsLive,
				IsMassStart:    isMassStart,
				DistanceMeters: distanceMeters,
				TotalLaps:      totalLaps,
				AnyFinished:    anyFinished,
				HeatGroups:     heatGroups,
			},
			Competitors: comps,
		})
	}
	return out
}
