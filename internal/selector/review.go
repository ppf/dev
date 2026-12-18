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
	// A code fence's line: its run of backticks or tildes, then what follows it
	fenceMark = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

// ReviewFields reads a close's rounds and not_fixed from a worker's final message, its line breaks kept: only its last
// nonblank line, when that is ReviewLine's form and nothing else, not indented and not in a code fence left open. ok is
// false otherwise.
func ReviewFields(note string) (rounds, notFixed int, ok bool) {
	var last, fence string
	for l := range strings.SplitSeq(note, "\n") {
		l = strings.TrimRight(l, " \t\r")
		if l == "" {
			continue
		}
		last = l
		mark := fenceMark.FindStringSubmatch(l)
		switch {
		case mark == nil:
		case fence == "":
			fence = mark[1]
		case mark[2] == "" && strings.HasPrefix(mark[1], fence):
			// Only a run as long as the opening one, of its character and alone on its line, closes it
			fence = ""
		}
	}
	m := reviewLine.FindStringSubmatch(last)
	if m == nil || fence != "" {
		return 0, 0, false
	}
	rounds, _ = strconv.Atoi(m[1])
	notFixed, _ = strconv.Atoi(m[2])
	return rounds, notFixed, true
}
