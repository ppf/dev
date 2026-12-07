package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// A live and a closed boss whose lists hold only finished items: dev todo --all --json and dev serve's board carry
// them, items empty; the sidebar reading that JSON shows no row for them, the popup gets them for its Done column, the text list doesn't.
func TestTodoAllFinishedOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sessions := []string{"boss-live", "boss-shut", "manager"}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			var out string
			for _, n := range sessions {
				out += tmux.FormatRow(n, "1")
			}
			return out, nil
		case "display-message":
			return tmux.FormatRow("/tmp/tmux-1/default", strings.Trim(args[3], "=:"), "1", "$1", "1700000000"), nil
		case "has-session":
			return "", nil
		}
		return "", nil
	})
	t0 := time.Now().Add(-time.Minute)
	for _, n := range []string{"boss-live", "boss-shut"} {
		s, err := todo.ForPane(c, tmux.SessionTarget(n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(todo.Item{Text: n + "'s"}, t0); err != nil {
			t.Fatal(err)
		}
		if err := s.Done([]int{1}, t0); err != nil {
			t.Fatal(err)
		}
	}
	sessions = []string{"boss-live", "manager"}

	var out bytes.Buffer
	if err := printAll(&out, io.Discard, c, true); err != nil {
		t.Fatal(err)
	}
	var lists []sidebar.NeedList
	if err := json.Unmarshal(out.Bytes(), &lists); err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(out.String()), "")
	for _, want := range []string{`"boss":"boss-live","items":[]`, `"boss":"boss-shut","closed":true,"items":[]`, `"text":"boss-shut's"`, `"assignee":{"kind":"you"}`} {
		if !strings.Contains(flat, want) {
			t.Errorf("JSON lacks %s:\n%s", want, out.String())
		}
	}
	if len(lists) != 2 {
		t.Fatalf("--all --json: %d lists, want 2", len(lists))
	}
	sess := []sidebar.Session{{Name: "boss-live", Project: "live", ID: "$1"}, {Name: "manager", Project: "manager", ID: "$2"}}
	for _, root := range []string{"", "boss-live", sidebar.Manager} {
		if rows := sidebar.NeedRows(sess, lists, root); len(rows) != 0 {
			t.Errorf("sidebar rows under %q: %+v", root, rows)
		}
	}

	out.Reset()
	if err := printAll(&out, io.Discard, c, false); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "no boss has a to do list\n" {
		t.Errorf("text list:\n%s", got)
	}
	l := kanbanLists(c, nil)
	if l.Err != nil || len(l.Lists) != 2 || len(l.Lists[0].Items) != 0 || len(l.Lists[0].Finished) != 1 || len(l.Lists[1].Finished) != 1 {
		t.Errorf("popup lists = %+v, %v", l.Lists, l.Err)
	}
	board, err := boardLists(c, io.Discard, time.Now)()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(board), `"finished":[{"id":1,"text":"boss-live's"`) {
		t.Errorf("dev serve's board lacks the finished items:\n%s", board)
	}
}

// dev todo --boss <closed boss> reads its list, as text and JSON, instead of "no session".
func TestTodoClosedBossList(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CLAUDECODE", "")
	t.Setenv("TMUX_PANE", "")
	sessions := []string{"boss-shut", "manager"}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			var out string
			for _, n := range sessions {
				out += tmux.FormatRow(n, "1")
			}
			return out, nil
		case "display-message":
			return tmux.FormatRow("/tmp/tmux-1/default", strings.Trim(args[3], "=:"), "1", "$1", "1700000000"), nil
		}
		return "", nil
	})
	s, err := todo.ForPane(c, tmux.SessionTarget("boss-shut"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "Left open"}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	sessions = []string{"manager"}
	old := closedTmux
	closedTmux = func() *tmux.Client { return c }
	t.Cleanup(func() { closedTmux = old })

	if got := run(t, "", "todo", "--boss", "boss-shut"); !strings.Contains(got, "Left open") {
		t.Errorf("text: %q, want its item", got)
	}
	if got := run(t, "", "todo", "--boss", "boss-shut", "--json"); !strings.Contains(got, `"text": "Left open"`) || !strings.Contains(got, `"status": "boss closed"`) {
		t.Errorf("JSON: %q, want its item with status boss closed", got)
	}
	if err := s.Done([]int{1}, time.Now().Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Run("read finished list", func(t *testing.T) {
		for _, flags := range [][]string{nil, {"--json"}} {
			if got := run(t, "", append([]string{"todo", "--boss", "boss-shut"}, flags...)...); !strings.Contains(got, "Left open") {
				t.Errorf("closed list with only finished items (%v): %q", flags, got)
			}
		}
	})
	t.Run("add to closed list", func(t *testing.T) {
		_, stderr, err := execute(t, "", "todo", "add", "--boss", "boss-shut", "Added while closed", "--no-details")
		if err != nil || !strings.Contains(stderr, "boss-shut is closed") {
			t.Fatalf("add to closed boss: %q, %v", stderr, err)
		}
		if got := run(t, "", "todo", "--boss", "boss-shut"); !strings.Contains(got, "Added while closed") {
			t.Errorf("closed list missing added item: %q", got)
		}
	})
	if _, _, err := execute(t, "", "todo", "--boss", "boss-nobody"); err == nil {
		t.Error("a boss that never was: want the error")
	}
}
