package itemview

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

func TestProgressAndFromView(t *testing.T) {
	now := time.Unix(1700001000, 0)
	it := Item{
		Boss: "boss-vitay",
		Shown: todo.Shown{
			ID:          727,
			Text:        "Evening mails",
			On:          "vitay-maile",
			Session:     &todo.Session{ID: "vitay-maile", Name: "vitay-maile"},
			Status:      sidebar.StatusWorking,
			Added:       now.Add(-34 * time.Minute).Unix(),
			Created:     now.Add(-2 * time.Hour).Unix(),
			From:        700,
			UpdatedFrom: 720,
			Now:         "Edit drafts/firewall.md",
			Progress: &progress.Progress{
				Done:  []string{"fetched 12", "grouped 5"},
				Now:   "draft: firewall window",
				Next:  []string{"file remaining", "summary"},
				Count: "12 found, 4 filed",
				Of:    &[2]int{4, 12},
				At:    now.Add(-6 * time.Minute).Unix(),
			},
			Placement: todo.Placement{
				Column:   sidebar.ColumnProgress,
				Assignee: todo.Assignee{Kind: sidebar.AssigneeWorker, Name: "vitay-maile", Running: true},
			},
		},
	}
	m := New(it, Actions{}, false)
	out := ansi.Strip(m.View(Width, 40, now))
	for _, want := range []string{
		"4/12 · 12 found, 4 filed",
		"fetched 12; grouped 5",
		"draft: firewall window",
		"file remaining; summary",
		"6m ago",
		"from    #700",
		"from #720",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("popup missing %q:\n%s", want, out)
		}
	}

	// Stale progress (> 10 min) falls back to worker tool call for now
	it.Progress.At = now.Add(-15 * time.Minute).Unix()
	m = New(it, Actions{}, false)
	staleOut := ansi.Strip(m.View(Width, 40, now))
	if !strings.Contains(staleOut, "Edit drafts/firewall.md") {
		t.Errorf("stale popup should fall back to tool call:\n%s", staleOut)
	}
}
