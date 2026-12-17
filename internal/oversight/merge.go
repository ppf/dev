package oversight

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ppf/dev/internal/todo"
)

// Kinds of a finding.
const (
	KindCard   = "card"
	KindChoice = "choice"
	KindItem   = "item"
)

// Evidence is a quote from a source; Line is where dev found it.
type Evidence struct {
	Source string `json:"source"`
	Quote  string `json:"quote"`
	Line   int    `json:"-"`
}

// Finding is one thing a role reports.
type Finding struct {
	Title     string     `json:"title"`
	TitleEN   string     `json:"title_en"`
	Problem   string     `json:"problem"`
	Proposal  string     `json:"proposal"`
	Kind      string     `json:"kind"`
	Evidence  []Evidence `json:"evidence"`
	Items     []int      `json:"items"`
	OpenItem  int        `json:"open_item"`
	NeedsUser bool       `json:"needs_user"`
	Roles     []string   `json:"-"`
}

// Answer is what a role returns.
type Answer struct {
	Covered  string    `json:"covered"`
	Count    int       `json:"count"`
	Findings []Finding `json:"findings"`
}

// Check reports an answer that is not whole: an incomplete one must not pass for "nothing found".
func (a Answer) Check() error {
	if a.Count != len(a.Findings) {
		return fmt.Errorf("states %d findings, returned %d", a.Count, len(a.Findings))
	}
	if strings.TrimSpace(a.Covered) == "" {
		return fmt.Errorf("doesn't say what it covered")
	}
	return nil
}

// RoleAnswer is a role's answer with the sources it read.
type RoleAnswer struct {
	Role    string
	Sources []Source
	Answer  Answer
}

// OpenItem is a row of the open list.
type OpenItem struct {
	ID   int
	Text string
}

// Dropped is a finding left out because an open item covers it.
type Dropped struct {
	Title string
	Item  int
}

// Merged is the round's result.
type Merged struct {
	Cards, Choices, Items []Finding
	AlreadyOpen           []Dropped
	Unproven, Private     int
	Joined                int // findings folded into another role's or an earlier one
}

// Merge checks every finding against its sources, f and the open list, and joins what two roles both found.
func Merge(answers []RoleAnswer, open []OpenItem, f Filter) Merged {
	var m Merged
	for _, a := range answers {
		for _, fd := range a.Answer.Findings {
			fd.Roles = []string{a.Role}
			if f.Blocks(fd.text()) {
				m.Private++
				continue
			}
			if !prove(&fd, a.Sources, open) {
				m.Unproven++
				continue
			}
			if fd.Kind != KindItem {
				if id := coveredBy(fd, open); id != 0 {
					m.AlreadyOpen = append(m.AlreadyOpen, Dropped{fd.Title, id})
					continue
				}
			}
			list := m.list(fd.Kind)
			if i := slices.IndexFunc(*list, func(o Finding) bool { return same(o, fd) }); i >= 0 {
				(*list)[i].join(fd)
				m.Joined++
				continue
			}
			*list = append(*list, fd)
		}
	}
	return m
}

func (m *Merged) list(kind string) *[]Finding {
	switch kind {
	case KindChoice:
		return &m.Choices
	case KindItem:
		return &m.Items
	}
	return &m.Cards
}

func (fd Finding) text() string {
	parts := []string{fd.Title, fd.TitleEN, fd.Problem, fd.Proposal}
	for _, e := range fd.Evidence {
		parts = append(parts, e.Source, e.Quote)
	}
	return strings.Join(parts, "\n")
}

// prove fills each quote's line and reports whether all of them are in their sources and the kind's other needs are met:
// quotes from two sources for a choice, only open items for an item.
func prove(fd *Finding, sources []Source, open []OpenItem) bool {
	need := 1
	switch fd.Kind {
	case KindChoice:
		need = 2
	case KindItem:
		if len(fd.Items) == 0 || slices.ContainsFunc(fd.Items, func(id int) bool { return !isOpen(open, id) }) {
			return false
		}
	case KindCard:
	default:
		return false
	}
	quoted := map[string]bool{}
	for _, e := range fd.Evidence {
		quoted[e.Source] = true
	}
	if len(quoted) < need {
		return false
	}
	fd.Evidence = slices.Clone(fd.Evidence)
	for i := range fd.Evidence {
		e := &fd.Evidence[i]
		s := slices.IndexFunc(sources, func(s Source) bool { return s.Label == e.Source })
		if s < 0 {
			return false
		}
		if e.Line = lineOf(sources[s].Text, e.Quote); e.Line == 0 {
			return false
		}
	}
	return true
}

// lineOf is the 1-based line of text that holds quote, spaces collapsed; 0 for none or a quote too short to prove anything.
func lineOf(text, quote string) int {
	quote = squash(quote)
	if len([]rune(quote)) < 15 {
		return 0
	}
	for i, l := range strings.Split(text, "\n") {
		if strings.Contains(squash(l), quote) {
			return i + 1
		}
	}
	return 0
}

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

func isOpen(open []OpenItem, id int) bool {
	return slices.ContainsFunc(open, func(o OpenItem) bool { return o.ID == id })
}

// coveredBy is the open item that fd repeats, 0 for none: the one the role named, else one with a similar text.
func coveredBy(fd Finding, open []OpenItem) int {
	if fd.OpenItem != 0 && isOpen(open, fd.OpenItem) {
		return fd.OpenItem
	}
	for _, o := range open {
		if todo.Similar(fd.TitleEN, o.Text) || todo.Similar(fd.Title, o.Text) {
			return o.ID
		}
	}
	return 0
}

// same reports whether two roles' findings of one kind say the same: the same items, a similar title and proposal, and a
// card or choice a shared quote and the same sources too. When unsure the report shows both: a joined one loses its text.
func same(a, b Finding) bool {
	x, y := slices.Clone(a.Items), slices.Clone(b.Items)
	slices.Sort(x)
	slices.Sort(y)
	if slices.ContainsFunc(b.Roles, func(r string) bool { return slices.Contains(a.Roles, r) }) ||
		!slices.Equal(slices.Compact(x), slices.Compact(y)) || !todo.Similar(a.Proposal, b.Proposal) ||
		!todo.Similar(a.TitleEN, b.TitleEN) && !todo.Similar(a.Title, b.Title) {
		return false
	}
	return a.Kind == KindItem || slices.Equal(a.sources(), b.sources()) && slices.ContainsFunc(a.Evidence, b.quotes)
}

func (fd Finding) sources() []string {
	var out []string
	for _, e := range fd.Evidence {
		out = append(out, e.Source)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (fd Finding) quotes(e Evidence) bool {
	return slices.ContainsFunc(fd.Evidence, func(o Evidence) bool { return o.Source == e.Source && squash(o.Quote) == squash(e.Quote) })
}

// join folds b, the same finding, into fd: its role, the quotes fd doesn't have, and its need of the user.
func (fd *Finding) join(b Finding) {
	for _, r := range b.Roles {
		if !slices.Contains(fd.Roles, r) {
			fd.Roles = append(fd.Roles, r)
		}
	}
	for _, e := range b.Evidence {
		if !fd.quotes(e) {
			fd.Evidence = append(fd.Evidence, e)
		}
	}
	fd.NeedsUser = fd.NeedsUser || b.NeedsUser
}
