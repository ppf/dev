package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const botTodoConfig = `[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo = true

[[project]]
name = "scoped"
path = "/tmp/scoped"
bot_todo = true
bot_todo_agents = ["Planista"]

[[project]]
name = "closed"
path = "/tmp/closed"

[[project]]
name = "empty_agents"
path = "/tmp/empty_agents"
bot_todo = true
bot_todo_agents = []

[[project]]
name = "bot_off_todo_on"
path = "/tmp/bot_off_todo_on"
bot = false
bot_todo = true
`

func TestBotTodoAddGuardsAndValidation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	withConfig(t, botTodoConfig)

	for _, tc := range []struct {
		name  string
		mark  string
		stdin string
		code  int
		want  string
		args  []string
	}{
		{
			name: "missing bot marker",
			mark: "",
			code: 3,
			want: "requires a bot caller",
			args: []string{"bot", "todo", "add", "dev", "Add feature", "--by", "Planista", "--details", "Details"},
		},
		{
			name: "bot todo without subcommand",
			mark: "1",
			code: 2,
			want: "use dev bot todo add",
			args: []string{"bot", "todo"},
		},
		{
			name: "missing args",
			mark: "1",
			code: 2,
			want: "accepts 2 arg",
			args: []string{"bot", "todo", "add", "dev"},
		},
		{
			name: "empty title",
			mark: "1",
			code: 2,
			want: "empty title",
			args: []string{"bot", "todo", "add", "dev", "   ", "--by", "Planista", "--details", "Details"},
		},
		{
			name: "missing --by",
			mark: "1",
			code: 2,
			want: "--by is required",
			args: []string{"bot", "todo", "add", "dev", "Title", "--details", "Details"},
		},
		{
			name: "blank --by",
			mark: "1",
			code: 2,
			want: "--by is required",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "   ", "--details", "Details"},
		},
		{
			name: "--by too long",
			mark: "1",
			code: 2,
			want: "at most 40",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", strings.Repeat("a", 41), "--details", "Details"},
		},
		{
			name: "--by control characters",
			mark: "1",
			code: 2,
			want: "control characters",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista\n", "--details", "Details"},
		},
		{
			name: "missing --details",
			mark: "1",
			code: 2,
			want: "--details is required",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista"},
		},
		{
			name: "empty --details",
			mark: "1",
			code: 2,
			want: "--details is empty",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "  \n  "},
		},
		{
			name:  "empty --details stdin",
			mark:  "1",
			stdin: "   \n",
			code:  2,
			want:  "--details -: stdin is empty",
			args:  []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "-"},
		},
		{
			name: "empty --context line",
			mark: "1",
			code: 2,
			want: "--context line 1 is empty",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "Details", "--context", "  "},
		},
		{
			name: "invalid --link prefix",
			mark: "1",
			code: 2,
			want: "cannot start with '-'",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "Details", "--link", "-bad"},
		},
		{
			name: "forbidden --replaces flag",
			mark: "1",
			code: 2,
			want: "unknown flag: --replaces",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "Details", "--replaces", "1"},
		},
		{
			name: "forbidden --on flag",
			mark: "1",
			code: 2,
			want: "unknown flag: --on",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "Details", "--on", "me"},
		},
		{
			name: "forbidden --until flag",
			mark: "1",
			code: 2,
			want: "unknown flag: --until",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "Details", "--until", "15:00"},
		},
		{
			name: "forbidden --done-on flag",
			mark: "1",
			code: 2,
			want: "unknown flag: --done-on",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "Details", "--done-on", "merged"},
		},
		{
			name: "forbidden --quiet flag",
			mark: "1",
			code: 2,
			want: "unknown flag: --quiet",
			args: []string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "Details", "--quiet"},
		},
		{
			name: "manager rejected",
			mark: "1",
			code: 3,
			want: "manager list is not open",
			args: []string{"bot", "todo", "add", "manager", "Title", "--by", "Planista", "--details", "Details"},
		},
		{
			name: "unknown project rejected",
			mark: "1",
			code: 3,
			want: "unknown OpenBot project",
			args: []string{"bot", "todo", "add", "nonexistent", "Title", "--by", "Planista", "--details", "Details"},
		},
		{
			name: "project without bot_todo rejected",
			mark: "1",
			code: 3,
			want: "bot_todo is off",
			args: []string{"bot", "todo", "add", "closed", "Title", "--by", "Planista", "--details", "Details"},
		},
		{
			name: "agent not in bot_todo_agents allowlist",
			mark: "1",
			code: 3,
			want: `agent "OtherBot" is not allowed`,
			args: []string{"bot", "todo", "add", "scoped", "Title", "--by", "OtherBot", "--details", "Details"},
		},
		{
			name: "explicit empty bot_todo_agents denies all",
			mark: "1",
			code: 3,
			want: `agent "Planista" is not allowed`,
			args: []string{"bot", "todo", "add", "empty_agents", "Title", "--by", "Planista", "--details", "Details"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(agent.OpenBotMarkerEnv, tc.mark)
			out, _, err := execute(t, tc.stdin, tc.args...)
			if err == nil || exitCode(err) != tc.code {
				t.Fatalf("exit = %d (%v), want %d; stdout=%q", exitCode(err), err, tc.code, out)
			}
			if !json.Valid([]byte(out)) || strings.Count(out, "\n") != 1 {
				t.Fatalf("stdout is not a single JSON line: %q", out)
			}
			var errResp struct {
				Error     string `json:"error"`
				Committed *bool  `json:"committed"`
			}
			if err := json.Unmarshal([]byte(out), &errResp); err != nil {
				t.Fatalf("unmarshal %q: %v", out, err)
			}
			if errResp.Committed == nil || *errResp.Committed || !strings.Contains(errResp.Error, tc.want) {
				t.Errorf("stdout %q: want committed:false and error containing %q", out, tc.want)
			}
		})
	}
}

func TestOpenBotBlocksMutatingTodoCommands(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	withConfig(t, botTodoConfig)

	for _, argv := range [][]string{
		{"todo", "add", "--boss", "boss-dev", "Sneaky task", "--details", "Body"},
		{"todo", "done", "--boss", "boss-dev", "1"},
		{"todo", "ask", "--boss", "boss-dev", "Proceed?", "--option", "Yes", "--option", "No"},
		{"todo", "reopen", "boss-dev", "1", "--question", "Q"},
		{"todo", "set", "--boss", "boss-dev", "One"},
		{"todo", "clear", "--boss", "boss-dev"},
		{"todo", "start", "boss-dev", "1", "--question", "Q"},
		{"rules"},
	} {
		out, _, err := execute(t, "", argv...)
		if err == nil || exitCode(err) != 3 || out != "" {
			t.Errorf("%v: stdout=%q err=%v (exit %d), want exit 3 and empty stdout", argv, out, err, exitCode(err))
		}
	}
}

func withFakeTodoTmux(t *testing.T, run func([]string) (string, error)) *tmux.Client {
	t.Helper()
	c := tmux.NewFake(run)
	oldTodo, oldClosed := todoTmux, closedTmux
	todoTmux = func() *tmux.Client { return c }
	closedTmux = func() *tmux.Client { return c }
	t.Cleanup(func() {
		todoTmux = oldTodo
		closedTmux = oldClosed
	})
	return c
}

func TestBotTodoAddSuccessDedupAndCLIVisibility(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	withConfig(t, botTodoConfig)
	withFakeTodoTmux(t, func([]string) (string, error) {
		return "", &tmux.Error{Stderr: "no server running on /tmp/tmux-test", Err: errors.New("exit status 1")}
	})

	// 1. Add item to allowlisted project ("scoped", without bot = true).
	out, stderr, err := execute(t, "",
		"bot", "todo", "add", "scoped", "Investigate flaky CI",
		"--by", "Planista",
		"--details", "Status: New\n\nCheck the last 3 runs.",
		"--link", "https://github.com/ppf/dev/issues/781",
		"--context", "workflow: test",
		"--context", "branch: main",
	)
	if err != nil || stderr != "" {
		t.Fatalf("bot todo add: err=%v stderr=%q stdout=%q", err, stderr, out)
	}
	var resp struct {
		ID        int          `json:"id"`
		UID       string       `json:"uid"`
		Hash      string       `json:"hash"`
		Boss      string       `json:"boss"`
		Origin    *todo.Origin `json:"origin"`
		Committed bool         `json:"committed"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("unmarshal response %q: %v", out, err)
	}
	if resp.ID != 1 || resp.Boss != "boss-scoped" || !resp.Committed {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Origin == nil || resp.Origin.Kind != "bot" || resp.Origin.Name != "Planista" {
		t.Fatalf("unexpected origin: %+v", resp.Origin)
	}

	// 2. Verify stored item is parked on boss in To Do and recorded in tally.jsonl.
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	s, err := todo.BotStore("scoped", socket)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	l, err := s.Read(now)
	if err != nil {
		t.Fatal(err)
	}
	l.SetStatus(todo.Owner{Name: s.Boss()})
	if len(l.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(l.Items))
	}
	it := l.Items[0]
	if resp.UID == "" || resp.UID != it.UID || resp.Hash != todo.TextHash(it.Text) {
		t.Errorf("card identity: response %+v, stored %+v", resp, it)
	}
	if it.On != todo.Boss || it.Column != sidebar.ColumnTodo || !it.Parked {
		t.Errorf("stored placement: On=%q Column=%q Parked=%t", it.On, it.Column, it.Parked)
	}
	if it.Origin == nil || it.Origin.Kind != "bot" || it.Origin.Name != "Planista" {
		t.Errorf("stored origin = %+v", it.Origin)
	}
	if it.Link != "https://github.com/ppf/dev/issues/781" || len(it.Context) != 2 {
		t.Errorf("stored link/context: link=%q context=%v", it.Link, it.Context)
	}

	// 3. Deduplication rejects same normalized title with JSON error + existing_id.
	dupOut, _, dupErr := execute(t, "",
		"bot", "todo", "add", "scoped", "  investigate   FLAKY ci ",
		"--by", "Planista",
		"--details", "Duplicate attempt",
	)
	if dupErr == nil || exitCode(dupErr) != 3 {
		t.Fatalf("dedup: exit=%d err=%v out=%q, want exit 3", exitCode(dupErr), dupErr, dupOut)
	}
	var dupResp struct {
		Error       string `json:"error"`
		ExistingID  int    `json:"existing_id"`
		ExistingUID string `json:"existing_uid"`
		Committed   *bool  `json:"committed"`
	}
	if err := json.Unmarshal([]byte(dupOut), &dupResp); err != nil {
		t.Fatalf("unmarshal dedup %q: %v", dupOut, err)
	}
	if dupResp.ExistingID != 1 || dupResp.ExistingUID != resp.UID || dupResp.Error == "" || dupResp.Committed == nil || *dupResp.Committed {
		t.Fatalf("unexpected dedup response: %+v", dupResp)
	}

	// 4. Verify CLI text rendering (todoLine & printShown) for open and finished items.
	openLine := todoLine(it, now)
	if !strings.Contains(openLine, "[bot: Planista]") {
		t.Errorf("open todoLine = %q, want [bot: Planista]", openLine)
	}
	var shownBuf bytes.Buffer
	printShown(&shownBuf, it, false, now)
	if !strings.Contains(shownBuf.String(), "[bot: Planista]") {
		t.Errorf("open printShown = %q, want [bot: Planista]", shownBuf.String())
	}

	// Verify dev todo --json includes origin on open item (and finished item once done).
	jsonBytes, err := json.Marshal(l)
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	if !strings.Contains(string(jsonBytes), `"origin":{"kind":"bot","name":"Planista"}`) {
		t.Errorf("list JSON missing origin: %s", jsonBytes)
	}

	// Verify printItem (dev todo text list) includes [bot: Planista].
	var listBuf bytes.Buffer
	printItem(&listBuf, "", it, now)
	if !strings.Contains(listBuf.String(), "[bot: Planista]") {
		t.Errorf("printItem missing [bot: Planista]: %q", listBuf.String())
	}

	// 5. Mark done, move to Finished, verify CLI/JSON visibility on finished item, and verify dedup allows re-add.
	doneAt := now.Add(time.Second)
	if err := s.Done([]int{1}, doneAt); err != nil {
		t.Fatalf("Done: %v", err)
	}
	afterPrune := doneAt.Add(10 * time.Second)
	lDone, err := s.Read(afterPrune)
	if err != nil {
		t.Fatalf("Read after prune: %v", err)
	}
	if len(lDone.Finished) != 1 {
		t.Fatalf("finished = %d, want 1", len(lDone.Finished))
	}
	finJSON, err := json.Marshal(lDone)
	if err != nil {
		t.Fatalf("marshal finished list: %v", err)
	}
	if !strings.Contains(string(finJSON), `"origin":{"kind":"bot","name":"Planista"}`) {
		t.Errorf("finished list JSON missing origin: %s", finJSON)
	}
	finShown := lDone.Finished[0].Shown()
	if finLine := todoLine(finShown, afterPrune); !strings.Contains(finLine, "[bot: Planista]") {
		t.Errorf("finished todoLine = %q, want [bot: Planista]", finLine)
	}
	shownBuf.Reset()
	printShown(&shownBuf, finShown, false, afterPrune)
	if !strings.Contains(shownBuf.String(), "[bot: Planista]") {
		t.Errorf("finished printShown = %q, want [bot: Planista]", shownBuf.String())
	}

	// Deduplication allows adding the same title again once the earlier item is done.
	reAddOut, _, reAddErr := execute(t, "",
		"bot", "todo", "add", "scoped", "Investigate flaky CI",
		"--by", "Planista",
		"--details", "Second occurrence",
	)
	if reAddErr != nil {
		t.Fatalf("re-add after done failed: %v, out=%q", reAddErr, reAddOut)
	}
	if !strings.Contains(reAddOut, `"id":2`) || !strings.Contains(reAddOut, `"committed":true`) {
		t.Errorf("re-add response = %q, want id 2 and committed:true", reAddOut)
	}

	// Verify tally.jsonl has both bot-added and bot-done.
	events, err := todo.ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	var hasAdded, hasDone bool
	for _, e := range events {
		if e.Kind == todo.TallyBotAdded && e.Origin != nil && e.Origin.Name == "Planista" {
			hasAdded = true
		}
		if e.Kind == todo.TallyBotDone && e.Origin != nil && e.Origin.Name == "Planista" {
			hasDone = true
		}
	}
	if !hasAdded || !hasDone {
		t.Errorf("tally.jsonl missing events: hasAdded=%t hasDone=%t events=%+v", hasAdded, hasDone, events)
	}
}

func TestBotTodoDoesNotGrantBotTreeMutations(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	withConfig(t, botTodoConfig)

	for _, argv := range [][]string{
		{"bot", "relay", "bot_off_todo_on", "--ask", "k1", "--rev", "1", "--pick", "Yes", "--quote", "yes"},
		{"bot", "message", "bot_off_todo_on", "--text", "Hello", "--request-id", "k2"},
		{"bot", "reply", "bot_off_todo_on", "m1", "--text", "Hello", "--request-id", "k3"},
	} {
		out, _, err := execute(t, "", argv...)
		if err == nil || exitCode(err) != 3 {
			t.Errorf("%v: exit=%d err=%v stdout=%q, want exit 3", argv, exitCode(err), err, out)
			continue
		}
		if !strings.Contains(out, todo.ErrBotDisabled.Error()) || !strings.Contains(out, `"committed":false`) {
			t.Errorf("%v: stdout=%q, want ErrBotDisabled and committed:false", argv, out)
		}
	}
}

func TestBotTodoAddMigratesLegacyList(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	withConfig(t, botTodoConfig)

	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	// Seed a list via BotStore, then rename it to the legacy session-key filename (<serverKey>-_1-100.json).
	seed, err := todo.BotStore("scoped", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Add(todo.Item{Text: "Existing legacy task", Details: "From before rename"}, time.Now()); err != nil {
		t.Fatalf("seed.Add: %v", err)
	}
	lists, err := filepath.Glob(filepath.Join(state, "dev", "todo", "*.json"))
	if err != nil || len(lists) != 1 {
		t.Fatalf("seeded lists = %v, err = %v", lists, err)
	}
	legacyPath := filepath.Join(state, "dev", "todo", config.ServerKey(socket)+"-_1-100.json")
	if err := os.Rename(lists[0], legacyPath); err != nil {
		t.Fatalf("rename to legacy: %v", err)
	}

	live := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "display-message":
			return tmux.FormatRow(socket, "boss-scoped", "1", "$1", "100"), nil
		}
		return "", nil
	})

	callAdd := func(title, details string) (string, error) {
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		err := runBotTodoAdd(cmd, live, "scoped", title, "Planista", details, "", nil)
		return out.String(), err
	}

	// Duplicate against the legacy item must be caught rather than hidden.
	dupOut, dupErr := callAdd("  existing   LEGACY task ", "Duplicate of legacy item")
	if dupErr == nil || exitCode(dupErr) != 3 {
		t.Fatalf("duplicate against legacy list: exit=%d err=%v out=%q, want exit 3", exitCode(dupErr), dupErr, dupOut)
	}
	if !strings.Contains(dupOut, `"existing_id":1`) || !strings.Contains(dupOut, `"committed":false`) {
		t.Fatalf("duplicate response = %q, want existing_id:1 and committed:false", dupOut)
	}

	// Non-duplicate add must preserve the migrated legacy item alongside the new bot item.
	addOut, addErr := callAdd("New bot task", "Fresh details")
	if addErr != nil {
		t.Fatalf("add after legacy migration: err=%v out=%q", addErr, addOut)
	}
	if !strings.Contains(addOut, `"id":2`) || !strings.Contains(addOut, `"committed":true`) {
		t.Fatalf("add response = %q, want id:2 and committed:true", addOut)
	}

	s, err := todo.BotStore("scoped", socket)
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 2 {
		t.Fatalf("items after migration + add = %d, want 2: %+v", len(l.Items), l.Items)
	}
	if l.Items[0].Text != "Existing legacy task" || l.Items[1].Text != "New bot task" {
		t.Errorf("unexpected items: %+v", l.Items)
	}
	if l.Items[1].Origin == nil || l.Items[1].Origin.Name != "Planista" {
		t.Errorf("new item origin = %+v, want Planista", l.Items[1].Origin)
	}
}

func TestBotTodoCLIVisibilityEntryPoints(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDECODE", "")
	withConfig(t, botTodoConfig)

	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	sessions := []string{sidebar.Manager, "boss-scoped"}
	hasSession := func(target string) bool {
		name := strings.Trim(target, "=:")
		for _, s := range sessions {
			if s == name {
				return true
			}
		}
		return false
	}
	tm := withFakeTodoTmux(t, func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			var out string
			for _, n := range sessions {
				if len(args) > 2 && strings.Contains(args[2], "@dev_started_by") {
					out += tmux.FormatRow(n, "")
				} else {
					out += tmux.FormatRow(n, "1")
				}
			}
			return out, nil
		case "has-session":
			if len(args) >= 3 && hasSession(args[2]) {
				return "", nil
			}
			return "", &tmux.Error{Stderr: "can't find session", Err: errors.New("exit status 1")}
		case "display-message":
			target := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					target = args[i+1]
				}
			}
			if strings.HasPrefix(args[len(args)-1], "#{pane_id}") {
				if !hasSession(target) {
					return "", &tmux.Error{Stderr: "can't find session", Err: errors.New("exit status 1")}
				}
				return "%1\t1\n", nil
			}
			name := strings.Trim(target, "=:")
			if name == "%1" {
				name = "boss-scoped"
			}
			if !hasSession(name) {
				return "", &tmux.Error{Stderr: "can't find session", Err: errors.New("exit status 1")}
			}
			return tmux.FormatRow(socket, name, "1", "$1", "1700000000"), nil
		}
		return "", nil
	})

	// Add a bot item via the real CLI entry point.
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	out, stderr, err := execute(t, "",
		"bot", "todo", "add", "scoped", "Verify CLI rendering",
		"--by", "Planista",
		"--details", "Check plain text, JSON, and show --print.",
	)
	if err != nil || stderr != "" || !strings.Contains(out, `"committed":true`) {
		t.Fatalf("bot todo add: err=%v stderr=%q out=%q", err, stderr, out)
	}

	// 1. Open item: dev todo, dev todo --json, and dev todo show --print all render [bot: Planista] / origin.
	plainOpen := run(t, "", "todo", "--boss", "boss-scoped")
	if !strings.Contains(plainOpen, "[bot: Planista]") || !strings.Contains(plainOpen, "Verify CLI rendering") {
		t.Errorf("open dev todo = %q, want [bot: Planista] and title", plainOpen)
	}
	jsonOpen := run(t, "", "todo", "--boss", "boss-scoped", "--json")
	if !strings.Contains(jsonOpen, `"kind": "bot"`) || !strings.Contains(jsonOpen, `"name": "Planista"`) {
		t.Errorf("open dev todo --json = %q, want origin", jsonOpen)
	}
	showOpen := run(t, "", "todo", "show", "--print", "boss-scoped", "1")
	if !strings.Contains(showOpen, "[bot: Planista]") || !strings.Contains(showOpen, "Verify CLI rendering") {
		t.Errorf("open dev todo show --print = %q, want [bot: Planista] and title", showOpen)
	}

	// 2. Recently-ticked item (within doneShown): plain dev todo still renders [bot: Planista].
	s, err := todo.ForPane(tm, tmux.SessionTarget("boss-scoped"))
	if err != nil {
		t.Fatalf("ForPane: %v", err)
	}
	if err := s.Done([]int{1}, time.Now()); err != nil {
		t.Fatalf("Done (recent): %v", err)
	}
	plainRecent := run(t, "", "todo", "--boss", "boss-scoped")
	if !strings.Contains(plainRecent, "[bot: Planista]") {
		t.Errorf("recently-ticked dev todo = %q, want [bot: Planista]", plainRecent)
	}

	// 3. Retained finished item (past doneShown): test with an aged Done timestamp in a fresh state dir.
	t.Run("retained finished", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		out, stderr, err := execute(t, "",
			"bot", "todo", "add", "scoped", "Verify finished rendering",
			"--by", "Planista",
			"--details", "Check retained finished rendering.",
		)
		if err != nil || stderr != "" || !strings.Contains(out, `"committed":true`) {
			t.Fatalf("bot todo add: err=%v stderr=%q out=%q", err, stderr, out)
		}
		s2, err := todo.ForPane(tm, tmux.SessionTarget("boss-scoped"))
		if err != nil {
			t.Fatalf("ForPane: %v", err)
		}
		if err := s2.Done([]int{1}, time.Now().Add(-30*time.Second)); err != nil {
			t.Fatalf("Done (aged): %v", err)
		}
		// On a live boss, plain dev todo intentionally omits retained Finished items.
		if plainLiveDone := run(t, "", "todo", "--boss", "boss-scoped"); plainLiveDone != "" {
			t.Errorf("live boss plain dev todo after doneShown = %q, want empty", plainLiveDone)
		}
		// dev todo --json and dev todo show --print still carry origin / [bot: Planista].
		jsonFin := run(t, "", "todo", "--boss", "boss-scoped", "--json")
		if !strings.Contains(jsonFin, `"finished"`) || !strings.Contains(jsonFin, `"name": "Planista"`) {
			t.Errorf("finished dev todo --json = %q, want finished with origin", jsonFin)
		}
		showFin := run(t, "", "todo", "show", "--print", "boss-scoped", "1")
		if !strings.Contains(showFin, "[bot: Planista]") || !strings.Contains(showFin, "Verify finished rendering") {
			t.Errorf("finished dev todo show --print = %q, want [bot: Planista] and title", showFin)
		}

		// On a closed boss with no open items, plain dev todo prints retained Finished items with [bot: Planista].
		sessions = []string{sidebar.Manager}
		plainClosedDone := run(t, "", "todo", "--boss", "boss-scoped")
		if !strings.Contains(plainClosedDone, "[bot: Planista]") || !strings.Contains(plainClosedDone, "Verify finished rendering") {
			t.Errorf("closed boss plain dev todo = %q, want [bot: Planista] and title", plainClosedDone)
		}
	})
}
