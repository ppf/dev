package cmd

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestTodoAddAskPriorityAndDatesCLI(t *testing.T) {
	todoEnv(t)

	// 1. Add with --priority, --start, --due
	run(t, "", "todo", "add", "--on", "boss", "--priority", "high", "--start", "2099-05-10", "--due", "2099-05-15", "Prepare release")
	// 2. Add with past --due on boss (stays open and overdue, never auto-ticks)
	run(t, "", "todo", "add", "--on", "boss", "--priority", "low", "--due", "2020-01-10", "Overdue boss task")
	// 3. Ask with --priority and --due
	run(t, "", "todo", "ask", "--priority", "high", "--due", "2099-06-01", "--option", "Yes (Recommended)", "--option", "No", "Ship now?")

	out := run(t, "", "todo")
	if !strings.Contains(out, "Prepare release\tboss's own\tpriority high\tstart 2099-05-10\tdue 2099-05-15") {
		t.Errorf("dev todo missing scheduled item:\n%s", out)
	}
	if !strings.Contains(out, "Overdue boss task\tboss's own\tpriority low\t⚠ overdue (due 2020-01-10)") {
		t.Errorf("dev todo missing overdue boss item:\n%s", out)
	}
	if !strings.Contains(out, "Ship now?\tpriority high\tdue 2099-06-01") {
		t.Errorf("dev todo missing scheduled ask:\n%s", out)
	}

	// Verify --json includes priority, start_at, due, overdue
	rawJSON := run(t, "", "todo", "--json")
	var l todo.List
	if err := json.Unmarshal([]byte(rawJSON), &l); err != nil {
		t.Fatalf("unmarshal todo --json: %v", err)
	}
	byID := map[int]todo.Shown{}
	for _, it := range l.Items {
		byID[it.ID] = it
	}
	if it := byID[1]; it.Priority != todo.PriorityHigh || it.StartAt == 0 || it.Due == 0 || it.Overdue {
		t.Errorf("item 1 JSON = %+v", it)
	}
	if it := byID[2]; it.Priority != todo.PriorityLow || it.Due == 0 || !it.Overdue || it.Done {
		t.Errorf("item 2 JSON = %+v", it)
	}
	if it := byID[3]; it.Priority != todo.PriorityHigh || it.Due == 0 {
		t.Errorf("item 3 JSON = %+v", it)
	}

	// 4. --replaces preserves schedule when omitted, then clears with --priority normal, --start "", --due -
	run(t, "", "todo", "add", "--replaces", "1", "Prepare release v2")
	out = run(t, "", "todo")
	if !strings.Contains(out, "Prepare release v2\tboss's own\tpriority high\tstart 2099-05-10\tdue 2099-05-15") {
		t.Errorf("replaces did not preserve schedule:\n%s", out)
	}
	run(t, "", "todo", "add", "--replaces", "1", "--priority", "normal", "--start", "", "--due", "-")
	out = run(t, "", "todo")
	if strings.Contains(out, "start 2099-05-10") || strings.Contains(out, "due 2099-05-15") {
		t.Errorf("replaces did not clear dates:\n%s", out)
	}
	if strings.Contains(out, "Prepare release v2\tboss's own\tpriority") {
		t.Errorf("replaces did not reset priority to normal:\n%s", out)
	}

	// 5. Ask --replaces with only --priority / --due succeeds
	run(t, "", "todo", "ask", "--replaces", "3", "--priority", "low", "--due", "2099-07-01")
	out = run(t, "", "todo")
	if !strings.Contains(out, "Ship now?\tpriority low\tdue 2099-07-01") {
		t.Errorf("ask replaces did not update schedule:\n%s", out)
	}

	// 6. Validation errors
	for _, args := range [][]string{
		{"todo", "add", "--on", "boss", "--priority", "urgent", "Bad prio"},
		{"todo", "add", "--on", "boss", "--start", "2099-05-20", "--due", "2099-05-10", "Inverted"},
		{"todo", "add", "--on", "boss", "--start", "2099-05-20", "--until", "2099-05-10", "Start after until"},
		{"todo", "add", "--on", "boss", "--start", "", "Empty start"},
		{"todo", "add", "--on", "boss", "--due", "-", "Dash due"},
	} {
		if _, _, err := execute(t, "", args...); err == nil {
			t.Errorf("dev %s: want error, got nil", strings.Join(args, " "))
		}
	}
}

func TestBotTodoAddAndListsPriorityAndDates(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	withConfig(t, `bot_todo_done_agents = ["Czysciciel"]

[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo = true
`)

	withFakeTodoTmux(t, func([]string) (string, error) {
		return "", &tmux.Error{Stderr: "no server running on /tmp/tmux-test", Err: errors.New("exit status 1")}
	})

	// 1. Validation failures return exit code 2
	for _, args := range [][]string{
		{"bot", "todo", "add", "dev", "Bad prio", "--by", "Planista", "--details", "d", "--priority", "urgent"},
		{"bot", "todo", "add", "dev", "Bad start", "--by", "Planista", "--details", "d", "--start", "not-a-date"},
		{"bot", "todo", "add", "dev", "Bad due", "--by", "Planista", "--details", "d", "--due", "not-a-date"},
		{"bot", "todo", "add", "dev", "Inverted", "--by", "Planista", "--details", "d", "--start", "2099-05-20", "--due", "2099-05-10"},
	} {
		_, _, err := execute(t, "", args...)
		var be botExit
		if !errors.As(err, &be) || be.code != 2 {
			t.Errorf("dev %s: err = %v, want botExit code 2", strings.Join(args, " "), err)
		}
	}

	// 2. Valid dev bot todo add with --priority high, --start, --due
	out, _, err := execute(t, "", "bot", "todo", "add", "dev", "Planista priority task", "--by", "Planista", "--details", "Details", "--priority", "high", "--start", "2099-05-10", "--due", "2099-05-15")
	if err != nil {
		t.Fatalf("bot todo add: %v (out=%s)", err, out)
	}
	var addResp struct {
		ID        int          `json:"id"`
		Boss      string       `json:"boss"`
		Origin    *todo.Origin `json:"origin"`
		Priority  string       `json:"priority"`
		StartAt   int64        `json:"start_at"`
		Due       int64        `json:"due"`
		Committed bool         `json:"committed"`
	}
	if err := json.Unmarshal([]byte(out), &addResp); err != nil {
		t.Fatalf("unmarshal addResp: %v", err)
	}
	if !addResp.Committed || addResp.ID != 1 || addResp.Priority != todo.PriorityHigh || addResp.StartAt == 0 || addResp.Due == 0 {
		t.Fatalf("unexpected addResp: %+v", addResp)
	}

	// 3. dev bot todo lists exposes priority, start_at, due, overdue
	listOut, _, err := execute(t, "", "bot", "todo", "lists", "--by", "Czysciciel")
	if err != nil {
		t.Fatalf("bot todo lists: %v (out=%s)", err, listOut)
	}
	var listsResp struct {
		Lists []botListRow `json:"lists"`
	}
	if err := json.Unmarshal([]byte(listOut), &listsResp); err != nil {
		t.Fatalf("unmarshal listsResp: %v", err)
	}
	if len(listsResp.Lists) != 1 || len(listsResp.Lists[0].Items) != 1 {
		t.Fatalf("unexpected listsResp: %+v", listsResp)
	}
	it := listsResp.Lists[0].Items[0]
	if it.Priority != todo.PriorityHigh || it.StartAt != addResp.StartAt || it.Due != addResp.Due || it.Overdue {
		t.Errorf("botListItem = %+v", it)
	}

	// Verify stored item is parked on boss (gate preserved)
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	st, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	l, err := st.Read(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 1 || l.Items[0].On != todo.Boss || l.Items[0].Priority != todo.PriorityHigh {
		t.Errorf("stored item = %+v", l.Items)
	}
}

func TestTodoLineOverdueDueAndUntil(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	pastDue := now.Add(-3 * time.Hour).Unix()
	pastUntil := now.Add(-time.Hour).Unix()
	futureUntil := now.Add(2 * time.Hour).Unix()

	both := todoLine(todo.Shown{ID: 1, Text: "Both", Due: pastDue, Until: pastUntil, Overdue: true}, now)
	if !strings.Contains(both, "⚠ overdue (due ") || !strings.Contains(both, "⚠ overdue ("+time.Unix(pastUntil, 0).Format(todo.UntilLayout)+")") {
		t.Errorf("both past todoLine = %q", both)
	}
	if strings.Contains(both, "\tuntil ") {
		t.Errorf("both past todoLine rendered future until: %q", both)
	}

	dueOnly := todoLine(todo.Shown{ID: 2, Text: "Due only", Due: pastDue, Until: futureUntil, Overdue: true}, now)
	if !strings.Contains(dueOnly, "⚠ overdue (due ") || !strings.Contains(dueOnly, "\tuntil "+time.Unix(futureUntil, 0).Format(todo.UntilLayout)) {
		t.Errorf("due past + future until todoLine = %q", dueOnly)
	}
}
