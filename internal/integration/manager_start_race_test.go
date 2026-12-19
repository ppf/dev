//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Two starts of the closed manager at once (a manager wake beside a manual dev boss manager) both pass the check
// for an existing session: the one whose new-session comes second finds the manager open, not tmux's duplicate error.
func TestManagerStartedTwiceAtOnce(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(d.tmp, "mgr-twice.jsonl")
	writeFile(t, transcript, "")
	writeFile(t, filepath.Join(stubs, "claude"), `#!/bin/sh
`+devBin+` state idle <<'EOF'
{"hook_event_name":"SessionStart","source":"startup","session_id":"mgr-twice","transcript_path":"`+transcript+`"}
EOF
rule=$(printf '─%.0s' $(seq 40))
printf '%s\n' "$rule"
printf '❯\302\240Try "fix it"\n'
printf '%s\n' "$rule"
while IFS= read -r line; do :; done
`)
	if err := os.Chmod(filepath.Join(stubs, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := tempDir(t)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "manager_auto_start = true\n")
	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))
	for round := range 5 {
		var wg sync.WaitGroup
		results := make([]string, 2)
		for i := range results {
			wg.Go(func() {
				out, errOut, st := runDev(env, "", "boss", "manager", "--background", "--auto-started", "--no-serve", "--timeout", "30s", "--model", "opus")
				results[i] = "exit " + st + ": " + strings.TrimSpace(out+" "+errOut)
			})
		}
		wg.Wait()
		for _, res := range results {
			if !strings.HasPrefix(res, "exit 0:") {
				t.Fatalf("round %d: %s", round, res)
			}
		}
		if got := d.T("list-sessions", "-F", "#{session_name}", "-f", "#{==:#{session_name},manager}"); got != "manager" {
			t.Fatalf("round %d: manager sessions %q, want one", round, got)
		}
		d.T("kill-session", "-t", "=manager")
	}
}
