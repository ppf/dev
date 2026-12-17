package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
)

func TestOpenBotMarker(t *testing.T) {
	withConfig(t, projectsTOML)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CLAUDECODE", "")
	t.Setenv("DEV_AGENT", "")
	t.Setenv(agent.OpenBotMarkerEnv, "0")
	if !agent.InAgent() {
		t.Fatal("a nonempty OpenBot marker must count as an agent")
	}
	for _, argv := range [][]string{
		{"todo", "answer", "boss-app", "1", "Yes"},
		{"todo", "answer", "--via", "manager", "boss-app", "1", "Yes"},
		{"todo", "answer", "--via", "manager", "--recommended", "boss-app", "1", "Yes", "--question", "Go?"},
		{"todo", "start", "boss-app", "1", "--question", "Go?"},
		{"todo", "reopen", "boss-app", "1", "--question", "Go?"},
		{"todo", "overrule", "boss-app", "1", "No", "--question", "Go?"},
		{"todo", "doing", "boss-app", "1", "Working"},
		{"todo", "done", "--boss", "boss-app", "1", "--text", "Go?"},
		{"todo", "show", "boss-app", "1"},
		{"todo", "asking", "boss-app", "1"},
		{"desktop", "answer", "local_abc", "tool_1"},
		{"desktop", "board"},
		{"serve", "pair"},
		{"serve", "pair", "--popup"},
		{"serve", "unpair"},
		{"serve", "--install"},
		{"serve", "--uninstall"},
		{"agent", "prompt", "boss-app", "Go"},
		{"agent", "send-keys", "boss-app", "Enter"},
		{"agent", "clear", "boss-app"},
		{"agent", "message", "boss-app", "Go"},
		{"agent", "reply", "m1", "Go"},
		{"agent", "start", "app"},
		{"agent", "close", "boss-app"},
		{"boss", "app", "--background"},
		{"boss", "app", "--adopt"},
		{"sidebar", "ensure", "boss-app"},
		{"memory", "set", "app", "fact"},
		{"app"},
		{},
	} {
		out, _, err := execute(t, "", argv...)
		if err == nil || exitCode(err) != 3 || !strings.Contains(err.Error(), "only use dev bot") || out != "" {
			t.Errorf("%v: stdout %q, error %v", argv, out, err)
		}
	}
	out, _, err := execute(t, "", "bot", "status", "app")
	if err != nil || strings.TrimSpace(out) != `{"bot":false}` {
		t.Fatalf("marked status: stdout %q, error %v", out, err)
	}
	for _, args := range [][]string{{"state", "working"}, {"statusline"}} {
		t.Setenv("TMUX_PANE", "%999999")
		out, stderr, err := execute(t, "ignored", args...)
		if err != nil || out != "" || stderr != "" {
			t.Errorf("marked hook %v: stdout %q, stderr %q, error %v", args, out, stderr, err)
		}
		out, stderr, err = execute(t, "", args[0], "--bogus")
		if err == nil || exitCode(err) != 1 || err.Error() != "unknown flag: --bogus" || out != "" || stderr != "" {
			t.Errorf("marked hook %s --bogus: stdout %q, stderr %q, error %v, want exit 1 and unknown flag", args[0], out, stderr, err)
		}
	}
}

func TestOpenBotCLIWire(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	withConfig(t, `bot_all = true
[[project]]
name = "fresh"
path = "/tmp/fresh"
[[project]]
name = "opt-out"
path = "/tmp/opt-out"
bot = false
`)
	for _, tc := range []struct {
		args     []string
		code     int
		contains string
	}{
		{[]string{"--bad"}, 2, `"committed":false`},
		{[]string{"projects", "extra"}, 2, `"committed":false`},
		{[]string{"projects", "--unknown"}, 2, `"committed":false`},
		{[]string{"status", "opt-out"}, 0, `{"bot":false}`},
		{[]string{"status", "missing"}, 3, `"committed":false`},
		{[]string{"events", "opt-out", "--after", "0"}, 3, `"committed":false`},
		{[]string{"events", "fresh"}, 2, `"committed":false`},
		{[]string{"events", "fresh", "--after", "-1"}, 2, `"committed":false`},
		{[]string{"events", "fresh", "--after", "0", "--limit", "0"}, 2, `"committed":false`},
		{[]string{"events", "fresh", "--after", "0", "--limit", "501"}, 2, `"committed":false`},
	} {
		out, _, err := execute(t, "", append([]string{"bot"}, tc.args...)...)
		var got int
		if err != nil {
			got = exitCode(err)
		}
		if got != tc.code || !json.Valid([]byte(out)) || !strings.Contains(out, tc.contains) || strings.Count(out, "\n") != 1 {
			t.Errorf("%v: exit %d, stdout %q, error %v", tc.args, got, out, err)
		}
	}
	if matches, err := filepath.Glob(filepath.Join(state, "dev", "*")); err != nil || len(matches) != 0 {
		t.Fatalf("empty or off reads created state: %v, %v", matches, err)
	}
}

// A project with no list under its name: empty with its boss closed, its earlier list with it live, else tmux's error.
func TestOpenBotReadBeforeNamedList(t *testing.T) {
	failing := func(stderr string) func([]string) (string, error) {
		return func([]string) (string, error) {
			return "", &tmux.Error{Stderr: stderr, Err: errors.New("exit status 1")}
		}
	}
	read := func(run func([]string) (string, error), limit int) (string, int) {
		t.Helper()
		cmd, out := &cobra.Command{}, &strings.Builder{}
		cmd.SetOut(out)
		if err := readBot(cmd, tmux.NewFake(run), "trial", 0, limit); err != nil {
			return out.String(), exitCode(err)
		}
		return out.String(), 0
	}
	list, state, setBot := relayCLI(t)
	for _, closed := range []string{"no server running on /x", "can't find session: =boss-trial:", "can't find window: b:"} {
		for limit, want := range map[int]string{0: `{"bot":true,"boss":"boss-trial","tail":0}`, 100: `{"events":[],"next_after":0}`} {
			if out, code := read(failing(closed), limit); code != 0 || out != want+"\n" {
				t.Errorf("%s, limit %d: exit %d, %s", closed, limit, code, out)
			}
		}
	}
	if matches, err := filepath.Glob(filepath.Join(state, "dev", "*")); err != nil || len(matches) != 0 {
		t.Fatalf("empty reads created state: %v, %v", matches, err)
	}

	setBot(false)
	addAsk(t, list)
	setBot(true)
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	lists, err := filepath.Glob(filepath.Join(state, "dev", "todo", "*.json"))
	if err != nil || len(lists) != 1 {
		t.Fatalf("lists: %v, %v", lists, err)
	}
	if err := os.Rename(lists[0], filepath.Join(state, "dev", "todo", config.ServerKey(socket)+"-_1-100.json")); err != nil {
		t.Fatal(err)
	}
	if out, code := read(failing("protocol version mismatch (client 8, server 7)"), 100); code != 1 || !strings.Contains(out, "protocol version mismatch") {
		t.Errorf("failed tmux call: exit %d, %s", code, out)
	}
	live := func(args []string) (string, error) {
		if args[0] == "display-message" {
			return tmux.FormatRow(socket, "boss-trial", "1", "$1", "100"), nil
		}
		return "", nil
	}
	if out, code := read(live, 100); code != 0 || !strings.Contains(out, "Run checks?") || !strings.Contains(out, `"next_after":1`) {
		t.Errorf("live boss with an earlier list: exit %d, %s", code, out)
	}
}

func TestBotReadFailureAliasReturnsExit3(t *testing.T) {
	cmd, out := &cobra.Command{}, &strings.Builder{}
	cmd.SetOut(out)
	err := botReadFailure(cmd, errors.Join(openbot.ErrAlias, errors.New("alias collision")))
	if code := exitCode(err); code != 3 {
		t.Fatalf("exitCode = %d, want 3 (err=%v)", code, err)
	}
	var body struct {
		Error     string `json:"error"`
		Committed *bool  `json:"committed"`
	}
	if jerr := json.Unmarshal([]byte(out.String()), &body); jerr != nil {
		t.Fatalf("invalid json %q: %v", out.String(), jerr)
	}
	if body.Committed == nil || *body.Committed {
		t.Fatalf("committed = %v, want false (stdout=%q)", body.Committed, out.String())
	}
}
