package herd

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// reviewTitle asks to submit the answers to Claude's questions, on the tab after the last question.
const reviewTitle = "Ready to submit your answers?"

const (
	// keyDelay separates the keys of one answer, so the agent redraws between them.
	keyDelay = 200 * time.Millisecond
	// answerTimeout is how long an answer's keys get to change the dialog, polled every answerPoll.
	answerTimeout = 2 * time.Second
	answerPoll    = 200 * time.Millisecond
)

// pick is a tile's dialog as the reply box shows it: the dialog on screen, told apart by the hook's
// question (@agent_question) when that is the dialog shown.
type pick struct {
	d     dialog
	tabs  []string    // the question tabs
	cur   int         // the tab on screen; -1 when unknown
	other int         // the free-text option ("Type something"); -1 when none
	asks  []agent.Ask // the hook's questions, one per tab, when it matched the dialog on screen (cur >= 0)
	// agy: its questions come one screen each, titled "Question 1/2: …", which sendAll doesn't follow
	agy bool
	// The permission the dialog asks: its tool, command, file or URL, and description
	tool, detail, about string
}

// agyNumbered is the "Question 1/2: " agy's question titles start with.
var agyNumbered = regexp.MustCompile(`^Question \d+/\d+: `)

// newPick decorates dialog d with q, the pane's question, when q is what d shows on screen.
func newPick(d dialog, q agent.Question, screen string) pick {
	p := pick{d: d, cur: -1, other: -1}
	switch {
	case q.Tool == agent.AskUserQuestion:
		for i, a := range q.Questions {
			title := agyNumbered.ReplaceAllString(d.title, "")
			if !sameText(a.Question, title) {
				continue
			}
			p.cur, p.agy = i, title != d.title
			p.d.opts = slices.Clone(d.opts)
			for k, c := range a.Options {
				if k < len(p.d.opts) {
					// Unwrapped, as the screen may cut it
					p.d.opts[k].desc = c.Description
				}
			}
			if len(a.Options) < len(p.d.opts) {
				p.other = len(a.Options)
			}
			p.d.multi = p.d.multi || a.MultiSelect
		}
		if d.title == reviewTitle {
			p.cur = len(q.Questions)
		}
		if p.cur >= 0 {
			p.asks = q.Questions
		}
		if p.cur >= 0 && len(q.Questions) > 1 || d.title == reviewTitle {
			for _, a := range q.Questions {
				p.tabs = append(p.tabs, a.Header)
			}
			p.tabs = append(p.tabs, "Submit")
		}
	case q.Tool != "" && strings.HasPrefix(d.title, "Do you want") && q.Shows(screen):
		p.tool, p.detail, p.about = q.Tool, cmp.Or(q.Command, q.File, q.URL), q.Description
	}
	if p.other < 0 {
		p.other = slices.IndexFunc(d.opts, func(o option) bool { return strings.HasPrefix(o.label, "Type something") })
	}
	if p.tabs == nil && len(d.tabs) > 1 {
		p.tabs = d.tabs
	}
	return p
}

// question reports a question's dialog (its tabs on screen, or the hook's question matched), not a
// permission prompt, menu or the answers' review, whose screen shows what it asks about; false for none.
func (p *pick) question() bool {
	return p != nil && (len(p.d.tabs) > 0 || p.cur >= 0) && p.d.title != reviewTitle
}

// whole reports a question of several tabs the board answers whole: the tabs before the open one answered,
// every tab from it on a single choice, each picked on the board and sent in one go (sendAll).
func (p *pick) whole() bool {
	if !p.question() || p.agy || len(p.asks) < 2 || p.cur >= len(p.asks) || p.d.multi || slices.Contains(p.answered()[:p.cur], false) {
		return false
	}
	return !slices.ContainsFunc(p.asks[p.cur:], func(a agent.Ask) bool { return a.MultiSelect || len(a.Options) == 0 })
}

// answered is by question whether the screen's tab row shows it answered; all false when it shows none.
func (p *pick) answered() []bool {
	if len(p.d.done) == len(p.asks)+1 {
		return p.d.done[:len(p.asks)]
	}
	return make([]bool, len(p.asks))
}

// qsig identifies p's question by its tabs' questions and options, the same on every tab.
func (p *pick) qsig() string {
	var b strings.Builder
	for _, a := range p.asks {
		b.WriteString(a.Question + "\x00" + strconv.FormatBool(a.MultiSelect))
		for _, c := range a.Options {
			b.WriteString("\x00" + c.Label)
		}
		b.WriteString("\x01")
	}
	return b.String()
}

// recommended is the first of a's options marked recommended (agent.Choice.Recommended); -1 when none.
func recommended(a agent.Ask) int {
	return slices.IndexFunc(a.Options, agent.Choice.Recommended)
}

// sameText compares texts ignoring how they wrap.
func sameText(a, b string) bool {
	return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

// squeeze drops s's whitespace.
func squeeze(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// key is d's sig with what's checked: what an answer must find unchanged before it sends anything.
func (d dialog) key() string {
	var b strings.Builder
	b.WriteString(d.sig())
	for _, o := range d.opts {
		b.WriteString(strconv.FormatBool(o.checked))
	}
	return b.String()
}

// stroke is one key for control.SendKeys, or text typed literally.
type stroke struct{ key, text string }

// answer is one step answering a dialog: its keys for the dialog as it is on screen now, and how to tell they
// took (after is the dialog after them; open=false when it's gone).
type answer struct {
	keys func(now dialog) ([]stroke, error)
	took func(before, after dialog, open bool) bool
}

var errNoCursor = errors.New("can't see the dialog's cursor: answer it in the worker")

// digit is the key picking o; past 9 there's none.
func digit(o option) ([]stroke, error) {
	if o.num > 9 {
		return nil, fmt.Errorf("option %d has no key: answer it in the worker", o.num)
	}
	return []stroke{{key: strconv.Itoa(o.num)}}, nil
}

// changed: the question on screen is another one, or none.
func changed(before, after dialog, open bool) bool { return !open || after.sig() != before.sig() }

// choose picks option k, which answers a single-choice question.
func choose(k int) answer {
	return answer{keys: func(now dialog) ([]stroke, error) { return digit(now.opts[k]) }, took: changed}
}

// toggle flips multi-select option k.
func toggle(k int) answer {
	return answer{
		keys: func(now dialog) ([]stroke, error) { return digit(now.opts[k]) },
		took: func(before, after dialog, open bool) bool {
			return open && after.sig() == before.sig() && after.opts[k].checked != before.opts[k].checked
		},
	}
}

// writeIn answers a single-choice question with text in its free-text option k: its number focuses the
// field, Enter submits.
func writeIn(k int, text string) answer {
	return answer{keys: func(now dialog) ([]stroke, error) {
		keys, err := digit(now.opts[k])
		return append(keys, stroke{text: text}, stroke{key: "enter"}), err
	}, took: changed}
}

// writeInMulti types text into multi-select free-text option k, which checks it: its number only checks it,
// so the cursor moves there. It took when the option's label changed (the screen may wrap or cut the text).
func writeInMulti(k int, text string) answer {
	return answer{
		keys: func(now dialog) ([]stroke, error) {
			keys, err := moves(now.cursor, now.row(k))
			return append(keys, stroke{text: text}), err
		},
		took: func(before, after dialog, open bool) bool { return open && after.sig() != before.sig() },
	}
}

// submit moves to the multi-select's Submit row and presses Enter: on to the next question or the review.
func submit() answer {
	return answer{keys: func(now dialog) ([]stroke, error) {
		if now.submitAt == 0 {
			return nil, errors.New("no Submit row on screen")
		}
		keys, err := moves(now.cursor, now.submitAt)
		return append(keys, stroke{key: "enter"}), err
	}, took: changed}
}

// moves are the arrow keys taking the dialog's cursor from row from to row to.
func moves(from, to int) ([]stroke, error) {
	if from < 0 {
		return nil, errNoCursor
	}
	var keys []stroke
	for ; from < to; from++ {
		keys = append(keys, stroke{key: "down"})
	}
	for ; from > to; from-- {
		keys = append(keys, stroke{key: "up"})
	}
	return keys, nil
}

// answeredMsg is an answer's outcome for session; took reports the dialog changed as the keys meant.
type answeredMsg struct {
	session string
	msg     message
	took    bool
}

// screenDialog captures pane and parses its dialog.
func screenDialog(c *tmux.Client, pane string) (dialog, bool, error) {
	out, err := c.Run("capture-pane", "-p", "-t", pane)
	if err != nil {
		return dialog{}, false, err
	}
	d, ok := parseDialog(out)
	return d, ok, nil
}

// send runs a: it sends nothing unless the dialog on screen is still shown (shown's key), then presses its
// keys keyDelay apart and polls until they took, or answerTimeout passes.
func (m Model) send(target, pane string, shown dialog, a answer) tea.Cmd {
	c, clk := m.c, m.clk
	return func() tea.Msg {
		fail := func(err error) tea.Msg {
			return answeredMsg{session: target, msg: alert("❌ " + target + ": " + err.Error())}
		}
		now, open, err := screenDialog(c, pane)
		if err != nil {
			return fail(err)
		}
		if !open || now.key() != shown.key() {
			return answeredMsg{session: target, msg: alert("⚠ " + target + "'s dialog changed: nothing sent, showing it again")}
		}
		if err := run(c, clk, pane, now, a); err != nil {
			return fail(err)
		}
		return answeredMsg{session: target, msg: info("Answered " + target), took: true}
	}
}

// run presses a's keys on dialog now, the one on screen, keyDelay apart, and polls until they took, or
// answerTimeout passes.
func run(c *tmux.Client, clk control.Clock, pane string, now dialog, a answer) error {
	keys, err := a.keys(now)
	if err != nil {
		return err
	}
	for i, k := range keys {
		if i > 0 {
			clk.Sleep(keyDelay)
		}
		if k.text != "" {
			err = control.SendText(c, pane, k.text)
		} else {
			err = control.SendKeys(c, pane, []string{k.key})
		}
		if err != nil {
			return fmt.Errorf("sent %d of %d keys, check the worker: %w", i, len(keys), err)
		}
	}
	return await(c, clk, pane, now, a.took)
}

// await polls pane until the keys sent to its dialog before took, or answerTimeout passes.
func await(c *tmux.Client, clk control.Clock, pane string, before dialog, took func(before, after dialog, open bool) bool) error {
	for start := clk.Now(); ; {
		clk.Sleep(answerPoll)
		after, open, err := screenDialog(c, pane)
		if err != nil {
			return fmt.Errorf("keys sent, check the worker: %w", err)
		}
		if took(before, after, open) {
			return nil
		}
		if clk.Now().Sub(start) >= answerTimeout {
			return ErrStillOpen
		}
	}
}

// sendAll answers asks[from:], the questions of the dialog shown on tab from, with picks (an option index
// per question), one tab after another, then submits them on the review. Before each key it checks the
// screen still shows what it expects (the dialog shown, then each next tab's question, then the review)
// and stops when it doesn't.
func (m Model) sendAll(target, pane string, shown dialog, asks []agent.Ask, from int, picks []int) tea.Cmd {
	c, clk := m.c, m.clk
	return func() tea.Msg {
		n := len(asks) - from
		for i := from; i <= len(asks); i++ {
			now, open, err := screenDialog(c, pane)
			if err != nil {
				return answeredMsg{session: target, msg: alert("❌ " + target + ": " + err.Error())}
			}
			k := -1
			switch {
			case !open:
			case i == from:
				if now.key() == shown.key() {
					k = picks[i]
				}
			case i < len(asks):
				if sameText(now.title, asks[i].Question) {
					k = picks[i]
				}
			case now.title == reviewTitle:
				k = slices.IndexFunc(now.opts, func(o option) bool { return o.label == "Submit answers" })
			}
			if k < 0 || k >= len(now.opts) {
				return answeredMsg{session: target, msg: alert(fmt.Sprintf("⚠ %s's dialog changed after %d of %d answers: nothing more sent, showing it again", target, i-from, n))}
			}
			if err := run(c, clk, pane, now, choose(k)); err != nil {
				return answeredMsg{session: target, msg: alert(fmt.Sprintf("❌ %s: after %d of %d answers: %v", target, i-from, n, err))}
			}
		}
		return answeredMsg{session: target, msg: info(fmt.Sprintf("Answered %s's %d questions", target, n)), took: true}
	}
}
