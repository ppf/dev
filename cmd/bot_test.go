package cmd

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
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
		{[]string{"status", "fresh"}, 0, `{"bot":true,"boss":"boss-fresh","tail":0}`},
		{[]string{"status", "opt-out"}, 0, `{"bot":false}`},
		{[]string{"status", "missing"}, 3, `"committed":false`},
		{[]string{"events", "fresh", "--after", "7"}, 0, `{"events":[],"next_after":7}`},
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
