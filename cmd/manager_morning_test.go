//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestManagerMorning(t *testing.T) {
	bin := t.TempDir()
	for name, src := range map[string]string{"dev": "..", "fake": "testdata/manager_morning.go"} {
		if cmdTestGoModCache == "" {
			t.Fatal("missing verified module cache")
		}
		build := exec.Command("go", "build", "-ldflags=-X=github.com/ppf/dev/internal/notify.underTest=1", "-o", filepath.Join(bin, name), src)
		build.Env = append(os.Environ(), "GOMODCACHE="+cmdTestGoModCache, "GOCACHE="+cmdTestGoCache)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	mux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	slots := make(chan struct{}, 3)
	for _, kind := range []string{"agy", "claude"} {
		for _, scene := range []string{"crash", "clear", "plan", "existing", "exited", "concurrent", "switch-agent", "interactive", "background", "nonterminal", "draft", "suggestion", "dialog", "missing", "no-id", "wake", "attached", "no-start"} {
			if scene == "no-start" && kind != "agy" {
				continue
			}
			t.Run(kind+"/"+scene, func(t *testing.T) {
				t.Parallel()
				slots <- struct{}{}
				defer func() { <-slots }()
				testMorningStart(t, bin, mux, kind, scene)
			})
		}
	}
}

func testMorningStart(t *testing.T, bin, mux, kind, scene string) {
	home, err := os.MkdirTemp(cmdTestTmuxDir, "morning-")
	if err != nil {
		t.Fatal(err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"bin", "config/dev/manager/.agents", "state", "data", "cache", "tmp", "run", "codex"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, src := range map[string]string{"tmux": mux, "agy": bin + "/fake", "claude": bin + "/fake", "dev": bin + "/dev"} {
		link := os.Link
		if name == "tmux" {
			link = os.Symlink
		}
		if err := link(src, home+"/bin/"+name); err != nil {
			t.Fatal(err)
		}
	}
	write("config/dev/manager/CLAUDE.md", "FIXTURE1034")
	write("config/dev/manager/.agents/hooks.json", `{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"command":"dev state --agy working"}]}}`)
	write("fake.jsonl", "")
	write("bin/bash", `#!/bin/sh
case "$*" in
 *--previews*) exec /bin/sleep 120 ;;
 *pty-wrap*) exec "$HOME/bin/dev" pty-wrap -- "$HOME/bin/claude" ;;
esac
while [ "$1" = -l ] || [ "$1" = -i ]; do shift; done
exec /bin/sh "$@"
`)
	env := []string{
		"HOME=" + home, "PATH=" + home + "/bin:/usr/bin:/bin", "SHELL=" + home + "/bin/bash",
		"XDG_CONFIG_HOME=" + home + "/config", "XDG_STATE_HOME=" + home + "/state", "XDG_CACHE_HOME=" + home + "/cache",
		"XDG_DATA_HOME=" + home + "/data", "XDG_RUNTIME_DIR=" + home + "/run", "CODEX_HOME=" + home + "/codex",
		"TMPDIR=" + home + "/tmp", "TMUX_TMPDIR=" + home,
		"DEV_PROOF=1", "DEV_NO_SERVE=1", "DEV_MANAGER_AUTO_START=0", "TERM=xterm-256color", "LC_ALL=en_US.UTF-8", "SCENE=" + scene,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	command := func(exe string, args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, exe, args...)
		c.Dir = home
		c.Env = env
		return c
	}
	socketDir := filepath.Join(home, fmt.Sprintf("tmux-%d", os.Getuid()))
	if err := os.Mkdir(socketDir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(socketDir, "default")
	tm := func(args ...string) string {
		t.Helper()
		out, err := command(home+"/bin/tmux", append([]string{"-S", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	tm("-f", "/dev/null", "new-session", "-d", "-s", "fixture", "/bin/sleep 90")
	if sock := tm("display", "-p", "#{socket_path}"); sock != socket {
		t.Fatal(sock)
	}
	defer func() {
		c := exec.Command(home+"/bin/tmux", "-S", socket, "kill-server")
		c.Env = env
		if err := c.Run(); err != nil {
			t.Error(err)
		}
	}()

	tm("set", "-g", "@resurrect-dir", home+"/resurrect", ";", "set", "-g", "default-shell", home+"/bin/bash", ";", "set", "-g", "base-index", "1", ";", "set", "-g", "@sidebar_hidden", "1", ";", "set", "-g", "@dev_notify", "off")
	events := func() string {
		data, err := os.ReadFile(home + "/events")
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	wait := func(cond func() bool) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); time.Now().Before(until); time.Sleep(40 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatal("timeout", events(), tm("list-panes", "-a", "-F", "#{pane_current_command} #{@agent_state} #{@agent_session}"))
	}
	args := []string{"--agent", kind, "--no-serve", "--timeout", "4s"}
	if scene == "background" || scene == "wake" {
		args = append([]string{"manager", "--background"}, args...)
	}
	if scene == "wake" {
		args = append(args, "--auto-started")
	}
	run := func() *exec.Cmd {
		c := command(home+"/bin/dev", append([]string{"boss"}, args...)...)
		c.Env = append(c.Env, "DEV_MANAGER_MORNING=1")
		return c
	}
	record := func() string {
		files, err := filepath.Glob(home + "/state/dev/inbox/manager-days/*.json")
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			return ""
		}
		var r struct {
			Received bool
			Effect   string
			Summary  string
		}
		data, err := os.ReadFile(files[0])
		if err != nil || len(files) != 1 || json.Unmarshal(data, &r) != nil || (r.Effect != "pending" && r.Effect != "done") {
			t.Fatal(files, err)
		}
		if r.Summary != "" && r.Effect == "done" {
			return r.Summary
		}
		if r.Received {
			return "received"
		}
		return "unconfirmed"
	}
	if scene == "existing" {
		tm("set-environment", "-g", "DEV_MANAGER_MORNING", "1")
	} else {
		tm("set-environment", "-g", "DEV_MANAGER_MORNING", "0")
	}
	if scene == "existing" {
		out, err := command(home+"/bin/dev", "boss", "manager", "--background", "--agent", kind, "--no-serve", "--timeout", "4s").CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		wait(func() bool { return strings.Contains(events(), "SessionStart") })
	}
	if scene == "interactive" || scene == "attached" {
		c := run()
		if scene == "attached" {
			c = command(home+"/bin/dev", append([]string{"boss"}, args...)...)
		}
		f, err := pty.StartWithSize(c, &pty.Winsize{Rows: 40, Cols: 180})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = f.Close()
			_ = c.Process.Kill()
			_ = c.Wait()
		}()
		go func() { _, _ = io.Copy(io.Discard, f) }()
		wait(func() bool {
			return strings.Contains(tm("list-sessions", "-F", "#{session_name}:#{session_attached}"), "manager:1")
		})
		if scene == "attached" {
			wait(func() bool { return strings.Contains(events(), "SessionStart") })
		}
		if scene == "interactive" && tm("display", "-p", "-t", "=manager:", "#{@dev_boss_pane}") != "coordinator" {
			t.Fatal("lost coordinator focus")
		}
		if scene == "interactive" && !strings.HasPrefix(record(), "Morning review") {
			t.Fatal("attached without receipt", events())
		}
	}
	if scene == "concurrent" {
		results := make(chan error, 4)
		for range 4 {
			c := run()
			go func() { results <- c.Run() }()
		}
		success := false
		for range 4 {
			if <-results == nil {
				success = true
			}
		}
		if !success || !strings.HasPrefix(record(), "Morning review") {
			t.Fatal("no successful start", events())
		}
	}
	out, err := run().CombinedOutput()

	if scene == "existing" && !strings.Contains(events(), "MORNING 0") || scene == "plan" && !strings.Contains(events(), "MORNING 1") {
		t.Fatal("stale server setting", events())
	}
	if strings.Contains(string(out), "KEEP") || strings.Contains(string(out), "its screen:") {
		t.Fatal("readiness output exposed the pane")
	}
	switch scene {
	case "draft", "suggestion", "dialog", "attached", "no-id", "existing":
		if err == nil || !strings.Contains(string(out), "not sent") || !strings.Contains(string(out), "manually") || strings.Contains(events(), "INPUT") || record() != "" {
			t.Fatal("unsafe start", err, events())
		}
		return
	case "wake":
		if err != nil || strings.Contains(events(), "INPUT") || record() != "" {
			t.Fatal("automatic wake", err, events())
		}
		return
	case "crash", "missing", "exited":
		if err == nil || !strings.Contains(string(out), "unconfirmed") {
			t.Fatal(err, events())
		}
		if scene == "crash" {
			wait(func() bool { return strings.Contains(events(), "CRASH") })
			if strings.Contains(tm("list-sessions", "-F", "#{session_name}"), "manager") {
				tm("kill-session", "-t", "=manager:")
			}
			if record() != "received" {
				t.Fatal("expected receipt before publication", record())
			}
		}
		retry, err := run().CombinedOutput()
		if err != nil || !strings.HasPrefix(record(), "Morning review") || !strings.Contains(string(retry), record()) || strings.Count(events(), "PASTED") != 1 {
			t.Fatal("retry", err, string(retry), events())
		}
		saved := record()
		again, err := run().CombinedOutput()
		if err != nil || saved != record() || !strings.Contains(string(again), saved) || strings.Count(events(), "PASTED") != 1 {
			t.Fatal("recovery changed", err, events())
		}
		t.Logf("%s recovered once, identical replay, one paste", scene)
		return
	}
	if err != nil || !strings.HasPrefix(record(), "Morning review") || !strings.Contains(string(out), record()) {
		t.Fatal("no receipt", err, string(out), events())
	}
	wait(func() bool {
		_, after, ok := strings.Cut(events(), "before-hook 0::0")
		return ok && strings.Contains(after, "Stop rules")
	})
	saved := record()
	if scene == "clear" {
		tm("send-keys", "-t", "=manager:", "/clear", "Enter")
		wait(func() bool { return strings.Contains(events(), "CLEARED") })
	}
	again, retryErr := run().CombinedOutput()
	if retryErr != nil || !strings.Contains(string(again), saved) || saved != record() {
		t.Fatal("different summary", retryErr, string(again))
	}
	t.Logf("%s first and repeat identical, one summary", scene)
	if scene == "plan" {
		status, err := run().CombinedOutput()
		if err != nil || !strings.Contains(string(status), record()) || !strings.Contains(record(), "B at 09:00 then A by 12:00") {
			t.Fatal(err, string(status), events())
		}
	}
	if scene == "switch-agent" {
		tm("kill-session", "-t", "=manager:")
		args[1] = map[string]string{"agy": "claude", "claude": "agy"}[kind]
		out, err := run().CombinedOutput()
		if err != nil || !strings.Contains(string(out), record()) {
			t.Fatal(err, string(out))
		}
		wait(func() bool { return strings.Count(events(), "SessionStart") == 2 })
	}
	if scene == "background" {
		args = append(args, "--auto-started")
		if out, err := run().CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	if scene == "no-start" && !strings.Contains(events(), "PreInvocation rules true") {
		t.Fatal("missing startup context", events())
	}
	if strings.Count(events(), "REVIEW") != 1 || strings.Count(events(), "PASTED true") != 1 || scene != "clear" && strings.Count(events(), "INPUT ") != 2 || strings.Contains(events(), "ERROR") {
		t.Fatal(events())
	}
}
