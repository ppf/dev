package itemview

import (
	"cmp"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

// span is the rows of a hand-on card's body on screen: [from, to) of all.
type span struct{ from, to, all int }

// handOn is the brief the view's question hands on, nil for any other question.
func (m Model) handOn() *todo.HandOnSpec {
	switch {
	case m.ask():
		return m.it.HandOn
	case m.answers():
		return m.it.WaitsOn.HandOn
	}
	return nil
}

// body is what a hand-on card scrolls: the item's context and details, then the whole brief, so its end is the body's.
func (m Model) body(h *todo.HandOnSpec, in int) []string {
	var out []string
	for _, c := range m.it.Context {
		for _, l := range strings.Split(ansi.Wrap(c, in, ""), "\n") {
			out = append(out, sidebar.Muted+l+reset)
		}
	}
	for _, l := range detailLines(m.it.Details, in, false) {
		out = append(out, l.text)
	}
	title := ansi.Truncate("brief to "+h.TargetBoss, max(1, in-4), "…")
	out = append(out, "", sidebar.Faint+"─ "+reset+bold+title+reset+" "+sidebar.Faint+strings.Repeat("─", max(0, in-3-ansi.StringWidth(title)))+reset)
	return append(out, strings.Split(ansi.Hardwrap(h.Shown(), in, true), "\n")...)
}

// position is the row under a body cut to s.
func (s span) position(in int) string {
	return ansi.Truncate(sidebar.Muted+fmt.Sprintf("lines %d-%d of %d · space/pgdn more · pgup back", min(s.from+1, s.to), s.to, s.all)+reset, in, "…")
}

// Resize tells the view the box it is drawn in, which says how much of a brief the user has seen.
func (m Model) Resize(w, h int) Model {
	if min(w, Width) != min(m.w, Width) {
		// Wrapped anew: the rows seen are others now
		m.scroll, m.read = 0, 0
		m.layout = briefLayouts.Add(1)
	}
	m.w, m.h = w, h
	return m
}

// readFrame credits a frame written to the terminal, when no earlier row was skipped.
func (m Model) readFrame(f briefFrame) Model {
	s := f.span
	if f.layout == m.layout && s.from <= m.read {
		m.read = max(m.read, s.to)
		m.allRead = m.allRead || s.all > 0 && m.read >= s.all
	}
	return m
}

// page scrolls the body a screen on (dir 1) or back (-1), a row kept in view.
func (m Model) page(dir int) Model {
	_, _, s := m.render(m.w, m.h, timeNow())
	n := s.to - s.from
	m.scroll = max(0, min(s.from+dir*max(1, n-1), s.all-n))
	if dir > 0 {
		// A message gone since gave the body rows: none is skipped
		m.scroll = min(m.scroll, m.read)
	}
	return m
}

// answer answers ask id with answer; one that hands a brief on only once all of it was on screen, sent with the revision
// and hash of what was shown.
func (m Model) answer(id int, question, answer string) (Model, tea.Cmd) {
	boss, h := m.it.Boss, m.handOn()
	if h == nil {
		return m.run("answering", func() (string, error) { return m.acts.Answer(boss, id, question, answer) })
	}
	_, _, options, _ := m.question()
	picked, err := todo.Pick(options, answer)
	if err != nil {
		m.msg = err.Error()
		return m, nil
	}
	if inbox.IsPicked(picked, inbox.HandItOn) && !m.allRead {
		m.msg = "Read the whole brief first: space shows more"
		if _, _, s := m.render(m.w, m.h, timeNow()); s.from == s.to {
			m.msg = "No room to show the brief: make the terminal taller"
		}
		return m, nil
	}
	m.busy = "answering"
	return m, func() tea.Msg {
		out, err := m.acts.HandOn(boss, id, question, answer, todo.HandOnExpect{
			Revision: cmp.Or(h.Revision, 1), BriefSHA256: inbox.ExactSum(h.Brief), Options: options,
		})
		result := doneMsg{out: out, err: err}
		if err != nil && m.acts.Reload != nil {
			if it, err := m.acts.Reload(boss, m.it.ID); err == nil {
				result.fresh = &it
			}
		}
		return result
	}
}
