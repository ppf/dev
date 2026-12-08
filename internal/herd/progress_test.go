package herd

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/sidebar"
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
}
