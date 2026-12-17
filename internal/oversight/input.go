// Package oversight is the read-only oversight round: it cuts dev's own state to three roles' input, runs each role as a
// model without tools, and merges their findings into one report of proposals.
package oversight

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// alwaysRestricted are the projects no round may read, whatever its caller names.
var alwaysRestricted = []string{"vitay"}

// NewFilter takes the deny patterns and the projects restricted besides alwaysRestricted, both in any case.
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
	f.restricted = regexp.MustCompile(`(?i)` + strings.Join(append(names, alwaysRestricted...), "|"))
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

// RestrictedJSON is Restricted for a JSON value, its strings decoded too: an escaped quote or line break can hide a
// secret. What isn't JSON is restricted.
func (f Filter) RestrictedJSON(data []byte) bool {
	var v any
	if json.Unmarshal(data, &v) != nil || f.Restricted(string(data)) {
		return true
	}
	var found func(v any) bool
	found = func(v any) bool {
		switch v := v.(type) {
		case string:
			return f.Restricted(v)
		case []any:
			return slices.ContainsFunc(v, found)
		case map[string]any:
			return slices.ContainsFunc(slices.Collect(maps.Keys(v)), f.Restricted) || slices.ContainsFunc(slices.Collect(maps.Values(v)), found)
		}
		return false
	}
	return found(v)
}

// Blocks reports whether text must not be in the report, also as the report prints it, on one line.
func (f Filter) Blocks(text string) bool {
	return slices.ContainsFunc([]string{text, squash(text)}, func(s string) bool {
		return f.Restricted(s) || slices.ContainsFunc(f.deny, func(re *regexp.Regexp) bool { return re.MatchString(s) })
	})
}

// Label is the source label of the file name under dir; false when the name itself is restricted. One that a deny
// pattern matches is replaced by a number that stays the same from round to round.
func (f Filter) Label(dir, name string) (string, bool) {
	words := strings.NewReplacer("-", " ", "_", " ", ".", " ", "/", " ").Replace(name)
	if f.Restricted(name) || f.Restricted(words) {
		return "", false
	}
	if f.Blocks(name) || f.Blocks(words) {
		name = fmt.Sprintf("file-%.4x.md", sha256.Sum256([]byte(name)))
	}
	return dir + "/" + name, true
}

// Mask is text with every match of a deny pattern replaced.
func (f Filter) Mask(text string) string {
	for _, re := range f.deny {
		text = re.ReplaceAllLiteralString(text, "[…]")
	}
	return text
}

var (
	keyBegin = regexp.MustCompile(`BEGIN [A-Z ]*PRIVATE KEY`)
	keyEnd   = regexp.MustCompile(`END [A-Z ]*PRIVATE KEY`)
)

// Lines is text masked and without its restricted lines, each replaced by an empty one so line numbers hold, and how
// many there were. A private key goes whole, up to its end marker or the text's.
func (f Filter) Lines(text string) (string, int) {
	lines := strings.Split(text, "\n")
	dropped, inKey := 0, false
	for i, l := range lines {
		begin := keyBegin.FindAllStringIndex(l, -1)
		blocked := inKey || begin != nil || f.Restricted(l)
		if begin != nil {
			inKey = !keyEnd.MatchString(l[begin[len(begin)-1][1]:])
		} else if keyEnd.MatchString(l) {
			inKey = false
		}
		if blocked {
			lines[i] = ""
			dropped++
			continue
		}
		lines[i] = f.Mask(l)
	}
	return strings.Join(lines, "\n"), dropped
}

// Row is a source row: the text the roles read, and whether what it was cut from is restricted.
type Row struct {
	Text    string
	Blocked bool
}

// Row is text cut from v, checked as a whole.
func (f Filter) Row(v any, text string) (Row, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return Row{}, err
	}
	return Row{text, f.RestrictedJSON(data)}, nil
}

// Rows joins the rows that aren't restricted, newest first as given, each masked and cut to maxRow characters, until
// maxTotal. It counts the restricted rows and those that didn't fit.
func (f Filter) Rows(rows []Row, maxRow, maxTotal int) (text string, kept, blocked, over int) {
	var b strings.Builder
	total := 0
	for _, row := range rows {
		if row.Blocked || f.Restricted(row.Text) {
			blocked++
			continue
		}
		r := Cut(f.Mask(row.Text), maxRow)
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
