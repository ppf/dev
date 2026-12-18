package selector

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ReviewLine is the fixed line a worker's final note ends with, as the standing worker rules show it.
const ReviewLine = "review: rounds=2 not_fixed=1"

const reviewForm = `review: rounds=(\d{1,3}) not_fixed=(\d{1,3})`

var (
	reviewLine = regexp.MustCompile(`^` + reviewForm + `$`)
	// A note kept as one line (its whitespace collapsed) has no lines to tell apart: only its end counts
	reviewEnd = regexp.MustCompile(`(?:^|\s)` + reviewForm + `$`)
)

// ReviewFields reads a close's rounds and not_fixed from a worker's final note: its last line that is ReviewLine's
// form and nothing else, outside a code fence and not indented, or for a note of one line that form at its end, after
// no quote or list mark. ok is false without one. A one-line note that names the form unquoted at its very end is read.
func ReviewFields(note string) (rounds, notFixed int, ok bool) {
	note = strings.TrimSpace(note)
	var m []string
	if lines := strings.Split(note, "\n"); len(lines) > 1 {
		fenced := false
		for _, l := range lines {
			l = strings.TrimRight(l, " \t\r")
			if strings.HasPrefix(strings.TrimSpace(l), "```") {
				fenced = !fenced
			} else if found := reviewLine.FindStringSubmatch(l); found != nil && !fenced {
				m = found
			}
		}
	} else if m = reviewEnd.FindStringSubmatch(note); m != nil {
		before := strings.Fields(note[:len(note)-len(strings.TrimSpace(m[0]))])
		if len(before) > 0 && slices.Contains([]string{">", "-", "*", "+", "•"}, before[len(before)-1]) {
			m = nil
		}
	}
	if m == nil {
		return 0, 0, false
	}
	rounds, _ = strconv.Atoi(m[1])
	notFixed, _ = strconv.Atoi(m[2])
	return rounds, notFixed, true
}
