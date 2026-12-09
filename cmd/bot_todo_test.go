package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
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
			name: "missing OPENBOT_AGENT_PROCESS",
			mark: "",
			code: 3,
			want: "OPENBOT_AGENT_PROCESS",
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

func TestBotTodoAddSuccessDedupAndCLIVisibility(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	withConfig(t, botTodoConfig)

	// 1. Add item to allowlisted project ("scoped", without bot = true).
	out, stderr, err := execute(t, "",
		"bot", "todo", "add", "scoped", "Investigate flaky CI",
		"--by", "Planista",
		"--details", "Stan: Nowe\n\nSprawdzić 3 ostatnie runy.",
		"--link", "https://github.com/ppf/dev/issues/781",
		"--context", "workflow: test",
		"--context", "branch: main",
	)
	if err != nil || stderr != "" {
		t.Fatalf("bot todo add: err=%v stderr=%q stdout=%q", err, stderr, out)
	}
	var resp struct {
		ID        int          `json:"id"`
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
		Error      string `json:"error"`
		ExistingID int    `json:"existing_id"`
		Committed  *bool  `json:"committed"`
	}
	if err := json.Unmarshal([]byte(dupOut), &dupResp); err != nil {
		t.Fatalf("unmarshal dedup %q: %v", dupOut, err)
	}
	if dupResp.ExistingID != 1 || dupResp.Error == "" || dupResp.Committed == nil || *dupResp.Committed {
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
