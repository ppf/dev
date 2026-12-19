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
	"github.com/ppf/dev/internal/wait"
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
	stretch := opt(app, "session_created") + ".0"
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
	s.T("set-option", "-p", "-t", app, "@agent_prompts", "1")
	refused("a prompt since", stretch, "took a prompt or was started again since the close offer")
	s.T("set-option", "-pu", "-t", app, "@agent_prompts")
	refused("a boss started again", "1.0", "took a prompt or was started again since the close offer")

	// A context share dev can't read stops the clear offer only
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered, ";", "set-option", "-pu", "-t", app, bossclear.OptChecked,
		";", "set-option", "-p", "-t", app, "@agent_context", "x")
	clk := control.Clock{Now: func() time.Time { return time.Unix(sec, 0).Add(past) }, Sleep: time.Sleep}
	if err := bossclear.Offer(s.tmux, clk, app); err == nil || !strings.Contains(err.Error(), "boss-app @agent_context") {
		t.Errorf("❌ Offer with an unreadable context share = %v, want its error", err)
	}
	check(t, "an unreadable context share: a close note all the same", take(), closeNote)

	// A close offered, then refused for a new ask: the stretch still gets its clear offer, once, and no second close
	if id, err = st.Add(todo.Item{Text: "Ship v3?", Options: []string{"Yes", "No"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	refused("an ask since the offer", stretch, "an open ask is on its list")
	round("30", past)
	check(t, "a refused close: a clear", take(),
		"[dev boss inbox] 1 worker update(s):\n- boss-app may be cleared: idle 31m, no worker running, context 30%: clear it? (dev agent clear boss-app, in the background)")
	round("30", past+time.Minute)
	check(t, "a refused close: one clear", take(), "")
	if _, err := st.Answer(id, "Ship v3?", "No", 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	round("30", past+2*time.Minute)
	check(t, "closable again after both offers: none", take(), "")
	s.T("set-option", "-p", "-t", app, bossclear.OptOffered, strconv.FormatInt(sec, 10)+" close")
	round("30", past)
	check(t, "closable again after its close offer: no second one, no clear", take(), "")
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)

	// A clear offered while a thread it started was open: once that is closed, the same rest gets its close offer, once,
	// which takes back a clear note the manager hasn't read
	clearNote := "[dev boss inbox] 1 worker update(s):\n- boss-app may be cleared: idle 31m, no worker running, context 45%: clear it? (dev agent clear boss-app, in the background)"
	for _, read := range []bool{true, false} {
		thread, err := inbox.OpenMessages(opt(app, "socket_path"))
		if err != nil {
			t.Fatal(err)
		}
		m, err := thread.Post("boss-app", "boss-other", "Which branch?", false, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		round("45", past)
		if read {
			check(t, "an open thread: a clear", take(), clearNote)
		}
		round("45", past+time.Minute)
		if read {
			check(t, "still open: no second clear", take(), "")
		}
		if _, err := thread.Reply("boss-other", m.ID, "main", true, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
		round("45", past)
		check(t, "thread closed after the clear offer: a close, alone", take(), closeNote)
		round("45", past+time.Minute)
		check(t, "both offered: nothing more", take(), "")
		s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)
	}

	// The same with its close note not read yet: the clear takes it back
	round("30", past)
	if id, err = st.Add(todo.Item{Text: "Ship v4?", Options: []string{"Yes", "No"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	round("30", past)
	check(t, "a refused close, its note unread: a clear, alone", take(),
		"[dev boss inbox] 1 worker update(s):\n- boss-app may be cleared: idle 31m, no worker running, context 30%: clear it? (dev agent clear boss-app, in the background)")
	if _, err := st.Answer(id, "Ship v4?", "No", 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)

	// A thread it started and waits on blocks its close, unless quiet over 24 h
	msgs, err := inbox.OpenMessages(opt(app, "socket_path"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := msgs.Post("boss-app", "boss-other", "Old one?", false, time.Now().Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := msgs.Post("boss-other", "boss-app", "Theirs?", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	asked, err := msgs.Post("boss-app", "boss-other", "Which port?", false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	round("12", past)
	check(t, "a thread it waits on: none", take(), "")
	refused("a thread it waits on", stretch, "a thread it started is open ("+asked.ID+" with boss-other, waits on boss-other: Which port?)")
	if _, err := msgs.Reply("boss-other", asked.ID, "8080", true, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	round("12", past)
	check(t, "answered, an old thread left: a close note", take(), closeNote)

	// A question asked while the manager's inbox was off still holds the close once it is on again
	hook := func(input string) {
		t.Helper()
		if err := inbox.WorkerHook(s.tmux, control.RealClock, app, []byte(input)); err != nil {
			t.Fatal(err)
		}
	}
	s.T("set-option", "-t", "=manager:", inbox.OptOff, "off")
	hook(`{"hook_event_name":"Stop","last_assistant_message":"Rebase or merge?"}`)
	s.T("set-option", "-u", "-t", "=manager:", inbox.OptOff)
	check(t, "asked while off: nothing queued", take(), "")
	// Before any watch round, which would record the question itself
	refused("asked while off, not watched yet", stretch, "the question its last turn ended on is unanswered")
	// The inbox on again: the watch's next round sends the manager the question
	s.T("set-option", "-p", "-t", app, "@agent_state", "idle")
	if err := inbox.Watch(s.tmux, control.RealClock, manager); err != nil {
		t.Fatal(err)
	}
	if got := take(); !strings.Contains(got, "boss-app asks: Rebase or merge?") {
		t.Fatalf("❌ the question asked while off isn't sent: %q", got)
	}
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)
	round("12", past)
	check(t, "asked while off: no close", take(), "")
	refused("asked while off", stretch, "the question its last turn ended on is unanswered")
	s.T("set-option", "-t", "=manager:", inbox.OptOff, "off")
	hook(`{"hook_event_name":"UserPromptSubmit","prompt":"merge"}`)
	s.T("set-option", "-u", "-t", "=manager:", inbox.OptOff)
	round("12", past)
	check(t, "answered while off: a close note", take(), closeNote)

	// A planned wait or rate-limit resume set since the offer
	if err := wait.Set(s.tmux, app, wait.Wait{Until: time.Now().Add(time.Hour), Reason: "CI"}); err != nil {
		t.Fatal(err)
	}
	refused("a planned wait", stretch, "it has a planned wait (until ")
	if err := wait.Unset(s.tmux, app); err != nil {
		t.Fatal(err)
	}
	s.T("set-option", "-p", "-t", app, "@dev_resume_at", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10), ";",
		"set-option", "-pF", "-t", app, "@dev_resume_prompts", "#{@agent_prompts}", ";", "set-option", "-pF", "-t", app, "@dev_resume_session", "#{@agent_session}")
	refused("a rate-limit resume", stretch, "it has a resume ahead (rate limit or model outage)")
	s.T("set-option", "-pu", "-t", app, "@dev_resume_at")

	// The user's draft, or a screen without its box: no close, with or without --if-free
	plainClose := func(name, want string) {
		t.Helper()
		cmd := exec.Command(devBin, "agent", "close", "boss-app")
		cmd.Env = s.scriptEnv("TMUX_PANE=" + manager)
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("❌ %s: close not refused with %q: %v\n%s", name, want, err, out)
		}
	}
	s.drawBox("boss-app", "half a sentence")
	s.T("set-option", "-pu", "-t", app, bossclear.OptOffered)
	round("12", past)
	check(t, "a draft: none", take(), "")
	refused("a draft", stretch, "maybe the user's draft")
	plainClose("a draft", "maybe the user's draft")
	writeFile(t, opt(app, "pane_tty"), "\x1b[2J\x1b[HSelect model\n")
	waitFor(t, "menu drawn", func() bool { return !strings.Contains(s.T("capture-pane", "-p", "-t", app), "half a") })
	refused("no input box", stretch, "shows no empty input box")
	plainClose("no input box", "shows no empty input box")
	if _, err := s.Try("has-session", "-t", "=boss-app:"); err != nil {
		t.Fatal("❌ a refused close killed boss-app")
	}
	s.drawBox("boss-app", "")

	// A late hook moves @agent_since without a turn: still the stretch offered
	s.T("set-option", "-p", "-t", app, "@agent_since", strconv.FormatInt(sec+60, 10))
	if out, err := closeIfFree(stretch); err != nil || !strings.Contains(out, "Closed boss-app") {
		t.Fatalf("❌ close --if-free of a boss free in its stretch: %v\n%s", err, out)
	}
	records, _, err := sidebar.Records()
	records = slices.DeleteFunc(records, func(r sidebar.Ended) bool { return r.Session != "boss-app" })
	if err != nil || len(records) == 0 ||
		slices.MaxFunc(records, func(a, b sidebar.Ended) int { return a.At.Compare(b.At) }).ClosedBy != "manager" {
		t.Fatalf("❌ boss-app's record doesn't name the manager as its closer: %v %+v", err, records)
	}
	t.Log("✅ an idle, empty boss is offered a close, not one with an open ask or a worker; --if-free closes only such a boss")
}
