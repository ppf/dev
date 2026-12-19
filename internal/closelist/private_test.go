//go:build integration

package closelist

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestPrivateCloseList(t *testing.T) {
	dir := isolate(t)
	wt := checkout(t)
	socketName := fmt.Sprintf("close-list-%d", os.Getpid())
	c := tmux.NewIsolated(socketName, "/dev/null", "DEV_PROOF=1")
	run := func(args ...string) string {
		t.Helper()
		out, err := c.Run(args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	root := t.TempDir()
	run("new-session", "-d", "-s", "boss-test", "-c", root, "sleep 300")
	t.Cleanup(func() {
		if _, err := c.Run("kill-server"); err != nil {
			t.Error(err)
		}
	})
	run("set-option", "-g", "@resurrect-dir", filepath.Join(dir, "resurrect"))
	run("set-option", "-g", "base-index", "1")
	run("move-window", "-s", "boss-test:0", "-t", "boss-test:1")
	run("set-option", "-t", "boss-test", "@dev_herd", "1")
	for _, name := range []string{"finished", "waiting", "limited", "manual"} {
		cwd := root
		switch name {
		case "finished":
			cwd = wt
		case "waiting", "limited":
			cwd = filepath.Join(filepath.Dir(wt), name)
			git(t, wt, "worktree", "add", "-b", name, cwd)
		}
		run("new-session", "-d", "-s", name, "-c", cwd, "printf '"+blank+"'; exec sleep 300")
		if name != "manual" {
			run("set-option", "-t", name, "@dev_started_by", "boss-test")
		}
	}
	// A pane counts as an agent's once its command is the agent's: Tick must not see the shell before its exec.
	for _, name := range []string{"boss-test", "finished", "waiting", "limited", "manual"} {
		ready := func() bool {
			return run("display-message", "-p", "-t", name, "#{pane_current_command}") == "sleep" &&
				(name == "boss-test" || strings.Contains(run("capture-pane", "-p", "-t", name), "❯"))
		}
		for deadline := time.Now().Add(10 * time.Second); !ready(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("pane of %s never ran sleep with its prompt on screen", name)
			}
		}
	}
	at := time.Now()
	for _, name := range []string{"boss-test", "finished", "waiting", "limited", "manual"} {
		for k, v := range map[string]string{"@agent_cmd": "sleep", "@agent_state": "idle", "@agent_since": strconv.FormatInt(at.Add(-time.Hour).Unix(), 10), "@agent_prompts": "1", "@agent_background": "0"} {
			run("set-option", "-p", "-t", name, k, v)
		}
	}
	run("set-option", "-p", "-t", "waiting", "@dev_wait_until", strconv.FormatInt(at.Add(2*time.Hour).Unix(), 10))
	run("set-option", "-p", "-t", "waiting", "@dev_wait_reason", "CI")
	run("set-option", "-p", "-t", "limited", "@dev_limit_stopped", "1")
	addItem(t, c, "boss-test", "finished", true, "", at)
	for _, ts := range []time.Time{at, at.Add(Interval)} {
		if err := Tick(c, ts); err != nil {
			t.Fatal(err)
		}
	}
	list, err := List(c, at.Add(Interval))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"boss-test": "started by hand", "finished": "idle and finished", "waiting": "planned wait", "limited": "usage limit", "manual": "started by hand"}
	for _, r := range list {
		t.Log(r.Session, r.Verdict, r.Reason)
		if r.Reason != want[r.Session] {
			t.Errorf("want %s", want[r.Session])
		}
		delete(want, r.Session)
	}
	if len(want) != 0 {
		t.Errorf("lost %v", want)
	}
	git(t, wt, "rev-parse", "HEAD")
}
