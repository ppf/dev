package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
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
	for _, args := range []string{"todo --waiting", waiting + " --json", waiting + " --disk"} {
		if _, _, err := execute(t, "", strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), "--waiting goes with --all") {
			t.Errorf("%s = %v, want a refusal", args, err)
		}
	}
}

// An unread list and asks hidden from the manager never read as nothing waits.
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
}

// Workers that couldn't be read never read as nothing waits.
func TestTodoWaitingWorkersUnread(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_PANE", "")
	const socket = "/tmp/tmux-1/default"
	withFakeTodoTmux(t, func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-live", "1"), nil
		case "display-message":
			return tmux.FormatRow(socket, "boss-live", "1", "$1", "1700000000"), nil
		}
		return "", errors.New("boom")
	})
	s, err := todo.BotStore("live", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, s, todo.Item{Text: "On a worker", On: "w"})
	if got, want := run(t, "", "todo", "--all", "--waiting"), "⚠ boss-live: nie odczytano stanu workerów, któryś może czekać na Ciebie\n⚠ nie odczytano pytań z terminala, któreś może czekać na Ciebie\n"; got != want {
		t.Errorf("unread workers = %q, want %q", got, want)
	}
}

// A start counts only once nobody took it up; a worker in a dialog does, one at work doesn't.
func TestWaitingItems(t *testing.T) {
	started := &todo.Started{To: "boss-a"}
	on := func(name string) *todo.Session { return &todo.Session{ID: name, Name: name} }
	l := todo.List{Items: []todo.Shown{
		{ID: 1, Text: "Mine"},
		{ID: 2, Text: "Starting", Started: started},
		{ID: 3, Text: "Late", Started: started, StartLate: true},
		{ID: 4, Text: "Asks", On: "w1", Session: on("w1")},
		{ID: 5, Text: "Works", On: "w2", Session: on("w2")},
	}}
	l.SetStatus(todo.Owner{Name: "boss-a", Workers: []sidebar.Session{
		{Name: "w1", Agent: agent.Claude, State: agent.Waiting, Deciding: true},
		{Name: "w2", Agent: agent.Claude, State: agent.Working},
	}})
	var ids []int
	for _, it := range waitingItems(bossList{Boss: "boss-a", List: l}, time.Now()) {
		ids = append(ids, it.ID)
	}
	if !slices.Equal(ids, []int{1, 3, 4}) {
		t.Errorf("waiting %v, want 1, 3 and 4", ids)
	}
}

func TestWaitingLine(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tt := range []struct {
		it   todo.Shown
		want string
	}{
		{todo.Shown{ID: 1, Text: "Fix", Status: todo.StatusBlocked, StatusOn: "app-fix"}, "- boss-a #1: Fix (worker app-fix czeka na Ciebie)"},
		{todo.Shown{ID: 4, Text: "Go", StartLate: true}, "- boss-a #4: Go (start nieodebrany)"},
		{todo.Shown{ID: 2, Text: "Pay", Overdue: true}, "- boss-a #2: Pay (po terminie)"},
		{todo.Shown{ID: 3, Text: "Test", Doing: &todo.Doing{}}, "- boss-a #3: Test (robisz to)"},
	} {
		if got := waitingLine(bossList{Boss: "boss-a"}, tt.it, now); got != tt.want {
			t.Errorf("%q, want %q", got, tt.want)
		}
	}
}

// The page counts the same board and prompts (testdata/manager.js): one prompt on two items is the two items, the
// manager's question is its ask, a prompt nothing stands for is one more.
func TestWaitingCountAsPage(t *testing.T) {
	raw, err := os.ReadFile("../internal/serve/web/testdata/waiting.json")
	if err != nil {
		t.Fatal(err)
	}
	var board struct {
		Count   int
		Dialogs []serve.LiveDialog
		Lists   []bossList
	}
	if err := json.Unmarshal(raw, &board); err != nil {
		t.Fatal(err)
	}
	loose := loosePrompts(board.Lists, board.Dialogs, time.Now())
	var sessions []string
	for _, d := range loose {
		sessions = append(sessions, d.Session)
	}
	if want := []string{"boss-docs", "manager", "shop-cart"}; !slices.Equal(sessions, want) {
		t.Errorf("loose prompts of %q, want %q", sessions, want)
	}
	n := len(loose)
	for _, bl := range board.Lists {
		n += len(waitingItems(bl, time.Now()))
	}
	if n != board.Count {
		t.Errorf("%d wait, want %d", n, board.Count)
	}
}

// A pane whose prompt couldn't be read is said, not passed over.
func TestDialogsListUnread(t *testing.T) {
	p := newPromptPane(t, "claude-permission-bash", agent.QuestionDetail{Tool: "Bash", Nonce: "n1", Command: "x"})
	p.fails = map[string]error{"display-message": errors.New("boom")}
	if dlgs, err := p.d.list(); err == nil || len(dlgs) > 0 {
		t.Errorf("list = %+v, %v; want the failed read", dlgs, err)
	}
	p.fails = map[string]error{"display-message": errors.New("can't find pane: %9")}
	if dlgs, err := p.d.list(); err != nil || len(dlgs) > 0 {
		t.Errorf("a pane closed meanwhile: %+v, %v; want nothing", dlgs, err)
	}
	p.fails, p.other = nil, p.screen
	c := p.d.c
	p.d.c = tmux.NewFake(func(args []string) (string, error) {
		if slices.Contains(args, "%8") {
			return "", errors.New("boom")
		}
		return c.Run(args...)
	})
	if dlgs, err := p.d.list(); err == nil || len(dlgs) != 1 {
		t.Errorf("one of two read: %+v, %v; want it and the failed read", dlgs, err)
	}
}

// A worker's terminal prompt no item stands for is counted, with a line of its own.
func TestTodoWaitingPrompt(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	t.Setenv("TMUX_PANE", "")
	withFakeTodoTmux(t, func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return "", nil
		case "has-session":
			return "", errors.New("can't find session")
		}
		return p.d.c.Run(args...)
	})
	if got, want := run(t, "", "todo", "--all", "--waiting"), "Czeka na Ciebie: 1\n- w: pytanie z terminala: Do you want to proceed?\n"; got != want {
		t.Errorf("a prompt = %q, want %q", got, want)
	}
}
