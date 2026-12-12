package herd

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// Permission is a permission prompt of Claude's with all it shows: what is above its frame (the kind, a file, a
// description), in the frame (a command, a file's new content) and under it (why Claude asks), then its options.
type Permission struct {
	Head, Body, Note string
	Options          []PermissionOption
}

// PermissionOption is one option of a Permission.
type PermissionOption struct {
	DialogOption
	// Permanent: it allows more than the one call, or may: everything but a plain Yes or No
	Permanent bool
	// Mode: it switches Claude's permission mode
	Mode bool
}

// moreLines is Claude's mark under a dialog too tall for its pane: some of it is scrolled out.
var moreLines = regexp.MustCompile(`^\s*[↑↓].*\bmore lines?\b`)

// ParsePermission is the permission prompt at the bottom of a captured screen; ok=false for none, another dialog, or
// one not wholly on screen.
func ParsePermission(capture string) (Permission, bool) {
	d, ok := parseDialog(capture)
	if !ok || d.multi || len(d.tabs) > 0 || !strings.HasPrefix(d.title, "Do you want") {
		return Permission{}, false
	}
	asks, ok := asked(capture, d)
	if !ok {
		return Permission{}, false
	}
	var p Permission
	frame := func(l string) bool { return strings.HasPrefix(l, "╌") && isRule(l) }
	if first := slices.IndexFunc(asks, frame); first < 0 {
		p.Body = block(asks)
	} else {
		last := len(asks) - 1
		for !frame(asks[last]) {
			last--
		}
		p.Head, p.Note = block(asks[:first]), block(asks[last+1:])
		if last > first {
			p.Body = block(unbarred(asks[first+1 : last]))
		}
	}
	for _, o := range d.opts {
		low := strings.ToLower(o.label)
		once := o.desc == "" && (low == "yes" || low == "no") || strings.HasPrefix(low, "no, and tell claude")
		p.Options = append(p.Options, PermissionOption{
			DialogOption: DialogOption{Num: o.num, Label: o.label, Desc: o.desc},
			Permanent:    !once,
			Mode:         strings.HasPrefix(low, "yes, and switch to "),
		})
	}
	return p, true
}

// asked is the lines of d, capture's dialog, from its top rule to its title; ok=false when some are off screen. The
// rule starts at the left edge: a line of a file's or command's own ─ is indented, so it can't hide what is above it.
func asked(capture string, d dialog) ([]string, bool) {
	lines := screenLines(capture)
	for i, l := range lines {
		lines[i] = strings.TrimRight(ansi.Strip(l), " ")
	}
	if slices.ContainsFunc(lines[d.titleAt:], moreLines.MatchString) {
		return nil, false
	}
	for i := d.titleAt - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "─") && isTopRule(lines[i]) {
			return lines[i+1 : d.titleAt], true
		}
	}
	return nil, false
}

// unbarred is a frame's lines without the │ Claude draws down the left of a command that takes more than one.
func unbarred(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		rest, ok := strings.CutPrefix(strings.TrimLeft(l, " "), "│")
		if !ok && l != "" {
			return lines
		}
		out[i] = rest
	}
	return out
}

// block is lines as one text, the blank ones around it and the indent they share dropped.
func block(lines []string) string {
	blank := func(l string) bool { return strings.TrimSpace(l) == "" }
	for len(lines) > 0 && blank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	shared := -1
	for _, l := range lines {
		if n := indent(l); !blank(l) && (shared < 0 || n < shared) {
			shared = n
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l[min(len(l), max(shared, 0)):]
	}
	return strings.Join(out, "\n")
}

// Asks is whether p is the prompt for q's whole command, file and URL: two calls at once may differ in a part
// Question.Shows doesn't compare. One with characters a reader can't see (bidi marks) is none to answer from afar.
func (p Permission) Asks(q agent.QuestionDetail) bool {
	if strings.ContainsFunc(q.Command+q.File+q.URL+p.Head+p.Body+p.Note, func(r rune) bool {
		return r != '\n' && r != '\t' && r != '\u00a0' && !unicode.IsPrint(r)
	}) {
		return false
	}
	body := squeeze(p.Body)
	if !strings.Contains(body, squeeze(q.Command)) || !strings.Contains(body, squeeze(q.URL)) {
		return false
	}
	if q.File == "" {
		return true
	}
	// Under the prompt's kind, the file as Claude shows it: relative to the project, or whole
	_, file, _ := strings.Cut(p.Head, "\n")
	file = squeeze(file)
	return file != "" && strings.HasSuffix("/"+squeeze(q.File), "/"+strings.TrimPrefix(file, "/"))
}

// ErrStillOpen: an answer's key was sent, but its dialog stayed on screen.
var ErrStillOpen = errors.New("keys sent, but the dialog didn't change: check the worker")

// PressOption answers the single-choice dialog on capture, pane's screen just now, with option num: its digit, then a
// wait until the dialog is gone or another. sent is whether the key went out, also with an error.
func PressOption(c *tmux.Client, clk control.Clock, pane, capture string, num int) (sent bool, err error) {
	d, ok := parseDialog(capture)
	if !ok || d.multi || num < 1 || num > len(d.opts) {
		return false, errors.New("no such option on screen")
	}
	if _, err := digit(d.opts[num-1]); err != nil {
		return false, err
	}
	return true, run(c, clk, pane, d, choose(num-1))
}
