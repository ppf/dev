package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/desktop"
)

// What only the user runs is refused under either mark of an agent's session, and changes nothing; the flag that let a
// board past is refused for anyone, as a board of an older dev sends it.
func TestUserOnlyRefused(t *testing.T) {
	todoEnv(t)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	run(t, "", "todo", "add", "--no-details", "mine")
	run(t, "", "todo", "add", "--no-details", "done already")
	run(t, "", "todo", "done", "2")
	before := run(t, "", "todo", "--json")
	user := [][]string{
		{"todo", "answer", "local_boss", "1", "Yes", "--question", "mine"},
		{"todo", "start", "local_boss", "1", "--question", "mine"},
		{"todo", "reopen", "local_boss", "2", "--question", "done already"},
		{"todo", "overrule", "local_boss", "2", "No", "--question", "done already"},
		{"todo", "doing", "local_boss", "1", "on it", "--question", "mine"},
	}
	refused := func(what, want string, args []string) {
		t.Helper()
		if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: dev %s: %v, want %q", what, strings.Join(args, " "), err, want)
		}
	}
	for _, mark := range []string{"CLAUDECODE", "DEV_AGENT"} {
		t.Run(mark, func(t *testing.T) {
			t.Setenv(mark, "1")
			for _, args := range append(user, []string{"todo", "done", "1", "--text", "mine"}, []string{"todo", "done", "1", "--where", "the board"},
				[]string{"desktop", "answer", "local_w", "tu1"}) {
				refused(mark, "refused in an agent's session", args)
			}
			for _, args := range user {
				refused(mark, "--from-board is gone", append(args, "--from-board"))
			}
		})
	}
	for _, args := range user {
		refused("no mark", "close and reopen it", append(args, "--from-board"))
	}
	if after := run(t, "", "todo", "--json"); after != before {
		t.Errorf("the refused calls changed the list:\n%s\nwas\n%s", after, before)
	}
	// The owner's own tick stays, as its own
	t.Setenv("CLAUDECODE", "1")
	run(t, "", "todo", "done", "1", "--result", "sent")
	if out := run(t, "", "todo", "--json"); !strings.Contains(out, `"result": "sent"`) || !strings.Contains(out, `"done_by": "boss"`) {
		t.Errorf("a boss's own tick:\n%s", out)
	}
}

// An agent's bare tick of an open ask is refused, ticking nothing beside it either, and names both ways to close it;
// with a result it ticks. Plain items tick bare, and the user's own tick of an ask needs none.
func TestAgentAskTickNeedsResult(t *testing.T) {
	for _, mark := range []string{"CLAUDECODE", "DEV_AGENT"} {
		t.Run(mark, func(t *testing.T) {
			todoEnv(t)
			t.Setenv("TMUX", "")
			t.Setenv("TMUX_TMPDIR", t.TempDir())
			run(t, "", "todo", "add", "--no-details", "plain")
			for _, q := range []string{"Merge it?", "Release now?", "Paint it?"} {
				run(t, "", "todo", "ask", q, "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
			}
			t.Setenv(mark, "1")
			before := run(t, "", "todo", "--json")
			for _, tt := range []struct{ args, want []string }{
				{[]string{"2"}, []string{`nothing ticked: #2 "Merge it?" is an open question`, "dev todo done 2 --result '<answer or why>'"}},
				{[]string{"1", "2", "3"}, []string{`nothing ticked: #2 "Merge it?", #3 "Release now?" are open questions`, "each on its own", "dev todo done <n> --result"}},
			} {
				_, _, err := execute(t, "", append([]string{"todo", "done"}, tt.args...)...)
				for _, want := range tt.want {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("dev todo done %v: %v, want %q", tt.args, err, want)
					}
				}
			}
			if after := run(t, "", "todo", "--json"); after != before {
				t.Errorf("the refused ticks changed the list:\n%s\nwas\n%s", after, before)
			}
			run(t, "", "todo", "done", "1")
			run(t, "", "todo", "done", "2", "--result", "moot: merged already")
			if out := run(t, "", "todo", "--json"); !strings.Contains(out, `"result": "moot: merged already"`) {
				t.Errorf("an ask ticked with a result:\n%s", out)
			}
			t.Setenv(mark, "")
			run(t, "", "todo", "done", "3", "4")
			if out := run(t, "", "todo", "--json"); strings.Contains(out, `"done": false`) || !strings.Contains(out, `"done_by": "you"`) {
				t.Errorf("the user's own tick of asks:\n%s", out)
			}
		})
	}
}

// The person's pick on the desktop board reaches the worker's question once the mark is empty, as the mod runs it.
func TestDesktopAnswerPerson(t *testing.T) {
	desktopHome(t)
	hooks, err := desktop.HookDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := desktop.QuestionsDir(hooks)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local_w.json"), []byte(`{"toolUseId":"tu1","questions":[{"question":"Which DB?"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	answered := filepath.Join(dir, "local_w.answer.json")
	t.Setenv("CLAUDECODE", "1")
	if _, _, err := execute(t, `{"Which DB?":"Mongo"}`, "desktop", "answer", "local_w", "tu1"); err == nil || exists(answered) {
		t.Errorf("in an agent's session: %v, answer written %v", err, exists(answered))
	}
	t.Setenv("CLAUDECODE", "")
	t.Setenv("DEV_AGENT", "")
	run(t, `{"Which DB?":"Mongo"}`, "desktop", "answer", "local_w", "tu1")
	if b, err := os.ReadFile(answered); err != nil || !strings.Contains(string(b), "Mongo") {
		t.Errorf("answer file %s %v", b, err)
	}
}
