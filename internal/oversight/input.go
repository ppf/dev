// Package oversight is the read-only oversight round: it cuts dev's own state to three roles' input, runs each role as a
// model without tools, and merges their findings into one report of proposals.
package oversight

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ppf/dev/internal/secrets"
)

// Source is one labelled text a role reads.
type Source struct {
	Label string
	Text  string
}

// Filter says what neither a model nor the report may see: text that names a restricted project, looks like a secret or
// matches a deny pattern. What it hits goes as a whole, a row, a paragraph, a file or a finding: a masked part would show
// what is left of a name.
type Filter struct {
	restricted []*regexp.Regexp
	deny       []*regexp.Regexp
}

// Why a filter leaves text out, as the notes say it in Polish.
const (
	ByProject = "projekt zastrzeżony"
	BySecret  = "sekret"
	ByDeny    = "wzorzec nazw"
	byRoom    = "nie zmieściło się"
	byName    = "nazwa pliku, "
	byLink    = "link poza folder ustawień dev"
)

// Losses counts what was left out of the input, by reason.
type Losses map[string]Loss

// Loss is a number of rows, paragraphs or files and their characters.
type Loss struct{ Units, Chars int }

func (l Losses) Add(why, text string) {
	l[why] = Loss{l[why].Units + 1, l[why].Chars + utf8.RuneCountInString(text)}
}

func (l Losses) Merge(other Losses) {
	for why, o := range other {
		l[why] = Loss{l[why].Units + o.Units, l[why].Chars + o.Chars}
	}
}

func (l Losses) String() string {
	var out []string
	for _, why := range slices.Sorted(maps.Keys(l)) {
		chars := fmt.Sprintf("%d znaków", l[why].Chars)
		if l[why].Chars == 0 { // stopped by its name
			chars = "nieczytane"
		}
		out = append(out, fmt.Sprintf("%s %d (%s)", why, l[why].Units, chars))
	}
	if len(out) == 0 {
		return "nic"
	}
	return strings.Join(out, ", ")
}

// alwaysRestricted are the projects no round may read, whatever its caller names.
var alwaysRestricted = []string{"vitay"}

// NewFilter takes the projects restricted besides alwaysRestricted and the deny file's text, a pattern per line, both in
// any case. A space in a pattern also matches a line break, ^ and $ match at each line, and the parts of a project's name
// any separator.
func NewFilter(restricted []string, deny string) (Filter, error) {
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
	// A byte order mark, a CR or a space at the end would become part of a pattern
	for i, p := range strings.Split(strings.TrimPrefix(deny, "\ufeff"), "\n") {
		p = strings.TrimSpace(p)
		if p == "" {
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

var (
	escapes    = strings.NewReplacer(`\n`, " ", `\r`, " ", `\t`, " ", `\"`, `"`)
	separators = strings.NewReplacer("-", " ", "_", " ", ".", " ", "/", " ", ">", " ", "*", " ", "`", " ")
	// tokenInName is a token's start after a separator that secrets.Check takes for a part of the same word.
	tokenInName = regexp.MustCompile(`[_-](gh[pousr]_|github_pat_|xox[baprs]-|sk-|AKIA|ASIA|AIza)`)
)

// Why is the reason text may reach neither a model nor the report, "" for none. It looks at the text as it is, also with
// plain line ends, on one line as the report prints it, with the escapes of a quoted JSON row read, and for names with the words of a slug, a quote or bold text apart.
func (f Filter) Why(text string) string {
	stored := text
	text = strings.ReplaceAll(text, "\r\n", "\n")
	plain := []string{text, squash(text), squash(escapes.Replace(text))}
	names := slices.Compact(append(plain, squash(separators.Replace(plain[2])), stored))
	hit := func(list []*regexp.Regexp) bool {
		return slices.ContainsFunc(list, func(re *regexp.Regexp) bool { return slices.ContainsFunc(names, re.MatchString) })
	}
	secret := func(s string) bool {
		_, found := secrets.Check(s)
		_, inName := secrets.Check(tokenInName.ReplaceAllString(s, " $1"))
		return found || inName
	}
	switch {
	case hit(f.restricted):
		return ByProject
	case slices.ContainsFunc(plain, secret):
		return BySecret
	case hit(f.deny):
		return ByDeny
	}
	return ""
}

func (f Filter) Blocks(text string) bool { return f.Why(text) != "" }

// whyValue is Why for a decoded JSON value: its keys and strings one by one, as a pattern may match only a whole one.
func (f Filter) whyValue(v any) string {
	switch v := v.(type) {
	case string:
		return f.Why(v)
	case []any:
		for _, value := range v {
			if why := f.whyValue(value); why != "" {
				return why
			}
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if why := cmp.Or(f.Why(key), f.whyValue(v[key])); why != "" {
				return why
			}
		}
	}
	return ""
}

// Paragraphs is text without the paragraphs and list items f blocks, their lines left empty so line numbers hold, and what
// went. A text with a private key goes whole: the key's body alone looks like nothing.
func (f Filter) Paragraphs(text string) (string, Losses) {
	lost := Losses{}
	if privateKey.MatchString(text) {
		lost.Add(BySecret, text)
		return "", lost
	}
	lines := strings.Split(text, "\n")
	for from := 0; from < len(lines); {
		to := from + 1
		for to < len(lines) && strings.TrimSpace(lines[to]) != "" && !listItem.MatchString(lines[to]) {
			to++
		}
		paragraph := strings.Join(lines[from:to], "\n")
		if why := f.Why(paragraph); why != "" {
			lost.Add(why, paragraph)
			clear(lines[from:to])
		}
		from = to
	}
	return strings.Join(lines, "\n"), lost
}

var (
	privateKey = regexp.MustCompile(`BEGIN [A-Z ]*PRIVATE KEY`)
	listItem   = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s`)
)

// Row is a source row: the text the roles read, and why it must not reach them, "" for a row that may.
type Row struct {
	Text string
	Why  string
}

// Row is text made from v. Both are checked, v whole and each of its strings as stored: the text may leave some out or
// put others around a match.
func (f Filter) Row(v any, text string) (Row, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return Row{}, err
	}
	var plain any
	if err := json.Unmarshal(data, &plain); err != nil {
		return Row{}, err
	}
	return Row{text, cmp.Or(f.whyValue(plain), f.Why(string(data)), f.Why(text))}, nil
}

// Rows joins the rows that may be read, newest first as given, each cut to maxRow characters, until maxTotal.
func Rows(rows []Row, maxRow, maxTotal int) (text string, kept int, lost Losses) {
	var b strings.Builder
	total := 0
	lost = Losses{}
	for _, row := range rows {
		if row.Why != "" {
			lost.Add(row.Why, row.Text)
			continue
		}
		r := Cut(row.Text, maxRow)
		n := len([]rune(r)) + 1
		if lost[byRoom].Units > 0 || total+n > maxTotal {
			lost.Add(byRoom, r)
			continue
		}
		total += n
		kept++
		b.WriteString(r + "\n")
	}
	return b.String(), kept, lost
}

// Cut is text's first n characters, marked when something is missing.
func Cut(text string, n int) string {
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	return string(r[:n]) + " [cut]"
}
