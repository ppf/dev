// Package oversight is the read-only oversight round: it cuts dev's own state to three roles' input, runs each role as a
// model without tools, and merges their findings into one report of proposals.
package oversight

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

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
	restricted []*regexp.Regexp // one per name: in a joint pattern a short name hides a longer one
	deny       []*regexp.Regexp
}

// alwaysRestricted are the projects no round may read, whatever its caller names.
var alwaysRestricted = []string{"vitay"}

// NewFilter takes the deny patterns and the projects restricted besides alwaysRestricted, both in any case. A space in a
// pattern also matches a line break, ^ and $ match at each line, and the parts of a project's name any separator.
func NewFilter(restricted, deny []string) (Filter, error) {
	var f Filter
	for _, n := range slices.Concat(restricted, alwaysRestricted) {
		parts := strings.FieldsFunc(n, func(r rune) bool { return strings.ContainsRune("-_./", r) || unicode.IsSpace(r) })
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		if len(parts) > 0 {
			f.restricted = append(f.restricted, regexp.MustCompile(`(?i)`+strings.Join(parts, `[-_./\s\v\x{85}\p{Z}]*`)))
		}
	}
	if len(f.restricted) == len(alwaysRestricted) {
		return f, errors.New("name at least one restricted project")
	}
	for i, p := range deny {
		if strings.TrimSpace(p) == "" {
			continue
		}
		re, err := regexp.Compile(`(?im)` + anySpace(p))
		if err != nil {
			// The pattern may hold a name: only its place is told
			return f, fmt.Errorf("deny pattern %d is no regular expression", i+1)
		}
		f.deny = append(f.deny, re)
	}
	return f, nil
}

// class is a regular expression's character class, with the named classes and the first bracket it may hold.
const class = `\[\^?\]?(?:\[:\^?\w+:\]|\\.|[^\]\\])*\]`

var spaceOrAtom = regexp.MustCompile(`(?s)\\Q.*?(?:\\E|$)|\\.|` + class + `| `)

// anySpace is pattern with each plain space matching any run of white space; one in a class or after a backslash stays.
func anySpace(pattern string) string {
	return spaceOrAtom.ReplaceAllStringFunc(pattern, func(atom string) string {
		switch {
		case atom == " ":
			return `(?:\s+)`
		case strings.HasPrefix(atom, `\Q`):
			return strings.ReplaceAll(atom, " ", `\E(?:\s+)\Q`)
		}
		return atom
	})
}

// Restricted reports whether text must not reach a model.
func (f Filter) Restricted(text string) bool {
	if slices.ContainsFunc(f.restricted, func(re *regexp.Regexp) bool { return re.MatchString(text) }) {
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
			for key, value := range v {
				if f.Restricted(key) || found(value) {
					return true
				}
			}
		}
		return false
	}
	return found(v)
}

// MaskJSON is v as JSON, masked string by string: in the finished JSON an escaped line break would stick to the name
// after it.
func (f Filter) MaskJSON(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var plain any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(&plain); err != nil {
		return "", err
	}
	var mask func(v any) any
	mask = func(v any) any {
		switch v := v.(type) {
		case string:
			return f.Mask(v)
		case []any:
			for i := range v {
				v[i] = mask(v[i])
			}
		case map[string]any:
			out := make(map[string]any, len(v))
			for key, value := range v {
				out[f.Mask(key)] = mask(value)
			}
			return out
		}
		return v
	}
	data, err = json.Marshal(mask(plain))
	return string(data), err
}

var escapes = strings.NewReplacer(`\n`, " ", `\r`, " ", `\t`, " ", `\"`, `"`)

// Blocks reports whether text must not be in the report, also as the report prints it, on one line, and with the escapes
// of a quoted JSON row read.
func (f Filter) Blocks(text string) bool {
	return slices.ContainsFunc([]string{text, squash(text), squash(escapes.Replace(text))}, func(s string) bool {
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

// Mask is text with every match of a deny pattern replaced, its line breaks kept. The matches are all found first: one
// replaced before the next pattern looks would leave the rest of a longer name.
func (f Filter) Mask(text string) string {
	var spans [][]int
	for _, re := range f.deny {
		spans = append(spans, re.FindAllStringIndex(text, -1)...)
	}
	slices.SortFunc(spans, slices.Compare)
	var b strings.Builder
	end := 0
	for i := 0; i < len(spans); {
		from, to := spans[i][0], spans[i][1]
		for i++; i < len(spans) && spans[i][0] < to; i++ {
			to = max(to, spans[i][1])
		}
		b.WriteString(text[end:from] + "[…]" + strings.Repeat("\n", strings.Count(text[from:to], "\n")))
		end = to
	}
	return b.String() + text[end:]
}

var (
	keyBegin = regexp.MustCompile(`BEGIN [A-Z ]*PRIVATE KEY`)
	keyEnd   = regexp.MustCompile(`END [A-Z ]*PRIVATE KEY`)
)

// Lines is text masked and without its restricted lines, each replaced by an empty one so line numbers hold, and how
// many there were. A private key goes whole, up to its end marker or the text's.
func (f Filter) Lines(text string) (string, int) {
	lines, masked := strings.Split(text, "\n"), strings.Split(f.Mask(text), "\n")
	// A restricted name can wrap over a line break: every line it touches goes
	wrapped := make([]bool, len(lines))
	for _, re := range f.restricted {
		for _, m := range re.FindAllStringIndex(text, -1) {
			first := strings.Count(text[:m[0]], "\n")
			for i := range strings.Count(text[m[0]:m[1]], "\n") + 1 {
				wrapped[first+i] = true
			}
		}
	}
	dropped, inKey := 0, false
	for i, l := range lines {
		begin := keyBegin.FindAllStringIndex(l, -1)
		blocked := inKey || wrapped[i] || begin != nil || f.Restricted(l) || f.Restricted(masked[i])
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
		lines[i] = masked[i]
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
