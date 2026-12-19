package herd

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
)

// screenRows is how much of its pane's screen an open card shows; an expanded one (v) shows half the pane.
const screenRows = 5

// sectionNames and sectionColours label the sections, in their order.
var (
	sectionNames   = [...]string{"ASKING", "WORKING", "WAITING", "IDLE"}
	sectionColours = [...]string{sidebar.Red, sidebar.Gold, sidebar.Green, sidebar.Muted}
)

// healthNotes are the note kinds a card flags with ⚠: something went wrong, or will.
var healthNotes = map[string]bool{inbox.Failed: true, inbox.Stuck: true, inbox.Context: true}

// hitKind is what a click on a board cell does.
type hitKind int

const (
	// hitCard selects the card.
	hitCard hitKind = iota
	// hitFold folds or unfolds the card.
	hitFold
	// hitOption picks option k of the card's dialog, as its number key does.
	hitOption
	// hitSubmit goes on from a multi-select question, as ⏎ does.
	hitSubmit
	// hitOpen switches to the worker, as g and ⏎ do.
	hitOpen
	// hitFocus is no cell (x0 == x1), only the row of the tab ←→ moved to, kept in view as the highlighted option is.
	hitFocus
	// hitMessage opens the reply box, as m does.
	hitMessage
	// hitPR opens its PR, as o does.
	hitPR
	// hitClose asks to close the worker, as x does.
	hitClose
)

// hit is the cells x0 to x1 (exclusive) of board row y, on tile's card; k is the option a hitOption picks.
type hit struct {
	y, x0, x1, tile, k int
	kind               hitKind
}

// board is the cards in sections as rows of the pane's width, before scrolling: what a click on each cell
// does, and the rows each card spans (its section's header with the first).
type board struct {
	lines []string
	hits  []hit
	spans [][2]int // by tile index: first row and the row after its last
	focus int      // the row of the reply box's highlighted option; -1 for none
}

// board lays out the cards of m's tiles, which come in section order.
func (m Model) board() board {
	b := board{focus: -1}
	w := m.width
	picking := m.activePick() != nil
	last := section(-1)
	for i, t := range m.snap.tiles {
		top := len(b.lines)
		if s := t.section(); s != last {
			last = s
			n := 0
			for _, u := range m.snap.tiles {
				if u.section() == s {
					n++
				}
			}
			b.lines = append(b.lines, sectionRow(s, n, w))
		}
		rows, hits := m.card(t, w)
		for j := range rows {
			b.hits = append(b.hits, hit{y: len(b.lines) + j, x0: 0, x1: w, tile: i, kind: hitCard})
		}
		for _, h := range hits {
			h.y += len(b.lines)
			h.tile = i
			b.hits = append(b.hits, h)
			if picking && t.sess.Name == m.box.session && (h.kind == hitOption && h.k == m.box.hl || h.kind == hitFocus) {
				b.focus = h.y
			}
		}
		b.lines = append(b.lines, rows...)
		b.spans = append(b.spans, [2]int{top, len(b.lines)})
	}
	return b
}

// offset is the first board row shown in h rows so the card of tile sel shows whole, or its top when it's
// taller than h, scrolled on to keep the reply box's highlighted option in view.
func (b board) offset(sel, h int) int {
	if sel >= len(b.spans) || h < 1 {
		return 0
	}
	top, end := b.spans[sel][0], b.spans[sel][1]
	off := max(0, min(top, end-h, len(b.lines)-h))
	if b.focus >= off+h {
		off = b.focus - h + 1
	}
	return off
}

// hitAt is what's under column x, row y of the pane, on the board as scrolled.
func (m Model) hitAt(x, y int) (hit, bool) {
	top, bh := m.boardSpan(m.height - len(m.bottom()))
	if y -= top; len(m.snap.tiles) == 0 || y < 0 || y >= bh {
		return hit{}, false
	}
	b := m.board()
	y += b.offset(index(m.snap.tiles, m.selected), bh)
	// The last match wins: a fold arrow over its card's row
	for _, h := range slices.Backward(b.hits) {
		if h.y == y && x >= h.x0 && x < h.x1 {
			return h, true
		}
	}
	return hit{}, false
}

// folded reports whether t's card shows as one row: the user's choice, else a boss's card (its row says its
// subtree), one needing the user itself (TO DO asks it) or an idle card without a warning is.
func (t tile) folded(folds map[string]bool) bool {
	if f, ok := folds[t.sess.Name]; ok {
		return f
	}
	return t.roll != nil || t.own() == needsYouSection || t.section() == restingSection && len(warnings(t)) == 0
}

// fold flips t's card between one row and open, for as long as its session is listed.
func (m *Model) fold(t tile) {
	if m.folds == nil {
		m.folds = map[string]bool{}
	}
	m.folds[t.sess.Name] = !t.folded(m.folds)
}

// toggleExpand shows half the pane of t's screen on its card, or screenRows again; a folded card unfolds,
// expanded.
func (m *Model) toggleExpand(t tile) {
	if m.expands == nil {
		m.expands = map[string]bool{}
	}
	folded := t.folded(m.folds)
	m.expands[t.sess.Name] = folded || !m.expands[t.sess.Name]
	if folded {
		m.fold(t)
	}
}

// sectionRow is section s's header: its name and count in its colour, ruled to width w.
func sectionRow(s section, n, w int) string {
	label := " " + sectionNames[s] + " " + strconv.Itoa(n) + " "
	return sectionColours[s] + bold + label + reset + rule + strings.Repeat("─", max(0, w-ansi.StringWidth(label))) + reset
}

// card is t's rows, each w columns wide, and what clicks on them do (rows counted from the card's first): one
// row when folded, else a box: its name and time, title, status or the dialog it waits on, branch and cost,
// PR, what it last said, its notes, its screen, then its buttons. A Asking or Waiting card has a bar in its
// section's colour on its left; the selected card's box is in its state's colour.
func (m Model) card(t tile, w int) (rows []string, hits []hit) {
	sec := t.section()
	gutter := " "
	if sec == needsYouSection || sec == waitingSection {
		gutter = sectionColours[sec] + "┃" + reset
	}
	selected := t.sess.Name == m.selected
	frame := rule
	if selected {
		frame = sidebar.StateColour(t.sess.Agent, t.sess.State)
	}
	// The selected card's name row is on the selection band
	band := func(row string) string {
		if !selected {
			return row
		}
		return sidebar.SelectedBG + strings.ReplaceAll(row, reset, reset+sidebar.SelectedBG) + reset
	}
	// The arrow, a cell wider each side so it's easy to hit; the reply box answering it opens it, for its dialog
	if t.folded(m.folds) && (m.box.session != t.sess.Name || m.activePick() == nil) && (t.own() != needsYouSection || m.blockShown()) {
		return []string{gutter + band(m.headRow(t, sec, true, w-1))}, []hit{{y: 0, x0: 1, x1: 4, kind: hitFold}}
	}
	hits = append(hits, hit{y: 1, x0: 2, x1: 5, kind: hitFold})
	iw := max(1, w-3)
	line := func(s string) string { return boxLine(gutter, frame, s, iw) }
	rows = append(rows, gutter+frame+"╭"+strings.Repeat("─", iw)+"╮"+reset)
	rows = append(rows, line(band(m.headRow(t, sec, false, iw))))
	// The rows under the name start under it
	in := "    "
	text := func(colour, s string) {
		if s != "" {
			rows = append(rows, line(in+colour+s+reset))
		}
	}
	if t.sess.Title != "" && t.sess.Title != t.sess.Name {
		text(rule, t.sess.Title)
	}
	// Columns before a row's text: the gutter, the box's │ and the indent
	x0 := 2 + len(in)
	// rowHits places a row's hits on the row about to be added
	rowHits := func(hs []hit) {
		for _, h := range hs {
			h.y, h.x0, h.x1 = len(rows), h.x0+x0, h.x1+x0
			hits = append(hits, h)
		}
	}
	switch {
	case t.pick != nil && sec == needsYouSection:
		for _, r := range m.dialogRows(t, iw-len(in)) {
			rowHits(r.hits)
			rows = append(rows, line(in+r.text))
		}
	case sec == needsYouSection && (t.roll == nil || t.own() == needsYouSection):
		status := statusText(t, sec)
		// Its options show on screen, under it
		if _, ask, _ := reply(t); len(optionRows(t, iw-len(in))) > 0 {
			status = strings.Join(strings.Fields(ask), " ")
		}
		text(sidebar.Red+bold, status)
		if t.roll != nil {
			rows = append(rows, line(in+rollFit(*t.roll, iw-len(in))))
		}
	case t.roll != nil:
		rows = append(rows, line(in+rollFit(*t.roll, iw-len(in))))
	default:
		text(sidebar.Muted, m.statusText(t, sec))
	}
	if t.sess.Branch != "" || t.sess.Cost != "" || t.context != "" || modelText(t) != "" {
		rows = append(rows, line(in+metaRow(t, iw-len(in))))
	}
	if pr := t.sess.PR; pr.Number != 0 {
		rows = append(rows, line(in+prColour(pr.State)+prIcon(pr.State)+" PR #"+strconv.Itoa(pr.Number)+" "+pr.State+reset+ciText(t.ci)))
	}
	lines := said(t)
	room := iw - len(in)
	// Only a reply line shown whole stands in for its rows on screen
	whole := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return ansi.StringWidth(l) > room })
	shown := m.screenRows(t, whole, room)
	// A question's chips replace its screen, which shows only the conversation above it
	if sec == needsYouSection && t.pick.question() {
		shown = nil
	}
	// A reply line still on screen shows there, in its place
	lines = slices.DeleteFunc(lines, func(l string) bool { return onScreen(shown, l, room) })
	for _, l := range lines {
		text(rule, l)
	}
	if t.roll != nil && t.note != "" && !healthNotes[noteKind(t.note)] && !staleNote(t) && !t.asks() {
		text(rule, t.note)
	}
	for _, n := range warnings(t) {
		text(sidebar.Gold, "⚠ "+n)
	}
	if t.roll != nil && t.roll.Warn && len(warnings(t)) == 0 {
		text(sidebar.Gold, "⚠ in its subtree: a failed, stuck or high-context note, or a list not read")
	}
	if len(shown) > 0 {
		rows = append(rows, line(in+rule+"┄ screen "+strings.Repeat("┄", max(0, iw-len(in)-10))+reset))
		for _, l := range shown {
			rows = append(rows, line(in+reset+l+reset))
		}
	}
	buttons, bhits := m.buttons(t, sec, iw-len(in))
	rowHits(bhits)
	rows = append(rows, line(in+buttons))
	rows = append(rows, gutter+frame+"╰"+strings.Repeat("─", iw)+"╯"+reset)
	return rows, hits
}

// boxLine is s inside a box's sides in frame, cut or padded to iw columns, after gutter.
func boxLine(gutter, frame, s string, iw int) string {
	s = ansi.Truncate(s, iw, "…")
	return gutter + frame + "│" + reset + s + strings.Repeat(" ", max(0, iw-ansi.StringWidth(s))) + frame + "│" + reset
}

// dialogRow is a row of a card's dialog and what clicks on its cells do (columns from the row's start).
type dialogRow struct {
	text string
	hits []hit
}

// dialogRows is the dialog t waits on, w columns: the permission's tool and command and what it says it
// does, the question tabs, the question, its options side by side (wrapping; the highlighted one, the reply
// box's or the dialog's own cursor, bracketed in t's colour; a multi-select's ☐/☑ and its Submit), then a
// question's described options as `label: description`. The options dim while any answer is in flight.
func (m Model) dialogRows(t tile, w int) []dialogRow {
	p := t.pick
	var rows []dialogRow
	add := func(s string) { rows = append(rows, dialogRow{text: s}) }
	if p.tool != "" {
		add(sidebar.Red + bold + p.tool + reset + "  " + strings.Join(strings.Fields(p.detail), " "))
		if p.about != "" {
			add(rule + p.about + reset)
		}
	}
	if len(p.tabs) > 1 {
		tabs := make([]string, len(p.tabs))
		for i, tab := range p.tabs {
			tabs[i] = rule + tab + reset
			if i == p.cur {
				tabs[i] = bold + tab + reset
			}
		}
		add(strings.Join(tabs, rule+" · "+reset))
	}
	if p.d.title != "" {
		add(m.focusMark(t, p.cur) + sidebar.Red + bold + p.d.title + reset)
	}
	bound := m.box.session == t.sess.Name && m.activePick() != nil
	hl := max(0, p.d.option(p.d.cursor))
	switch {
	case bound && p.whole():
		hl = m.picked(t, p.cur)
	case bound:
		hl = m.box.hl
	}
	accent, waiting := sidebar.StateColour(t.sess.Agent, t.sess.State), m.answering != "" || bound && m.waiting(p)
	var chips []chip
	for i, o := range p.d.opts {
		label := strconv.Itoa(o.num) + " "
		switch {
		case o.checkbox && o.checked:
			label += "☑ "
		case o.checkbox:
			label += "☐ "
		}
		label += starred(p, p.cur, i, optionLabel(p, o))
		c := " " + label + " "
		switch {
		case waiting:
			c = rule + c + reset
		case i == hl:
			c = accent + bold + "[" + label + "]" + reset
		}
		chips = append(chips, chip{c, hit{kind: hitOption, k: i}})
	}
	if p.d.multi {
		chips = append(chips, chip{sidebar.Muted + " Submit ⏎ " + reset, hit{kind: hitSubmit}})
	}
	rows = append(rows, wrapChips(chips, w)...)
	for _, o := range p.d.opts {
		if o.desc != "" && p.tool == "" {
			add(rule + strings.Join(strings.Fields(o.label), " ") + ": " + o.desc + reset)
		}
	}
	return append(rows, m.tabRows(t, w)...)
}

// optionLabel is o's label on its chip; a permission's indented lines are its label's wrapped rest, a
// question's its description.
func optionLabel(p *pick, o option) string {
	if p.tool != "" && o.desc != "" {
		return strings.Join(strings.Fields(o.label+" "+o.desc), " ")
	}
	return strings.Join(strings.Fields(o.label), " ")
}

// buttons is a card's last row, w columns: Open, Message… and its PR, × at the right, and what clicks on
// them do. Open leads on an Asking or Waiting card that shows no dialog; else they recede.
func (m Model) buttons(t tile, sec section, w int) (string, []hit) {
	type button struct {
		label string
		kind  hitKind
	}
	bs := []button{{"Open", hitOpen}}
	if t.via == "" {
		bs = append(bs, button{"Message…", hitMessage})
	}
	if t.sess.PR.Number != 0 {
		bs = append(bs, button{"PR #" + strconv.Itoa(t.sess.PR.Number), hitPR})
	}
	var b strings.Builder
	var hits []hit
	x := 0
	for i, bt := range bs {
		colour := sidebar.Muted
		switch {
		case bt.kind == hitMessage && m.box.session == t.sess.Name && m.activePick() == nil:
			// The reply box under the board writes to this card
			colour = sidebar.StateColour(t.sess.Agent, t.sess.State) + bold
		case i == 0 && (sec == needsYouSection || sec == waitingSection) && t.pick == nil:
			colour = bold
		}
		bw := ansi.StringWidth(bt.label)
		// Room for it and × after it: a narrow card drops the buttons that don't fit whole
		if x+2+bw+3 > w {
			break
		}
		if i > 0 {
			b.WriteString("  ")
			x += 2
		}
		b.WriteString(colour + bt.label + reset)
		hits = append(hits, hit{x0: x, x1: x + bw, kind: bt.kind})
		x += bw
	}
	if gap := w - x - 2; gap > 0 && t.via == "" {
		b.WriteString(strings.Repeat(" ", gap) + sidebar.Muted + "×" + reset)
		hits = append(hits, hit{x0: w - 3, x1: w, kind: hitClose})
	}
	return b.String(), hits
}

// headRow is a card's first row, w columns: its fold arrow, state dot and name, then at the right its time in
// its state. Folded, the status, PR and a ⚠ for a warning follow the name and the model comes before the time; a
// roll-up drops parts whole when the row is too narrow (rollFit).
func (m Model) headRow(t tile, sec section, folded bool, w int) string {
	arrow := "▾"
	if folded {
		arrow = "▸"
	}
	dot := sidebar.StateColour(t.sess.Agent, t.sess.State) + "●" + reset
	if t.onWorkers() > 0 {
		dot = sidebar.WorkersDot
	}
	left := rule + arrow + reset + " " + dot + " " + bold + t.sess.Name + reset
	if t.via != "" {
		left += "  " + sidebar.Muted + "via " + t.via + reset
	}
	right := ""
	if !t.since.IsZero() {
		right = sidebar.Muted + span(m.clk.Now().Sub(t.since)) + reset + " "
	}
	if mt := modelText(t); folded && mt != "" {
		right = sidebar.Muted + mt + reset + "  " + right
	}
	room := max(1, w-ansi.StringWidth(right)-1)
	if folded {
		status, badges := "", ""
		if t.roll != nil && !t.deciding {
			status = "  " + rollText(*t.roll)
		} else if t.own() == needsYouSection {
			status = "  " + sidebar.Red + blockStatus(t) + reset
		} else if s := m.statusText(t, sec); s != "" {
			status = "  " + sidebar.Muted + s + reset
		}
		if pr := t.sess.PR; pr.Number != 0 {
			badges += "  " + prColour(pr.State) + prIcon(pr.State) + " #" + strconv.Itoa(pr.Number) + reset
			if icon := ciIcon(t.ci.state); icon != "" {
				badges += " " + icon
			}
			if t.ci.err != "" {
				// Its checks couldn't be read again: the icon may be stale
				badges += sidebar.Muted + "?" + reset
			}
		}
		if len(warnings(t)) > 0 || t.roll != nil && t.roll.Warn {
			badges += " " + sidebar.Gold + "⚠" + reset
		}
		if t.roll != nil && !t.deciding {
			status = "  " + rollFit(*t.roll, room-ansi.StringWidth(" "+left+badges)-2)
		}
		left += status + badges
	}
	left = ansi.Truncate(" "+left, room, "…")
	return left + strings.Repeat(" ", max(1, w-ansi.StringWidth(left)-ansi.StringWidth(right))) + right
}

// onWorkers is how many of a resting boss's workers work (sidebar.Rollup.OnWorkers), 0 for a worker.
func (t tile) onWorkers() int {
	if t.roll == nil {
		return 0
	}
	return t.roll.OnWorkers
}

// blockShown reports a pane tall enough for TO DO (needBlock), which then asks what folded cards point at.
func (m Model) blockShown() bool { return m.height-1 >= minBlockRows }

// blockStatus is a folded card's status while TO DO asks its question: what it is, and where.
func blockStatus(t tile) string {
	what := "question"
	switch {
	case t.pick != nil && t.pick.tool != "":
		what = t.pick.tool + " prompt"
	case t.pick == nil && t.deciding && t.question.Tool != "" && t.question.Tool != agent.AskUserQuestion && t.question.Tool != agent.OpenCodeAsk:
		what = t.question.Tool + " prompt"
	case !t.deciding:
		what = "asks"
	}
	return what + " · in the block ↑"
}

// span is d as a card's time: now under a minute, else inbox's 12m, 3h.
func span(d time.Duration) string {
	if d < time.Minute {
		return "now"
	}
	return inbox.Span(d)
}

// statusText is statusText, or what a Waiting card's planned wait or a Working card's progress says.
func (m Model) statusText(t tile, sec section) string {
	if sec == waitingSection && t.sess.Wait.Held() {
		return t.sess.Wait.Text(m.clk.Now())
	}
	if sec == workingSection && t.sess.Progress != nil {
		fallback := strings.Join(strings.Fields(cmp.Or(t.tail.ToolDescription, t.tail.Tool)), " ")
		if s := t.sess.Progress.Short(fallback, m.clk.Now()); s != "" {
			return s
		}
	}
	return statusText(t, sec)
}

// rollText is a boss card's status, its subtree's roll-up, in its section's colour but a trailing "N to do",
// "N on others" and its cost, "$54.93 · $20.71 closed", muted.
func rollText(r sidebar.Rollup) string {
	ps := r.Parts()
	n := min(len(ps)-1, min(r.ToDo, 1)+min(r.OnOthers, 1))
	head, tail := ps[:len(ps)-n], ps[len(ps)-n:]
	if r.HasCost {
		tail = append(tail, sidebar.FormatCost(r.CostUSD))
		if r.ClosedUSD > 0 {
			tail = append(tail, sidebar.FormatCost(r.ClosedUSD)+" closed")
		}
	}
	out := sectionColours[r.Rank] + strings.Join(head, " · ") + reset
	if len(tail) > 0 {
		out += sidebar.Muted + " · " + strings.Join(tail, " · ") + reset
	}
	return out
}

// rollFit is rollText dropping whole parts until it fits w columns: the closed cost, "N on others", the total, then
// "N to do", waiting, a resting boss's WorkingLabel for "N working", and working; the caller cuts what still doesn't fit.
func rollFit(r sidebar.Rollup, w int) string {
	text := rollText(r)
	for _, drop := range []func(){
		func() { r.ClosedUSD = 0 }, func() { r.OnOthers = 0 }, func() { r.HasCost = false },
		func() { r.ToDo = 0 }, func() { r.Waiting = 0 }, func() { r.Working, r.OnWorkers = cmp.Or(r.OnWorkers, r.Working), 0 }, func() { r.Working = 0 },
	} {
		if ansi.StringWidth(text) <= w {
			break
		}
		drop()
		text = rollText(r)
	}
	return text
}

// statusText is what a card says about its worker, leaving out what its section says: the dialog it waits on
// or the question its turn ended on, what its tool call does (else the tool), what it waits on, or how its
// last turn ended ("asks its boss" for a question its boss answers).
func statusText(t tile, sec section) string {
	clean := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	switch sec {
	case needsYouSection:
		switch {
		// The dialog on screen first: the hook's record may be of an earlier question or command
		case t.pick != nil && t.pick.tool != "":
			return clean("allow " + t.pick.tool + ": " + t.pick.detail)
		case t.pick != nil && t.pick.d.title != "":
			return clean(t.pick.d.title)
		case t.deciding && t.question.Tool != "":
			return clean(t.question.Ask())
		case t.deciding:
			return "waiting for you"
		}
		_, ask, _ := strings.Cut(t.note, ": ")
		// The note keeps only a long question's end: the reply read says it from its start
		if _, _, asked := reply(t); len(asked) > 0 {
			ask = strings.Join(asked, " ")
		}
		return clean(cmp.Or(ask, "asks"))
	case workingSection:
		return clean(cmp.Or(t.tail.ToolDescription, t.tail.Tool, "working"))
	case waitingSection:
		_, what, _ := desktop.Marker(t.tail.Lines)
		return clean(what)
	}
	switch kind := noteKind(t.note); {
	case healthNotes[kind] || staleNote(t):
		return ""
	case kind == inbox.Asks:
		return sidebar.StatusWord(sidebar.StatusAsks)
	default:
		return kind
	}
}

// staleNote reports a needs a decision note outliving its dialog (answered No or Esc, which fires no hook):
// the worker no longer asks anything.
func staleNote(t tile) bool {
	return !t.deciding && noteKind(t.note) == inbox.Decision
}

// modelText is a Claude, Codex or agy worker's model and effort as "opus·medium", "" when no --model was passed.
func modelText(t tile) string {
	if t.model == "" {
		return ""
	}
	return strings.Join(slices.DeleteFunc([]string{t.model, t.effort}, func(s string) bool { return s == "" }), "·")
}

// metaRow is the branch, cut at its start so its end shows, and at the right the model, cost and context use, w columns.
// The model gives way to the cost and context, the branch to all of them.
func metaRow(t tile, w int) string {
	var right []string
	if t.sess.Cost != "" {
		right = append(right, t.sess.Cost)
	}
	if t.context != "" {
		right = append(right, t.context+"%")
	}
	r := strings.Join(right, " · ")
	rw := ansi.StringWidth(r)
	r = sidebar.Muted + r + reset
	if mt := modelText(t); mt != "" {
		sep := 0
		if rw > 0 {
			sep = 2
		}
		if ansi.StringWidth(mt)+sep+rw <= w-1 {
			r = sidebar.Muted + mt + reset + strings.Repeat(" ", sep) + r
			rw += ansi.StringWidth(mt) + sep
		}
	}
	room := max(0, w-rw-2)
	branch := t.sess.Branch
	switch {
	case room == 0:
		branch = ""
	case ansi.StringWidth(branch) > room:
		branch = ansi.TruncateLeft(branch, ansi.StringWidth(branch)-room+1, "…")
	}
	gap := max(1, w-ansi.StringWidth(branch)-rw-1)
	return rule + branch + reset + strings.Repeat(" ", gap) + r
}

// prIcon is a PR state's glyph, each its own shape.
func prIcon(state string) string {
	switch state {
	case "merged":
		return "◆"
	case "closed":
		return "✕"
	case "draft":
		return "◌"
	}
	return "○"
}

// prColour is a PR's colour by state as sidebar gives it, but a draft's at the card's muted level: sidebar's faint is too dim on a card.
func prColour(state string) string {
	if state == "draft" {
		return sidebar.Muted
	}
	return sidebar.PRColour(state)
}

// lastSaid is how many of its newest reply's lines a card shows.
const lastSaid = 2

// said is the last lines of t's newest reply, without its markdown's backticks and bold, a turn-end marker
// line (the status says it), table rows or rules, or the question an asks card's status says and its
// options; with no reply read, its note when that isn't a warning, nor the question an Asking card's
// status already shows.
func said(t tile) []string {
	read, _, _ := reply(t)
	lines := slices.DeleteFunc(slices.Clone(read), tableRow)
	// Its dialog or status says the question, but for a dialog without a title or tool, or one neither its
	// screen nor its hook told
	asked := t.own() == needsYouSection && (t.pick != nil && (t.pick.d.title != "" || t.pick.tool != "") ||
		t.pick == nil && (t.question.Tool != "" || !t.deciding))
	if len(read) == 0 && t.note != "" && !healthNotes[noteKind(t.note)] && !staleNote(t) && !asked && t.roll == nil {
		if _, text, ok := strings.Cut(t.note, ": "); ok {
			lines = []string{text}
		}
	}
	return tail(lines, lastSaid)
}

// reply is the last lines of t's newest reply without backticks, bold or a turn-end marker line; on an asks
// card it stops at the question: ask is the question, asked it and the lines under it (its options, or more questions); or ask is the first option
// (asked nil) when the question is above the lines read.
func reply(t tile) (lines []string, ask string, asked []string) {
	strip := strings.NewReplacer("**", "", "`", "")
	lines = replyLines(t)
	if t.asks() {
		if i := inbox.QuestionAt(lines); i >= 0 {
			lines, asked = lines[:i], lines[i:]
		} else if len(lines) > 0 && !slices.ContainsFunc(lines, func(l string) bool { return !inbox.IsOption(l) }) {
			lines, ask = nil, strip.Replace(lines[0])
		}
	}
	for _, ls := range [][]string{lines, asked} {
		for i, l := range ls {
			ls[i] = strip.Replace(l)
		}
	}
	if len(asked) > 0 {
		// An italic question shows without its * or _
		asked[0] = strings.Trim(asked[0], "*_ ")
		ask = asked[0]
	}
	return lines, ask, asked
}

// replyLines is t's newest reply lines read without a turn-end marker line.
func replyLines(t tile) []string {
	var lines []string
	for _, l := range t.tail.Lines {
		if _, _, marker := desktop.Marker([]string{l}); !marker {
			lines = append(lines, l)
		}
	}
	return lines
}

// tableRow reports a reply line that is a table's row or rule, markdown or box-drawn, or a "---" break: cut
// from its table, it says nothing.
func tableRow(l string) bool {
	t := strings.TrimSpace(l)
	return strings.HasPrefix(t, "|") || strings.HasPrefix(t, "│") || strings.Trim(t, "─│┌┐└┘├┤┬┴┼╭╮╰╯+-:| ") == ""
}

// warnings are what a card flags with ⚠: a health note, a transcript it could not read or whose rows didn't parse.
func warnings(t tile) []string {
	var ws []string
	if healthNotes[noteKind(t.note)] {
		ws = append(ws, t.note)
	}
	if t.tailErr != nil {
		// The cause before the path, which a card's width would cut it off behind
		var pe *fs.PathError
		if errors.As(t.tailErr, &pe) {
			ws = append(ws, "transcript: "+pe.Op+": "+pe.Err.Error()+" ("+pe.Path+")")
		} else {
			ws = append(ws, "transcript: "+t.tailErr.Error())
		}
	}
	if t.tail.Broken > 0 {
		ws = append(ws, fmt.Sprintf("transcript: %d rows did not parse", t.tail.Broken))
	}
	return ws
}

// screenRows is the end of t's captured screen its card shows: screenRows rows, half the pane while expanded,
// without blank rows or the leading lines shown whole; on an asks card, only the rows above its question, then
// its options when its status doesn't fit them (optionRows), but with only its options read, only when its
// status (then the note) fits room.
func (m Model) screenRows(t tile, lines []string, room int) []string {
	n := screenRows
	if m.expands[t.sess.Name] {
		n = max(n, m.height/2)
	}
	shown := t.body
	if _, ask, asked := reply(t); ask != "" && (len(asked) > 0 || ansi.StringWidth(statusText(t, needsYouSection)) <= room) {
		shown = append(slices.Clip(aboveSaid(shown, lines, ask, asked)), optionRows(t, room)...)
	}
	shown = tail(shown, n)
	for len(shown) > 0 {
		if k := saidRows(shown, lines); k > 0 {
			shown = shown[k:]
		} else if rowText(shown[0]) == "" {
			shown = shown[1:]
		} else {
			break
		}
	}
	return shown
}

// aboveSaid is rows above the wrapped ask, without blank rows and the lines shown whole or a copy of the
// question asked and its options (a prompt quoting them) just above; rows whole when ask isn't on them. An
// option ask is cut with all options and the "?" paragraph above them.
func aboveSaid(rows, lines []string, ask string, asked []string) []string {
	end := askRow(rows, ask)
	if end < 0 {
		return rows
	}
	rows = rows[:end]
	if inbox.IsOption(ask) {
		for len(rows) > 0 && (rowText(rows[len(rows)-1]) == "" || inbox.IsOption(rowText(rows[len(rows)-1]))) {
			rows = rows[:len(rows)-1]
		}
		top := len(rows)
		for top > 0 && rowText(rows[top-1]) != "" {
			top--
		}
		if top < len(rows) && strings.HasSuffix(rowText(rows[len(rows)-1]), "?") {
			rows = rows[:top]
		}
	}
	said := append(append(slices.Clip(lines), ask), asked...)
	for len(rows) > 0 {
		if rowText(rows[len(rows)-1]) == "" {
			rows = rows[:len(rows)-1]
			continue
		}
		k := 1
		for k <= len(rows) && saidRows(rows[len(rows)-k:], said) != k {
			k++
		}
		if k > len(rows) {
			break
		}
		rows = rows[:len(rows)-k]
	}
	return rows
}

// askRow is the first of the last rows saying ask as the screen wraps it; -1 for none.
func askRow(rows []string, ask string) int {
	end := len(rows) - 1
	for end >= 0 && saidRows(rows[end:], []string{ask}) == 0 {
		end--
	}
	return end
}

// optionRows is the screen rows of an asks card's options below its question, without blank rows, when its
// status, the question with them, doesn't fit room; nil otherwise, or when they aren't on screen.
func optionRows(t tile, room int) []string {
	_, ask, asked := reply(t)
	if len(asked) < 2 || ansi.StringWidth(statusText(t, needsYouSection)) <= room {
		return nil
	}
	i := askRow(t.body, ask)
	if i < 0 {
		return nil
	}
	var rows []string
	for i += saidRows(t.body[i:], []string{ask}); i < len(t.body); {
		if rowText(t.body[i]) == "" {
			i++
			continue
		}
		k := saidRows(t.body[i:], asked[1:])
		if k == 0 {
			break
		}
		rows, i = append(rows, t.body[i:i+k]...), i+k
	}
	return rows
}

// saidRows is how many of rows, from the first, make up one of lines as the screen wraps it; 0 for none.
func saidRows(rows, lines []string) int {
	text := ""
	for i, row := range rows {
		r := rowText(row)
		if r == "" {
			return 0
		}
		text = strings.TrimPrefix(text+" "+r, " ")
		more := false
		for _, l := range lines {
			l = strings.Join(strings.Fields(l), " ")
			if l == text {
				return i + 1
			}
			more = more || strings.HasPrefix(l, text+" ")
		}
		if !more {
			return 0
		}
	}
	return 0
}

// onScreen reports line l among rows as the screen wraps it, each row whole in room columns.
func onScreen(rows []string, l string, room int) bool {
	for i := range rows {
		k := saidRows(rows[i:], []string{l})
		if k > 0 && !slices.ContainsFunc(rows[i:i+k], func(r string) bool { return ansi.StringWidth(r) > room }) {
			return true
		}
	}
	return false
}

// rowText is a screen row's text, spaces squeezed, without Claude's ⏺ that marks a reply's first line.
func rowText(row string) string {
	return strings.Join(strings.Fields(strings.TrimPrefix(strings.TrimSpace(ansi.Strip(row)), "⏺")), " ")
}

// ciIcon is a CI state's glyph in its colour: ✓ passed, ✗ failed, ● running (◷ draws half height in some terminals); "" for none.
func ciIcon(state string) string {
	switch state {
	case ciPassed:
		return sidebar.Green + "✓" + reset
	case ciFailed:
		return sidebar.Red + "✗" + reset
	case ciRunning:
		return sidebar.Gold + "●" + reset
	}
	return ""
}

// ciText is what a PR row says of its checks after the PR: the icon and the checks that make it as last
// read; after a failed read the icon (if any) and why, first, so a narrow row keeps it.
func ciText(c ci) string {
	icon := ciIcon(c.state)
	switch {
	case c.err != "" && icon != "":
		return "  " + icon + " " + sidebar.Muted + "CI unknown: " + c.err + reset
	case c.err != "":
		return "  " + sidebar.Muted + "CI unknown: " + c.err + reset
	case icon != "":
		return "  " + icon + " " + sidebar.Muted + strings.Join(c.names, ", ") + reset
	}
	return ""
}
