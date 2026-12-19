//go:build integration

package closelist

import (
	"encoding/base64"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// A kill queues `<this binary> resurrect snapshot` on the server: the test binary must not run its tests again.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "resurrect" {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func box(typed string) string {
	return "printf '" + rule + "❯ " + typed + "\n" + rule + "'; exec sleep 300"
}

func socketName(name string) string { return fmt.Sprintf("close-list-%s-%d", name, os.Getpid()) }

// private starts a server of the test's own with a manager in root, and returns its client and a Run that fails the test.
func private(t *testing.T, name, dir, root string) (*tmux.Client, func(args ...string) string) {
	t.Helper()
	sidebar.BossEnding = inbox.BossClosing
	t.Cleanup(func() { sidebar.BossEnding = nil })
	c := tmux.NewIsolated(socketName(name), "/dev/null", "DEV_PROOF=1")
	run := func(args ...string) string {
		t.Helper()
		out, err := c.Run(args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	run("new-session", "-d", "-s", "manager", "-c", root, box(""))
	t.Cleanup(func() {
		if _, err := c.Run("kill-server"); err != nil {
			t.Error(err)
		}
	})
	run("set-option", "-g", "@resurrect-dir", filepath.Join(dir, "resurrect"))
	run("set-option", "-g", "base-index", "1")
	run("move-window", "-s", "manager:0", "-t", "manager:1")
	return c, run
}

// attach attaches a client to session on the server of private(name) and returns what takes it off again.
func attach(t *testing.T, name, session string, c *tmux.Client) (leave func()) {
	t.Helper()
	attached := func() string {
		out, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(session), "#{session_attached}")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	wait := func(want string) {
		for end := time.Now().Add(10 * time.Second); attached() != want; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %s clients, want %s", session, attached(), want)
			}
		}
	}
	// A control client is one as any other
	client := exec.Command("tmux", "-L", socketName(name), "-f", "/dev/null", "-C", "attach-session", "-t", tmux.SessionTarget(session))
	client.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "TMUX") })
	stdin, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	wait("1")
	return func() {
		if attached() != "1" {
			t.Errorf("%s: the user's client was taken off it", session)
		}
		_ = stdin.Close()
		_ = client.Wait()
		wait("0")
	}
}

// rested marks session name's pane an agent at rest for an hour at at, with options over that.
func rested(t *testing.T, run func(args ...string) string, name string, at time.Time, options ...string) {
	t.Helper()
	// A pane counts as an agent's once its command is the agent's: Tick must not see the shell before its exec
	ready := func() bool {
		return run("display-message", "-p", "-t", name, "#{pane_current_command}") == "sleep" &&
			strings.Contains(run("capture-pane", "-p", "-t", name), "❯")
	}
	for deadline := time.Now().Add(10 * time.Second); !ready(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("pane of %s never ran sleep with its prompt on screen", name)
		}
	}
	stamp := func(d time.Duration) string { return strconv.FormatInt(at.Add(d).Unix(), 10) }
	options = append([]string{"@agent_cmd", "sleep", "@agent_state", "idle", "@agent_since", stamp(-time.Hour), "@agent_prompts", "1",
		"@agent_prompt_at", stamp(-2 * time.Hour), "@agent_background", "0", "@agent_session", "conversation-" + name}, options...)
	for i := 0; i < len(options); i += 2 {
		run("set-option", "-p", "-t", name, options[i], options[i+1])
	}
}

// On a private server: the dry run lists and closes nothing; with the switch on a finished worker and a finished boss
// are closed, once, and every session something holds stays.
func TestPrivateCloseList(t *testing.T) {
	dir := isolate(t)
	wt := checkout(t)
	root := t.TempDir()
	c, run := private(t, "list", dir, root)
	// After the sessions are made: a tick from before a session started says nothing of it
	at := time.Now().Add(time.Minute)
	stamp := func(d time.Duration) string { return strconv.FormatInt(at.Add(d).Unix(), 10) }
	// Each worker but the first is held by one thing
	workers := map[string][]string{
		"finished":   nil,
		"waiting":    {"@dev_wait_until", stamp(2 * time.Hour), "@dev_wait_reason", "CI"},
		"limited":    {"@dev_limit_stopped", "1"},
		"background": {"@agent_background", "2"},
		"prompted":   {"@agent_prompt_at", stamp(time.Minute)},
		"unknown":    {"@agent_session", ""},
		"typed":      nil,
		"open":       nil,
		"dirty":      nil,
		"laid-out":   nil,
		"opened":     nil,
		"job":        nil,
		"window":     nil,
	}
	want := map[string]string{"manager": "manager has its own rules", "manual": "started by hand", "boss-test": "has workers",
		"boss-done": "idle and finished", "finished": "idle and finished", "waiting": "planned wait", "limited": "usage limit",
		"background": "background task or monitor", "prompted": reworked, "unknown": "conversation id unknown",
		"typed": "typed text", "open": "item #", "dirty": "uncommitted files", "laid-out": "idle and finished",
		"opened": "opened before", "job": "a job in one of its shells", "window": "a window or pane that isn't dev's own"}
	// A worker's item needs its boss
	for _, name := range append([]string{"manager", "boss-test", "boss-done", "manual"}, slices.Sorted(maps.Keys(workers))...) {
		cwd, typed := root, ""
		if _, worker := workers[name]; worker && name != "finished" {
			cwd = filepath.Join(filepath.Dir(wt), name)
			git(t, wt, "worktree", "add", "-b", name, cwd)
		} else if worker {
			cwd = wt
		}
		if name == "typed" {
			typed = "draft"
		}
		if name != "manager" {
			// No echo: keys sent to it stay off its screen
			run("new-session", "-d", "-s", name, "-c", cwd, "stty -echo; "+box(typed))
		}
		rested(t, run, name, at, workers[name]...)
		switch {
		case strings.HasPrefix(name, "boss-"):
			run("set-option", "-t", name, "@dev_started_by", "manager")
			run("set-option", "-t", name, "@dev_herd", "1")
		case name == "manager":
			run("set-option", "-t", name, "@dev_herd", "1")
		case name != "manual":
			run("set-option", "-t", name, "@dev_started_by", "boss-test")
			addItem(t, c, "boss-test", name, name != "open", "", at)
		}
	}
	write(t, filepath.Join(filepath.Dir(wt), "dirty", "new.go"), "uncommitted")
	// As dev agent start lays a worker out: panes of its own beside the agent and in a second window
	for name, made := range map[string]string{"laid-out": "sleep", "opened": "sleep", "job": sidebar.MadeShell, "window": ""} {
		for _, add := range [][]string{{"split-window", "-d", "-t", name}, {"new-window", "-d", "-t", name}} {
			pane := run(append(add, "-PF", "#{pane_id}", "exec sleep 300")...)
			if made != "" {
				run("set-option", "-p", "-t", pane, sidebar.OptMade, made)
			}
		}
	}
	attach(t, "list", "opened", c)()
	// What dev gives them has passwords in it, the worker's a prompt of its boss's, the boss's keys from outside tmux
	paneOf := func(name string) string { return run("display-message", "-p", "-t", name, "#{pane_id}") }
	t.Setenv("TMUX", "socket,"+run("display-message", "-p", "#{pid}")+",0")
	t.Setenv("TMUX_PANE", paneOf("boss-test"))
	secrets := []string{"prompt-hunter2;", "keys-hunter3"}
	if err := control.MarkSent(c, paneOf("finished"), secrets[0]); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX_PANE", "")
	if err := control.SendText(c, paneOf("boss-done"), secrets[1]); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"finished", "boss-done"} {
		// As old as its last prompt
		run("set-option", "-p", "-t", name, control.OptSent, stamp(-2*time.Hour)+"000000000")
	}
	noSecret := func(when string) {
		t.Helper()
		err := filepath.WalkDir(filepath.Dir(dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			for _, secret := range secrets {
				if strings.Contains(string(data), secret) || strings.Contains(string(data), base64.StdEncoding.EncodeToString([]byte(secret))) {
					t.Errorf("%s: %s holds the sent text %q", when, filepath.Base(path), secret)
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sessions := func() string { return strings.Join(strings.Fields(run("list-sessions", "-F", "#{session_name}")), " ") }
	logged := func(verdict string) []string {
		data, err := os.ReadFile(filepath.Join(dir, "close-list.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for line := range strings.Lines(string(data)) {
			if strings.Contains(line, `"verdict":"`+verdict+`"`) {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
		return lines
	}
	all := sessions()

	// The default, a dry run
	for _, ts := range []time.Time{at, at.Add(Interval)} {
		if err := Tick(c, ts); err != nil {
			t.Fatal(err)
		}
	}
	list, err := List(c, at.Add(Interval))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		t.Log("dry run:", r.Session, "|", r.Verdict, "|", r.Reason)
		if !strings.HasPrefix(r.Reason, want[r.Session]) {
			t.Errorf("%s: want %s", r.Session, want[r.Session])
		}
		delete(want, r.Session)
	}
	if len(want) != 0 {
		t.Errorf("lost %v", want)
	}
	if now := sessions(); now != all || len(logged(closing)) != 0 {
		t.Fatalf("the dry run closed something: %s", now)
	}
	noSecret("dry run")

	// Switched on: twice, the second finds nothing more
	write(t, filepath.Join(dir, "config.toml"), `auto_close = "on"`)
	for _, ts := range []time.Time{at.Add(2 * Interval), at.Add(3 * Interval)} {
		if err := Tick(c, ts); err != nil {
			t.Fatal(err)
		}
	}
	left := strings.Join(slices.DeleteFunc(strings.Fields(all), func(name string) bool { return name == "finished" || name == "boss-done" || name == "laid-out" }), " ")
	if now := sessions(); now != left {
		t.Errorf("sessions %s, want %s", now, left)
	}
	t.Log("left open:", sessions())
	closes := logged(closed)
	for _, line := range closes {
		t.Log("close log:", strings.ReplaceAll(line, filepath.Dir(dir), "<state>"))
	}
	if text := strings.Join(closes, "\n"); len(closes) != 3 || len(logged(closing)) != 3 || len(logged(notClosed)) != 0 ||
		!strings.Contains(text, `"resume":"claude --resume conversation-finished"`) || !strings.Contains(text, `"by":"boss-test","kind":"prompt","length":15}`) ||
		!strings.Contains(text, `"by":"dev","kind":"keys","length":12}`) ||
		!strings.Contains(text, `"resume":"claude --resume conversation-boss-done"`) || strings.Contains(text, `"left"`) {
		t.Errorf("close log: %q, not closed: %q", closes, logged(notClosed))
	}
	noSecret("closed")
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Errorf("the closed worker's worktree: %v", err)
	}
	if left := git(t, filepath.Join(filepath.Dir(wt), "dirty"), "branch", "--list", "test", "laid-out"); left != "" {
		t.Errorf("the closed workers' branches: %s", left)
	}
	records, bad, err := sidebar.Records()
	if err != nil || bad != nil || len(records) != 3 {
		t.Fatalf("archive records %+v, %v, %v", records, bad, err)
	}
	for _, r := range records {
		if r.Conversation != "conversation-"+r.Session || !strings.Contains(r.Note, "closed by dev itself") {
			t.Errorf("record %+v", r)
		}
	}
	file, err := inbox.LastSessionPath(run("display-message", "-p", "#{socket_path}"), "boss-done")
	if err != nil {
		t.Fatal(err)
	}
	if text, err := os.ReadFile(file); err != nil || !strings.Contains(string(text), "boss-done") {
		t.Errorf("the closed boss's last-session file: %v", err)
	}
	git(t, filepath.Join(filepath.Dir(wt), "dirty"), "rev-parse", "HEAD")
}

// A prompt that comes after the close's last check finds the kill itself refused: the worker and the boss stay, the
// worktree and its branch too, and nothing says they were closed.
func TestPrivateGuardRefuses(t *testing.T) {
	dir := isolate(t)
	wt := checkout(t)
	root := t.TempDir()
	c, run := private(t, "guard", dir, root)
	at := time.Now().Add(time.Minute)
	for _, name := range []string{"manager", "boss-test", "boss-done", "finished"} {
		switch name {
		case "manager":
		case "finished":
			run("new-session", "-d", "-s", name, "-c", wt, box(""))
			run("set-option", "-t", name, "@dev_started_by", "boss-test")
			addItem(t, c, "boss-test", name, true, "", at)
		default:
			run("new-session", "-d", "-s", name, "-c", root, box(""))
			run("set-option", "-t", name, "@dev_started_by", "manager")
		}
		if name != "finished" {
			run("set-option", "-t", name, "@dev_herd", "1")
		}
		rested(t, run, name, at)
	}
	sessions := func() string { return strings.Join(strings.Fields(run("list-sessions", "-F", "#{session_name}")), " ") }
	all := sessions()
	for _, ts := range []time.Time{at, at.Add(Interval)} {
		if err := Tick(c, ts); err != nil {
			t.Fatal(err)
		}
	}
	h, err := read(filepath.Join(dir, "close-list.json"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := inspect(c, at.Add(2*Interval), h, func(Result) {})
	if err != nil {
		t.Fatal(err)
	}
	var tried []string
	for _, r := range rows {
		if r.Verdict != would {
			continue
		}
		tried = append(tried, r.Session)
		for _, arrival := range []struct {
			name   string
			arrive func() (leave func())
		}{
			{"a prompt", func() func() {
				run("set-option", "-p", "-t", r.agent.Pane, "@agent_prompts", "2")
				return func() { run("set-option", "-p", "-t", r.agent.Pane, "@agent_prompts", "1") }
			}},
			{"a prompt dev pastes, not counted yet", func() func() {
				run("set-option", "-p", "-t", r.agent.Pane, control.OptSent, "1")
				return func() { run("set-option", "-p", "-u", "-t", r.agent.Pane, control.OptSent) }
			}},
			{"keys dev sends, which no hook counts", func() func() {
				if err := control.SendText(c, r.agent.Pane, ""); err != nil {
					t.Fatal(err)
				}
				return func() { run("set-option", "-p", "-u", "-t", r.agent.Pane, control.OptSent) }
			}},
			{"a window", func() func() {
				id := run("new-window", "-d", "-t", r.Session, "-PF", "#{window_id}", "exec sleep 300")
				return func() { run("kill-window", "-t", id) }
			}},
			// Last: a client that was there once is seen too
			{"the user", func() func() { return attach(t, "guard", r.Session, c) }},
		} {
			// The second check is the last one before the kill
			checks, leave := 0, func() {}
			last := func() error {
				if checks++; checks == 2 {
					leave = arrival.arrive()
				}
				return nil
			}
			var done control.Closed
			unasked := control.Unasked{Rest: r.rest, Last: func(kill func() error) error { return kill() }}
			if r.agent.Boss {
				_, err = control.CloseBossRested(c, r.owner, r.agent, unasked, last)
			} else {
				done, err = control.CloseRested(c, r.owner, r.agent, unasked, last)
			}
			t.Log("guard:", r.Session, "|", arrival.name, "|", err)
			if err == nil || !strings.Contains(err.Error(), "still there after kill-session") || done.Killed || done.Branch != "" || checks != 2 {
				t.Errorf("%s, %s: closed %+v after %d checks: %v", r.Session, arrival.name, done, checks, err)
			}
			if now := sessions(); now != all {
				t.Fatalf("%s: sessions %s, want %s", arrival.name, now, all)
			}
			leave()
		}
	}
	if got := strings.Join(tried, " "); got != "boss-done finished" {
		t.Fatalf("tried to close %q", got)
	}
	if now := sessions(); now != all {
		t.Errorf("sessions %s, want %s", now, all)
	}
	if git(t, wt, "rev-parse", "--abbrev-ref", "HEAD") != "test" {
		t.Error("the worker's branch is gone")
	}
	if records, bad, err := sidebar.Records(); err != nil || bad != nil || len(records) != 0 {
		t.Errorf("archive records %+v, %v, %v", records, bad, err)
	}
	store, err := todo.ForPane(c, tmux.SessionTarget("boss-done"))
	if err != nil {
		t.Fatal(err)
	}
	// Its later close writes the file anew
	if start, unwritten, err := store.SessionStart(); err != nil || start == 0 || !unwritten {
		t.Errorf("the boss's last-session file counts as written: start %d, unwritten %v, %v", start, unwritten, err)
	}
}

// What comes after the last recheck stops the close while the lists, the inboxes and the switch still say so; what comes
// after the kill costs the session, never work: the worktree and its branch stay as they were left, and the log says it.
func TestPrivateLateArrivals(t *testing.T) {
	dir := isolate(t)
	wt := checkout(t)
	root := t.TempDir()
	c, run := private(t, "late", dir, root)
	at := time.Now().Add(time.Minute)
	socket := run("display-message", "-p", "#{socket_path}")
	config := filepath.Join(dir, "config.toml")
	tree := func(name string) string { return filepath.Join(filepath.Dir(wt), name) }
	note := func(boss, worker string) {
		if err := inbox.AddPendingNote(socket, boss, inbox.Note{Worker: worker, Kind: inbox.Finished, Text: "late"}); err != nil {
			t.Fatal(err)
		}
	}
	arrivals := []struct {
		name   string
		killed bool // it comes after the kill
		arrive func()
		want   string // the reason the close is refused for, or what is left
		check  func() // of what must not be lost
	}{
		{"switch", false, func() { write(t, config, `auto_close = "list"`) }, "switched off", nil},
		{"note", false, func() { note("boss-test", "note") }, "undelivered note", nil},
		{"item", false, func() { addItem(t, c, "boss-test", "item", false, "", at) }, "its items changed during check", nil},
		{"boss-done", false, func() { note("boss-done", "") }, "undelivered note", nil},
		{"edit", true, func() { write(t, filepath.Join(tree("edit"), "file"), "late") }, "uncommitted changes", func() {
			if text, err := os.ReadFile(filepath.Join(tree("edit"), "file")); err != nil || string(text) != "late" {
				t.Errorf("the late edit: %q, %v", text, err)
			}
		}},
		{"new", true, func() { write(t, filepath.Join(tree("new"), "late"), "late") }, "untracked files", func() {
			if _, err := os.Stat(filepath.Join(tree("new"), "late")); err != nil {
				t.Error(err)
			}
		}},
		{"result", true, func() { write(t, filepath.Join(tree("result"), "RESULT.md"), "newer") }, "changed after it was copied", func() {
			if text, err := os.ReadFile(filepath.Join(tree("result"), "RESULT.md")); err != nil || string(text) != "newer" {
				t.Errorf("the later result: %q, %v", text, err)
			}
			if text, err := os.ReadFile(filepath.Join(dir, "results", "result", "RESULT.md")); err != nil || string(text) != "first" {
				t.Errorf("the copied result: %q, %v", text, err)
			}
		}},
		{"commit", true, func() { git(t, tree("commit"), "commit", "--allow-empty", "-m", "late") }, "got a commit", func() {
			if got := git(t, root, "-C", wt, "log", "-1", "--format=%s", "commit"); got != "late" {
				t.Errorf("the branch is at %q", got)
			}
		}},
	}
	names := []string{"manager", "boss-test"}
	for _, a := range arrivals {
		names = append(names, a.name)
	}
	for _, name := range names {
		starter := "boss-test"
		if strings.HasPrefix(name, "boss-") || name == "manager" {
			starter = "manager"
		}
		if name != "manager" {
			cwd := root
			if starter == "boss-test" {
				cwd = tree(name)
				git(t, wt, "worktree", "add", "-b", name, cwd)
			}
			run("new-session", "-d", "-s", name, "-c", cwd, box(""))
			run("set-option", "-t", name, "@dev_started_by", starter)
		}
		if starter == "manager" {
			run("set-option", "-t", name, "@dev_herd", "1")
		} else {
			addItem(t, c, "boss-test", name, true, "", at)
		}
		rested(t, run, name, at)
	}
	write(t, filepath.Join(tree("result"), "RESULT.md"), "first")
	for _, ts := range []time.Time{at, at.Add(Interval)} {
		if err := Tick(c, ts); err != nil {
			t.Fatal(err)
		}
	}
	h, err := read(filepath.Join(dir, "close-list.json"))
	if err != nil {
		t.Fatal(err)
	}
	later := at.Add(2 * Interval)
	rows, err := inspect(c, later, h, func(Result) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range arrivals {
		i := slices.IndexFunc(rows, func(r observation) bool { return r.Session == a.name })
		if rows[i].Verdict != would {
			t.Errorf("%s: %+v", a.name, rows[i].Result)
			continue
		}
		write(t, config, `auto_close = "on"`)
		checks, tried, arrived := 0, false, false
		late := tmux.NewFake(func(args []string) (string, error) {
			if tried = tried || args[0] == "if-shell"; tried && args[0] == "has-session" && a.killed && !arrived {
				arrived = true
				a.arrive()
			}
			out, err := c.Run(args...)
			// The last thing a recheck reads; the second one is the last before the kill
			if strings.HasPrefix(args[len(args)-1], "#{session_last_attached}/") {
				if checks++; checks == 2 && !a.killed {
					arrived = true
					a.arrive()
				}
			}
			return out, err
		})
		var lines []logLine
		if err := rows[i].close(late, later, h, func(l logLine) error { lines = append(lines, l); return nil }); (err != nil) != a.killed {
			t.Errorf("%s: %v", a.name, err)
		}
		if len(lines) != 2 || !arrived || tried != a.killed {
			t.Errorf("%s: arrived %v, kill tried %v, log %+v", a.name, arrived, tried, lines)
			continue
		}
		_, err := c.Run("has-session", "-t", tmux.SessionTarget(a.name))
		if !a.killed {
			t.Log("late:", a.name, "| open |", lines[1].Reason)
			if err != nil || lines[1].Verdict != notClosed || lines[1].Reason != a.want && lines[1].Reason != "refused: "+a.want {
				t.Errorf("%s: %v, log %+v", a.name, err, lines[1])
			}
			continue
		}
		t.Log("late:", a.name, "| closed |", strings.ReplaceAll(strings.ReplaceAll(lines[1].Left, filepath.Dir(wt), "<worktrees>"), filepath.Dir(dir), "<state>"))
		if err == nil || lines[1].Verdict != closed || !strings.Contains(lines[1].Left, a.want) || !strings.Contains(lines[1].Left, "remain") {
			t.Errorf("%s: %v, log %+v", a.name, err, lines[1])
		}
		if got := git(t, tree(a.name), "rev-parse", "--abbrev-ref", "HEAD"); got != a.name {
			t.Errorf("%s: its worktree is on %s", a.name, got)
		}
		a.check()
	}
}
