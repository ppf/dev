//go:build integration

package integration

import (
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
	"github.com/ppf/dev/internal/tmux"
)

// notifyRig runs dev state with a PATH of only a tmux link, a fake terminal-notifier that logs its
// arguments, and /usr/bin:/bin, so no real notifier on the machine can fire.
type notifyRig struct {
	s   *server
	log string
	bin string // tmux link + fake terminal-notifier
}

func newNotifyRig(t *testing.T, s *server) *notifyRig {
	return newNotifyRigThen(t, s, "")
}

// newNotifyRigThen's fake notifier runs then after logging.
func newNotifyRigThen(t *testing.T, s *server, then string) *notifyRig {
	t.Helper()
	tmp := t.TempDir()
	r := &notifyRig{s: s, log: filepath.Join(tmp, "notes.log"), bin: filepath.Join(tmp, "bin")}
	writeStubs(t, r.bin, `{ printf '%s\037' "$@"; echo; } >> '`+r.log+`'`+"\n"+then, "terminal-notifier")
	linkTmux(t, r.bin)
	return r
}

func linkTmux(t *testing.T, dir string) {
	t.Helper()
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmuxPath, filepath.Join(dir, "tmux")); err != nil {
		t.Fatal(err)
	}
}

// state runs `dev state <state>` for pane with stdin; bin replaces the rig's PATH dir when non-empty.
func (r *notifyRig) state(t *testing.T, pane, state, stdin, bin string) string {
	t.Helper()
	if bin == "" {
		bin = r.bin
	}
	cmd := exec.Command(devBin, "state", state)
	cmd.Env = r.s.scriptEnv("TMUX_PANE="+pane, "PATH="+bin+":/usr/bin:/bin", "__CFBundleIdentifier=com.test.term")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("❌ dev state %s: %v\n%s", state, err, out)
	}
	return string(out)
}

// session starts a session with a working agent, a boss when boss is set, under the session by if any; returns its pane.
func (r *notifyRig) session(t *testing.T, name, by string, boss bool) string {
	t.Helper()
	r.s.T("new-session", "-d", "-s", name, "sleep 600")
	if boss {
		r.s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
	}
	if by != "" {
		r.s.T("set-option", "-t", "="+name+":", "@dev_started_by", by)
	}
	p := r.s.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
	r.state(t, p, "idle", sessionStart, "")
	r.state(t, p, "working", promptSubmit, "")
	return p
}

// notes waits until n notifications were logged and returns them; more than n already logged fails the test.
func (r *notifyRig) notes(t *testing.T, n int) [][]string {
	t.Helper()
	var notes [][]string
	waitFor(t, "notifications logged", func() bool {
		data, _ := os.ReadFile(r.log)
		notes = nil
		for line := range strings.Lines(string(data)) {
			notes = append(notes, strings.Split(strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\x1f"), "\x1f"))
		}
		return len(notes) >= n
	})
	if len(notes) != n {
		t.Fatalf("❌ %d notifications, want %d: %q", len(notes), n, notes)
	}
	return notes
}

func arg(note []string, flag string) string {
	if i := slices.Index(note, flag); i >= 0 && i+1 < len(note) {
		return note[i+1]
	}
	return "<no " + flag + ">"
}

const (
	needsInput = `{"hook_event_name":"Notification","title":"Permission needed","message":"Claude needs your permission to use Bash"}`
	stopped    = `{"hook_event_name":"Stop","last_assistant_message":"All tests pass."}`
	failed     = `{"hook_event_name":"StopFailure","error":"rate_limit"}`

	sessionStart = `{"hook_event_name":"SessionStart"}`
	promptSubmit = `{"hook_event_name":"UserPromptSubmit"}`
	permPrompt   = `{"hook_event_name":"Notification","notification_type":"permission_prompt","title":"Permission needed","message":"Claude needs your permission to use Bash"}`
)

// A pane no client shows notifies; non-notifying events and @dev_notify off don't, each followed by a
// sentinel that must be the next note. A missing notifier prints one stderr line and still records the state.
func TestNotifyUnwatched(t *testing.T) {
	s := newServer(t, "")
	s.T("new-session", "-d", "-s", "agents", "sleep 600")
	pane := s.T("display", "-t", "=agents:", "-p", "#{pane_id}")
	r := newNotifyRig(t, s)

	r.state(t, pane, "waiting", needsInput, "")
	n := r.notes(t, 1)[0]
	check(t, "title is the session", arg(n, "-title"), "agents")
	check(t, "subtitle", arg(n, "-subtitle"), "Permission needed")
	check(t, "message", arg(n, "-message"), "Claude needs your permission to use Bash")
	check(t, "group per server and pane", arg(n, "-group"), "dev-"+s.T("display", "-p", "#{pid}")+"-"+pane)
	tmuxLink := filepath.Join(r.bin, "tmux")
	check(t, "click switches to the pane on the test server", arg(n, "-execute"),
		tmux.ShellJoin(tmuxLink, "-S", s.socketPath(), "switch-client", "-t", pane))
	check(t, "activate from __CFBundleIdentifier", arg(n, "-activate"), "com.test.term")
	check(t, "sound on needs input", arg(n, "-sound"), "default")
	check(t, "state still recorded", s.T("show-option", "-pqv", "-t", pane, "@agent_state"), "waiting")

	r.state(t, pane, "working", `{"hook_event_name":"PostToolUse"}`, "")
	r.state(t, pane, "idle", `{"hook_event_name":"SessionStart"}`, "")
	r.state(t, pane, "idle", stopped, "")
	r.state(t, pane, "idle", failed, "")
	n = r.notes(t, 2)[1]
	check(t, "non-notifying events and Stop skipped, StopFailure notifies", arg(n, "-subtitle")+"/"+arg(n, "-message"), "Failed/rate_limit")
	check(t, "no sound on StopFailure", arg(n, "-sound"), "<no -sound>")

	s.T("set", "-g", "@dev_notify", "off")
	r.state(t, pane, "waiting", needsInput, "")
	s.T("set", "-gu", "@dev_notify")
	s.T("set", "-t", "=agents:", "@dev_notify_activate", "com.other.term")
	r.state(t, pane, "idle", `{"hook_event_name":"StopFailure","error":"overloaded"}`, "")
	n = r.notes(t, 3)[2]
	check(t, "@dev_notify off skipped, StopFailure notifies", arg(n, "-subtitle")+"/"+arg(n, "-message"), "Failed/overloaded")
	check(t, "@dev_notify_activate overrides", arg(n, "-activate"), "com.other.term")

	noNotifier := filepath.Join(t.TempDir(), "bin")
	linkTmux(t, noNotifier)
	out := r.state(t, pane, "idle", failed, noNotifier)
	if !strings.HasPrefix(out, "❌ dev state: notify: ") {
		t.Errorf("❌ missing notifier: output %q, want a ❌ dev state: notify: line", out)
	}
	check(t, "state recorded without a notifier", s.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")
}

// A focused client showing the pane's window suppresses; focus-out (as the terminal sends it) notifies.
func TestNotifyWatched(t *testing.T) {
	d := newDevServer(t, "set -g focus-events on\n")
	pane := d.T("display", "-t", "=boot:", "-p", "#{pane_id}")
	r := newNotifyRig(t, d.server)
	focused := func() bool { return strings.Contains(d.T("list-clients", "-F", "#{client_flags}"), "focused") }
	waitFor(t, "client focused", focused)

	r.state(t, pane, "waiting", needsInput, "")
	d.T("split-window", "-t", pane, "sleep 600") // another pane active, window still in view
	r.state(t, pane, "idle", `{"hook_event_name":"StopFailure","error":"split"}`, "")

	d.outer.T("send-keys", "-t", "out", "-H", "1b", "5b", "4f")
	waitFor(t, "client unfocused", func() bool { return !focused() })
	r.state(t, pane, "idle", failed, "")
	n := r.notes(t, 1)[0]
	check(t, "watched skipped, unfocused notifies", arg(n, "-message"), "rate_limit")
}

// A slow notifier doesn't hold up the hook: dev state returns, pipes closed, while it still runs.
func TestNotifyDoesNotWait(t *testing.T) {
	s := newServer(t, "")
	s.T("new-session", "-d", "-s", "agents", "sleep 600")
	pane := s.T("display", "-t", "=agents:", "-p", "#{pane_id}")
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := newNotifyRigThen(t, s, "echo $$ > '"+pidFile+"'; exec sleep 30")
	t.Cleanup(func() {
		if pid, err := os.ReadFile(pidFile); err == nil {
			exec.Command("kill", strings.TrimSpace(string(pid))).Run()
		}
	})

	start := time.Now()
	r.state(t, pane, "idle", failed, "")
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("❌ dev state took %v with a notifier that sleeps 30s", d)
	}
	r.notes(t, 1)
}

// The click command, run by sh outside tmux as terminal-notifier does, switches the attached client to the
// pane's session, window and pane.
func TestNotifyClickSwitches(t *testing.T) {
	d := newDevServer(t, "set -g focus-events on\n")
	d.T("new-session", "-d", "-s", "agents", "sleep 600")
	target := d.T("split-window", "-t", "=agents:1", "-PF", "#{pane_id}", "sleep 600")
	d.T("select-pane", "-t", "=agents:1.1")
	d.T("new-window", "-t", "=agents:", "sleep 600")
	r := newNotifyRig(t, d.server)

	r.state(t, target, "waiting", needsInput, "")
	cmd := exec.Command("/bin/sh", "-c", arg(r.notes(t, 1)[0], "-execute"))
	cmd.Env = d.tmux.Env()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("❌ click command: %v\n%s", err, out)
	}
	check(t, "client switched to the session", d.T("list-clients", "-F", "#{client_session}"), "agents")
	check(t, "window and pane selected", d.T("display", "-t", "=agents:", "-p", "#{window_index}/#{pane_id}"), "1/"+target)
}

// Only a session with no running boss directly above it notifies; one closed, crashed or with its inbox off does not count.
func TestNotifyParentHierarchy(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	s := newServer(t, "set -g base-index 1\n", "XDG_STATE_HOME="+stateDir)
	r := newNotifyRig(t, s)

	mgr := r.session(t, "manager", "", true)
	app := r.session(t, "boss-app", "manager", true)
	solo := r.session(t, "boss-solo", "", true)
	w := r.session(t, "app-w", "boss-app", false)

	// Under a running parent: boss-app and two-level worker app-w send nothing (prompt or failure).
	r.state(t, app, "waiting", permPrompt, "")
	r.state(t, app, "idle", failed, "")
	r.state(t, w, "waiting", permPrompt, "")
	r.state(t, w, "idle", failed, "")

	// Manager and parentless boss notify (also acting as sentinels for the suppressed events above).
	r.state(t, mgr, "waiting", permPrompt, "")
	notes := r.notes(t, 1)
	check(t, "first note from manager", arg(notes[0], "-title"), "manager")
	r.state(t, solo, "waiting", permPrompt, "")
	notes = r.notes(t, 2)
	check(t, "second note from parentless boss", arg(notes[1], "-title"), "boss-solo")

	// Parent has its inbox off: boss-app notifies.
	s.T("set-option", "-t", "=manager:", inbox.OptOff, "off")
	r.state(t, app, "waiting", permPrompt, "")
	notes = r.notes(t, 3)
	check(t, "parent inbox off: boss-app notifies", arg(notes[2], "-title"), "boss-app")
	s.T("set-option", "-u", "-t", "=manager:", inbox.OptOff)

	// Parent crashed (remain-on-exit leaves pane_dead=1): child notifies.
	deadBoss := r.session(t, "boss-dead", "", true)
	deadChild := r.session(t, "dead-w", "boss-dead", false)
	s.T("set-option", "-p", "-t", deadBoss, "remain-on-exit", "on")
	s.T("respawn-pane", "-k", "-t", deadBoss, "true")
	waitFor(t, "parent pane dead", func() bool { return s.T("display", "-t", deadBoss, "-p", "#{pane_dead}") == "1" })
	r.state(t, deadChild, "waiting", permPrompt, "")
	notes = r.notes(t, 4)
	check(t, "parent crashed: child notifies", arg(notes[3], "-title"), "dead-w")

	// Manager closed: boss-app notifies, while app-w (whose running boss is itself under a closed manager) sends none.
	s.T("kill-session", "-t", "=manager:")
	r.state(t, w, "waiting", permPrompt, "")
	r.state(t, app, "waiting", permPrompt, "")
	notes = r.notes(t, 5)
	check(t, "manager closed: boss-app notifies, app-w stays silent", arg(notes[4], "-title"), "boss-app")
}

// A held back prompt open for StuckDecision notifies once from its own session, via the watch loop of the boss above.
func TestNotifyUnansweredFallback(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("XDG_STATE_HOME", stateDir)
	s := newServer(t, "set -g base-index 1\n", "XDG_STATE_HOME="+stateDir)
	r := newNotifyRig(t, s)
	t.Setenv("PATH", r.bin+":/usr/bin:/bin")
	t.Setenv("__CFBundleIdentifier", "com.test.term")

	mgr := r.session(t, "manager", "", true)
	app := r.session(t, "boss-app", "manager", true)
	w := r.session(t, "app-w", "boss-app", false)
	w2 := r.session(t, "app-w2", "boss-app", false)

	r.state(t, app, "waiting", permPrompt, "")
	r.state(t, w, "waiting", permPrompt, "")
	r.state(t, w2, "waiting", permPrompt, "")

	sinceSec := func(pane string) time.Time {
		sec, err := strconv.ParseInt(s.T("show-option", "-pqv", "-t", pane, "@agent_since"), 10, 64)
		if err != nil {
			t.Fatalf("parse @agent_since: %v", err)
		}
		return time.Unix(sec, 0)
	}
	watchAt := func(bossPane string, when time.Time) {
		t.Helper()
		clk := control.Clock{Now: func() time.Time { return when }, Sleep: time.Sleep}
		if err := inbox.Watch(s.tmux, clk, bossPane); err != nil {
			t.Fatalf("❌ inbox.Watch: %v", err)
		}
	}

	appStart := sinceSec(app)
	wStart := sinceSec(w)
	w2Start := sinceSec(w2)

	watchAt(mgr, appStart.Add(inbox.StuckDecision-time.Second))
	watchAt(app, wStart.Add(inbox.StuckDecision-time.Second))

	// w answered before 3 minutes, w2 stays open: boss-app's watch notifies only for w2.
	r.state(t, w, "working", promptSubmit, "")
	watchAt(app, w2Start.Add(inbox.StuckDecision))
	notes := r.notes(t, 1)
	check(t, "two-level worker fallback title", arg(notes[0], "-title"), "app-w2")

	// Boss prompt still open at 3 minutes: manager's watch sends one fallback notification from boss-app.
	watchAt(mgr, appStart.Add(inbox.StuckDecision))
	notes = r.notes(t, 2)
	check(t, "fallback title is waiting session", arg(notes[1], "-title"), "boss-app")
	check(t, "fallback subtitle", arg(notes[1], "-subtitle"), "Needs input")
	check(t, "fallback sound", arg(notes[1], "-sound"), "default")

	// Another round and a simulated dev restart (new state dir): still only 2 notifications.
	watchAt(mgr, appStart.Add(inbox.StuckDecision+time.Minute))
	watchAt(app, w2Start.Add(inbox.StuckDecision+time.Minute))
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state-after-restart"))
	watchAt(mgr, appStart.Add(inbox.StuckDecision+2*time.Minute))
	watchAt(app, w2Start.Add(inbox.StuckDecision+2*time.Minute))

	// A new prompt right after (distinct @agent_since): silent before 3m, then notifies once at 3m.
	newStart := appStart.Add(inbox.StuckDecision + 3*time.Minute)
	r.state(t, app, "working", promptSubmit, "")
	r.state(t, app, "waiting", permPrompt, "")
	s.T("set-option", "-p", "-t", app, "@agent_since", strconv.FormatInt(newStart.Unix(), 10))
	watchAt(mgr, newStart.Add(time.Minute))
	watchAt(mgr, newStart.Add(inbox.StuckDecision))
	notes = r.notes(t, 3)
	check(t, "second prompt fallback from boss-app", arg(notes[2], "-title"), "boss-app")
}

// The timer of a held back notification (dev notify-unanswered) notifies with the boss above gone and no watch loop
// running: once for a prompt however many come at once, and for a failure nobody prompted since.
func TestNotifyHeldTimer(t *testing.T) {
	s := newServer(t, "set -g base-index 1\n")
	r := newNotifyRig(t, s)
	s.T("new-session", "-d", "-s", "boss-app", "sleep 600")
	s.T("set-option", "-t", "=boss-app:", "@dev_herd", "1")
	s.T("new-session", "-d", "-s", "app-w", "sleep 600")
	s.T("set-option", "-t", "=app-w:", "@dev_started_by", "boss-app")
	boss, w := s.T("display", "-t", "=boss-app:", "-p", "#{pane_id}"), s.T("display", "-t", "=app-w:", "-p", "#{pane_id}")
	r.state(t, boss, "idle", sessionStart, "")
	r.state(t, w, "working", promptSubmit, "")

	opt := func(name string) string { return s.T("display", "-t", w, "-p", "#{"+name+"}") }
	timer := func(args ...string) *exec.Cmd {
		cmd := exec.Command(devBin, append([]string{"notify-unanswered", "--prompts=" + opt("@agent_prompts"), "--session=" + opt("@agent_session")}, args...)...)
		cmd.Env = r.s.scriptEnv("PATH=" + r.bin + ":/usr/bin:/bin")
		return cmd
	}
	run := func(cmds ...*exec.Cmd) {
		t.Helper()
		for _, c := range cmds {
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range cmds {
			if err := c.Wait(); err != nil {
				t.Fatalf("❌ dev notify-unanswered: %v", err)
			}
		}
	}

	r.state(t, w, "waiting", `{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"Claude needs your permission"}`, "")
	s.T("kill-session", "-t", "=boss-app:")
	since := opt("@agent_since")
	var at []*exec.Cmd
	for range 5 {
		at = append(at, timer(w, since))
	}
	run(at...)
	check(t, "the prompt's one note", arg(r.notes(t, 1)[0], "-title"), "app-w")

	// Answered, then failed: a prompt since the failure keeps its timer silent
	r.state(t, w, "working", promptSubmit, "")
	run(timer(w, since))
	s.T("new-session", "-d", "-s", "boss-app", "sleep 600")
	s.T("set-option", "-t", "=boss-app:", "@dev_herd", "1")
	r.state(t, s.T("display", "-t", "=boss-app:", "-p", "#{pane_id}"), "idle", sessionStart, "")
	r.state(t, w, "idle", `{"hook_event_name":"StopFailure","error":"server_error"}`, "")
	old := timer("--failed=old", w, opt("@agent_since"))
	r.state(t, w, "working", promptSubmit, "")
	r.state(t, w, "idle", `{"hook_event_name":"StopFailure","error":"server_error"}`, "")
	run(old)
	// The model couldn't be reached: dev tries again, so it notifies only once the last try failed too
	run(timer("--failed=retried", w, opt("@agent_since")))
	r.state(t, w, "working", promptSubmit, "")
	s.T("set-option", "-p", "-t", w, outageCount, "3")
	r.state(t, w, "idle", `{"hook_event_name":"StopFailure","error":"server_error"}`, "")
	run(timer("--failed=server_error", w, opt("@agent_since")))
	notes := r.notes(t, 2)
	check(t, "the last failure's note", arg(notes[1], "-subtitle")+": "+arg(notes[1], "-message"), "Failed: server_error")
}

// The timer dev state sets is run by tmux itself, here 1 s instead of 180 after the prompt.
func TestNotifyHeldTimerRuns(t *testing.T) {
	s := newServer(t, "set -g base-index 1\n")
	r := newNotifyRig(t, s)
	link := filepath.Join(r.bin, "tmux")
	tmuxPath, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	writeStubs(t, r.bin, `if [ "$2 $3 $4 $5" = "run-shell -b -d 180" ]; then shift 5; set -- -u run-shell -b -d 1 "$@"; fi; exec '`+tmuxPath+`' "$@"`, "tmux")
	r.session(t, "boss-app", "", true)
	w := r.session(t, "app-w", "boss-app", false)
	r.state(t, w, "waiting", permPrompt, "")
	s.T("kill-session", "-t", "=boss-app:")
	note := r.notes(t, 1)[0]
	check(t, "the timer's note", arg(note, "-title"), "app-w")
	check(t, "its click's app", arg(note, "-activate"), "com.test.term")
	r.state(t, r.session(t, "boss-app", "", true), "idle", `{"hook_event_name":"SessionStart"}`, "")
	r.state(t, w, "working", promptSubmit, "")
	r.state(t, w, "idle", `{"hook_event_name":"StopFailure","error":"it's #1 $HOME"}`, "")
	check(t, "a failure's text survives the shell", arg(r.notes(t, 2)[1], "-message"), "it's #1 $HOME")
}
