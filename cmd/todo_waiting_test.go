package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/todo"
)

// --waiting prints one line per open item of the user's on every list, a closed boss's too, as --all --json holds
// them; nothing waits only when no list has one and every list was read.
func TestTodoWaiting(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	t.Setenv(agent.OpenBotMarkerEnv, "")
	const waiting = "todo --all --waiting"
	if got := run(t, "", strings.Fields(waiting)...); got != nothingWaits+"\n" {
		t.Errorf("no lists: %q", got)
	}
	a, err := todo.BotStore("a", socket)
	if err != nil {
		t.Fatal(err)
	}
	b, err := todo.BotStore("b", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, a, todo.Item{Text: "Boss work", On: todo.Boss})
	addItem(t, a, todo.Item{Text: "A test", Quiet: true})
	if got := run(t, "", strings.Fields(waiting)...); got != nothingWaits+"\n" {
		t.Errorf("only the boss's own and a test item: %q", got)
	}
	addItem(t, a, todo.Item{Text: "Ship\nit?", Options: []string{"Yes", "No"}, Context: []string{"one", "two"}})
	ticked := addItem(t, a, todo.Item{Text: "Ticked"})
	if err := a.Done([]int{ticked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	addItem(t, b, todo.Item{Text: "Check the phone"})
	addItem(t, b, todo.Item{Text: "Ask Marek", On: "Marek"})
	got := run(t, "", strings.Fields(waiting)...)
	want := "Czeka na Ciebie: 2\n- boss-a #3: Ship it? (decyzja, boss zamknięty)\n- boss-b #1: Check the phone (boss zamknięty)\n"
	if got != want {
		t.Errorf("waiting = %q, want %q", got, want)
	}
	var lists []bossList
	if err := json.Unmarshal([]byte(run(t, "", "todo", "--all", "--json")), &lists); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range lists {
		for _, it := range l.Items {
			if it.Done || it.Quiet || it.On != "" {
				continue
			}
			n++
			if !strings.Contains(got, fmt.Sprintf("- %s #%d: ", l.Boss, it.ID)) {
				t.Errorf("%s #%d is on the list, not in the print", l.Boss, it.ID)
			}
		}
	}
	if lines := strings.Count(got, "\n- "); lines != n {
		t.Errorf("%d lines for %d items on the lists", lines, n)
	}
	for _, args := range []string{"todo --waiting", waiting + " --json"} {
		if _, _, err := execute(t, "", strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), "--waiting goes with --all") {
			t.Errorf("%s = %v, want a refusal", args, err)
		}
	}
}

// An unread list, unread workers and asks hidden from the manager never read as nothing waits.
func TestTodoWaitingIncomplete(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	t.Setenv(agent.OpenBotMarkerEnv, "")
	t.Setenv("TMUX_PANE", "%4")
	t.Setenv(agent.MarkerEnv, agent.Codex)
	withConfig(t, "[[project]]\nname = 'x'\npath = '/tmp/x'\nbot = true\n")
	x, err := todo.BotStore("x", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, x, todo.Item{Text: "Hidden ask?", Options: []string{"Yes", "No"}})
	if got, want := run(t, "", "todo", "--all", "--waiting"), "Czeka na Ciebie: 1\n- boss-x: pytania w OpenBot: 1\n"; got != want {
		t.Errorf("a bot project's ask = %q, want %q", got, want)
	}
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "*boss-x.json"))
	if len(files) != 1 {
		t.Fatalf("list files %q", files)
	}
	if err := os.WriteFile(files[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run(t, "", "todo", "--all", "--waiting"); strings.Contains(got, nothingWaits) || !strings.HasPrefix(got, "⚠ boss-x: nie odczytano listy (") {
		t.Errorf("an unread list = %q", got)
	}
	if !workersUnread(bossList{List: todo.List{Items: []todo.Shown{{ID: 1, On: "w"}}}}) {
		t.Error("an item with no status isn't reported")
	}
}

func TestWaitingLine(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tt := range []struct {
		it   todo.Shown
		want string
	}{
		{todo.Shown{ID: 1, Text: "Fix", Status: todo.StatusBlocked, StatusOn: "app-fix"}, "- boss-a #1: Fix (worker app-fix czeka na Ciebie)"},
		{todo.Shown{ID: 2, Text: "Pay", Overdue: true}, "- boss-a #2: Pay (po terminie)"},
		{todo.Shown{ID: 3, Text: "Test", Doing: &todo.Doing{}}, "- boss-a #3: Test (robisz to)"},
	} {
		if got := waitingLine(bossList{Boss: "boss-a"}, tt.it, now); got != tt.want {
			t.Errorf("%q, want %q", got, tt.want)
		}
	}
}
