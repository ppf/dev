//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// cardRig is a server with the manager and a boss under it on stub coordinators, a session "user" for shells, and a fake
// notifier that logs its arguments.
type cardRig struct {
	*notifyRig
	t     *testing.T
	tmp   string
	state string
	pane  map[string]string
}

const (
	handOnQ     = "Hand on to boss-dev?"
	handOnBrief = "Cache the CI\nOnly the modules."
)

func newCardRig(t *testing.T, conf string) *cardRig {
	t.Helper()
	tmp := t.TempDir()
	state := filepath.Join(tmp, "state")
	s := newServer(t, "set -g base-index 1\nset -g remain-on-exit on\n"+conf, "XDG_STATE_HOME="+state)
	r := &cardRig{notifyRig: newNotifyRig(t, s), t: t, tmp: tmp, state: state, pane: map[string]string{}}
	s.T("new-session", "-d", "-s", "user", "-x", "120", "-y", "40", "sleep 600")
	s.T("set-environment", "-g", "PATH", r.bin+":"+os.Getenv("PATH"))
	r.boss("manager", "")
	r.boss("boss-dev", "manager")
	return r
}

// boss starts name on a stub coordinator, under by if any.
func (r *cardRig) boss(name, by string) {
	r.t.Helper()
	script := filepath.Join(r.tmp, "boss.sh")
	writeFile(r.t, script, stubBoss)
	r.s.T("new-session", "-d", "-s", name, "bash", script, "", filepath.Join(r.tmp, name+".log"))
	r.s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
	if by != "" {
		r.s.T("set-option", "-t", "="+name+":", "@dev_started_by", by)
	}
	r.pane[name] = r.s.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
	r.s.T("set-option", "-p", "-t", r.pane[name], "@dev_boss_pane", "coordinator")
	r.hook(name, sessionStart, "state", "idle")
	waitFor(r.t, name+" box drawn", func() bool { return strings.Contains(r.s.T("capture-pane", "-p", "-t", r.pane[name]), "Try") })
}

// dev runs dev with the rig's notifier; in a boss's pane as its agent, else as the user in a shell.
func (r *cardRig) dev(as, stdin string, argv ...string) (stdout, stderr string, err error) {
	r.t.Helper()
	cmd := exec.Command(devBin, argv...)
	cmd.Env = r.s.scriptEnv("TMUX_PANE=", "CLAUDECODE=", "PATH="+r.bin+":"+os.Getenv("PATH"))
	if as != "" {
		cmd.Env = append(cmd.Env, "TMUX_PANE="+r.pane[as], "CLAUDECODE=1")
	}
	cmd.Stdin = strings.NewReader(stdin)
	var errOut strings.Builder
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	return string(out), errOut.String(), err
}

func (r *cardRig) must(as string, argv ...string) string {
	r.t.Helper()
	out, stderr, err := r.dev(as, "", argv...)
	if err != nil {
		r.t.Fatalf("❌ dev %s: %v %s", strings.Join(argv, " "), err, stderr)
	}
	return out
}

func (r *cardRig) hook(boss, stdin string, argv ...string) {
	r.t.Helper()
	if _, stderr, err := r.dev(boss, stdin, argv...); err != nil || stderr != "" {
		r.t.Fatalf("❌ dev %s: %v %s", strings.Join(argv, " "), err, stderr)
	}
}

// card puts a hand-on card on the manager's list.
func (r *cardRig) card() {
	r.t.Helper()
	r.must("manager", "todo", "ask", handOnQ, "--hand-on", "boss-dev", "--brief", handOnBrief, "--details", "Sound.",
		"--option", "Hand it on (Recommended)", "--option", "Drop it")
}

// pin is the --hand-on-rev and --hand-on-sha of card n as the list has them.
func (r *cardRig) pin(n int) []string {
	r.t.Helper()
	var lists []struct {
		Boss  string
		Items []struct {
			ID     int
			HandOn struct {
				Revision int    `json:"revision"`
				SHA      string `json:"brief_sha256"`
			} `json:"hand_on"`
		}
	}
	out := r.must("", "todo", "--all", "--json")
	if err := json.Unmarshal([]byte(out), &lists); err != nil {
		r.t.Fatal(err, out)
	}
	for _, l := range lists {
		for _, it := range l.Items {
			if l.Boss == "manager" && it.ID == n && it.HandOn.SHA != "" {
				return []string{fmt.Sprintf("--hand-on-rev=%d", it.HandOn.Revision), "--hand-on-sha=" + it.HandOn.SHA}
			}
		}
	}
	r.t.Fatalf("❌ no hand-on card %d in %s", n, out)
	return nil
}

// open reports the manager's ask n as still open.
func (r *cardRig) open(n int) bool {
	r.t.Helper()
	return strings.HasPrefix(r.must("", "todo", "show", "--print", "manager", fmt.Sprint(n)), fmt.Sprintf("%d\t☐", n))
}

// gets waits until the manager was given want: pasted into its idle pane, or by its own hooks at a turn's end and start.
func (r *cardRig) gets(want string) {
	r.t.Helper()
	var given string
	waitFor(r.t, "the manager gets: "+want, func() bool {
		for _, h := range [][2]string{{stopped, "idle"}, {promptSubmit, "working"}} {
			out, _, _ := r.dev("manager", h[0], "state", h[1])
			given += strings.ReplaceAll(out, `\"`, `"`)
		}
		data, _ := os.ReadFile(filepath.Join(r.tmp, "manager.log"))
		return strings.Contains(given+string(data), want)
	})
}

// shell runs dev in a window of the user's session, so on a terminal, and returns its pane.
func (r *cardRig) shell(env []string, argv ...string) string {
	r.t.Helper()
	args := []string{"new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "=user:"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	return r.s.T(append(append(args, devBin), argv...)...)
}

// A hand-on card is answered in the popup and in a shell, its whole brief shown first, with the manager idle, working and
// closed: the note with the approval waits for a closed one.
func TestHandOnCardAnswered(t *testing.T) {
	for _, manager := range []string{"idle", "working", "closed"} {
		for _, where := range []string{"popup", "shell"} {
			t.Run(manager+" "+where, func(t *testing.T) {
				r := newCardRig(t, "set -g @dev_notify off\n")
				r.card()
				switch manager {
				case "working":
					r.hook("manager", promptSubmit, "state", "working")
				case "closed":
					r.s.T("kill-session", "-t", "=manager:")
				}
				var view, want, key string
				if where == "popup" {
					view = r.shell([]string{"DEV_TODO_SHOW_IN_POPUP=1"}, "todo", "show", "manager", "1")
					want, key = "1-2 answer", "1"
				} else {
					view = r.shell(nil, "todo", "answer", "manager", "1", "1")
					want, key = "Hand it on to boss-dev? [y/N]", "y"
				}
				waitScreen(t, r.s, view, want)
				if shown := r.s.T("capture-pane", "-p", "-t", view); !strings.Contains(shown, "Cache the CI") || !strings.Contains(shown, "Only the modules.") {
					t.Errorf("❌ the brief isn't all shown:\n%s", shown)
				}
				if !r.open(1) {
					t.Fatal("❌ answered before the user did")
				}
				r.s.T("send-keys", "-t", view, key, "Enter")
				waitFor(t, "answered", func() bool { return !r.open(1) })
				if manager == "closed" {
					r.boss("manager", "")
				}
				note := `you answered #1 "` + handOnQ + `": Hand it on [approval:`
				pasted := func() bool {
					data, _ := os.ReadFile(filepath.Join(r.tmp, "manager.log"))
					return strings.Contains(string(data), note)
				}
				if manager == "idle" {
					waitFor(t, "pasted into the idle manager", pasted)
					return
				}
				if pasted() {
					t.Error("❌ pasted into a manager that isn't idle")
				}
				r.gets(note)
			})
		}
	}
}

func TestHandOnPopupRefusesOptionsEdit(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify off\n")
	r.card()
	r.must("manager", "todo", "ask", "--replaces", "1", "--brief", strings.Repeat("Brief line.\n", 60))
	view := r.shell([]string{"DEV_TODO_SHOW_IN_POPUP=1"}, "todo", "show", "manager", "1")
	waitScreen(t, r.s, view, "In your own words")
	r.must("manager", "todo", "ask", "--replaces", "1", "--option", "Hand it on | after CI (Recommended)", "--option", "Drop it | Cancel the change")
	r.s.T("send-keys", "-t", view, "m")
	r.s.T("send-keys", "-t", view, "-l", "Hand it on | after CI")
	r.s.T("send-keys", "-t", view, "Enter")
	waitScreen(t, r.s, view, "options changed since shown")
	waitScreen(t, r.s, view, "Cancel the change")
	if !r.open(1) {
		t.Fatal("the edited card was answered")
	}
	r.s.T("send-keys", "-t", view, "2")
	waitFor(t, "fresh choice answered", func() bool { return !r.open(1) })
}

func TestHandOnTerminalPages(t *testing.T) {
	for _, where := range []string{"popup", "board"} {
		t.Run(where, func(t *testing.T) {
			r := newCardRig(t, "set -g @dev_notify off\n")
			r.card()
			r.must("manager", "todo", "ask", "--replaces", "1", "--brief", strings.Repeat("Brief line.\n", 50)+"The end of the brief.")
			var view string
			if where == "board" {
				view = r.shell([]string{"DEV_TODO_BOARD_IN_POPUP=1"}, "todo", "board", "--client", "none", "--", "manager")
				waitScreen(t, r.s, view, handOnQ)
				r.s.T("send-keys", "-t", view, "Enter")
			} else {
				view = r.shell([]string{"DEV_TODO_SHOW_IN_POPUP=1"}, "todo", "show", "manager", "1")
			}
			waitScreen(t, r.s, view, "Brief line.")
			r.s.T("send-keys", "-t", view, "1")
			waitScreen(t, r.s, view, "Read the whole brief first")
			r.s.T("send-keys", "-t", view, "PageDown")
			waitScreen(t, r.s, view, "The end of the brief.")
			r.s.T("send-keys", "-t", view, "1")
			waitFor(t, "rendered brief answered", func() bool { return !r.open(1) })
		})
	}
}

// The shell hands a card on only on a yes, in a terminal, for the brief and the options it printed; an agent's session is
// refused with the right revision and hash too.
func TestHandOnCardShellRefusals(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify off\n")
	r.card()
	if out := r.must("", "todo", "show", "--print", "manager", "1"); !strings.Contains(out, "    brief to boss-dev (revision 1):\n    | Cache the CI\n    | Only the modules.\n") {
		t.Errorf("❌ show --print without the brief: %q", out)
	}
	out, stderr, err := r.dev("", "y\n", "todo", "answer", "manager", "1", "Hand it on")
	if err == nil || !strings.Contains(stderr, "needs your yes in a terminal") || !strings.Contains(out, "| Only the modules.") {
		t.Errorf("❌ handed on without a terminal: %q %v %q", out, err, stderr)
	}
	pinned := append([]string{"todo", "answer", "manager", "1", "Hand it on", "--question", handOnQ}, r.pin(1)...)
	for _, as := range []string{"manager", "boss-dev"} {
		if _, stderr, err := r.dev(as, "", pinned...); err == nil || !strings.Contains(stderr, "refused in an agent's session") {
			t.Errorf("❌ %s answered a card: %v %q", as, err, stderr)
		}
	}

	replace := func(args ...string) func() {
		return func() { r.must("manager", append([]string{"todo", "ask", "--replaces", "1"}, args...)...) }
	}
	for _, c := range []struct {
		what   string
		before func()
		key    string
		want   string
	}{
		{"no", func() {}, "n", "not handed on: #1 stays open"},
		{"enter alone", func() {}, "", "not handed on: #1 stays open"},
		{"options changed", replace("--option", "Drop it", "--option", "Hand it on (Recommended)"), "y", "options changed since shown"},
		{"brief changed", replace("--brief", "Delete the CI"), "y", "brief changed since shown"},
	} {
		view := r.shell(nil, "todo", "answer", "manager", "1", "Hand it on")
		waitScreen(t, r.s, view, "[y/N]")
		c.before()
		r.s.T("send-keys", "-t", view, c.key, "Enter")
		waitScreen(t, r.s, view, c.want)
		if !r.open(1) {
			t.Fatalf("❌ %s: answered", c.what)
		}
	}
	replace("--brief", "keep\x1b[2Kgone\tleaf")()
	if out := r.must("", "todo", "show", "--print", "manager", "1"); !strings.Contains(out, "| keep<U+001B>[2Kgone<U+0009>leaf\n") {
		t.Errorf("❌ a brief's escape printed as it is: %q", out)
	}
	r.must("", append([]string{"todo", "answer", "manager", "1", "Hand it on"}, r.pin(1)...)...)
	if r.open(1) {
		t.Error("❌ open after the user's pinned answer")
	}
}

// "Drop it" and the user's own words need no yes, and count in dev agent handoffs as a pick in the dialog does.
func TestHandOnCardCounted(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify off\n")
	r.card()
	r.must("", "todo", "answer", "manager", "1", "Drop it")
	r.card()
	r.must("", "todo", "answer", "manager", "2", "only for main")
	out := r.must("", "agent", "handoffs", "--json")
	for _, want := range []string{"dropped", "corrected"} {
		if strings.Count(out, `"kind": "`+want+`"`) != 1 {
			t.Errorf("❌ not one %s in %s", want, out)
		}
	}
}

// A manager with the old prompt is told what to do with a hand-on card it asks or relays; a boss's ask is still relayed.
func TestHandOnCardOldManager(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify off\n")
	r.card()
	r.must("boss-dev", "todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait", "--details", "x")
	time.Sleep(1100 * time.Millisecond)
	const what = "a hand-on card isn't relayed: leave it open"
	if _, stderr, err := r.dev("manager", "", "todo", "asking", "manager", "1", "--question", handOnQ); err == nil || !strings.Contains(stderr, what) {
		t.Errorf("❌ asking a hand-on card: %v %q", err, stderr)
	}
	pick := func(question, option string) {
		t.Helper()
		in, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
			"questions": []map[string]any{{"question": question}}, "answers": map[string]string{question: option}}})
		r.hook("manager", string(in), "state", "working")
	}
	pick("manager #1: "+handOnQ, "Hand it on")
	for _, pins := range [][]string{nil, r.pin(1)} {
		_, stderr, err := r.dev("manager", "", append([]string{"todo", "answer", "manager", "1", "Hand it on", "--question", handOnQ, "--via", "manager"}, pins...)...)
		if err == nil || !strings.Contains(stderr, what) || strings.Count(strings.TrimSpace(stderr), "\n") != 0 {
			t.Errorf("❌ relaying a hand-on card: %v %q", err, stderr)
		}
	}
	if !r.open(1) {
		t.Error("❌ the relayed card is answered")
	}
	if out := r.must("manager", "todo", "asking", "boss-dev", "1", "--question", "Merge #148?"); !strings.Contains(out, "asked in manager now") {
		t.Errorf("❌ asking a boss's ask: %q", out)
	}
	pick("dev #1: Merge #148?", "Merge")
	if out := r.must("manager", "todo", "answer", "boss-dev", "1", "Merge", "--question", "Merge #148?", "--via", "manager"); out != "#1 answered, received by boss-dev\n" {
		t.Errorf("❌ relaying a boss's ask: %q", out)
	}
}

// 1 on a hand-on row, in the sidebar or on a board, opens the card's popup on the client, which answers it.
func TestHandOnCardRows(t *testing.T) {
	for _, where := range []string{"sidebar", "board"} {
		t.Run(where, func(t *testing.T) {
			d := actServer(t, "app")
			pane, log, dev := needsBoss(t, d)
			dev("todo", "ask", handOnQ, "--hand-on", "boss-dev", "--brief", handOnBrief, "--option", "Hand it on (Recommended)", "--option", "Drop it")
			out := newServer(t, "")
			out.T("new-session", "-d", "-s", "out", "-x", "160", "-y", "40")
			out.T("send-keys", "-t", "out", "TMUX= tmux -L "+d.socket+" attach -t boss-a", "Enter")
			waitFor(t, "the client attached", func() bool {
				c, _ := d.Try("list-clients", "-F", "#{client_session}")
				return strings.Contains(c, "boss-a")
			})
			var rows string
			if where == "sidebar" {
				d.T("set-option", "-t", "=boss-a:", "@dev_started_by", d.T("display", "-t", "=app:", "-p", "#{session_id}"))
				rows = actEnsure(d, "boss-a")
				waitScreen(t, d.server, rows, "Hand on to boss-dev?")
			} else {
				rows = d.T("split-window", "-t", pane, "-h", "-l", "90", "-PF", "#{pane_id}", devBin+" boss --previews")
				d.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
				d.T("set-option", "-p", "-t", rows, "@dev_boss_pane", "previews")
				waitScreen(t, d.server, rows, "Hand on to boss-dev?")
			}
			d.T("select-pane", "-t", rows)
			d.T("send-keys", "-t", rows, "n")
			if where == "sidebar" {
				d.T("send-keys", "-t", rows, "Enter")
			}
			waitScreen(t, d.server, rows, "Hand it on")
			d.T("send-keys", "-t", rows, "1")
			waitScreen(t, out, "out", "brief to boss-dev")
			waitScreen(t, out, "out", "Only the modules.")
			out.T("send-keys", "-t", "out", "1")
			waitFor(t, "boss-a gets the answer", func() bool {
				data, _ := os.ReadFile(log)
				return strings.Contains(string(data), `you answered #1 "`+handOnQ+`": Hand it on [approval:`)
			})
		})
	}
}

// fastTimers has the rig's tmux run a card's timers (180 s, then each 60 s) after 1 s, as TestNotifyHeldTimerRuns does.
func (r *cardRig) fastTimers() {
	r.t.Helper()
	link := filepath.Join(r.bin, "tmux")
	path, err := os.Readlink(link)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		r.t.Fatal(err)
	}
	writeStubs(r.t, r.bin, `case "$2 $3 $4 $5" in "run-shell -b -d 180"|"run-shell -b -d 60") echo "$5" >> '`+r.tmp+`/timers'; shift 5; set -- -u run-shell -b -d 1 "$@";; esac; exec '`+path+`' "$@"`, "tmux")
}

// later runs the card's timer command now.
func (r *cardRig) later(boss string, n, created int) {
	r.t.Helper()
	if _, stderr, err := r.dev("", "", "notify-card", r.pane[boss], boss, fmt.Sprint(n), fmt.Sprint(created)); err != nil {
		r.t.Fatalf("❌ notify-card: %v %s", err, stderr)
	}
}

// created is when boss's item n was put.
func (r *cardRig) created(boss string, n int) int {
	r.t.Helper()
	var lists []struct {
		Boss  string
		Items []struct{ ID, Added, Created int }
	}
	if err := json.Unmarshal([]byte(r.must("", "todo", "--all", "--json")), &lists); err != nil {
		r.t.Fatal(err)
	}
	for _, l := range lists {
		for _, it := range l.Items {
			if l.Boss == boss && it.ID == n {
				return max(it.Created, it.Added)
			}
		}
	}
	r.t.Fatalf("❌ no item %d of %s", n, boss)
	return 0
}

// A new card notifies once: the manager's own at once, working or idle; a boss's at once only with the manager closed, else
// by its timer while still open.
func TestCardNotifiesOnce(t *testing.T) {
	r := newCardRig(t, "")
	ask := func(boss, q string) {
		t.Helper()
		if _, stderr, err := r.dev(boss, "", "todo", "ask", q, "--option", "Yes (Recommended)", "--option", "No", "--details", "x"); err != nil || strings.Contains(stderr, "notif") {
			t.Fatalf("❌ ask: %v %s", err, stderr)
		}
	}
	r.card()
	n := r.notes(t, 1)[0]
	check(t, "the manager's card", arg(n, "-title")+": "+arg(n, "-subtitle")+": "+arg(n, "-message"), "manager: Needs your answer: "+handOnQ)
	r.hook("manager", promptSubmit, "state", "working")
	ask("manager", "Take over?")
	n2 := r.notes(t, 2)[1]
	check(t, "working manager's card", arg(n2, "-message"), "Take over?")
	if arg(n, "-group") == arg(n2, "-group") {
		t.Errorf("❌ both cards in group %s: the later replaces the first", arg(n, "-group"))
	}

	// Under a running manager, which may settle it: the timer's, only while open
	ask("boss-dev", "Merge #1?")
	ask("boss-dev", "Merge #2?")
	at1, at2 := r.created("boss-dev", 1), r.created("boss-dev", 2)
	r.notes(t, 2)
	r.must("", "todo", "answer", "boss-dev", "1", "Yes")
	r.later("boss-dev", 1, at1)
	r.later("boss-dev", 2, at2-5) // another item that had its number
	r.later("boss-dev", 2, at2)
	check(t, "the open one's", arg(r.notes(t, 3)[2], "-message"), "Merge #2?")

	// With the manager closed a boss's card notifies at once
	r.s.T("kill-session", "-t", "=manager:")
	ask("boss-dev", "Merge #3?")
	check(t, "with the manager closed", arg(r.notes(t, 4)[3], "-message"), "Merge #3?")
}

// A card's timer notifies also with the boss's inbox off; a gone pane's click goes to the boss's pane now, else the manager's.
func TestCardTimerPane(t *testing.T) {
	r := newCardRig(t, "")
	r.s.T("set-option", "-t", "=boss-dev:", "@dev_boss_inbox", "off")
	r.must("boss-dev", "todo", "ask", "Merge?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	at, gone, n := r.created("boss-dev", 1), "%99", 0
	notifies := func(pane string) {
		t.Helper()
		r.later("boss-dev", 1, at)
		n++
		if note := r.notes(t, n)[n-1]; arg(note, "-message") != "Merge?" || !strings.HasSuffix(arg(note, "-execute"), "'"+pane+"'") {
			t.Errorf("❌ note %d: %q, want a click to %s", n, note, pane)
		}
	}
	was := r.pane["boss-dev"]
	notifies(was)
	r.pane["boss-dev"] = gone
	notifies(was)
	r.s.T("kill-session", "-t", "=boss-dev:")
	notifies(r.pane["manager"])
	r.s.T("kill-session", "-t", "=manager:")
	notifies(gone)
}

// An unknown @dev_notify is reported at the ask, also where only the timer would send.
func TestCardNotifyValue(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify maybe\n")
	if _, stderr, err := r.dev("boss-dev", "", "todo", "ask", "Merge?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x"); err != nil || !strings.Contains(stderr, `@dev_notify is "maybe", want on or off`) {
		t.Errorf("❌ ask: %v %q", err, stderr)
	}
}

// No notification of a correction, an ask settled by its boss, a test item, or with @dev_notify off; without
// terminal-notifier the ask says nothing about it and sets no timer.
func TestCardNotNotified(t *testing.T) {
	r := newCardRig(t, "")
	r.fastTimers()
	// The manager runs: the ask would set a timer
	bare := filepath.Join(r.tmp, "bare")
	if err := os.Mkdir(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(r.bin, "tmux"), filepath.Join(bare, "tmux")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(devBin, "todo", "ask", "No notifier?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	cmd.Env = r.s.scriptEnv("TMUX_PANE="+r.pane["boss-dev"], "CLAUDECODE=1", "PATH="+bare+":/usr/bin:/bin")
	if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(out), "notif") {
		t.Errorf("❌ ask without a notifier: %v %s", err, out)
	}
	r.s.T("kill-session", "-t", "=manager:")
	r.must("boss-dev", "todo", "ask", "Easy?", "--type", "work_order", "--option", "Yes (Recommended)", "--option", "No", "--details", "x", "--knew", "facts", "--decided", "cheap", "--basis", "plan", "--unless", "changed")
	r.must("boss-dev", "todo", "ask", "Test?", "--option", "Yes (Recommended)", "--option", "No", "--quiet")
	r.s.T("set-option", "-g", "@dev_notify", "off")
	r.must("boss-dev", "todo", "ask", "Off?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	r.s.T("set-option", "-gu", "@dev_notify")
	r.must("boss-dev", "todo", "ask", "--replaces", "4", "--option", "Yes (Recommended)", "--option", "Never")

	r.must("boss-dev", "todo", "ask", "Last?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	check(t, "the only note", arg(r.notes(t, 1)[0], "-message"), "Last?")
	if data, err := os.ReadFile(filepath.Join(r.tmp, "timers")); err == nil {
		t.Errorf("❌ timers set: %q", data)
	}
}

// A first send that fails is reported at the ask, and the timer tries again.
func TestCardSendFails(t *testing.T) {
	r := newCardRig(t, "")
	r.fastTimers()
	stub := filepath.Join(r.bin, "terminal-notifier")
	good, err := os.ReadFile(stub)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, stub, "#!/nowhere\n")
	_, stderr, err := r.dev("manager", "", "todo", "ask", "Take over?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	writeFile(t, stub, string(good))
	if err != nil || !strings.Contains(stderr, "may get no notification of it: ") {
		t.Errorf("❌ ask: %v %q", err, stderr)
	}
	check(t, "the timer's note", arg(r.notes(t, 1)[0], "-message"), "Take over?")
}

// tmux itself runs the timer of a card under the manager, also once that closed.
func TestCardTimerRuns(t *testing.T) {
	r := newCardRig(t, "")
	r.fastTimers()
	r.must("boss-dev", "todo", "ask", "It's #1 $HOME?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	r.s.T("kill-session", "-t", "=manager:")
	check(t, "the timer's note", arg(r.notes(t, 1)[0], "-message"), "It's #1 $HOME?")
	time.Sleep(2500 * time.Millisecond)
	r.notes(t, 1)
	data, _ := os.ReadFile(filepath.Join(r.tmp, "timers"))
	check(t, "its timers", string(data), "180\n")
}

// A card whose boss is in view waits: its timer asks again until the user looks away, then notifies once.
func TestCardInView(t *testing.T) {
	r := newCardRig(t, "set -g focus-events on\n")
	r.fastTimers()
	out := newServer(t, "set -g focus-events on\n")
	out.T("new-session", "-d", "-s", "out", "-x", "160", "-y", "40")
	out.T("send-keys", "-t", "out", "TMUX= tmux -L "+r.s.socket+" attach -t manager", "Enter")
	focused := func() bool {
		f, _ := r.s.Try("list-clients", "-F", "#{client_flags}")
		return strings.Contains(f, "focused")
	}
	waitFor(t, "client focused", focused)
	r.card()
	waitFor(t, "asked again in view", func() bool {
		data, _ := os.ReadFile(filepath.Join(r.tmp, "timers"))
		return strings.HasPrefix(string(data), "180\n60\n")
	})
	if data, err := os.ReadFile(r.log); err == nil {
		t.Fatalf("❌ notified in view: %s", data)
	}
	out.T("send-keys", "-t", "out", "-H", "1b", "5b", "4f")
	waitFor(t, "client unfocused", func() bool { return !focused() })
	check(t, "once looked away", arg(r.notes(t, 1)[0], "-message"), handOnQ)
	time.Sleep(2500 * time.Millisecond)
	r.notes(t, 1)
}

// dev todo tally counts the manager's dialogs by kind, each once though a permission hook comes too; a boss's isn't one.
func TestManagerDialogsCounted(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify off\n")
	dialog := func(boss, event string, questions ...string) {
		t.Helper()
		var qs []map[string]any
		for _, q := range questions {
			opts := []map[string]string{{"label": "Yes"}, {"label": "No"}}
			if strings.HasPrefix(q, "Hand on") {
				opts[0]["label"] = "Hand it on (Recommended)"
			}
			qs = append(qs, map[string]any{"question": q, "options": opts})
		}
		in, _ := json.Marshal(map[string]any{"hook_event_name": event, "tool_name": "AskUserQuestion", "tool_input": map[string]any{"questions": qs}})
		r.hook(boss, string(in), "question")
	}
	dialog("manager", "PreToolUse", "dev #1: Merge?", "kite #2: Deploy?")
	dialog("manager", "PermissionRequest", "dev #1: Merge?", "kite #2: Deploy?")
	dialog("manager", "PreToolUse", "Hand on to boss-dev?")
	dialog("manager", "PreToolUse", "Permission: dev-w1 wants to run rm?")
	dialog("manager", "PreToolUse", "Take over the running bosses?")
	dialog("boss-dev", "PreToolUse", "Which one?")
	var got struct {
		Dialogs map[string]int `json:"manager_dialogs"`
	}
	if err := json.Unmarshal([]byte(r.must("", "todo", "tally", "--json")), &got); err != nil {
		t.Fatal(err)
	}
	check(t, "dialogs", fmt.Sprint(got.Dialogs), "map[dialogs:4 hand_on:1 own:1 prompts:1 relayed_asks:2]")
	if out := r.must("", "todo", "tally"); !strings.Contains(out, ": 4 with 5 questions: relayed asks 2, hand-on 1, permission prompts and dialogs 1, own 1\n") {
		t.Errorf("❌ tally: %s", out)
	}
}

// The commands the manager's prompt teaches: a card from a brief file, then that file sent unchanged on its approval, once.
func TestHandOnCardFromFile(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify off\n")
	brief := filepath.Join(r.tmp, "brief.md")
	writeFile(t, brief, handOnBrief+"\n")
	r.must("manager", "todo", "ask", handOnQ, "--hand-on", "boss-dev", "--brief-file", brief, "--context", brief)
	approve := func() {
		r.must("", append([]string{"todo", "answer", "manager", "1", "Hand it on", "--question", handOnQ}, r.pin(1)...)...)
	}
	approve()
	approval := regexp.MustCompile(`Hand it on \[approval:([0-9a-f]+) `)
	var id string
	waitFor(t, "the approval's note", func() bool {
		data, _ := os.ReadFile(filepath.Join(r.tmp, "manager.log"))
		if m := approval.FindSubmatch(data); m != nil {
			id = string(m[1])
		}
		return id != ""
	})
	send := func() (string, error) {
		_, stderr, err := r.dev("manager", handOnBrief+"\n", "agent", "prompt", "boss-dev", "--kind", "work", "--approval", id)
		return stderr, err
	}
	owed := func() bool {
		out, _, _ := r.dev("manager", `{"hook_event_name":"SessionStart","source":"compact","session_id":"c1"}`, "state", "idle")
		return strings.Contains(out, "on to boss-dev (card #1), not sent on that approval yet") && strings.Contains(out, "--approval "+id)
	}
	if !owed() {
		t.Error("❌ a compaction loses the approval not sent yet")
	}
	// Taken back, the approval is revoked (retained as evidence) and rejected; approved again, only the new one is valid.
	r.must("", "todo", "reopen", "manager", "1", "--question", handOnQ)
	if owed() {
		t.Error("❌ an approval taken back is still owed")
	}
	if stderr, err := send(); err == nil || !strings.Contains(stderr, "approval revoked before delivery") {
		t.Errorf("❌ sent on an approval taken back: %v %q", err, stderr)
	}
	approve()
	// Its note waits: the stub manager confirms no batch
	files, _ := filepath.Glob(filepath.Join(r.state, "dev", "handoffs", "*.approvals.json"))
	if len(files) != 1 {
		t.Fatalf("❌ approvals files after re-approval: %v", files)
	}
	var records []struct {
		ID         string `json:"id"`
		TargetBoss string `json:"target_boss"`
		ConsumedAt int64  `json:"consumed_at"`
		SentAt     int64  `json:"sent_at"`
		RevokedAt  int64  `json:"revoked_at"`
	}
	data, err := os.ReadFile(files[0])
	if err != nil || json.Unmarshal(data, &records) != nil {
		t.Fatalf("❌ reading approvals after re-approval: %v %s", err, data)
	}
	if len(records) != 2 {
		t.Fatalf("❌ expected 2 approval records (1 revoked + 1 active), got %d: %s", len(records), data)
	}
	var revokedOld bool
	var newID string
	for _, rec := range records {
		switch {
		case rec.ID == id:
			if rec.RevokedAt == 0 {
				t.Fatalf("❌ prior approval %s was not marked revoked: %s", id, data)
			}
			revokedOld = true
		case rec.RevokedAt == 0:
			if newID != "" {
				t.Fatalf("❌ multiple unrevoked approvals after re-approval: %s", data)
			}
			if rec.ID == "" || rec.ConsumedAt != 0 || rec.SentAt != 0 || rec.TargetBoss != "boss-dev" {
				t.Fatalf("❌ unexpected new approval record: %+v (%s)", rec, data)
			}
			newID = rec.ID
		default:
			t.Fatalf("❌ unexpected extra revoked approval record: %+v (%s)", rec, data)
		}
	}
	if !revokedOld || newID == "" {
		t.Fatalf("❌ approvals after re-approval missing revoked old=%v or newID=%q: %s", revokedOld, newID, data)
	}
	if stderr, err := send(); err == nil || !strings.Contains(stderr, "approval revoked before delivery") {
		t.Errorf("❌ revoked approval accepted after re-approval: %v %q", err, stderr)
	}
	id = newID
	if stderr, err := send(); err != nil {
		t.Fatalf("❌ the approved brief: %v %s", err, stderr)
	}
	waitFor(t, "the brief in the boss", func() bool {
		data, _ := os.ReadFile(filepath.Join(r.tmp, "boss-dev.log"))
		return strings.Contains(string(data), "Only the modules.")
	})
	if owed() {
		t.Error("❌ still owed once sent")
	}
	if out := r.must("", "agent", "handoffs"); !strings.Contains(out, "(approval:"+id+")") {
		t.Errorf("❌ the send isn't listed by its approval: %s", out)
	}
	if stderr, err := send(); err == nil || !strings.Contains(stderr, "already used") {
		t.Errorf("❌ sent twice on one approval: %v %q", err, stderr)
	}
}
