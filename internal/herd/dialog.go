package herd

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/ppf/dev/internal/screen"
)

// maxDialogTail is how close to the screen's bottom a dialog's last option must be (it, then hints or a
// rule); numbered lines further up are conversation, not a dialog.
const maxDialogTail = 6

// dialog is a numbered choice an agent shows at the bottom of its screen: Claude's questions and permission
// prompts and Codex's menus.
type dialog struct {
	title string // the text just above the options, wrapped lines joined
	// what is the text above the title up to the dialog's top rule (a permission's command or file), spaces
	// dropped: two prompts alike but for it are two dialogs
	what   string
	tabs   []string // Claude's question tabs ("Color", "Extras", "Submit"); nil for one plain question
	done   []bool   // by tab: answered (☒, or ✔ Submit)
	opts   []option
	cursor int  // the row the agent's cursor is on, see row; -1 unknown
	multi  bool // checkbox options
	// submitAt is where Claude's multi-select Submit row is among the rows its cursor moves over: the number
	// of options above it; 0 when none
	submitAt int
	// top is the screen line a Claude dialog starts on (its top rule), among the capture's screenLines (for
	// others, where the scan for what it asks stopped); titleAt the line its title starts on (its options'
	// when it has none)
	top, titleAt int
}

type option struct {
	num      int
	label    string
	desc     string   // the indented lines under it: a description, or the label's wrapped rest
	rest     []string // desc by line: a wrap may cut a word, where desc gets a space it doesn't have
	checkbox bool     // a multi-select option; its question's other options (Chat about this) answer at once
	checked  bool
}

// sig identifies the question on screen: its title and labels, not where the cursor is or what's checked.
func (d dialog) sig() string {
	parts := []string{d.what, d.title}
	for _, o := range d.opts {
		parts = append(parts, o.label)
	}
	return strings.Join(parts, "\x00")
}

// row is option k's place among the rows the cursor moves over: options under the Submit row come one later.
func (d dialog) row(k int) int {
	if d.submitAt > 0 && k >= d.submitAt {
		return k + 1
	}
	return k
}

// option is the option on cursor row r; -1 for the Submit row or none.
func (d dialog) option(r int) int {
	switch {
	case d.submitAt > 0 && r == d.submitAt, r < 0:
		return -1
	case d.submitAt > 0 && r > d.submitAt:
		return r - 1
	}
	return r
}

// optionLine is a numbered option, maybe under the cursor (❯ Claude, › Codex, > agy).
var optionLine = regexp.MustCompile(`^(\s*)(?:([❯›>])\s*)?(\d{1,2})\.\s(.*)$`)

// parseDialog finds the dialog at the bottom of a captured screen; ok=false when there is none.
func parseDialog(capture string) (dialog, bool) {
	lines := screenLines(capture)
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = strings.TrimRight(ansi.Strip(l), " ")
	}
	last := -1
	for i := len(plain) - 1; i >= 0 && i >= len(plain)-maxDialogTail; i-- {
		if optionLine.MatchString(plain[i]) {
			last = i
			break
		}
	}
	if last < 0 {
		return dialog{}, false
	}
	col := digitCol(plain[last])
	// Up from the last option over options, their indented lines, the Submit row and rules between them
	first := last
	for i := last - 1; i >= 0; i-- {
		l := plain[i]
		switch {
		case optionLine.MatchString(l) && digitCol(l) == col, indent(l) > col && strings.TrimSpace(l) != "", submitRow(l):
			first = i
			continue
		case isRule(l) && i > 0 && (optionLine.MatchString(plain[i-1]) || indent(plain[i-1]) > col):
			continue
		case l != "" && i > 0 && optionLine.MatchString(plain[i-1]) && digitCol(plain[i-1]) == col:
			// An option's label wrapped flush left (agy's, in a narrow pane)
			first = i
			continue
		}
		break
	}
	d := dialog{cursor: -1}
	for _, l := range plain[first : last+1] {
		if submitRow(l) {
			d.submitAt = len(d.opts)
			if strings.HasPrefix(strings.TrimSpace(l), "❯") {
				d.cursor = d.submitAt
			}
			continue
		}
		m := optionLine.FindStringSubmatch(l)
		if m == nil || digitCol(l) != col {
			if len(d.opts) > 0 && !isRule(l) {
				o := &d.opts[len(d.opts)-1]
				o.rest = append(o.rest, strings.TrimSpace(l))
				o.desc = strings.TrimSpace(strings.Join(o.rest, " "))
			}
			continue
		}
		n, _ := strconv.Atoi(m[3])
		if n != len(d.opts)+1 {
			return dialog{}, false
		}
		o := option{num: n, label: m[4]}
		for _, box := range []string{"[ ] ", "[✔] ", "[x] "} {
			if rest, ok := strings.CutPrefix(o.label, box); ok {
				o.label, o.checkbox, o.checked, d.multi = rest, true, box != "[ ] ", true
			}
		}
		o.label = strings.TrimSpace(o.label)
		if m[2] != "" {
			d.cursor = d.row(len(d.opts))
		}
		d.opts = append(d.opts, o)
	}
	if len(d.opts) == 0 {
		return dialog{}, false
	}
	// The title: the paragraph above the options, then the tab row above it
	i := first - 1
	for i >= 0 && strings.TrimSpace(plain[i]) == "" {
		i--
	}
	var title []string
	for ; i >= 0 && strings.TrimSpace(plain[i]) != "" && !isRule(plain[i]) && !tabRow(plain[i]); i-- {
		if l := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(plain[i]), "│")); l != "" {
			title = append([]string{l}, title...)
		}
	}
	d.title, d.titleAt = strings.Join(title, " "), i+1
	for i >= 0 && strings.TrimSpace(plain[i]) == "" {
		i--
	}
	if i >= 0 && tabRow(plain[i]) {
		d.tabs, d.done, d.top = parseTabs(plain[i]), tabsDone(plain[i]), i
		// The rule above the tabs is the dialog's too
		for j := i - 1; j >= 0; j-- {
			if isTopRule(plain[j]) {
				d.top = j
			}
			if strings.TrimSpace(plain[j]) != "" {
				break
			}
		}
		return d, true
	}
	var what []string
	for ; i >= 0 && i > first-maxWhat && !isTopRule(plain[i]); i-- {
		if !isRule(plain[i]) {
			what = append([]string{squeeze(plain[i])}, what...)
		}
	}
	d.what, d.top = countdownTick.ReplaceAllString(strings.Join(what, ""), "$1"), i+1
	if i >= 0 && isTopRule(plain[i]) {
		d.top = i
	}
	return d, true
}

// countdownTick is the time left on a prompt's countdown, in a dialog's lines as they are or squeezed: with it the same
// prompt would be another one each second, to a reply from the page and to the wait for a key to take.
var countdownTick = regexp.MustCompile(`(⚠\s*Claude\s*Code\s*will\s*automatically\s*block\s*this\s*request\s*in)\s*\d+:\d\d`)

// maxWhat bounds the lines above a dialog's options taken for what it asks.
const maxWhat = 30

// isTopRule is a full ─ rule, as tops Claude's dialogs; its ╌ rules frame a command inside one.
func isTopRule(l string) bool {
	t := strings.TrimSpace(l)
	return len([]rune(t)) >= screen.MinRule && strings.Trim(t, "─") == ""
}

// digitCol is the column of an option line's number.
func digitCol(l string) int {
	for i, r := range []rune(l) {
		if r >= '0' && r <= '9' {
			return i
		}
	}
	return -1
}

func indent(l string) int {
	return len([]rune(l)) - len([]rune(strings.TrimLeft(l, " ")))
}

// isRule is a line of ─ or ╌ only, or a box's top or bottom edge.
func isRule(l string) bool {
	t := strings.TrimSpace(l)
	return t != "" && strings.Trim(t, "─╌╭╮╰╯") == ""
}

// submitRow is the Submit row under Claude's multi-select options.
func submitRow(l string) bool {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "❯")) == "Submit"
}

// tabRow is Claude's row of question tabs: "←  ☐ Color  ☒ Extras  ✔ Submit  →", or " ☐ Size" alone.
func tabRow(l string) bool {
	t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "←"))
	return strings.HasPrefix(t, "☐ ") || strings.HasPrefix(t, "☒ ")
}

// tabsDone is by tab of a tab row whether its box is checked.
func tabsDone(l string) []bool {
	var done []bool
	for _, f := range strings.Fields(l) {
		if f == "☐" || f == "☒" || f == "✔" {
			done = append(done, f != "☐")
		}
	}
	return done
}

// DialogOption is one selectable option parsed from a terminal dialog.
type DialogOption struct {
	Num      int    `json:"num"`
	Label    string `json:"label"`
	Desc     string `json:"desc,omitempty"`
	Checkbox bool   `json:"checkbox,omitempty"`
	Checked  bool   `json:"checked,omitempty"`
}

// DialogView is a read-only view of an active terminal dialog parsed from pane capture.
type DialogView struct {
	Key     string         `json:"key"`
	Title   string         `json:"title"`
	Above   string         `json:"above,omitempty"` // the lines from its top rule to its title, rules and tabs left out
	Options []DialogOption `json:"options,omitempty"`
	Multi   bool           `json:"multi,omitempty"`
	Tabs    []string       `json:"tabs,omitempty"`
}

// ParseDialogView detects and parses an active dialog from a raw tmux pane capture.
func ParseDialogView(capture string) (DialogView, bool) {
	d, ok := parseDialog(capture)
	if !ok {
		return DialogView{}, false
	}
	out := DialogView{
		Key:   d.sig(),
		Title: d.title,
		Above: above(capture, d),
		Multi: d.multi,
		Tabs:  append([]string(nil), d.tabs...),
	}
	for _, o := range d.opts {
		out.Options = append(out.Options, DialogOption{
			Num:      o.num,
			Label:    o.label,
			Desc:     o.desc,
			Checkbox: o.checkbox,
			Checked:  o.checked,
		})
	}
	// sig has the last maxWhat lines of what it asks and no option's wrapped rest
	if asks, ok := asked(capture, d); ok {
		out.Key += "\x00" + countdownTick.ReplaceAllString(strings.Join(asks, "\n"), "$1")
	}
	for _, o := range d.opts {
		out.Key += "\x00" + strings.Join(o.rest, "\n")
	}
	return out, true
}

func above(capture string, d dialog) string {
	lines, ok := asked(capture, d)
	if !ok { // d.top is at most maxWhat lines up
		lines = screenLines(capture)[d.top:d.titleAt]
	}
	var out []string
	for _, l := range lines {
		if l = strings.TrimRight(ansi.Strip(l), " "); !isRule(l) && !tabRow(l) {
			out = append(out, l)
		}
	}
	return block(out)
}

// parseTabs is a tab row's names, the box marks dropped.
func parseTabs(l string) []string {
	t := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(l), "←"), "→"))
	var tabs []string
	for _, f := range strings.Split(t, "  ") {
		f = strings.TrimSpace(f)
		for _, mark := range []string{"☐ ", "☒ ", "✔ "} {
			f = strings.TrimPrefix(f, mark)
		}
		if f != "" {
			tabs = append(tabs, f)
		}
	}
	return tabs
}
