//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// startIn makes the next newDevServer start its tmux server in dir: the server keeps the cwd of the client that
// started it.
func startIn(t *testing.T, dir, extraConf string) *devServer {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	d := newDevServer(t, extraConf)
	t.Chdir(wd)
	return d
}

// dev agent close keeps a worker's worktree the tmux server works in: removing it would break every new pane.
func TestCloseKeepsServerDir(t *testing.T) {
	root := newRepo(t, "", "")
	wt := filepath.Join(root, ".claude", "worktrees", "stuck")
	git(t, root, "worktree", "add", "-q", "-b", "stuck", wt, "origin/main")
	d := startIn(t, wt, "set -g @dev_notify off\n")
	// boot's shell started where the server did
	d.T("respawn-pane", "-k", "-t", "=boot:", "-c", tempDir(t))
	d.T("new-session", "-d", "-s", "coord", "sleep 600")
	coord := d.T("display", "-t", "=coord:", "-p", "#{pane_id}")
	d.T("new-session", "-d", "-s", "stuck", "-c", wt, "sleep 600")
	d.T("set-option", "-t", "=stuck:", "@dev_started_by", d.T("display", "-t", "=coord:", "-p", "#{session_id}"))
	env := d.scriptEnv(gitEnv...)
	idle := `{"hook_event_name":"Stop"}`
	for _, pane := range []string{coord, d.T("display", "-t", "=stuck:", "-p", "#{pane_id}")} {
		if _, e, s := runDev(append(env, "TMUX_PANE="+pane), idle, "state", "idle"); s != "0" {
			t.Fatalf("❌ dev state idle: %s", e)
		}
	}

	_, errOut, status := devAgent(append(env, "TMUX_PANE="+coord), "", "close", "stuck")
	if status == "0" || !strings.Contains(errOut, "the tmux server works in "+wt) {
		t.Errorf("❌ close stuck: exit %s, %q; want the worktree kept for the server", status, errOut)
	}
	if !strings.Contains(git(t, root, "worktree", "list"), wt) {
		t.Error("❌ worktree removed under the tmux server")
	}
}

// With the tmux server's working directory gone, tmux 3.8 starts every pane in it, whatever -c says. dev's panes
// still start where they belong: every pane of a worker in its worktree, its sidebar, and a boss's
// coordinator in its folder with its previews.
func TestDeadServerDir(t *testing.T) {
	dead := filepath.Join(tempDir(t), "dead")
	if err := os.Mkdir(dead, 0o755); err != nil {
		t.Fatal(err)
	}
	d := startIn(t, dead, "set -g @dev_notify off\nset -g @dev_restored 1\n")
	if err := os.Remove(dead); err != nil {
		t.Fatal(err)
	}
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	agentStub(t, stubs, "claude")
	elsewhere := tempDir(t)
	d.T("new-session", "-d", "-s", "probe", "-c", elsewhere, "sleep 600")
	// Linux reads the cwd from /proc, which marks it " (deleted)"
	check(t, "tmux ignores -c in a dead server dir", strings.TrimSuffix(d.T("display", "-t", "=probe:", "-p", "#{pane_current_path}"), " (deleted)"), dead)

	root := newRepo(t, "", "")
	d.T("new-session", "-d", "-s", "coord", "sleep 600")
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	coord := d.T("display", "-t", "=coord:", "-p", "#{pane_id}")
	env := d.scriptEnv(append(gitEnv, writeProjects(t, [2]string{"repo", root}), "TMUX_PANE="+coord)...)
	out, errOut, status := devAgent(env, "", "start", "repo", "fix", "--json", "--timeout", "30s")
	if status != "0" {
		t.Fatalf("❌ start repo fix: exit %s: %s", status, errOut)
	}
	var started map[string]string
	if strings.Count(errOut, "new panes start in a deleted folder") != 1 || !strings.Contains(errOut, "restart tmux") {
		t.Errorf("want one restart warning, got %q", errOut)
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("❌ %v: %s", err, out)
	}
	wt := filepath.Join(root, ".claude", "worktrees", "fix")
	check(t, "agent in its worktree", d.T("display", "-t", started["pane"], "-p", "#{pane_current_path}"), wt)
	// lazygit, nvim and the three terminals (the agent runs under dev pty-wrap)
	waitFor(t, "every other pane in the worktree", func() bool {
		return d.T("list-panes", "-s", "-t", "=repo-fix:", "-f", "#{!=:#{pane_current_command},dev}", "-F", "#{pane_current_path}") ==
			strings.TrimSuffix(strings.Repeat(wt+"\n", 5), "\n")
	})
	sidebar := d.T("show-option", "-qv", "-t", "=repo-fix:", "@sidebar_pane")
	waitFor(t, "sidebar running", func() bool {
		return d.T("display", "-t", sidebar, "-p", "#{pane_dead} #{pane_current_command} #{pane_current_path}") == "0 dev "+wt
	})

	// A boss: dev boss without a terminal starts the manager detached
	xdg := writeProjects(t, [2]string{"hq", tempDir(t)})
	boss := exec.Command(devBin, "boss")
	boss.Env = d.scriptEnv(xdg)
	if out, err := boss.CombinedOutput(); err != nil {
		t.Fatalf("❌ dev boss: %v\n%s", err, out)
	}
	managerDir, err := filepath.EvalSymlinks(filepath.Join(strings.TrimPrefix(xdg, "XDG_CONFIG_HOME="), "dev", "manager"))
	if err != nil {
		t.Fatal(err)
	}
	panes := d.T("list-panes", "-t", "=manager:1", "-F", "#{pane_index}")
	check(t, "manager panes", panes, "1\n2")
	waitFor(t, "coordinator in its folder", func() bool {
		return d.T("display", "-t", "=manager:1.1", "-p", "#{pane_current_path}") == managerDir
	})
	waitFor(t, "previews running", func() bool {
		return d.T("display", "-t", "=manager:1.2", "-p", "#{pane_dead} #{pane_current_command} #{pane_current_path}") == "0 dev "+managerDir
	})
}
