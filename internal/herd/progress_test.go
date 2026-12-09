package herd

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

func TestProgressOnBoardRowAndTile(t *testing.T) {
	now := time.Unix(1700001000, 0)
	m := Model{clk: control.Clock{Now: func() time.Time { return now }}}

	p := &progress.Progress{
		Now: "draft: okno",
		Of:  &[2]int{4, 12},
		At:  now.Add(-5 * time.Minute).Unix(),
	}
	r := needRow{
		NeedRow: sidebar.NeedRow{
			Kind:     sidebar.NeedOn,
			Text:     "Maile od 19:00",
			Doing:    "Edit a.md",
			Progress: p,
		},
		label: "maile-1915",
	}
	lines, _ := m.needLines(r, 12, 80, false)
	got := ansi.Strip(lines[0])
	if !strings.Contains(got, "▸ 4/12 · draft: okno") {
		t.Errorf("needLines = %q, want ▸ 4/12 · draft: okno", got)
	}

	// Working tile statusText uses fresh progress, falls back to tool call when stale
	tl := tile{
		sess: sidebar.Session{Progress: p},
		tail: desktop.Tail{ToolDescription: "Edit drafts/okno.md"},
	}
	if st := m.statusText(tl, workingSection); st != "4/12 · draft: okno" {
		t.Errorf("fresh tile statusText = %q", st)
	}
	stale := *p
	stale.At = now.Add(-15 * time.Minute).Unix()
	tl.sess.Progress = &stale
	if st := m.statusText(tl, workingSection); st != "4/12 · Edit drafts/okno.md" {
		t.Errorf("stale tile statusText = %q", st)
	}

	// Stale progress on a herd item row falls back to linked worker's Shown.Now (r.Now), even when r.Doing is empty
	staleRow := needRow{
		NeedRow: sidebar.NeedRow{
			Kind:     sidebar.NeedOn,
			Text:     "Maile od 19:00",
			Now:      "Edit drafts/okno.md",
			Progress: &stale,
		},
		label: "maile-1915",
	}
	staleLines, _ := m.needLines(staleRow, 12, 80, false)
	if got := ansi.Strip(staleLines[0]); !strings.Contains(got, "▸ 4/12 · Edit drafts/okno.md") {
		t.Errorf("stale needLines = %q, want worker Now fallback", got)
	}

	// snapshot.rollUp copies working tile's tool description into Shown.Now for needItems -> needRows
	s := snapshot{
		name: "boss-vitay",
		all: []sidebar.Session{
			{Name: "boss-vitay", ID: "$1", Boss: true},
			{Name: "vitay-maile", ID: "$2", Agent: "Claude", State: agent.Working, StartedBy: "boss-vitay", Progress: &stale},
		},
		tiles: []tile{{
			sess: sidebar.Session{Name: "vitay-maile", State: agent.Working, Progress: &stale},
			tail: desktop.Tail{ToolDescription: "Edit drafts/okno.md"},
		}},
		todo: todo.List{Items: []todo.Shown{{
			ID:      727,
			Text:    "Maile od 19:00",
			On:      "vitay-maile",
			Session: &todo.Session{ID: "$2", Name: "vitay-maile"},
		}}},
	}
	s.rollUp()
	if s.todo.Items[0].Now != "Edit drafts/okno.md" {
		t.Errorf("rollUp Shown.Now = %q, want Edit drafts/okno.md", s.todo.Items[0].Now)
	}
	if got := s.needLists()[0].Items[0].Now; got != "Edit drafts/okno.md" {
		t.Errorf("needItems Now = %q, want Edit drafts/okno.md", got)
	}
}
