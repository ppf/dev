//go:build integration

package integration

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dev todo show draws a boss's ask with its options and answers it by number, and opens it answered as Done; it refuses
// an item that reads otherwise or isn't there. The view runs in a pane as it does in its popup (the guard set), as a detached server has no client to
// pop up on.
func TestTodoShow(t *testing.T) {
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+filepath.Join(t.TempDir(), "state"))
	dev := askingBoss(t, s)
	user := []string{"TMUX_PANE=", "CLAUDECODE="}

	if _, err := dev(user, "todo", "show", "--question", "Another?", "boss-a", "1"); err == nil || !strings.Contains(string(err.(*exec.ExitError).Stderr), `is "Merge #148?" now, not "Another?"`) {
		t.Errorf("❌ show with a changed question: %v, want refused", err)
	}
	if _, err := dev(user, "todo", "show", "boss-a", "2"); err == nil || !strings.Contains(string(err.(*exec.ExitError).Stderr), "has no item #2, open or ticked in the last day") {
		t.Errorf("❌ show of no item: %v, want refused", err)
	}

	// --print: the item as text, no popup, as the manager checks a note from a Claude pane
	if out, err := dev([]string{"TMUX_PANE=", "CLAUDECODE=1"}, "todo", "show", "--print", "boss-a", "1"); err != nil ||
		out != "1\t☐\tMerge #148?\toptions: Merge | ships today (Recommended) · Wait\n    - CI green\n" {
		t.Errorf("❌ show --print = %q, %v", out, err)
	}

	s.T("new-window", "-t", "=boss-a:", "-e", "DEV_TODO_SHOW_IN_POPUP=1", "-e", "CLAUDECODE=1", "-e", "DEV_AGENT=claude", devBin, "todo", "show", "boss-a", "1")
	view := s.T("display", "-t", "=boss-a:2", "-p", "#{pane_id}")
	waitFor(t, "the view drawn", func() bool {
		return strings.Contains(s.T("capture-pane", "-p", "-t", view), "1-2 answer")
	})
	shown := s.T("capture-pane", "-p", "-t", view)
	for _, want := range []string{"a #1 · To do", "Merge #148?", "CI green", "▸ 1  ★ Merge", "ships today", "2    Wait", "m    In your own words…", "status  decide"} {
		if !strings.Contains(shown, want) {
			t.Errorf("❌ %q missing:\n%s", want, shown)
		}
	}
	s.T("send-keys", "-t", view, "2")
	waitFor(t, "#1 answered", func() bool {
		out, _ := dev(user, "todo", "--all", "--json")
		return strings.Contains(out, `"answer": "Wait"`)
	})
	// Answered, it opens as Done, to reopen
	s.T("new-window", "-t", "=boss-a:", "-e", "DEV_TODO_SHOW_IN_POPUP=1", "-e", "CLAUDECODE=1", "-e", "DEV_AGENT=claude", devBin, "todo", "show", "boss-a", "1")
	done := s.T("display", "-t", "=boss-a:3", "-p", "#{pane_id}")
	waitFor(t, "the answered item drawn", func() bool {
		out := s.T("capture-pane", "-p", "-t", done)
		return strings.Contains(out, "a #1 · Done") && strings.Contains(out, "r  Reopen")
	})
	if _, err := dev(user, "todo", "show", "nobody", "1"); err == nil || !strings.Contains(string(err.(*exec.ExitError).Stderr), "nobody has no to do list (dev todo --all prints") {
		t.Errorf("❌ show of no list: %v, want refused", err)
	}

	// In its popup, an error before the view starts stays on screen until a key
	s.T("new-window", "-t", "=boss-a:", "-e", "DEV_TODO_SHOW_IN_POPUP=1", "-e", "CLAUDECODE=1", "-e", "DEV_AGENT=claude", devBin, "todo", "show", "boss-a", "9")
	failed := s.T("display", "-t", "=boss-a:4", "-p", "#{pane_id}")
	waitFor(t, "the error kept", func() bool {
		out := s.T("capture-pane", "-p", "-t", failed)
		return strings.Contains(out, "has no item #9") && strings.Contains(out, "Press enter to close")
	})
}

// Start and Overrule in the item popup act as the user, though the popup's pane carries an agent's marks.
func TestTodoShowStartOverrule(t *testing.T) {
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+filepath.Join(t.TempDir(), "state"))
	dev := askingBoss(t, s)
	boss := []string{"TMUX_PANE=" + s.T("display", "-t", "=boss-a:", "-p", "#{pane_id}"), "CLAUDECODE=1"}
	for _, argv := range [][]string{
		{"todo", "add", "--no-details", "Deploy the fix"},
		{"todo", "ask", "Re-run CI?", "--type", "local_check", "--option", "Re-run (Recommended)", "--option", "Look first", "--knew", "CI timed out", "--decided", "known flake", "--basis", "agreed retry", "--unless", "fails twice", "--details", "x"},
	} {
		if _, err := dev(boss, argv...); err != nil {
			t.Fatalf("❌ %v: %s", argv, err.(*exec.ExitError).Stderr)
		}
	}
	for _, c := range []struct{ id, shown, key, want string }{
		{"2", "s  Start", "s", `"status": "starting"`},
		{"3", "Look first", "2", `"answer": "Look first"`},
	} {
		view := s.T("new-window", "-P", "-F", "#{pane_id}", "-t", "=boss-a:", "-e", "DEV_TODO_SHOW_IN_POPUP=1", "-e", "CLAUDECODE=1", "-e", "DEV_AGENT=claude", devBin, "todo", "show", "boss-a", c.id)
		waitFor(t, "#"+c.id+" drawn", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", view), c.shown) })
		s.T("send-keys", "-t", view, c.key)
		waitFor(t, "#"+c.id+" "+c.want, func() bool {
			out, _ := dev([]string{"TMUX_PANE=", "CLAUDECODE="}, "todo", "--all", "--json")
			return strings.Contains(out, c.want)
		})
	}
}

// The detached server has no client to open a popup on.
func TestTodoShowWithoutTerminal(t *testing.T) {
	s := newServer(t, "set -g @dev_restored 1\nset -g @resurrect-dir "+shellQuote(t.TempDir())+"\nset -g @dev_notify off\n",
		"DEV_PROOF=1", "XDG_STATE_HOME="+filepath.Join(t.TempDir(), "state"))
	dev := askingBoss(t, s)
	out, err := dev([]string{"TMUX_PANE=", "CLAUDECODE="}, "todo", "show", "boss-a", "1")
	if want := "1\t☐\tMerge #148?\toptions: Merge | ships today (Recommended) · Wait\n    - CI green\n"; err != nil || out != want {
		t.Errorf("show without a terminal = %q, %v, want %q", out, err, want)
	}
}

// askingBoss starts boss session boss-a on s, its list holding ask #1 "Merge #148?", and returns dev run against s.
func askingBoss(t *testing.T, s *server) func(env []string, argv ...string) (string, error) {
	t.Helper()
	tmp := t.TempDir()
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	s.T("new-session", "-d", "-s", "boss-a", "-x", "120", "-y", "40", "bash", script, "", filepath.Join(tmp, "boss-a.log"))
	s.T("set-option", "-t", "=boss-a:", "@dev_herd", "1")
	pane := s.T("display", "-t", "=boss-a:", "-p", "#{pane_id}")
	dev := func(env []string, argv ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv(env...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return string(out), &exec.ExitError{Stderr: []byte(stderr.String())}
		}
		return string(out), nil
	}
	reg := exec.Command(devBin, "state", "idle")
	reg.Env = s.scriptEnv("TMUX_PANE=" + pane)
	reg.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart"}`)
	if out, err := reg.CombinedOutput(); err != nil {
		t.Fatalf("❌ register boss-a: %v %s", err, out)
	}
	boss := []string{"TMUX_PANE=" + pane, "CLAUDECODE=1"}
	if _, err := dev(boss, "todo", "ask", "Merge #148?", "--option", "Merge | ships today (Recommended)", "--option", "Wait", "--context", "CI green"); err != nil {
		t.Fatal(err)
	}
	return dev
}

// A worker's refused dev todo hints at show --print, which reads its boss's item; with no boss there is no hint.
func TestTodoShowFromWorker(t *testing.T) {
	s := newServer(t, "set -g @dev_notify off\n", "XDG_STATE_HOME="+filepath.Join(t.TempDir(), "state"))
	dev := askingBoss(t, s)
	worker := func(name, starter string) []string {
		s.T("new-session", "-d", "-s", name, "sleep 600")
		s.T("set-option", "-t", "="+name+":", "@dev_started_by", starter)
		return []string{"TMUX_PANE=" + s.T("display", "-t", "="+name+":", "-p", "#{pane_id}"), "CLAUDECODE=1"}
	}
	refused := func(env []string, argv ...string) string {
		t.Helper()
		_, err := dev(env, argv...)
		e, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("❌ dev %s: %v, want refused", strings.Join(argv, " "), err)
		}
		return string(e.Stderr)
	}
	w, plain := worker("a-fix", "boss-a"), worker("b-fix", "$0")
	const hint = "dev todo show --print boss-a <n>"
	for _, argv := range [][]string{{"todo"}, {"todo", "done", "1"}, {"todo", "show", "1"}} {
		if got := refused(w, argv...); !strings.Contains(got, hint) {
			t.Errorf("❌ dev %s: %q, want %q", strings.Join(argv, " "), got, hint)
		}
		if got := refused(plain, argv...); strings.Contains(got, "--print") {
			t.Errorf("❌ dev %s with no boss: %q, want no hint", strings.Join(argv, " "), got)
		}
	}
	// From the boss's own pane its name; with --boss, that boss
	boss := []string{"TMUX_PANE=" + s.T("display", "-t", "=boss-a:", "-p", "#{pane_id}"), "CLAUDECODE=1"}
	if got := refused(boss, "todo", "show", "1"); !strings.Contains(got, hint) {
		t.Errorf("❌ show 1 from the boss: %q, want %q", got, hint)
	}
	if got := refused(boss, "todo", "show", "--boss", "boss-b", "1"); !strings.Contains(got, "dev todo show --print boss-b <n>") {
		t.Errorf("❌ show --boss boss-b 1: %q, want boss-b named", got)
	}
	if out, err := dev(w, "todo", "show", "--print", "boss-a", "1"); err != nil || !strings.HasPrefix(out, "1\t☐\tMerge #148?") || !strings.Contains(out, "CI green") {
		t.Errorf("❌ show --print from a worker = %q, %v", out, err)
	}
}

// dev todo show's and board's popups have the terminal's colours the views are drawn for, not tmux's popup-style:
// with a light client theme that is mid grey (gray45), on which the views' dim text can't be read.
func TestTodoPopupColours(t *testing.T) {
	const rgb = "set -as terminal-features ',*:RGB'\n"
	in := newServer(t, rgb+"set -g theme light\nset -g escape-time 0\nset -g @dev_notify off\n", "XDG_STATE_HOME="+filepath.Join(t.TempDir(), "state"))
	dev := askingBoss(t, in)
	out := newServer(t, rgb)
	out.T("new-session", "-d", "-s", "out", "-x", "160", "-y", "40")
	out.T("send-keys", "-t", "out", "TMUX= tmux -L "+in.socket+" attach -t boss-a", "Enter")
	var client string
	waitFor(t, "the client attached", func() bool { client, _ = in.Try("list-clients", "-F", "#{client_name}"); return client != "" })
	grey := "48;2;115;115;115m"
	// Each popup's own text, so a redraw still showing the last one isn't taken for the next
	for _, c := range []struct {
		argv []string
		mark string
	}{
		{[]string{"todo", "show", "--client", client, "boss-a", "1"}, "a #1 · To do"},
		{[]string{"todo", "board", "--client", client}, "TO DO board"},
	} {
		done := make(chan error, 1)
		go func() { _, err := dev([]string{"TMUX_PANE=", "CLAUDECODE="}, c.argv...); done <- err }()
		waitFor(t, c.argv[1]+" popup drawn", func() bool {
			return strings.Contains(out.T("capture-pane", "-p", "-t", "out"), c.mark)
		})
		if screen := out.T("capture-pane", "-e", "-p", "-t", "out"); strings.Contains(screen, grey) {
			t.Errorf("❌ %s popup on popup-style's grey:\n%s", c.argv[1], screen)
		}
		out.T("send-keys", "-t", "out", "Escape")
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("❌ %s: %v", c.argv[1], err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("❌ %s popup still open after esc", c.argv[1])
		}
	}
}

// Even when the tmux server environment carries both bot markers (and other agent markers),
// user-launched item and board popups clear those markers in the popup subprocess and render cleanly,
// while direct commands run with a bot marker remain refused by the bot access gate.
func TestTodoPopupClearsServerAgentMarkers(t *testing.T) {
	in := newServer(t, "set -g escape-time 0\nset -g @dev_notify off\n",
		"XDG_STATE_HOME="+filepath.Join(t.TempDir(), "state"))
	dev := askingBoss(t, in)
	in.T("set-environment", "-g", "OPENBOT_AGENT_PROCESS", "1")
	in.T("set-environment", "-g", "DEV_BOT_PROCESS", "1")
	in.T("set-environment", "-g", "CLAUDECODE", "1")
	in.T("set-environment", "-g", "DEV_AGENT", "agy")
	out := newServer(t, "")
	out.T("new-session", "-d", "-s", "out", "-x", "160", "-y", "40")
	out.T("send-keys", "-t", "out", "TMUX= tmux -L "+in.socket+" attach -t boss-a", "Enter")
	var client string
	waitFor(t, "the client attached", func() bool { client, _ = in.Try("list-clients", "-F", "#{client_name}"); return client != "" })

	// Direct commands from a bot process must still be refused.
	for _, marker := range []string{"OPENBOT_AGENT_PROCESS=1", "DEV_BOT_PROCESS=1"} {
		for _, argv := range [][]string{
			{"todo", "show", "--client", client, "boss-a", "1"},
			{"todo", "board", "--client", client},
		} {
			_, err := dev([]string{"TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=", "DEV_BOT_PROCESS=", marker}, argv...)
			if err == nil || !strings.Contains(string(err.(*exec.ExitError).Stderr), "bot callers may only use dev bot") {
				t.Errorf("❌ direct %s %v: err = %v, want bot access refusal", marker, argv, err)
			}
		}
	}

	// Clean user-launched popups render even though the tmux server has both bot markers set.
	user := []string{"TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=", "DEV_BOT_PROCESS="}
	for _, c := range []struct {
		argv []string
		mark string
	}{
		{[]string{"todo", "show", "--client", client, "boss-a", "1"}, "a #1 · To do"},
		{[]string{"todo", "board", "--client", client}, "TO DO board"},
	} {
		done := make(chan error, 1)
		go func() { _, err := dev(user, c.argv...); done <- err }()
		waitFor(t, c.argv[1]+" popup drawn with server markers", func() bool {
			return strings.Contains(out.T("capture-pane", "-p", "-t", "out"), c.mark)
		})
		out.T("send-keys", "-t", "out", "Escape")
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("❌ %s: %v", c.argv[1], err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("❌ %s popup still open after esc", c.argv[1])
		}
	}
}
