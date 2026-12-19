package herd

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/textcheck"
	"github.com/ppf/dev/internal/tmux"
)

// Permission is Claude's permission prompt: what it asks (Title), what it shows above (Head), in (Body) and under (Note)
// its frame, its options.
type Permission struct {
	Title, Head, Body, Note string
	Options                 []PermissionOption
	// Typing: the cursor isn't on a plain Yes or No; the user may be adding words (tab to amend), and a digit would join them
	Typing bool
	// Counting: Claude denies the call itself in DeniesIn seconds, unless a key stops that. Its line is not in Head or Note.
	Counting bool
	DeniesIn int
}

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
	cursor := d.option(d.cursor)
	p := Permission{Title: d.title, Typing: cursor < 0 || d.opts[cursor].desc != "" || d.opts[cursor].label != "Yes" && d.opts[cursor].label != "No"}
	if first, last := frameOf(asks, screenWidth(capture)); first < 0 {
		p.Body = block(asks)
	} else {
		p.Head, p.Note = block(asks[:first]), block(asks[last+1:])
		// Only outside the frame: inside it is the command's or file's own text
		for _, part := range []*string{&p.Head, &p.Note} {
			if rest, left, ok := cutCountdown(*part); ok {
				*part, p.Counting, p.DeniesIn = rest, true, left
			}
		}
		if last > first {
			p.Body = block(unbarred(asks[first+1 : last]))
		}
	}
	for _, o := range d.opts {
		low := strings.ToLower(o.label)
		once := o.desc == "" && (low == "yes" || low == "no") || strings.HasPrefix(low, "no, and tell claude")
		p.Options = append(p.Options, PermissionOption{
			DialogOption: DialogOption{Num: o.num, Label: o.label, Desc: strings.Join(o.rest, "\n")},
			Permanent:    !once,
			Mode:         strings.HasPrefix(low, "yes, and switch to "),
		})
	}
	return p, true
}

// countdown is the line of a prompt that Claude answers itself, with a No, when nobody does in time.
var countdown = regexp.MustCompile(`^⚠ Claude Code will automatically block this request in (\d+):(\d\d)(?:, to avoid holding up an unattended session)?$`)

// cutCountdown is text without its countdown line and the seconds left on it.
func cutCountdown(text string) (rest string, left int, ok bool) {
	lines := strings.Split(text, "\n")
	i, j, left, ok := countdownAt(lines)
	if !ok {
		return text, 0, false
	}
	return block(slices.Delete(lines, i, j)), left, true
}

// countdownAt is where the countdown line is in lines, lines[i:j] as a narrow screen wraps it, and the seconds left on it.
func countdownAt(lines []string) (i, j, left int, ok bool) {
	for i := range lines {
		for j := min(i+3, len(lines)); j > i; j-- {
			words := strings.Join(strings.Fields(strings.Join(lines[i:j], " ")), " ")
			m := countdown.FindStringSubmatch(words)
			if m == nil {
				continue
			}
			minutes, _ := strconv.Atoi(m[1])
			seconds, _ := strconv.Atoi(m[2])
			return i, j, minutes*60 + seconds, true
		}
	}
	return 0, 0, 0, false
}

// frameOf is the first and the last ╌ rule in asks, a prompt's lines on a screen width wide: its command or file is
// between them. first is -1 for none.
func frameOf(asks []string, width int) (first, last int) {
	frame := func(l string) bool { return strings.HasPrefix(l, "╌") && isRule(l) && ansi.StringWidth(l) >= width }
	first = slices.IndexFunc(asks, frame)
	for last = len(asks) - 1; last > first && !frame(asks[last]); last-- {
	}
	return first, last
}

// steady is asks, a whole prompt's lines above its title on a screen width wide, without the time left on its countdown
// line: with it the same prompt would be another one each second, to a reply from the page and to the wait for a key to
// take. Only outside the frame: inside it the time is the command's or file's own text, a part of what an answer allows.
// With no frame nothing says whose text it is, and the time stays.
func steady(asks []string, width int) []string {
	first, last := frameOf(asks, width)
	if first < 0 {
		return asks
	}
	out := slices.Clone(asks)
	for _, part := range [][]string{out[:first], out[last+1:]} {
		if i, j, _, ok := countdownAt(part); ok {
			for k := i; k < j; k++ {
				part[k] = clockTime.ReplaceAllString(part[k], "")
			}
		}
	}
	return out
}

// clockTime is the time left, the only digits of a countdown line.
var clockTime = regexp.MustCompile(`\d+:\d\d`)

// asked is the lines of d, capture's dialog, from its top rule to its title; ok=false when some are off screen. The
// rule starts at the left edge and is as wide as the screen: a line of a file's or command's own ─ is indented, and the
// tail of one that tmux draws wider than Claude thinks is short, so neither can hide what is above it.
func asked(capture string, d dialog) ([]string, bool) {
	width := screenWidth(capture)
	lines := screenLines(capture)
	for i, l := range lines {
		lines[i] = strings.TrimRight(ansi.Strip(l), " ")
	}
	if slices.ContainsFunc(lines[d.titleAt:], moreLines.MatchString) {
		return nil, false
	}
	for i := d.titleAt - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "─") && isTopRule(lines[i]) && ansi.StringWidth(lines[i]) >= width {
			return lines[i+1 : d.titleAt], true
		}
	}
	return nil, false
}

// screenWidth is the width of capture's widest line.
func screenWidth(capture string) int {
	width := 0
	for _, l := range screenLines(capture) {
		width = max(width, ansi.StringWidth(strings.TrimRight(ansi.Strip(l), " ")))
	}
	return width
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

// Asks is whether p is the prompt for q's whole command, file and URL, all that q has of them and at least one: with two
// calls at once the hook's record may be the other one's. A prompt with characters a reader can't see is none to answer
// from afar.
func (p Permission) Asks(q agent.QuestionDetail) bool {
	if q.Command == "" && q.File == "" && q.URL == "" {
		return false
	}
	texts := []string{q.Command, q.File, q.URL, p.Title, p.Head, p.Body, p.Note}
	for _, o := range p.Options {
		texts = append(texts, o.Label, o.Desc)
	}
	if _, found := MarkUnseen(strings.Join(texts, "\n")); found || strings.Contains(q.Command+q.File+q.URL, "\u00a0") {
		return false
	}
	return (q.Command == "" || wraps(p.Body, q.Command)) && (q.URL == "" || p.fetches(q.URL)) && (q.File == "" || p.names(q.File, q.Cwd))
}

// unseen is a character a reader can't see, or that moves others: controls, bidi marks, fillers, selectors of a variant.
func unseen(r rune) bool {
	switch r {
	case '\n', '\t', '\u00a0', '\ufe0f': // the last one is in many emoji
		return false
	}
	return !unicode.IsPrint(r) || textcheck.Invisible(r)
}

// MarkUnseen is text with each character a reader can't see, or that moves others, written out as [U+202E]; found is
// whether there was one. An emoji's selector is seen only on its emoji or in a keycap (1, selector, U+20E3), a combining
// mark only on a letter, a digit, a seen mark or a keycap's selector: on a path's slash it would change the next name.
func MarkUnseen(text string) (marked string, found bool) {
	var b strings.Builder
	rs := []rune(text)
	based := false   // a seen character stands before, for a selector to show on
	carries := false // and it is one a mark shows on
	for i, r := range rs {
		hidden, keycap := unseen(r), false
		switch {
		case r == '\ufe0f':
			keycap = i > 0 && strings.ContainsRune("0123456789#*", rs[i-1]) && i+1 < len(rs) && rs[i+1] == '\u20e3'
			hidden = !based || !keycap && !unicode.Is(textcheck.EmojiBase, rs[i-1])
		case unicode.IsMark(r):
			hidden = hidden || !carries
		}
		if hidden {
			fmt.Fprintf(&b, "[U+%04X]", r)
			found, based, carries = true, false, false
			continue
		}
		based = unicode.IsMark(r) || !unicode.IsSpace(r)
		bare := (r == '#' || r == '*') && i+1 < len(rs) && rs[i+1] == '\u20e3' // a keycap with no selector
		carries = keycap || bare || r != '\ufe0f' && (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r))
		b.WriteRune(r)
	}
	return b.String(), found
}

// wraps is whether body is text as a screen wraps it: the same words, a gap wherever text has one. Only a line's end may
// also stand for none, in a word cut at the edge.
func wraps(body, text string) bool {
	words := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	rest := words(text)
	for line := range strings.Lines(body) {
		var ok bool
		if rest, ok = strings.CutPrefix(rest, words(line)); !ok {
			return false
		}
		rest = strings.TrimPrefix(rest, " ")
	}
	return rest == ""
}

// fetches is whether p's frame starts with url and has only the fetch's prompt after it: one line, or more with a bar.
func (p Permission) fetches(url string) bool {
	lines := strings.Split(p.Body, "\n")
	if len(lines) == 2 && strings.HasPrefix(lines[1], "prompt: ") {
		return lines[0] == "url: "+url
	}
	return lines[0] == "url: "+url && !slices.ContainsFunc(lines[1:], func(l string) bool { return !strings.HasPrefix(l, "│") })
}

// names is whether the path under p's kind is file: whole, or from cwd, Claude's folder.
func (p Permission) names(file, cwd string) bool {
	_, shown, _ := strings.Cut(p.Head, "\n")
	shown = strings.ReplaceAll(shown, "\n", "")
	if shown != "" && cwd != "" && !filepath.IsAbs(shown) {
		shown = filepath.Join(cwd, shown)
	}
	return shown == file
}

// ErrStillOpen: an answer's key was sent, but its dialog stayed on screen.
var ErrStillOpen = errors.New("keys sent, but the dialog didn't change: check the worker")

// OptionKey is the key that picks option num of capture's single-choice dialog.
func OptionKey(capture string, num int) (string, error) {
	d, ok := parseDialog(capture)
	if !ok || d.multi || num < 1 || num > len(d.opts) {
		return "", errors.New("no such option on screen")
	}
	keys, err := digit(d.opts[num-1])
	if err != nil {
		return "", err
	}
	return keys[0].key, nil
}

// optShown has, while IfShown's script runs, a 1 for each row that is as it was.
const optShown = "@dev_shown"

// IfShown is a tmux script, for source-file, that runs then, commands a line each, only while pane shows capture's dialog:
// every row from its top rule to the screen's end, but for the time left on a countdown. Copy mode gives the rows, as
// #{C:...} finds only the first of two alike. tmux runs all of it in one step, so nothing changes or shows in between.
func IfShown(pane, capture string, then ...string) (string, error) {
	d, ok := parseDialog(capture)
	if !ok {
		return "", errors.New("no dialog on screen")
	}
	asks, ok := asked(capture, d)
	if !ok {
		return "", errors.New("the dialog isn't whole on screen")
	}
	still := steady(asks, screenWidth(capture))
	top := d.titleAt - len(asks)
	script := []string{
		tmux.ShellJoin("set-option", "-p", "-t", pane, optShown, ""),
		tmux.ShellJoin("copy-mode", "-t", pane),
		tmux.ShellJoin("send-keys", "-X", "-t", pane, "top-line"),
	}
	if top > 1 { // -N 0 is an error
		script = append(script, tmux.ShellJoin("send-keys", "-X", "-N", strconv.Itoa(top-1), "-t", pane, "cursor-down"))
	}
	down := tmux.ShellJoin("send-keys", "-X", "-t", pane, "cursor-down")
	// Blank ones at the end too: what comes below the prompt may take the key
	rows := strings.Split(strings.TrimSuffix(osc.ReplaceAllString(capture, ""), "\n"), "\n")[top-1:]
	for i, l := range rows {
		row := regexp.QuoteMeta(strings.TrimRight(ansi.Strip(l), " "))
		if i > 0 && i <= len(asks) && asks[i-1] != still[i-1] {
			row = clockTime.ReplaceAllString(row, "[0-9]+:[0-9][0-9]")
		}
		script = append(script, tmux.ShellJoin("set-option", "-p", "-F", "-t", pane, optShown,
			"#{"+optShown+"}#{m/r:"+tmux.FormatText("^"+row+" *$")+",#{copy_cursor_line}}"), down)
	}
	script = append(script, tmux.ShellJoin("send-keys", "-X", "-t", pane, "cancel"),
		tmux.ShellJoin("if-shell", "-F", "-t", pane, "#{==:#{"+optShown+"},"+strings.Repeat("1", len(rows))+"}")+" {")
	script = append(append(script, then...), "}", tmux.ShellJoin("set-option", "-pu", "-t", pane, optShown))
	return strings.Join(script, "\n"), nil
}

// AwaitAnswer waits for capture's dialog to leave pane once its OptionKey was sent; ErrStillOpen when it stays.
func AwaitAnswer(c *tmux.Client, clk control.Clock, pane, capture string) error {
	d, _ := parseDialog(capture)
	return await(c, clk, pane, d, changed)
}
