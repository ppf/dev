//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Two starts that both saw no session: the one that comes second, at new-session or already at the worktree, logs no
// start and puts no item on the winner's session. A start whose own layout fails after new-session still does both.
func TestAgentStartLosesRace(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	agentStub(t, stubs, "claude")
	d.T("new-session", "-d", "-s", "coord", "sleep 600")
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	coord := d.T("display", "-t", "=coord:", "-p", "#{pane_id}")
	projects := writeProjects(t, [2]string{"repo", newRepo(t, "", "")})
	env := func(pane, path string) []string {
		return d.scriptEnv(append(gitEnv, projects, "TMUX_PANE="+pane, "PATH="+path)...)
	}
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const taken = "was opened by someone else during the start"
	for _, tt := range []struct {
		name, pane  string
		from        bool
		cmd, before string // before runs ahead of the start's call of cmd, with $winner the rival's new-session
		wantErr     string
		own         bool
	}{
		{"newsession", coord, false, tmuxBin, `case " $* " in *" new-session "*) $winner;; esac`, taken, false},
		{"outside", "", false, tmuxBin, `case " $* " in *" new-session "*) $winner;; esac`, taken, false},
		{"takeover", coord, true, tmuxBin, `case " $* " in *" new-session "*) $winner;; esac`, taken, false},
		{"worktree", coord, false, gitBin, `case " $* " in *" worktree add "*) $winner; exit 1;; esac`, "Failed to", false},
		{"layout", coord, false, tmuxBin, `case " $* " in *" split-window "*) echo no room >&2; exit 1;; esac`, "no room", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := d.with(t)
			session := "repo-" + tt.name
			args := []string{"start", "repo", tt.name, "--item", "7", "--timeout", "30s"}
			if tt.from {
				if _, errOut, status := devAgent(env(tt.pane, d.path), "", "start", "repo", tt.name, "--timeout", "30s"); status != "0" {
					t.Fatalf("first start: exit %s: %s", status, errOut)
				}
				args = []string{"start", "--from", session, "--item", "7", "--timeout", "30s"}
			}
			log := filepath.Join(d.tmp, "state", "dev", "selector.jsonl")
			if err := os.Remove(log); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			race := writeStubs(t, t.TempDir(), "winner='"+tmuxBin+" new-session -d -s "+session+" sleep 600'\n"+
				tt.before+"\nexec "+tt.cmd+` "$@"`, filepath.Base(tt.cmd))
			_, errOut, status := devAgent(env(tt.pane, race+":"+d.path), "", args...)
			if status == "0" || !strings.Contains(errOut, tt.wantErr) {
				t.Errorf("start: exit %s: %s; want it to fail with %q", status, errOut, tt.wantErr)
			}
			raw, err := os.ReadFile(log)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if logged := strings.Contains(string(raw), `"event":"start"`) || strings.Contains(string(raw), `"event":"takeover"`); logged != tt.own {
				t.Errorf("start logged = %v, want %v: %s", logged, tt.own, raw)
			}
			item := d.T("show-option", "-qv", "-t", "="+session+":", "@dev_item")
			if marked := strings.HasSuffix(item, ":7"); marked != tt.own {
				t.Errorf("item on the session = %q, want it there: %v", item, tt.own)
			}
		})
	}
}
