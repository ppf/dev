//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A worker's start command longer than a terminal line holds (1023 bytes on macOS, 4095 on Linux) still runs
// whole in a pane whose shell is not reading yet, and leaves no start file. DEV_IT_STARTS starts that many in a row.
func TestAgentStartLongCommand(t *testing.T) {
	starts := 3
	if v := os.Getenv("DEV_IT_STARTS"); v != "" {
		var err error
		if starts, err = strconv.Atoi(v); err != nil {
			t.Fatal(err)
		}
	}
	// The line is typed while the pane still sleeps
	d := newDevServer(t, "set -g @dev_notify off\nset -g default-command 'sleep 1; exec /bin/sh'\n")
	model := "gpt-" + strings.Repeat("long-", 1000)
	stubs := filepath.SplitList(d.path)[0]
	catalog := `{"models":[{"slug":"` + model + `","supported_reasoning_levels":[{"effort":"low"}]}]}`
	if err := os.Rename(codexStubWith(t, catalog), filepath.Join(stubs, "codex")); err != nil {
		t.Fatal(err)
	}
	boss := d.T("display", "-t", "=boot:", "-p", "#{pane_id}")
	for i := range starts {
		name := fmt.Sprintf("long%d", i)
		env := append(d.scriptEnv(writeProjectWithAgents(t, name, tempDir(t), "codex")), "TMUX_PANE="+boss)
		out, errOut, status := devAgent(env, "", "start", name, "--agent", "codex", "--model", model, "--json", "--timeout", "10s")
		var got map[string]string
		if err := json.Unmarshal([]byte(out), &got); err != nil || status != "0" {
			t.Fatalf("start %d of %d: exit %s, %v: %q %q", i+1, starts, status, err, out, errOut)
		}
		if args := agentArgs(t, d, got["pane"]); !strings.Contains(args, "codex -m "+model+" ") || !strings.Contains(args, "-c developer_instructions=") {
			t.Fatalf("start %d of %d: codex not started with its whole command: %q", i+1, starts, args)
		}
		check(t, "the pane's command is the agent", d.T("display", "-t", got["pane"], "-p", "#{pane_current_command}"), "codex")
		if left, err := os.ReadDir(filepath.Join(d.tmp, "state/dev/starts")); err != nil || len(left) != 0 {
			t.Fatalf("start %d of %d: start files left: %v, %v", i+1, starts, left, err)
		}
		// The last one stays: the harness then checks that its agent ends with the server
		if i < starts-1 {
			d.T("kill-session", "-t", "="+name+":")
		}
	}
}
