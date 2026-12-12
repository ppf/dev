package todo

import (
	"regexp"
	"strings"
)

// count is a number and word opening brackets, then ")", ";", "," or ":": "(6 maili)", "(35 maili; ostatni …)", while
// dates and other numbers (a PR, an amount, a price per month) are news.
var count = regexp.MustCompile(`\(\d+\s+(\pL+)([);,:])`)

const months = " january jan february feb march mar april apr may june jun july jul august aug september sep sept october oct november nov december dec stycznia sty lutego lut marca mar kwietnia kwi maja maj czerwca cze lipca lip sierpnia sie września wrz października paź listopada lis grudnia gru "

// SameAsk reports texts a and b of one item asking the same but for their counts: no new question.
func SameAsk(a, b string) bool { return sameBar(a, b) || Gist(a, nil) == Gist(b, nil) }

// Gist is an item's text and options with its counts folded, so a note on it that only bumps one ("(6 mails)" → "(7
// mails)") reads the same; a unit keeps all but its last 2 letters (at least 3), so a plural ending may change ("6
// maili", "23 maile").
func Gist(text string, options []string) string {
	fold := count.ReplaceAllStringFunc(text, func(m string) string {
		sub := count.FindStringSubmatch(m)
		if strings.Contains(months, " "+strings.ToLower(sub[1])+" ") {
			return m
		}
		unit := []rune(sub[1])
		return "(# " + string(unit[:max(min(3, len(unit)), len(unit)-2)]) + sub[2]
	})
	return strings.Join(append([]string{fold}, options...), "\x00")
}
