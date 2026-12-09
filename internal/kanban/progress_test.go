package kanban

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

func TestMarksProgressAndTopic(t *testing.T) {
	now := time.Unix(1700001000, 0)
	c := card{
		boss: "boss-vitay",
		it: todo.Shown{
			ID:     727,
			Text:   "Evening mails",
			Status: sidebar.StatusWorking,
			Now:    "Edit a.md",
			Progress: &progress.Progress{
				Now: "draft: okno zmian",
				Of:  &[2]int{4, 12},
				At:  now.Add(-6 * time.Minute).Unix(),
			},
			Placement: todo.Placement{
				Column:   sidebar.ColumnProgress,
				Assignee: todo.Assignee{Kind: sidebar.AssigneeWorker, Name: "vitay-maile", Running: true},
			},
		},
	}
	m := marksOf(c, now)
	if m.line != "4/12 · draft: okno zmian" {
		t.Errorf("line = %q, want 4/12 · draft: okno zmian", m.line)
	}
	if !slices.ContainsFunc(m.chips, func(ch chip) bool { return ch.text == "said 6m ago" }) {
		t.Errorf("chips = %+v, want said 6m ago", m.chips)
	}

	// Stale falls back to tool call
	c.it.Progress.At = now.Add(-15 * time.Minute).Unix()
	if got := marksOf(c, now).line; got != "4/12 · Edit a.md" {
		t.Errorf("stale line = %q, want 4/12 · Edit a.md", got)
	}

	// Topic cards: from #n and updated from #n
	fromCard := card{boss: "boss-vitay", it: todo.Shown{ID: 731, Text: "Firewall", From: 727}}
	if m := marksOf(fromCard, now); !slices.ContainsFunc(m.chips, func(ch chip) bool { return ch.text == "from #727" }) {
		t.Errorf("fromCard chips = %+v, want from #727", m.chips)
	}
	updCard := card{boss: "boss-vitay", it: todo.Shown{ID: 723, Text: "Invoice", Added: now.Unix(), Created: now.Add(-time.Hour).Unix(), UpdatedFrom: 727}}
	if m := marksOf(updCard, now); !slices.ContainsFunc(m.chips, func(ch chip) bool {
		return strings.HasPrefix(ch.text, "updated ") && strings.HasSuffix(ch.text, " · from #727")
	}) {
		t.Errorf("updCard chips = %+v, want updated ... · from #727", m.chips)
	}
}
