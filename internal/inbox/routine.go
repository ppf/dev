package inbox

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// routineMark starts a worker's turn-end message that only repeats what it already told the user live, in any case, as
// a heading or bold or italic ("**FYI**:"), ended by a colon or a long dash; not a list item ("* fyi:") or a quote: its
// finished note goes quiet.
var routineMark = regexp.MustCompile(`(?i)^(?:#{1,6}[ \t]+)?([*_]*)fyi([*_]*[ \t]*[:—].*)`)

// routine reports a turn-end message that starts with routineMark, its bold or italic closed on that line: one left
// open is a list item written without its space ("*FYI: …").
func routine(last string) bool {
	m := routineMark.FindStringSubmatch(strings.TrimLeftFunc(last, func(r rune) bool {
		// Invisible format characters too: a BOM, a zero-width space
		return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	}))
	if m == nil {
		return false
	}
	closing := []byte(m[1])
	slices.Reverse(closing)
	// Odd: each bold or italic word after it opens and closes one of its own
	return len(closing) == 0 || strings.Count(m[2], string(closing))%2 == 1
}
