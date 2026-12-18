package selector

import (
	"regexp"
	"strconv"
	"strings"
)

// ReviewLine is the fixed line a worker's final note ends with, as the standing worker rules show it.
const ReviewLine = "review: rounds=2 not_fixed=1"

var (
	reviewLine = regexp.MustCompile(`^review: rounds=(\d{1,3}) not_fixed=(\d{1,3})$`)
	// A note kept as one line (its whitespace collapsed) has no lines to tell apart: only its end counts
	reviewEnd = regexp.MustCompile(`(?:^|\s)review: rounds=(\d{1,3}) not_fixed=(\d{1,3})$`)
)

// ReviewFields reads a close's rounds and not_fixed from a worker's final note: its last line that is ReviewLine's
// form and nothing else, or for a note of one line that form at its end. A line that quotes it, or carries more, is
// not read; ok is false without one.
func ReviewFields(note string) (rounds, notFixed int, ok bool) {
	note = strings.TrimSpace(note)
	var m []string
	if lines := strings.Split(note, "\n"); len(lines) > 1 {
		for i := len(lines) - 1; i >= 0 && m == nil; i-- {
			m = reviewLine.FindStringSubmatch(strings.TrimSpace(lines[i]))
		}
	} else {
		m = reviewEnd.FindStringSubmatch(note)
	}
	if m == nil {
		return 0, 0, false
	}
	rounds, _ = strconv.Atoi(m[1])
	notFixed, _ = strconv.Atoi(m[2])
	return rounds, notFixed, true
}
