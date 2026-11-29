package marathon

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A message is "{TYPE,field,...}". These are the types that are read, with their number of fields; a message of such
// a type with another number is not used (see known).
var fieldCounts = map[string]int{"WI": 6, "WL": 2, "D": 5, "S": 9}

// memberField is the position of the member number in the parts of a rider message. It identifies a person and is not
// kept.
const memberField = 3

// split cuts a message into its type and fields; ok is false for text that is not one framed message.
func split(msg string) (parts []string, ok bool) {
	if len(msg) < 2 || msg[0] != '{' || msg[len(msg)-1] != '}' {
		return nil, false
	}
	return strings.Split(msg[1:len(msg)-1], ","), true
}

func join(parts []string) string { return "{" + strings.Join(parts, ",") + "}" }

// known reports whether parts have the number of fields of their type. Commas are not escaped, so a rider message has
// more when a text of it has one. The bib, the display number and the member number come before the texts and stay in
// place; the name is then cut at its comma.
func known(parts []string) bool {
	n, ok := fieldCounts[parts[0]]
	return ok && (len(parts) == n+1 || parts[0] == "D" && len(parts) > n+1)
}

// Strip removes the member number from a rider message, also from one with a wrong number of fields, and line breaks
// from any message.
func Strip(msg string) string {
	msg = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(msg)
	parts, ok := split(msg)
	if !ok {
		if strings.HasPrefix(msg, "{D,") {
			return "{D}" // cut off, so there is no telling what is where
		}
		return msg
	}
	if parts[0] != "D" || len(parts) <= memberField {
		return msg
	}
	parts[memberField] = ""
	return join(parts)
}

var (
	wordRe = regexp.MustCompile(`\p{L}{3,}`)
	letter = regexp.MustCompile(`\p{L}`)
	bibRe  = regexp.MustCompile(`^\d{1,6}$`)
	typeRe = regexp.MustCompile(`^[A-Z]{1,3}$`)
)

// Anonymize removes who the competitors are from a message, for a download: a rider keeps the bib and is called
// "Competitor <bib>". The race information is kept. A message that is not understood, or has a word where none is
// expected, has the letters after its type replaced by x, which keeps its shape.
func Anonymize(msg string) string {
	parts, ok := split(msg)
	if !ok {
		return letter.ReplaceAllString(msg, "x")
	}
	switch {
	case parts[0] == "D":
		if len(parts) < 2 || !bibRe.MatchString(parts[1]) {
			return "{D}"
		}
		show := ""
		if len(parts) > 2 && bibRe.MatchString(parts[2]) {
			show = parts[2]
		}
		return join([]string{"D", parts[1], show, "", "Competitor " + parts[1], ""})
	case parts[0] == "WI" && known(parts):
		return msg
	}
	if !known(parts) || slices.ContainsFunc(parts[1:], isWord) {
		return "{" + typeOf(parts) + letter.ReplaceAllString(strings.TrimPrefix(join(parts), "{"+parts[0]), "x")
	}
	return msg
}

func isWord(field string) bool {
	return field != "True" && field != "False" && wordRe.MatchString(field)
}

// typeOf is the type of a message when it looks like one, else its shape.
func typeOf(parts []string) string {
	if typeRe.MatchString(parts[0]) {
		return parts[0]
	}
	return letter.ReplaceAllString(parts[0], "x")
}

var clockRe = regexp.MustCompile(`^(\d{1,3}:){0,2}\d{1,3}([.]\d{1,7})?$`)

// duration is the length of a time text; ok is false for no time.
func duration(s string) (d time.Duration, ok bool) {
	if !clockRe.MatchString(s) {
		return 0, false
	}
	var seconds float64
	for part := range strings.SplitSeq(s, ":") {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, false
		}
		seconds = seconds*60 + v
	}
	return time.Duration(math.Round(seconds*1000)) * time.Millisecond, true
}

// timeText turns a time of the timing stream into "hh:mm:ss.fff". The timing stream gives milliseconds; text that already is a time
// is kept. Zero and anything else is no time.
func timeText(s string) string {
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		if ms <= 0 || ms >= 100*3600*1000 {
			return ""
		}
		return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
	}
	if strings.Contains(s, ":") && clockRe.MatchString(s) {
		return s
	}
	return ""
}
