package inbox

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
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
	return m != nil && (m[1] == "" || closes(len(m[1]), m[2]))
}

// marks is a run of bold and italic marks; closedAtOnce is one right after fyi or its colon.
var (
	marks        = regexp.MustCompile(`[*_]+`)
	closedAtOnce = regexp.MustCompile(`^(?:[ \t]*[:—])?[*_]`)
)

// closes reports whether rest closes the open marks before it. As in Markdown, a run of them closes after a word or its
// punctuation, opens before one, and does neither inside a word (foo_bar).
func closes(open int, rest string) bool {
	if closedAtOnce.MatchString(rest) {
		return true
	}
	inWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	for _, at := range marks.FindAllStringIndex(rest, -1) {
		// Never the first: rest starts with the colon or dash. At the line's end next is utf8.RuneError, no word or space
		prev, _ := utf8.DecodeLastRuneInString(rest[:at[0]])
		next, _ := utf8.DecodeRuneInString(rest[at[1]:])
		switch {
		case !unicode.IsSpace(prev) && !inWord(next):
			if open -= at[1] - at[0]; open <= 0 {
				return true
			}
		case !unicode.IsSpace(next) && !inWord(prev):
			open += at[1] - at[0]
		}
	}
	return false
}
