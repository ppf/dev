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
	return m != nil && (m[1] == "" || closes(m[1], m[2]))
}

// marks is a run of one bold or italic mark; closedAtOnce is one right after fyi or its colon, lineEnd what may follow one
// that closes the whole line.
var (
	marks        = regexp.MustCompile(`\*+|_+`)
	closedAtOnce = regexp.MustCompile(`^(?:[ \t]*[:—])?[*_]`)
	lineEnd      = regexp.MustCompile(`^[\s.!:;]*$`)
)

// closes reports whether rest closes the first of the marks open before it, at once or at its end: a glob's star in
// between may look like it. As in Markdown, a run closes after a word or its punctuation (not a path's /), opens before
// one, does neither inside a word (foo_bar), and closes only its own mark.
func closes(before, rest string) bool {
	if closedAtOnce.MatchString(rest) {
		return true
	}
	open := marks.FindAllString(before, -1)
	inWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	for _, at := range marks.FindAllStringIndex(rest, -1) {
		run := rest[at[0]:at[1]]
		// Never the first: rest starts with the colon or dash. At the line's end next is utf8.RuneError, no word or space
		prev, _ := utf8.DecodeLastRuneInString(rest[:at[0]])
		next, _ := utf8.DecodeRuneInString(rest[at[1]:])
		switch {
		case !unicode.IsSpace(prev) && prev != '/' && !inWord(next):
			open = closed(open, run)
		case !unicode.IsSpace(next) && !inWord(prev):
			open = append(open, run)
		}
		if len(open) == 0 {
			return lineEnd.MatchString(rest[at[1]:])
		}
	}
	return false
}

// closed is open without what run closes: its latest equal with all after it (a glob's star opens none), else the latest
// ones that make it up together ("***" for "*" and "**").
func closed(open []string, run string) []string {
	for i := len(open) - 1; i >= 0; i-- {
		if open[i] == run {
			return open[:i]
		}
	}
	left := open
	for len(left) > 0 && run != "" && strings.HasPrefix(run, left[len(left)-1]) {
		run = strings.TrimPrefix(run, left[len(left)-1])
		left = left[:len(left)-1]
	}
	if run != "" {
		return open
	}
	return left
}
