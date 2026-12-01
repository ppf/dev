package todo

import (
	"regexp"
	"strings"
)

// count is a number and word opening brackets, then ")", ";", "," or ":": "(6 maili)", "(35 maili; ostatni …)", also
// "(30 listopada)"; other numbers (a PR, an amount, a price per month) are news.
var count = regexp.MustCompile(`\(\d+\s+(\pL+)([);,:])`)

// Gist is an item's text and options with its counts folded, so a note on it that only bumps one ("(6 mails)" → "(7
// mails)") reads the same; a unit keeps all but its last 2 letters (at least 3), so a plural ending may change ("6
// maili", "23 maile").
func Gist(text string, options []string) string {
	fold := count.ReplaceAllStringFunc(text, func(m string) string {
		sub := count.FindStringSubmatch(m)
		unit := []rune(sub[1])
		return "(# " + string(unit[:max(min(3, len(unit)), len(unit)-2)]) + sub[2]
	})
	return strings.Join(append([]string{fold}, options...), "\x00")
}
