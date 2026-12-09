package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strconv"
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
		// A linked worker stays linked by its name; another name is said to be unlinked; a person and the boss itself are taken
		w := todo.Session{ID: "$9", Name: "fix-ci"}
		id, err := s.Add(todo.Item{Text: "Fix CI", On: w.Name, Session: &w}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			args       []string
			on, stderr string
			linked     bool
		}{
			{[]string{"--replaces", strconv.Itoa(id), "--on", "Fix-CI", "Fix the CI"}, "fix-ci", "", true},
			{[]string{"--replaces", strconv.Itoa(id), "--on", "$9", "Fix all of CI"}, "fix-ci", "", true},
			{[]string{"--on", "fix-ci", "Other"}, "fix-ci", "on fix-ci: kept as a person's name", false},
			{[]string{"--waiting-for", "Ana", "Review"}, "Ana", "", false},
			{[]string{"--on", "boss-shut", "Own"}, todo.Boss, "", false},
		} {
			_, stderr, err := execute(t, "", append([]string{"todo", "add", "--boss", "boss-shut", "--details", "x"}, tt.args...)...)
			if err != nil || !strings.Contains(stderr, tt.stderr) || strings.Contains(stderr, "kept as a person") != (tt.stderr != "") {
				t.Fatalf("%v: %q, %v", tt.args, stderr, err)
			}
			l, err := s.Read(time.Now())
			if err != nil {
				t.Fatal(err)
			}
			text := tt.args[len(tt.args)-1]
			i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.Text == text })
			if i < 0 || l.Items[i].On != tt.on || (l.Items[i].Session != nil) != tt.linked {
				t.Errorf("%v: %+v, want on %s, linked %v", tt.args, l.Items, tt.on, tt.linked)
			}
		}
	})
	if _, _, err := execute(t, "", "todo", "--boss", "boss-nobody"); err == nil {
		t.Error("a boss that never was: want the error")
	}
}

// dev serve's board says which ticked items the user's Reopen takes: a bot's close though a worker's, still on the list
// and among the finished; the user's own; never a worker's the user ticked nothing of, nor one ticked over a day ago.
func TestBoardReopenable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-live", "1") + tmux.FormatRow("manager", "1"), nil
		case "display-message":
			return tmux.FormatRow("/tmp/tmux-1/default", strings.Trim(args[3], "=:"), "1", "$1", "1700000000"), nil
		}
		return "", nil
	})
	s, err := todo.ForPane(c, tmux.SessionTarget("boss-live"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	add := func(it todo.Item, at time.Time) int {
		t.Helper()
		got, err := s.Add(it, at)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	worker := todo.Item{On: "dev-x", Session: &todo.Session{ID: "dev-x", Name: "dev-x"}}
	bot := func(text string, at time.Time) {
		t.Helper()
		w := worker
		w.Text = text
		id := add(w, at)
		l, err := s.Read(at)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id })
		if err := s.DoneBot(l.Items[i], todo.BotClose{Text: text, By: todo.Origin{Kind: "bot", Name: "Czyściciel"}, Reason: "stale now"}, at); err != nil {
			t.Fatal(err)
		}
	}
	tick := func(it todo.Item, at time.Time) {
		t.Helper()
		if err := s.Done([]int{add(it, at)}, at); err != nil {
			t.Fatal(err)
		}
	}
	bot("Bot old", now.Add(-25*time.Hour))
	bot("Bot new", now.Add(-time.Hour))
	bot("Bot just now", now)
	tick(todo.Item{Text: "Own"}, now.Add(-time.Hour))
	w := worker
	w.Text = "Worker's"
	tick(w, now.Add(-time.Hour))
	board, err := boardLists(c, io.Discard, func() time.Time { return now })()
	if err != nil {
		t.Fatal(err)
	}
	var lists []struct {
		Items    []map[string]any `json:"items"`
		Finished []map[string]any `json:"finished"`
	}
	if err := json.Unmarshal(board, &lists); err != nil || len(lists) == 0 {
		t.Fatalf("%v: %s", err, board)
	}
	got := map[string]bool{}
	for _, l := range lists {
		for _, it := range append(l.Items, l.Finished...) {
			if it["done"] == true || it["done_at"] != nil {
				got[it["text"].(string)] = it["reopenable"] == true
			}
		}
	}
	want := map[string]bool{"Bot new": true, "Bot just now": true, "Own": true, "Worker's": false}
	for text, w := range want {
		if g, ok := got[text]; !ok || g != w {
			t.Errorf("%s: reopenable %v (seen %v), want %v; board %s", text, g, ok, w, board)
		}
	}
	if got["Bot old"] {
		t.Errorf("a bot's close over a day ago reopenable: %s", board)
	}
}
