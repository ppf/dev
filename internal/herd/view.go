package herd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
)

const (
	rule  = sidebar.Faint
	bold  = "\x1b[1m"
	reset = "\x1b[0m"
	// cursorCell is a blank cell in reverse video: the cursor at a draft's end
	cursorCell = "\x1b[7m \x1b[27m"

	// maxDraftRows bounds the rows a draft grows to.
	maxDraftRows = 8
)

// View renders the cards, then the bottom row.
func (m Model) View() string {
	if m.height == 0 {
		return ""
	}
	return strings.Join(m.render(), "\n")
}

// render lays out exactly m.height lines: TO DO, the board under them scrolled to the
// selected card, the message threads under it, then the bottom rows.
func (m Model) render() []string {
	w, h := m.width, m.height
	lines := make([]string, h)
	bottom := m.bottom()
	gh := h - len(bottom)
	copy(lines[gh:], bottom)
	top := m.topRows(gh)
	copy(lines, top)
	msgs := m.msgRows(gh - len(top))
	copy(lines[gh-len(msgs):], msgs)
	board, bh := lines[len(top):gh-len(msgs)], gh-len(top)-len(msgs)
	if len(m.snap.tiles) == 0 {
		// Before a reload's first good refresh the workers aren't read yet, not gone
		if bh > 0 && !m.restored {
			board[0] = sidebar.HintRow("No worker sessions yet: ask the coordinator to start some", w)
		}
		return lines
	}
	b := m.board()
	off := b.offset(index(m.snap.tiles, m.selected), bh)
	copy(board[:bh], b.lines[off:])
	return lines
}

// topRows are the rows above the board, in gh rows: TO DO.
func (m Model) topRows(gh int) []string {
	block, _, _ := m.needBlock(gh)
	if len(block) == 0 && m.snap.todoErr != nil && gh > 0 {
		// TO DO, too short to show, would say it
		return []string{sidebar.AlertRow("❌ to do: "+m.snap.todoErr.Error(), m.width)}
	}
	return block
}

// boardSpan is the row the board starts at, under TO DO, and the rows it gets above the
// message threads, when gh rows are above the bottom rows.
func (m Model) boardSpan(gh int) (top, height int) {
	top = len(m.topRows(gh))
	return top, gh - top - len(m.msgRows(gh-top))
}

// boardHeight is the rows the board gets between TO DO and the message threads.
func (m Model) boardHeight() int {
	_, bh := m.boardSpan(m.height - len(m.bottom()))
	return bh
}

// bottom is the rows under the cards: the reply box while open, else one row of hints or a message.
func (m Model) bottom() []string {
	w := m.width
	if m.box.session != "" {
		t, ok := m.bound()
		if !ok {
			t = tile{sess: sidebar.Session{Name: m.box.session}}
		}
		rows := m.boxRows(t)
		// A pane too short for the box keeps its bottom rows
		return rows[max(0, len(rows)-m.height):]
	}
	tiles := m.snap.tiles
	switch {
	case m.confirm != "":
		return []string{sidebar.AlertRow("Kill "+m.confirm+"? y/n", w)}
	case m.msg.alert:
		return []string{sidebar.AlertRow(m.msg.text, w)}
	case m.reload.Err != nil:
		// Before info: the key that clears one clears it too, unseen
		return []string{sidebar.AlertRow("❌ "+m.reload.Err.Error(), w)}
	case m.msg.text != "":
		return []string{sidebar.HintRow(m.msg.text, w)}
	case m.err != nil:
		return []string{sidebar.AlertRow(m.err.Error(), w)}
	}
	if m.needMode {
		rows := m.needRows()
		var r needRow
		if m.needIdx < len(rows) {
			r = rows[m.needIdx]
		}
		open := ""
		if r.opens() {
			open = "  space open"
		}
		switch {
		case r.fold != nil:
			return m.hintRow("j/k move  ⏎ open or fold  t fold to do  esc cards  b board")
		case r.Kind == sidebar.NeedPlain || r.Kind == sidebar.NeedOn || r.Kind == sidebar.NeedUnread || r.Closed && r.Kind != sidebar.NeedListAsk:
			keys := "j/k move"
			if r.Startable(m.managerRuns()) {
				keys += "  s start"
			}
			if r.Tickable() {
				keys += "  d tick (stays till ticked)"
			}
			return m.hintRow(keys + open + "  g/⏎ go  t fold to do  esc cards  b board")
		}
		if r.Closed {
			return m.hintRow("j/k move  1-9 answer" + open + "  t fold to do  esc cards  b board")
		}
		return m.hintRow("j/k move  1-9 answer  m reply" + open + "  g/⏎ go  t fold to do  esc cards  b board")
	}
	pages := ""
	sel := index(tiles, m.selected)
	if _, bh := m.boardSpan(m.height - 1); len(tiles) > 0 && len(m.board().lines) > bh {
		// Where the selection is on a board taller than the pane; first, so a narrow row cuts the hint
		pages = fmt.Sprintf("%d/%d  ", sel+1, len(tiles))
	}
	hint := "j/k select  g/⏎ go  m message  v screen  f fold  x kill"
	if m.todoFolded && len(m.needRows()) > 0 {
		pages += "t open to do  "
	}
	if sel < len(tiles) {
		// o only offers what openPR does: the PR, or why its lookup failed
		switch s := tiles[sel].sess; {
		case tiles[sel].via != "":
			hint = "j/k select  g/⏎ go  m message  v screen  · " + tiles[sel].via + "'s"
		case s.State == agent.Waiting || len(tiles[sel].options()) > 0:
			hint = "1-9 answer  " + hint
		case s.PR.Number != 0 || s.PR.Err != "":
			hint = "j/k select  g/⏎ go  m message  v screen  f fold  o PR  x kill"
		}
	}
	if len(m.needRows()) > 0 && !m.tooShort() {
		hint += "  n to do"
		// What n leads to, only whole
		then := ": b board"
		if slices.ContainsFunc(m.needRows(), needRow.opens) {
			then = ": space open  b board"
		}
		if ansi.StringWidth(pages+hint+then) <= w-1 {
			hint += then
		}
	}
	return m.hintRow(pages + hint)
}

// hintRow is the bottom row of keys with a reload's flash or what holds a ready reload: before them, so a narrow pane
// shows it, but a held reload after TO DO's keys, which the user is using.
func (m Model) hintRow(keys string) []string {
	if m.reload.Flash != "" {
		keys = "↻ dev " + m.reload.Flash + "  " + keys
	}
	switch h := m.held(); {
	case h == "":
	case m.needMode:
		keys += "  " + h
	default:
		keys = h + "  " + keys
	}
	return []string{sidebar.HintRow(keys, m.width)}
}

// boxRows is the reply box bound to t, boxed like t's card in t's colour: a top border naming what it does and
// to whom (agent, state, branch), the draft (or, while its card's dialog is answered, the free-text answer
// being typed), then a bottom border with its keys (or a message) at the right; an alert goes under it.
func (m Model) boxRows(t tile) []string {
	accent := sidebar.StateColour(t.sess.Agent, t.sess.State)
	iw := max(1, m.width-3)
	verb := "Message"
	var body []string
	var hint string
	if p := m.activePick(); p != nil {
		verb = "Answer"
		body, hint = m.pickRows(p, iw-2)
	} else {
		body, hint = m.draftRows(iw-2), m.draftHint()
	}
	if m.msg.text != "" && !m.msg.alert {
		hint = m.msg.text
	}
	title := ""
	if iw > 4 {
		title = " " + ansi.Truncate(bold+verb+reset+sidebar.Header(t.sess, t.onWorkers(), iw, false), iw-4, "…") + reset + " "
	}
	rows := []string{" " + accent + "╭─" + reset + title + accent + strings.Repeat("─", max(0, iw-1-ansi.StringWidth(title))) + "╮" + reset}
	for _, l := range body {
		rows = append(rows, boxLine(" ", accent, " "+l, iw))
	}
	bottom := strings.Repeat("─", iw)
	if hint = ansi.Truncate(hint, iw-4, "…"); hint != "" {
		bottom = strings.Repeat("─", iw-3-ansi.StringWidth(hint)) + reset + " " + rule + hint + reset + " " + accent + "─"
	}
	rows = append(rows, " "+accent+"╰"+bottom+"╯"+reset)
	if m.msg.alert {
		rows = append(rows, sidebar.AlertRow(m.msg.text, m.width))
	}
	return rows
}

// draftHint is the reply box's keys while it isn't answering a dialog.
func (m Model) draftHint() string {
	hint := "⏎ send · esc cancel · ⇧⏎ newline"
	if len(m.history) > 0 {
		hint += " · ↑ recent"
	}
	return hint
}

// draftRows is the draft wrapped to width with its cursor, at most maxDraftRows rows (a third of a short
// pane) scrolled to keep the cursor; an empty draft shows a placeholder.
func (m Model) draftRows(width int) []string {
	if len(m.box.ed.text) == 0 {
		return []string{cursorCell + rule + ansi.Truncate("type a message", max(0, width-1), "…") + reset}
	}
	rows, cur := m.box.ed.rows(width)
	if n := min(maxDraftRows, max(1, m.height/3)); len(rows) > n {
		start := min(max(0, cur-n+1), len(rows)-n)
		rows = rows[start : start+n]
	}
	return rows
}

// pickRows is the reply box's body while it answers p, whose options its card shows: the free-text option's
// typed answer while it is typed, else nothing; hint is its keys.
func (m Model) pickRows(p *pick, width int) (body []string, hint string) {
	b := m.box
	if b.other {
		row := p.d.opts[p.other].label + ": "
		if len(b.ed.text) == 0 {
			row += cursorCell + rule + "type the answer" + reset
		} else {
			rows, cur := b.ed.rows(max(1, width-ansi.StringWidth(row)))
			row += rows[cur]
		}
		body = []string{ansi.Truncate(row, width, "…")}
	}
	switch {
	case m.waiting(p):
		hint = "⏳ answering " + b.session + "…"
	case b.other:
		hint = "⏎ send · esc back"
	case p.whole():
		hint = "1-9 ↑↓ pick · ←→ tab · ⏎ answer all · esc close"
	case p.d.multi:
		hint = "←→ move · space toggle · ⏎ next · 1-9 · esc close"
	default:
		hint = "←→ move · ⏎ pick · 1-9 · esc close"
	}
	return body, hint
}
