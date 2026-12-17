// Package oversight is the read-only oversight round: it cuts dev's own state to three roles' input, runs each role as a
// model without tools, and merges their findings into one report of proposals.
package oversight

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ppf/dev/internal/secrets"
)

// Source is one labelled text a role reads.
type Source struct {
	Label string
	Text  string
}

// Filter says what neither a model nor the report may see: in the input a text that names a restricted project or looks
// like a secret is left out and a deny pattern's match is masked; in a finding each of them blocks it.
type Filter struct {
	restricted *regexp.Regexp
	deny       []*regexp.Regexp
}

// NewFilter takes the restricted projects' names and the deny patterns, both in any case.
func NewFilter(restricted, deny []string) (Filter, error) {
	var f Filter
	var names []string
	for _, n := range restricted {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, regexp.QuoteMeta(n))
		}
	}
	if len(names) == 0 {
		return f, errors.New("name at least one restricted project")
	}
	f.restricted = regexp.MustCompile(`(?i)` + strings.Join(names, "|"))
	for i, p := range deny {
		if strings.TrimSpace(p) == "" {
			continue
		}
		re, err := regexp.Compile(`(?i)(?:` + p + `)`)
		if err != nil {
			// The pattern may hold a name: only its place is told
			return f, fmt.Errorf("deny pattern %d is no regular expression", i+1)
		}
		f.deny = append(f.deny, re)
	}
	return f, nil
}

// Restricted reports whether text must not reach a model.
func (f Filter) Restricted(text string) bool {
	if f.restricted.MatchString(text) {
		return true
	}
	_, secret := secrets.Check(text)
	return secret
}

// Blocks reports whether text must not be in the report.
func (f Filter) Blocks(text string) bool {
	return f.Restricted(text) || slices.ContainsFunc(f.deny, func(re *regexp.Regexp) bool { return re.MatchString(text) })
}

// Mask is text with every match of a deny pattern replaced.
func (f Filter) Mask(text string) string {
	for _, re := range f.deny {
		text = re.ReplaceAllLiteralString(text, "[…]")
	}
	return text
}

// Lines is text masked and without its restricted lines, each replaced by an empty one so line numbers hold, and how
// many there were.
func (f Filter) Lines(text string) (string, int) {
	lines := strings.Split(text, "\n")
	dropped := 0
	for i, l := range lines {
		if f.Restricted(l) {
			lines[i] = ""
			dropped++
			continue
		}
		lines[i] = f.Mask(l)
	}
	return strings.Join(lines, "\n"), dropped
}

// Rows joins the rows that aren't restricted, newest first as given, each masked and cut to maxRow characters, until
// maxTotal. It counts the restricted rows and those that didn't fit.
func (f Filter) Rows(rows []string, maxRow, maxTotal int) (text string, kept, blocked, over int) {
	var b strings.Builder
	total := 0
	for _, r := range rows {
		if f.Restricted(r) {
			blocked++
			continue
		}
		r = Cut(f.Mask(r), maxRow)
		n := len([]rune(r)) + 1
		if over > 0 || total+n > maxTotal {
			over++
			continue
		}
		total += n
		kept++
		b.WriteString(r + "\n")
	}
	return b.String(), kept, blocked, over
}

// Cut is text's first n characters, marked when something is missing.
func Cut(text string, n int) string {
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	return string(r[:n]) + " [cut]"
}
