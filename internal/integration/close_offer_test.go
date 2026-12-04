//go:build integration

package integration

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

// A boss of the manager's with no workers and no open asks, idle past the limit, gets a close note instead of a clear
// note, whatever its context share, once per stretch; an open ask or an idle worker: none (a clear when it qualifies).
// Its early clear (big context) waits for the close.
func TestCloseOffer(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+stateDir)
	stub := clearStub(t, filepath.Join(tmp, "bin"))
	pane := func(session string) string { return s.T("display", "-t", "="+session+":", "-p", "#{pane_id}") }
	opt := func(p, name string) string { return s.T("display", "-t", p, "-p", "#{"+name+"}") }
	s.T("new-session", "-d", "-s", "manager", "sleep 600")
	s.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	manager := pane("manager")
	for _, ev := range []string{"SessionStart", "UserPromptSubmit"} {
		cmd := exec.Command(devBin, "state", map[string]string{"SessionStart": "idle", "UserPromptSubmit": "working"}[ev])
		cmd.Env = s.scriptEnv("TMUX_PANE="+manager, "CLAUDECODE=1")
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"` + ev + `"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("❌ dev state: %v %s", err, out)
		}
	}
	mb, ok, err := inbox.Here(s.tmux, manager)
	if !ok || err != nil {
		t.Fatalf("❌ no manager inbox: %v", err)
	}
	take := func() string {
		t.Helper()
		bt, err := mb.Box.Take()
		if err != nil {
			t.Fatal(err)
		}
		return bt.String()
	}
	s.T("new-session", "-d", "-s", "boss-app", "-e", "STUB_DIR="+tmp, stub)
	s.T("set-option", "-t", "=boss-app:", "@dev_herd", "1")
	s.T("set-option", "-t", "=boss-app:", "@dev_started_by", "manager")
	app := pane("boss-app")
	s.T("set-option", "-p", "-t", app, "@dev_boss_pane", "coordinator")
	waitFor(t, "boss-app registered", func() bool { return opt(app, "@agent_session") == "s0" })
	sec, err := strconv.ParseInt(opt(app, "@agent_since"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	// round is one watch round's offer at context, after past the stretch's start, with nothing throttled
	round := func(context string, after time.Duration) {
		t.Helper()
		s.T("set-option", "-p", "-t", app, "@agent_context", context, ";", "set-option", "-pu", "-t", app, bossclear.OptChecked)
		clk := control.Clock{Now: func() time.Time { return time.Unix(sec, 0).Add(after) }, Sleep: time.Sleep}
		if err := bossclear.Offer(s.tmux, clk, app); err != nil {
			t.Fatal(err)
		}
	}
	past := bossclear.IdleLimit + time.Minute
	stretch := strconv.FormatInt(sec, 10)
	closeNote := "[dev boss inbox] 1 worker update(s):\n- boss-app may be closed: idle 31m, no workers, no open asks: close it? (dev agent close boss-app --if-free " + stretch + ")"
	// closeIfFree is the manager's close of boss-app as a close offer names it, for stretch
	closeIfFree := func(stretch string) (string, error) {
		cmd := exec.Command(devBin, "agent", "close", "boss-app", "--if-free", stretch)
		cmd.Env = s.scriptEnv("TMUX_PANE=" + manager)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	refused := func(name, stretch, want string) {
		t.Helper()
		if out, err := closeIfFree(stretch); err == nil || !strings.Contains(out, want) {
			t.Fatalf("❌ %s: close --if-free not refused with %q: %v\n%s", name, want, err, out)
		}
		t.Logf("✅ %s: close --if-free refused", name)
	}

	round("45", bossclear.QuietFor+time.Minute)
	check(t, "big context, quiet: its early clear waits for the close", take(), "")
	round("45", bossclear.IdleLimit-time.Minute)
	check(t, "too soon", take(), "")
	round("12", past)
	check(t, "idle, empty, low context: a close note", take(), closeNote)
	round("12", past+time.Minute)
	check(t, "no second note in the stretch", take(), "")
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)
	round("45", past)
	check(t, "a context a clear qualifies for: a close, not a clear", take(), closeNote)
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered, ";", "set-option", "-pu", "-t", app, "@agent_context")
	round("", past)
	check(t, "no context share: a close", take(), closeNote)
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)

	own, ok, err := inbox.Coordinator(s.tmux, app)
	if !ok || err != nil {
		t.Fatalf("❌ no boss-app inbox: %v", err)
	}
	if _, err := own.Box.Add(inbox.Note{Worker: "boss-other", Kind: inbox.Message, Text: "hi", Key: "m"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	round("12", past)
	check(t, "a note queued for it: none", take(), "")
	refused("a note queued for it", stretch, "inbox notes wait for it")
	if got := opt(app, bossclear.OptOffered); got != "" {
		t.Fatalf("❌ a stretch marked offered without a note: %q", got)
	}
	if _, err := own.Box.Take(); err != nil {
		t.Fatal(err)
	}
	if _, err := mb.Box.Add(inbox.Note{Worker: "boss-app", Kind: inbox.Asks, Text: "Rebase or merge?", Key: "q"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	take()
	round("12", past)
	check(t, "its last turn's question unanswered: none", take(), "")
	refused("an unanswered question", stretch, "the question its last turn ended on is unanswered")
	if err := mb.Box.Forget("boss-app"); err != nil {
		t.Fatal(err)
	}

	st, err := todo.ForPane(s.tmux, app)
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.Add(todo.Item{Text: "Ship v2?", Options: []string{"Yes", "No"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	round("12", past)
	check(t, "an open ask, low context: none", take(), "")
	round("30", past)
	check(t, "an open ask: a clear, not a close", take(),
		"[dev boss inbox] 1 worker update(s):\n- boss-app may be cleared: idle 31m, no worker running, context 30%: clear it? (dev agent clear boss-app, in the background)")
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)
	refused("an open ask", stretch, "an open ask is on its list")
	if _, err := st.Answer(id, "Ship v2?", "No", 0, time.Now()); err != nil {
		t.Fatal(err)
	}

	s.T("new-session", "-d", "-s", "app-w", "sleep 600")
	s.T("set-option", "-t", "=app-w:", "@dev_started_by", "boss-app")
	w := pane("app-w")
	s.T("set-option", "-p", "-t", w, "@agent_state", "idle", ";", "set-option", "-p", "-t", w, "@agent_cmd", "sleep")
	round("12", past)
	check(t, "an idle worker: none", take(), "")
	refused("an idle worker", stretch, "it has workers (app-w)")
	s.T("kill-session", "-t", "=app-w")
	round("12", past)
	check(t, "worker gone, ask answered: a close note", take(), closeNote)
	refused("another stretch", strconv.FormatInt(sec-1, 10), "worked since the close offer")
	if out, err := closeIfFree(stretch); err != nil || !strings.Contains(out, "Closed boss-app") {
		t.Fatalf("❌ close --if-free of a boss free in its stretch: %v\n%s", err, out)
	}
	records, _, err := sidebar.Records()
	if i := slices.IndexFunc(records, func(r sidebar.Ended) bool { return r.Session == "boss-app" }); err != nil || i < 0 ||
		records[i].ClosedBy != "manager" {
		t.Fatalf("❌ boss-app's record doesn't name the manager as its closer: %v %+v", err, records)
	}
	t.Log("✅ an idle, empty boss is offered a close, not one with an open ask or a worker; --if-free closes only such a boss")
}
