package inbox

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// clockReset is the reset in a Codex limit's note, as wait.Clock wrote it: "resets 13:55", "resets Dec 15 09:00".
var clockReset = regexp.MustCompile(`resets ((?:[A-Z][a-z]{2} \d{1,2} )?\d{2}:\d{2})\)`)

// LimitNote reports a failed note (OptNote) of label's agent ("Claude", "Codex", "Agy", "OpenCode") that a rate limit
// made, and its reset: the note has only a clock time, read from when it was written; the zero time when either is unknown.
func LimitNote(label, note string, written time.Time) (reset time.Time, limited bool) {
	text, failed := strings.CutPrefix(note, Failed+": ")
	if !failed {
		return time.Time{}, false
	}
	// The note's words are the agent's own too: the next agent WorkerHook adds at a limit tells
	next := strings.Contains(text, "; next: ")
	switch label {
	case "Agy":
		limited = next && isRateLimitError([]byte(text))
	case "OpenCode":
		raw, _ := json.Marshal(text)
		limited = next && openCodeLimit(raw)
	default:
		limited = strings.HasPrefix(text, "rate_limit")
	}
	if !limited || written.IsZero() {
		return time.Time{}, limited
	}
	if m := clockReset.FindStringSubmatch(text); m != nil {
		return clockOf(m[1], written), true
	}
	reset, _ = ResetTime(text, written)
	return reset, true
}

// clockOf reads back what wait.Clock wrote at now: that day's time, or the date's, next year's for an earlier month.
func clockOf(s string, now time.Time) time.Time {
	if t, err := time.ParseInLocation("15:04", s, now.Location()); err == nil {
		return time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	}
	t, err := time.ParseInLocation("Jan 2 15:04", s, now.Location())
	if err != nil {
		return time.Time{}
	}
	year := now.Year()
	if t.Month() < now.Month() {
		year++
	}
	return time.Date(year, t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
}
