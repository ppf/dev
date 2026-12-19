package control

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/spent"
	"github.com/ppf/dev/internal/tmux"
)

// fakeClock advances only when slept on.
func fakeClock() Clock {
	now := time.Unix(0, 0)
	return Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}
}

func paneRow(session, pane, command, state, stateCmd, project, sidebar string) string {
	return tmux.FormatRow(session, "1", pane, "/nonexistent/"+session, "title", command, state, stateCmd, "", project, sidebar, "$"+session, "", "", "", "", "", "", "", "", "", "", "", "", "", "", "")
}

func TestList(t *testing.T) {
	rows := paneRow("app", "%1", "2.1.3", "idle", "2.1.3", "app", "%0") +
		paneRow("app", "%0", "dev", "", "", "app", "%0") +
		paneRow("shell", "%5", "zsh", "", "", "", "") +
		paneRow("cx", "%7", "codex", "", "", "", "")
	c := tmux.NewFake(func(args []string) (string, error) { return rows, nil })
	got, err := List(c)
	if err != nil {
		t.Fatal(err)
	}
	want := []Agent{
		{Session: "app", Pane: "%1", Label: "Claude", State: "idle", Project: "app", Path: "/nonexistent/app"},
		{Session: "cx", Pane: "%7", Label: "Codex", Path: "/nonexistent/cx"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
}

// A working Claude whose input box says it holds a queued prompt is listed queued.
func TestListQueued(t *testing.T) {
	queued := "✻ Nucleating… (5s)\n" + rule + "\n❯ Press up to edit queued messages\n" + rule + "\n"
	rows := paneRow("busy", "%1", "2.1.3", "working", "2.1.3", "", "") + paneRow("free", "%2", "2.1.3", "working", "2.1.3", "", "") +
		paneRow("idle", "%3", "2.1.3", "idle", "2.1.3", "", "")
	var captured []string
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "capture-pane" {
			captured = append(captured, args[len(args)-1])
			if args[len(args)-1] == "%1" {
				return queued, nil
			}
			return workingScreen, nil
		}
		return rows, nil
	})
	got, err := List(c)
	if err != nil || len(got) != 3 || !got[0].Queued || got[1].Queued || got[2].Queued {
		t.Errorf("List = %+v, %v; want only busy queued", got, err)
	}
	if !slices.Equal(captured, []string{"%1", "%2"}) {
		t.Errorf("captured %q, want only the working panes", captured)
	}
	a, err := Resolve(c, "busy")
	if err != nil || a.Queued {
		t.Errorf("Resolve(busy) = %+v, %v; want no capture", a, err)
	}
	if err := a.ReadQueued(c); err != nil || !a.Queued {
		t.Errorf("ReadQueued(busy) = %v, queued %v; want queued", err, a.Queued)
	}
	// A pane closed since list-panes isn't queued, and doesn't fail the list
	gone := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "capture-pane" {
			return "", &tmux.Error{Err: errors.New("exit status 1"), Stderr: "can't find pane: %1"}
		}
		return rows, nil
	})
	if got, err := List(gone); err != nil || len(got) != 3 || got[0].Queued {
		t.Errorf("List(pane gone) = %+v, %v", got, err)
	}
}

// A deciding Claude's AskUserQuestion dialog is listed whole, from its agent pane's @agent_question (not its
// session's first pane), with the recommended options marked; a permission's question, or one left over from
// an answered dialog, isn't.
func TestListQuestions(t *testing.T) {
	ask := `{"tool":"AskUserQuestion","questions":[` +
		`{"question":"Which repos?","header":"Scope","options":[{"label":"core only (Recommended)","description":"least risk"},{"label":"all","description":""}],"multiSelect":false},` +
		`{"question":"Add e2e?","header":"Tests","options":[{"label":"yes","description":""},{"label":"no (Recommended)","description":""}],"multiSelect":true}]}`
	line := func(session, pane, cmd, state, waitingFor, question string) string {
		return tmux.FormatRow(session, "1", pane, "/p/"+session, "t", cmd, state, cmd, "", "", "%0", "$"+session, "", "", "", "", "", "",
			waitingFor, question, "", "", "", "", "", "", "")
	}
	out := line("asks", "%0", "dev", "", "", "") + line("asks", "%1", "claude", "waiting", "permission_prompt", ask) +
		line("answered", "%2", "claude", "working", "", ask) + line("idle", "%3", "claude", "waiting", "idle_prompt", ask) +
		line("bash", "%4", "claude", "waiting", "permission_prompt", `{"tool":"Bash","command":"ls"}`)
	agents, err := List(tmux.NewFake(func([]string) (string, error) { return out, nil }))
	if err != nil || len(agents) != 4 {
		t.Fatalf("List = %+v, %v", agents, err)
	}
	want := []Question{
		{Header: "Scope", Question: "Which repos?", Options: []Option{{Label: "core only (Recommended)", Description: "least risk", Recommended: true}, {Label: "all"}}},
		{Header: "Tests", Question: "Add e2e?", MultiSelect: true, Options: []Option{{Label: "yes"}, {Label: "no (Recommended)", Recommended: true}}},
	}
	if !reflect.DeepEqual(agents[0].Questions, want) {
		t.Errorf("asks: questions = %+v, want %+v", agents[0].Questions, want)
	}
	for _, a := range agents[1:] {
		if a.Questions != nil {
			t.Errorf("%s: questions = %+v, want none", a.Session, a.Questions)
		}
	}
	b, err := json.Marshal(agents[0].Questions[1])
	if err != nil || string(b) != `{"header":"Tests","question":"Add e2e?","multi_select":true,"options":[{"label":"yes"},{"label":"no (Recommended)","recommended":true}]}` {
		t.Errorf("JSON = %s, %v", b, err)
	}
}

func TestListEmptyIsNotNil(t *testing.T) {
	c := tmux.NewFake(func(args []string) (string, error) { return paneRow("shell", "%5", "zsh", "", "", "", ""), nil })
	got, err := List(c)
	if err != nil || got == nil {
		t.Errorf("List = %#v, %v; want empty non-nil slice", got, err)
	}
}

func TestResolve(t *testing.T) {
	rows := paneRow("app", "%1", "2.1.3", "idle", "2.1.3", "", "") + paneRow("shell", "%5", "zsh", "", "", "", "")
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "has-session" {
			if args[2] == "=shell:" {
				return "", nil
			}
			return "", &tmux.Error{Err: errors.New("exit status 1")}
		}
		return rows, nil
	})
	for _, tt := range []struct{ target, pane, err string }{
		{"app", "%1", ""},
		{"%1", "%1", ""},
		{"ap", "", `no session "ap"`},
		{"shell", "", `session "shell" has no agent pane`},
		{"%5", "", "pane %5 is not an agent pane"},
	} {
		a, err := Resolve(c, tt.target)
		if a.Pane != tt.pane || (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("Resolve(%q) = %q, %v; want %q, %q", tt.target, a.Pane, err, tt.pane, tt.err)
		}
	}
}

// Only a worker some coordinator started counts as exited, once its agent pane is back at tmux's default shell and
// its session is older than a start takes; any other session without an agent keeps Resolve's error.
func TestResolveExited(t *testing.T) {
	const none = `session "w" has no agent pane`
	for _, tt := range []struct {
		name, starter, herd, command string
		age                          time.Duration
		err                          string
		stats                        string // ps states on its terminal
	}{
		{"exited", "$boss", "", "zsh", time.Minute, "", "Ss+ S"},
		{"exited, its starter gone", "$9", "", "zsh", time.Minute, "", "Ss+ S"},
		{"suspended", "$boss", "", "zsh", time.Minute, none + ": it may be suspended (Ctrl-Z), fg in its pane brings it back", "Ss+ T"},
		{"a command run by the shell (sh -c)", "$boss", "", "zsh", time.Minute, none, "Ss+ S+"},
		{"just started, at its shell still", "$boss", "", "zsh", exitedAfter - 5*time.Second, none, "Ss+ S"},
		{"an agent not registered", "$boss", "", "node", time.Minute, none, "Ss+ S"},
		{"the user's own session", "", "", "zsh", time.Minute, none, "Ss+ S"},
		{"a boss", "$boss", "1", "zsh", time.Minute, none, "Ss+ S"},
		{"an agent runs", "$boss", "", "codex", time.Minute, "", "Ss+ S"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer func(f func(string) ([]string, error)) { ttyStats = f }(ttyStats)
			ttyStats = func(string) ([]string, error) { return strings.Fields(tt.stats), nil }
			pane := func(session, id, command, starter, herd string) string {
				return tmux.FormatRow(session, "1", id, "/nonexistent/"+session, "", command, "", "", "", "app", "%0", "$"+session, starter, herd,
					"", "", "", "", "", "", "", "", "", "", "", "", "")
			}
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "list-panes":
					return pane("boss", "%9", "codex", "", "1") + pane("w", "%0", "dev", tt.starter, tt.herd) +
						pane("w", "%1", tt.command, tt.starter, tt.herd) + pane("w", "%2", "lazygit", tt.starter, tt.herd), nil
				case "display-message":
					if args[3] != "%1" {
						t.Errorf("read pane %s, want its agent pane %%1", args[3])
					}
					return tmux.FormatRow(tt.command, "/bin/zsh", strconv.FormatInt(time.Now().Add(-tt.age).Unix(), 10), "/dev/ttys1", "/nonexistent/started"), nil
				}
				return "", nil
			})
			a, err := ResolveExited(c, "w")
			if errString(err) != tt.err || err == nil && (a.Pane != "%1" || a.Exited != (tt.command == "zsh") || a.Exited && a.Path != "/nonexistent/started") {
				t.Fatalf("ResolveExited = %+v, %v; want error %q", a, err, tt.err)
			}
			if _, err := Resolve(c, "w"); a.Exited && !NoAgent(err) {
				t.Errorf("Resolve = %v, want no agent pane", err)
			}
			// Its agent back since: no longer closable as exited
			if err := settled(c, Agent{Session: "w", Pane: "%1", Exited: true}); (err == nil) != a.Exited {
				t.Errorf("settled = %v, exited %v", err, a.Exited)
			}
		})
	}
}

func TestRead(t *testing.T) {
	var calls [][]string
	c := tmux.NewFake(func(args []string) (string, error) {
		calls = append(calls, args)
		return "one\ntwo  \n\nthree\n\n   \n\n", nil
	})
	out, err := Read(c, "%1", 2, false)
	if err != nil || out != "\nthree\n" {
		t.Errorf("Read = %q, %v; want %q", out, err, "\nthree\n")
	}
	if want := []string{"capture-pane", "-p", "-J", "-S", "-2", "-t", "%1"}; len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("args = %q, want only %q", calls, want)
	}
	if _, err := Read(c, "%1", 0, false); err == nil {
		t.Error("Read with 0 lines: want error")
	}
}

// Read marks the input row Claude Code's dim suggestion fills, which plain text can't tell from typing; typed text
// stays unmarked.
func TestReadSuggestion(t *testing.T) {
	const rule = "────────────────────────────────────────"
	for _, tt := range []struct {
		row, want string
	}{
		{"❯ \x1b[2mrun it\x1b[0m", "❯ run it  [suggestion]"},
		{"❯ run it", "❯ run it"},
		{"❯ \x1b[2mrun the full suite\x1b[0m\n  \x1b[2mand report\x1b[0m", "❯ run the full suite  [suggestion]"},
	} {
		c := tmux.NewFake(func(args []string) (string, error) {
			screen := "output\n" + rule + "\n" + tt.row + "\n" + rule + "\n"
			if !slices.Contains(args, "-e") {
				screen = ansi.Strip(screen)
			}
			return screen, nil
		})
		out, err := Read(c, "%1", 10, true)
		if err != nil || !strings.Contains(out, "\n"+tt.want+"\n") {
			t.Errorf("%q: Read = %q, %v; want a line %q", tt.row, out, err, tt.want)
		}
		// Not a Claude pane: its screen as it is
		if out, err := Read(c, "%1", 10, false); err != nil || strings.Contains(out, "[suggestion]") {
			t.Errorf("%q: Read of another agent = %q, %v; want no mark", tt.row, out, err)
		}
	}
}

// promptRig fakes a pane whose status follows statuses, one per display-message (the last repeats), and
// whose screen is screen, or follows screens one per capture-pane (the last repeats); it records the other
// commands and the pasted text.
type promptRig struct {
	statuses []Status
	screen   string
	screens  []string
	cmds     []string
	pasted   string
	pasteErr error
	captures int
}

// marked is what a prompt leaves on its pane before it goes in (OptSent), as promptRig records it.
const marked = "set-option -p -t %1 " + OptSent

func (r *promptRig) client() *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			st := r.statuses[0]
			if len(r.statuses) > 1 {
				r.statuses = r.statuses[1:]
			}
			return tmux.FormatRow(st.Command, st.State, st.StateCmd, st.Prompts, st.WaitingFor, st.Since, st.Session, st.Active, st.Question, st.Answers), nil
		case "capture-pane":
			r.captures++
			if len(r.screens) == 0 {
				return r.screen, nil
			}
			screen := r.screens[0]
			if len(r.screens) > 1 {
				r.screens = r.screens[1:]
			}
			if !slices.Contains(args, "-e") {
				screen = ansi.Strip(screen)
			}
			return screen, nil
		case "load-buffer":
			b, err := os.ReadFile(args[3])
			r.pasted = string(b)
			return "", err
		}
		if args[0] == "set-option" && args[4] == OptSent {
			// Without its time and kind
			args = args[:5]
		}
		r.cmds = append(r.cmds, strings.Join(args, " "))
		if args[0] == "paste-buffer" && r.pasteErr != nil {
			return "", r.pasteErr
		}
		return "", nil
	})
}

func status(state, prompts string) Status {
	return Status{Command: "claude", State: state, StateCmd: "claude", Prompts: prompts}
}

// waitingFor is a waiting status recorded for a Notification of type why.
func waitingFor(why, prompts string) Status {
	st := status("waiting", prompts)
	st.WaitingFor = why
	return st
}

func TestPromptWait(t *testing.T) {
	codex := Status{Command: "codex"}
	tests := []struct {
		name     string
		statuses []Status
		want     string
		err      error
		errText  string
		sent     bool
	}{
		{name: "turn ends idle", statuses: []Status{status("idle", "4"), status("idle", "4"), status("working", "5"), status("idle", "5")}, want: "idle", sent: true},
		{name: "turn shorter than a poll", statuses: []Status{status("idle", ""), status("idle", "1")}, want: "idle", sent: true},
		{name: "idle reminder to a permission question", statuses: []Status{waitingFor("idle_prompt", "2"), status("working", "3"), waitingFor("permission_prompt", "3")}, want: "waiting", sent: true},
		{name: "permission dialog refused", statuses: []Status{waitingFor("permission_prompt", "2")}, errText: "agent is waiting for a decision (permission_prompt): read it and answer with send-keys"},
		{name: "waiting for an unknown reason refused", statuses: []Status{status("waiting", "2")}, errText: "agent is waiting for a decision (unknown): read it and answer with send-keys"},
		{name: "agent exits mid-turn", statuses: []Status{status("idle", "2"), status("working", "3"), {Command: "zsh", State: "working", StateCmd: "claude", Prompts: "3"}}, err: errGone, sent: true},
		{name: "state lost mid-turn", statuses: []Status{status("idle", "2"), status("working", "3"), {Command: "claude", Prompts: "3"}}, err: errGone, sent: true},
		{name: "never picked up", statuses: []Status{status("idle", "2")}, err: ErrStalled, sent: true},
		{name: "idle notification is not a pickup", statuses: []Status{status("idle", "2"), waitingFor("idle_prompt", "2")}, err: ErrStalled, sent: true},
		{name: "never settles", statuses: []Status{status("idle", "2"), status("working", "3")}, err: ErrTimeout, sent: true},
		{name: "busy agent refused", statuses: []Status{status("working", "2")}, errText: "agent is working: wait for it first"},
		{name: "codex refused", statuses: []Status{codex}, err: errNoState},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: tt.statuses}
			called := false
			st, err := PromptWaitSent(r.client(), fakeClock(), "%1", "line one\nline two;", 5*time.Second, time.Minute, func() { called = true })
			if called != tt.sent {
				t.Errorf("sent called = %v, want %v", called, tt.sent)
			}
			switch {
			case tt.err != nil && !errors.Is(err, tt.err), tt.errText != "" && (err == nil || err.Error() != tt.errText):
				t.Errorf("err = %v, want %v%s", err, tt.err, tt.errText)
			case tt.err == nil && tt.errText == "" && (err != nil || st.Trusted() != tt.want):
				t.Errorf("PromptWait = %q, %v; want %q", st.Trusted(), err, tt.want)
			}
			if sent := r.pasted != ""; sent != tt.sent {
				t.Fatalf("sent = %v, want %v", sent, tt.sent)
			}
			// Only a refusal before the paste says nothing was typed
			if err != nil && NotSent(err) == tt.sent {
				t.Errorf("NotSent(%v) = %v, want %v", err, NotSent(err), !tt.sent)
			}
			if !tt.sent {
				return
			}
			if r.pasted != "line one\nline two;" {
				t.Errorf("pasted %q", r.pasted)
			}
			buffer := "dev-agent-" + strconv.Itoa(os.Getpid())
			if want := []string{marked, "paste-buffer -p -d -b " + buffer + " -t %1", "send-keys -t %1 Enter"}; !slices.Equal(r.cmds, want) {
				t.Errorf("cmds = %q, want %q", r.cmds, want)
			}
		})
	}
}

// A timeout shorter than the stall limit says whether the prompt was seen taken, which a working state alone doesn't.
func TestPromptWaitUnpicked(t *testing.T) {
	for _, tt := range []struct {
		name     string
		statuses []Status
		unpicked bool
	}{
		{"counted, still working", []Status{status("idle", "2"), status("working", "3")}, false},
		{"never counted", []Status{status("idle", "2"), status("working", "2")}, true},
	} {
		r := &promptRig{statuses: tt.statuses}
		st, err := PromptWait(r.client(), fakeClock(), "%1", "next", 10*time.Second, 5*time.Second)
		if !errors.Is(err, ErrTimeout) || Unpicked(err) != tt.unpicked || st.Trusted() != "working" {
			t.Errorf("%s: %q, %v, unpicked %v; want a timeout, unpicked %v", tt.name, st.Trusted(), err, Unpicked(err), tt.unpicked)
		}
	}
}

// TestPromptWaitClear: /clear starts no turn (no prompt counted); the new session's SessionStart confirms it.
func TestPromptWaitClear(t *testing.T) {
	in := func(session string, st Status) Status {
		st.Session = session
		return st
	}
	cleared := Status{Command: "claude", Prompts: "4"}
	tests := []struct {
		name     string
		statuses []Status
		err      error
		errText  string
		sent     bool
	}{
		{name: "new session starts idle", statuses: []Status{in("a", status("idle", "4")), in("a", status("idle", "4")), cleared, in("b", status("idle", "4"))}, sent: true},
		{name: "idle-waiting before", statuses: []Status{in("a", waitingFor("idle_prompt", "4")), in("b", status("idle", "4"))}, sent: true},
		{name: "session never changes", statuses: []Status{in("a", status("idle", "4"))}, err: ErrStalled, sent: true},
		{name: "a counted prompt isn't the reset", statuses: []Status{in("a", status("idle", "4")), in("a", status("idle", "5"))}, err: ErrStalled, sent: true},
		{name: "no session recorded: refused", statuses: []Status{status("idle", "4")}, errText: "--wait confirms /clear by the new session its hook records, and this agent's hook records none at it (Codex, agy): send it without --wait"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: tt.statuses}
			st, err := PromptWait(r.client(), fakeClock(), "%1", "/clear\n", 5*time.Second, time.Minute)
			switch {
			case tt.err != nil && !errors.Is(err, tt.err), tt.errText != "" && (err == nil || err.Error() != tt.errText):
				t.Errorf("err = %v, want %v%s", err, tt.err, tt.errText)
			case tt.err == nil && tt.errText == "" && (err != nil || st.Session != "b" || st.Trusted() != "idle"):
				t.Errorf("PromptWait = %+v, %v; want session b idle", st, err)
			}
			if sent := r.pasted != ""; sent != tt.sent {
				t.Errorf("sent = %v, want %v", sent, tt.sent)
			}
			if err != nil && NotSent(err) == tt.sent {
				t.Errorf("NotSent(%v) = %v, want %v", err, NotSent(err), !tt.sent)
			}
		})
	}
}

func TestPrompt(t *testing.T) {
	// A busy agent queues the prompt, unless its screen shows a dialog its hooks haven't reported yet
	r := &promptRig{statuses: []Status{status("working", "1")}, screen: workingScreen}
	if queued, err := Prompt(r.client(), fakeClock(), "%1", "next"); err != nil || !queued || r.pasted != "next" {
		t.Errorf("Prompt(busy) = %v, %v, pasted %q; want queued", queued, err, r.pasted)
	}
	r = &promptRig{statuses: []Status{status("idle", "1")}}
	if queued, err := Prompt(r.client(), fakeClock(), "%1", "next"); err != nil || queued {
		t.Errorf("Prompt(idle) = %v, %v; want sent, not queued", queued, err)
	}
	r = &promptRig{statuses: []Status{status("working", "1")}, screen: dialogScreen}
	if _, err := Prompt(r.client(), fakeClock(), "%1", "next"); !NotSent(err) || r.pasted != "" {
		t.Errorf("Prompt(busy, dialog drawn) = %v, pasted %q; want error, nothing sent", err, r.pasted)
	}
	r = &promptRig{statuses: []Status{waitingFor("elicitation_dialog", "1")}}
	if _, err := Prompt(r.client(), fakeClock(), "%1", "2"); !NotSent(err) || r.pasted != "" {
		t.Errorf("Prompt(dialog) = %v, pasted %q; want error, nothing sent", err, r.pasted)
	}
	// A failed paste deletes the buffer and never presses Enter
	r = &promptRig{statuses: []Status{status("idle", "1")}, pasteErr: errors.New("no pane")}
	_, err := Prompt(r.client(), fakeClock(), "%1", "x")
	buffer := "dev-agent-" + strconv.Itoa(os.Getpid())
	if want := []string{marked, "paste-buffer -p -d -b " + buffer + " -t %1", "delete-buffer -b " + buffer}; !NotSent(err) || !slices.Equal(r.cmds, want) {
		t.Errorf("Prompt(paste fails) = %v, cmds %q; want error, %q", err, r.cmds, want)
	}
}

// Claude's screens with its input box back at the bottom (idle, working) and with a dialog in its place.
var (
	rule          = strings.Repeat("─", 40)
	idleScreen    = "  ⎿  Interrupted · What should Claude do instead?\n\n" + rule + "\n❯ \n" + rule + "\n  ⏸ manual mode on · ? for shortcuts\n\n"
	workingScreen = "⏺ Next step\n\n" + rule + "\n❯ \n" + rule + "\n  ⏸ manual mode on · esc to interrupt\n"
	dialogScreen  = rule + "\n Bash command\n\n   rm -rf build\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel · Tab to amend\n"
	cacheScreen   = strings.Repeat("▔", 40) + "\n   Change effort level?\n   This conversation is cached for the current\n   effort level.\n   ❯ 1. Yes, switch to high\n     2. No, go back\n"
	commandScreen = "⏺ Done.\n\n" + rule + "\n❯ /effort high\n" + rule + "\n  ⏸ manual mode on · ? for shortcuts\n"
	doneScreen    = "  ⎿  Set effort level to high\n\n" + rule + "\n❯ \n" + rule + "\n  ⏸ manual mode on · ? for shortcuts\n"
)

// TestPromptCommand: Claude fires no hook for a slash command it runs itself, and /effort and /model open
// a dialog mid-conversation, which the prompt confirms once it shows.
func TestPromptCommand(t *testing.T) {
	press := "send-keys -t %1 -l 1"
	pressed := func(r *promptRig) int { return strings.Count(strings.Join(r.cmds, "\n"), press) }
	tests := []struct {
		name    string
		screens []string
		errText string
		presses int
	}{
		{"cache dialog confirmed once", []string{commandScreen, cacheScreen, cacheScreen, doneScreen}, "", 1},
		{"no dialog", []string{doneScreen}, "", 0},
		{"a turn starts (a skill)", []string{workingScreen}, "", 0},
		{"another dialog", []string{dialogScreen}, "/effort opened a dialog: read it and answer with send-keys", 0},
		{"left in the input box", []string{commandScreen}, "/effort not seen running within 3s: read the pane", 0},
		{"left in the input box, wrapped", []string{strings.Replace(commandScreen, "❯ /effort high", "❯ /effort\n  high", 1)}, "/effort not seen running within 3s: read the pane", 0},
		{"dialog still open after 1", []string{cacheScreen}, "/effort not seen running within 3s: read the pane", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: []Status{status("idle", "1")}, screens: tt.screens}
			_, err := Prompt(r.client(), fakeClock(), "%1", "/effort high")
			if tt.errText == "" && err != nil || tt.errText != "" && (err == nil || err.Error() != tt.errText) {
				t.Errorf("Prompt = %v, want %q", err, tt.errText)
			}
			if got := pressed(r); got != tt.presses {
				t.Errorf("pressed 1 %d times, want %d; cmds %q", got, tt.presses, r.cmds)
			}
		})
	}
	// Plain text isn't a command: no screen read, no 1
	r := &promptRig{statuses: []Status{status("idle", "1")}, screen: cacheScreen}
	if _, err := Prompt(r.client(), fakeClock(), "%1", "/effort high\nand more"); err != nil || pressed(r) != 0 {
		t.Errorf("Prompt(multi-line) = %v, cmds %q", err, r.cmds)
	}

	// PromptWait: a command counts no prompt, its screen says it ran
	idle := []Status{status("idle", "1")}
	working := slices.Repeat([]string{workingScreen}, 60) // 12s of polls
	waits := []struct {
		name    string
		screens []string
		err     error
		presses int
	}{
		{"local command after its dialog", []string{commandScreen, cacheScreen, doneScreen}, nil, 1},
		{"a long command (/compact) outlasts the stall", append(working, doneScreen), nil, 0},
		{"left in the input box", []string{commandScreen}, ErrStalled, 0},
	}
	for _, tt := range waits {
		t.Run("wait: "+tt.name, func(t *testing.T) {
			r := &promptRig{statuses: idle, screens: tt.screens}
			st, err := PromptWait(r.client(), fakeClock(), "%1", "/effort high", 5*time.Second, time.Minute)
			if !errors.Is(err, tt.err) || tt.err == nil && st.Trusted() != "idle" {
				t.Errorf("PromptWait = %q, %v; want idle, %v", st.Trusted(), err, tt.err)
			}
			if got := pressed(r); got != tt.presses {
				t.Errorf("pressed 1 %d times, want %d", got, tt.presses)
			}
		})
	}
	// A command that starts a turn counts a prompt like any other
	r = &promptRig{statuses: []Status{status("idle", "1"), status("working", "2"), status("idle", "2")}, screen: workingScreen}
	if st, err := PromptWait(r.client(), fakeClock(), "%1", "/review", 5*time.Second, time.Minute); err != nil || st.Trusted() != "idle" {
		t.Errorf("PromptWait(skill) = %q, %v; want idle", st.Trusted(), err)
	}
}

// TestInterrupted: Esc ending a turn fires no hook, so a working state is checked against the screen.
func TestInterrupted(t *testing.T) {
	working := status("working", "3")
	working.Since = "50"
	settle := "if-shell -F -t %1 #{&&:#{==:#{@agent_state},working},#{&&:#{==:#{@agent_since},50},#{==:#{@agent_prompts},3}}} set-option -p -t %1 @agent_state idle"
	settled := func(r *promptRig) bool {
		return slices.ContainsFunc(r.cmds, func(c string) bool { return strings.HasPrefix(c, settle) })
	}
	r := &promptRig{statuses: []Status{working, status("idle", "3")}, screen: idleScreen}
	if st, err := PromptWait(r.client(), fakeClock(), "%1", "next", 5*time.Second, time.Minute); !errors.Is(err, ErrStalled) || st.Trusted() != "idle" || !settled(r) || r.pasted != "next" {
		t.Errorf("PromptWait(interrupted) = %q, %v, settled %v, pasted %q; want sent", st.Trusted(), err, settled(r), r.pasted)
	}
	r = &promptRig{statuses: []Status{working}, screen: workingScreen}
	if _, err := PromptWait(r.client(), fakeClock(), "%1", "next", 5*time.Second, time.Minute); err == nil || settled(r) {
		t.Errorf("PromptWait(working) = %v, settled %v; want refused", err, settled(r))
	}
	// A prompt just sent may not be drawn yet over the last turn's "Interrupted"
	fresh := working
	fresh.Active = strconv.FormatInt(time.Now().Unix(), 10)
	r = &promptRig{statuses: []Status{fresh}, screen: idleScreen}
	if st, err := ReadChecked(r.client(), "%1"); err != nil || st.Trusted() != "working" || settled(r) {
		t.Errorf("ReadChecked(just prompted) = %q, %v, settled %v; want working", st.Trusted(), err, settled(r))
	}
	// wait notices within screenEvery: its first read, five polls, then the screen check
	r = &promptRig{statuses: append(slices.Repeat([]Status{working}, 7), status("idle", "3")), screens: []string{workingScreen, idleScreen}}
	clk := fakeClock()
	start := clk.Now()
	st, err := Wait(r.client(), clk, "%1", time.Minute, func(s Status) bool { return s.Trusted() == "idle" })
	if err != nil || st.Trusted() != "idle" || !settled(r) || clk.Now().Sub(start) > 2*screenEvery {
		t.Errorf("Wait(interrupted later) = %q, %v after %s, settled %v", st.Trusted(), err, clk.Now().Sub(start), settled(r))
	}
}

// TestPromptDecisionGone: Claude fires no hook when its dialog is answered No or Esc, so the waiting state
// is checked against the screen before a prompt is refused.
func TestPromptDecisionGone(t *testing.T) {
	stale := waitingFor("permission_prompt", "2")
	stale.Since = "50"
	fresh := stale
	fresh.Since = strconv.FormatInt(time.Now().Unix(), 10)
	codex := stale
	codex.Command, codex.StateCmd = "codex", "codex"
	moved := stale
	moved.Since = "60"
	settle := "if-shell -F -t %1 #{&&:#{==:#{@agent_state},waiting},#{==:#{@agent_since},50}} set-option -p -t %1 @agent_state "
	tests := []struct {
		name     string
		statuses []Status
		screen   string
		settled  string // the state recorded, "" for none
		sent     bool
	}{
		{"answered No: settles idle and sends", []Status{stale, status("idle", "2")}, idleScreen, "idle", true},
		{"answered, Claude goes on: settles working and queues", []Status{stale, status("working", "2")}, workingScreen, "working", true},
		{"dialog still open: refused", []Status{stale}, dialogScreen, "", false},
		{"screen it doesn't know: refused", []Status{stale}, "", "", false},
		{"a new dialog since: refused", []Status{stale, moved}, idleScreen, "idle", false},
		{"decision just recorded, its dialog maybe not drawn yet: refused", []Status{fresh}, idleScreen, "", false},
		{"not Claude: refused", []Status{codex}, idleScreen, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: tt.statuses, screen: tt.screen}
			_, err := Prompt(r.client(), fakeClock(), "%1", "do X instead")
			if sent := r.pasted != ""; sent != tt.sent || sent != (err == nil) || err != nil && !NotSent(err) {
				t.Errorf("Prompt = %v, pasted %q; want sent %v", err, r.pasted, tt.sent)
			}
			var settled []string
			for _, cmd := range r.cmds {
				if rest, ok := strings.CutPrefix(cmd, settle); ok {
					settled = append(settled, rest)
				}
			}
			if tt.settled == "" && len(settled) > 0 || tt.settled != "" && (len(settled) != 1 || !strings.HasPrefix(settled[0], tt.settled+" ; ")) {
				t.Errorf("settled %q, want %q; cmds %q", settled, tt.settled, r.cmds)
			}
		})
	}
	// PromptWait needs an agent done with its turn: back to idle it sends, back to working it refuses
	r := &promptRig{statuses: []Status{stale, status("idle", "2"), status("idle", "3")}, screen: idleScreen}
	if st, err := PromptWait(r.client(), fakeClock(), "%1", "do X instead", 5*time.Second, time.Minute); err != nil || st.Trusted() != "idle" || r.pasted == "" {
		t.Errorf("PromptWait(answered No) = %q, %v, pasted %q; want idle, sent", st.Trusted(), err, r.pasted)
	}
	r = &promptRig{statuses: []Status{stale, status("working", "2")}, screen: workingScreen}
	if _, err := PromptWait(r.client(), fakeClock(), "%1", "x", 5*time.Second, time.Minute); err == nil || err.Error() != "agent is working: wait for it first" || r.pasted != "" {
		t.Errorf("PromptWait(Claude went on) = %v, pasted %q; want refused as working", err, r.pasted)
	}
}

func TestPromptEmpty(t *testing.T) {
	r := &promptRig{statuses: []Status{status("idle", "1")}}
	if _, err := Prompt(r.client(), fakeClock(), "%1", " \n"); !NotSent(err) || r.pasted != "" {
		t.Errorf("Prompt(blank) = %v, pasted %q; want error, nothing sent", err, r.pasted)
	}
}

func TestWait(t *testing.T) {
	idle := func(s Status) bool { return s.Trusted() == "idle" }
	r := &promptRig{statuses: []Status{status("working", "1"), status("working", "1"), status("idle", "1")}}
	if st, err := Wait(r.client(), fakeClock(), "%1", time.Minute, idle); err != nil || st.Trusted() != "idle" {
		t.Errorf("Wait = %q, %v; want idle", st.Trusted(), err)
	}
	r = &promptRig{statuses: []Status{status("working", "1")}}
	if _, err := Wait(r.client(), fakeClock(), "%1", time.Second, idle); !errors.Is(err, ErrTimeout) {
		t.Errorf("Wait on a busy agent = %v, want ErrTimeout", err)
	}
	// A crash leftover: the state's writer no longer runs in the pane
	gone := Status{Command: "zsh", State: "working", StateCmd: "claude"}
	r = &promptRig{statuses: []Status{gone}}
	if _, err := Wait(r.client(), fakeClock(), "%1", time.Minute, idle); !errors.Is(err, errNoState) {
		t.Errorf("Wait on a stale state = %v, want errNoState", err)
	}
	// /clear unsets the state briefly; an agent that left its pane fails after lostGrace, not the timeout
	cleared := status("", "1")
	r = &promptRig{statuses: []Status{status("working", "1"), cleared, cleared, status("idle", "1")}}
	if st, err := Wait(r.client(), fakeClock(), "%1", time.Minute, idle); err != nil || st.Trusted() != "idle" {
		t.Errorf("Wait across /clear = %q, %v; want idle", st.Trusted(), err)
	}
	r = &promptRig{statuses: []Status{status("working", "1"), gone}}
	clk := fakeClock()
	start := clk.Now()
	if _, err := Wait(r.client(), clk, "%1", time.Minute, idle); !errors.Is(err, errGone) || clk.Now().Sub(start) > 2*lostGrace {
		t.Errorf("Wait on an exited agent = %v after %s, want errGone within %s", err, clk.Now().Sub(start), 2*lostGrace)
	}
}

// /clear's start hook may outlast lostGrace: PromptWait waits up to stall while the agent still runs in the pane.
func TestPromptWaitClearSlowHook(t *testing.T) {
	with := func(state, session string) Status {
		st := status(state, "1")
		st.Session = session
		return st
	}
	before, unset := with("idle", "s0"), Status{Command: "claude"}
	slow := append([]Status{before}, slices.Repeat([]Status{unset}, int(2*lostGrace/pollInterval))...)
	exited := Status{Command: "zsh"}
	// Exits less than lostGrace before the 10 s stall
	late := slices.Repeat([]Status{before}, int(9*time.Second/pollInterval)+1)
	for _, tt := range []struct {
		name     string
		statuses []Status
		err      error
	}{
		{"hook slower than lostGrace", append(slow, with("idle", "s1")), nil},
		{"new session never recorded", []Status{before, unset}, errClearing},
		{"/clear never ran", []Status{before}, ErrStalled},
		{"agent exits", []Status{before, exited}, errGone},
		{"agent exits just before stall", append(late, exited), errGone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: tt.statuses}
			st, err := PromptWait(r.client(), fakeClock(), "%1", "/clear", 10*time.Second, time.Minute)
			if !errors.Is(err, tt.err) || tt.err == nil && st.Session != "s1" || tt.err == errClearing && errors.Is(err, ErrStalled) {
				t.Errorf("session %q, err %v; want %v", st.Session, err, tt.err)
			}
			// Only the pane /clear left without a state is registered again
			if got := strings.Contains(strings.Join(r.cmds, "\n"), "if-shell -F -t %1 #{&&:#{==:#{@agent_state},},#{==:#{pane_current_command},claude}} set-option -p -t %1 @agent_state waiting ; set-option -p -t %1 @agent_waiting_for not_ready"); got != (tt.err == errClearing) {
				t.Errorf("pane registered = %v on %v: %q", got, tt.err, r.cmds)
			}
		})
	}
}

func TestPromptCleared(t *testing.T) {
	const rule = "────────────────────"
	box := func(row string) string { return rule + "\n" + row + "\n" + rule + "\n" }
	const dialog = "  Pick one\n  ❯ 1. Yes\n    2. No\n"
	notReady, idle, hooked := waitingFor(agent.NotReady, "1"), waitingFor(agent.NotReady, "1"), waitingFor(agent.NotReady, "1")
	idle.State, hooked.State, hooked.Session = agent.Idle, agent.Idle, "s1"
	for _, tt := range []struct {
		name     string
		statuses []Status
		screens  []string
		settled  bool
		err      error
	}{
		{"dialog", []Status{notReady}, []string{dialog}, false, errNotReady},
		{"draft", []Status{notReady}, []string{box("❯ a draft")}, false, errNotReady},
		{"working", []Status{notReady}, []string{"❯ hi\n✻ Hashing… (3s)\n" + box("❯ ")}, false, errNotReady},
		{"empty box", []Status{notReady, idle}, []string{box("❯ ")}, true, nil},
		{"dialog after it was seen ready", []Status{notReady, idle}, []string{box("❯ "), dialog}, true, errNotReady},
		{"recorded idle earlier, a dialog since", []Status{idle}, []string{dialog}, false, errNotReady},
		{"its hook came", []Status{hooked}, []string{dialog}, false, nil},
	} {
		for name, send := range map[string]func(*tmux.Client) error{
			"Prompt":               func(c *tmux.Client) error { _, err := Prompt(c, fakeClock(), "%1", "go"); return err },
			"CheckPromptWaitReady": func(c *tmux.Client) error { return CheckPromptWaitReady(c, "%1") },
			"PromptWait": func(c *tmux.Client) error {
				_, err := PromptWait(c, fakeClock(), "%1", "go", time.Second, time.Minute)
				if errors.Is(err, ErrStalled) {
					return nil // sent: the rig records no turn
				}
				return err
			},
		} {
			t.Run(tt.name+" "+name, func(t *testing.T) {
				r := &promptRig{statuses: slices.Clone(tt.statuses), screens: slices.Clone(tt.screens)}
				if err := send(r.client()); !errors.Is(err, tt.err) {
					t.Fatalf("err %v, want %v", err, tt.err)
				}
				if sent := r.pasted != ""; sent != (tt.err == nil && name != "CheckPromptWaitReady") {
					t.Errorf("pasted %q on %v", r.pasted, tt.err)
				}
				if settled := strings.Contains(strings.Join(r.cmds, "\n"), "#{==:#{@agent_waiting_for},not_ready}} set-option -p -t %1 @agent_state idle"); settled != tt.settled {
					t.Errorf("recorded idle = %v, want %v: %q", settled, tt.settled, r.cmds)
				}
			})
		}
	}
}

func TestPromptWaitClearTimeoutBeforeStall(t *testing.T) {
	before := status("idle", "1")
	before.Session = "s0"
	r := &promptRig{statuses: []Status{before, {Command: "claude"}}}
	_, err := PromptWait(r.client(), fakeClock(), "%1", "/clear", 10*time.Second, 5*time.Second)
	if !errors.Is(err, ErrTimeout) || !strings.Contains(strings.Join(r.cmds, "\n"), "@agent_waiting_for not_ready") {
		t.Errorf("err %v, want ErrTimeout and the pane registered: %q", err, r.cmds)
	}
}

// A pane Claude left not ready, now running Codex: the leftover reason isn't Codex's.
func TestCheckClearedBoxOtherAgent(t *testing.T) {
	r := &promptRig{}
	st := Status{Command: "codex", State: agent.Idle, StateCmd: "codex", WaitingFor: agent.NotReady}
	if err := checkClearedBox(r.client(), "%1", st); err != nil {
		t.Error(err)
	}
}

func TestSendKeys(t *testing.T) {
	r := &promptRig{}
	if err := SendKeys(r.client(), "%1", []string{"Esc", "shift+tab", "1", ";", "é"}); err != nil {
		t.Fatal(err)
	}
	want := []string{marked, "send-keys -t %1 Escape", "send-keys -t %1 BTab", "send-keys -t %1 -l 1", `send-keys -t %1 -l \;`, "send-keys -t %1 -l é"}
	if !slices.Equal(r.cmds, want) {
		t.Errorf("cmds = %q, want %q", r.cmds, want)
	}
	r = &promptRig{}
	if err := SendKeys(r.client(), "%1", []string{"enter", "ctrl+z"}); err == nil || len(r.cmds) != 0 {
		t.Errorf("SendKeys(unknown) = %v, sent %q; want error, nothing sent", err, r.cmds)
	}
}

func TestAwaitAgent(t *testing.T) {
	registered := false
	var captured []string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "capture-pane":
			captured = args
			return "Do you trust this folder?\n\n", nil
		}
		if registered {
			return paneRow("app", "%1", "2.1.3", "idle", "2.1.3", "app", ""), nil
		}
		return paneRow("app", "%1", "zsh", "", "", "app", ""), nil
	})
	clk := fakeClock()
	_, err := AwaitAgent(c, clk, "app", 2*time.Second)
	if !errors.Is(err, ErrTimeout) || !strings.HasSuffix(err.Error(), `session "app" has no agent pane; its screen:`+"\nDo you trust this folder?") {
		t.Errorf("AwaitAgent timeout = %v", err)
	}
	if want := []string{"capture-pane", "-p", "-t", "=app:1"}; !slices.Equal(captured, want) {
		t.Errorf("captured %q, want %q", captured, want)
	}
	registered = true
	if a, err := AwaitAgent(c, clk, "app", time.Second); err != nil || a.Pane != "%1" {
		t.Errorf("AwaitAgent = %+v, %v", a, err)
	}
	// Anything but "no agent yet" fails at once
	broken := tmux.NewFake(func(args []string) (string, error) { return "", errors.New("server exited") })
	start := clk.Now()
	if _, err := AwaitAgent(broken, clk, "app", time.Minute); err == nil || errors.Is(err, ErrTimeout) || clk.Now() != start {
		t.Errorf("AwaitAgent on a broken server = %v after %s", err, clk.Now().Sub(start))
	}
}

func TestListStartedByAndHerd(t *testing.T) {
	outside := map[string]string{"by-name": "1"} // started with --boss
	// Started with --model and --effort, or only one of them
	model, effort := map[string]string{"fix-login": "sonnet", "herd": "opus"}, map[string]string{"fix-login": "medium", "mine-too": "low"}
	line := func(session, id, pane, startedBy, herd string) string {
		return tmux.FormatRow(session, "1", pane, "/p/"+session, "t", "claude", "idle", "claude", "", "", "", id, startedBy, herd, "", outside[session],
			model[session], effort[session], "", "", "", "", "", "", "", "", "")
	}
	out := line("herd", "$1", "%1", "", "1") + line("fix-login", "$2", "%2", "$1", "") + line("mine-too", "$3", "%3", "$1", "") +
		line("user", "$4", "%4", "", "") + line("orphan", "$5", "%5", "$9", "") +
		line("by-name", "$6", "%6", "herd", "") + line("not-a-boss", "$7", "%7", "user", "")
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-panes":
			return out, nil
		case "display-message":
			return "herd\n", nil
		}
		return "", nil
	})
	agents, _, err := list(c)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range agents {
		got[a.Session] = fmt.Sprintf("%s/%v/%v", a.StartedBy, a.Boss, a.Outside)
	}
	want := map[string]string{"herd": "/true/false", "fix-login": "herd/false/false", "mine-too": "herd/false/false", "user": "/false/false",
		"orphan": "/false/false", "by-name": "herd/false/true", "not-a-boss": "/false/false"}
	if !maps.Equal(got, want) {
		t.Errorf("started_by/herd/outside = %v, want %v", got, want)
	}
	started, err := json.Marshal(agents[:4])
	if err != nil {
		t.Fatal(err)
	}
	if got := regexp.MustCompile(`"(model|effort)":"[^"]*"|"session":"user"`).FindAllString(string(started), -1); !slices.Equal(got,
		[]string{`"model":"opus"`, `"model":"sonnet"`, `"effort":"medium"`, `"effort":"low"`, `"session":"user"`}) {
		t.Errorf("model and effort in JSON = %q, want each only where it was given", got)
	}
	mine, err := StartedBy(c, agents, "%1")
	if err != nil || len(mine) != 3 || mine[0].Session != "fix-login" || mine[1].Session != "mine-too" || mine[2].Session != "by-name" {
		t.Errorf("StartedBy = %+v, %v; want fix-login, mine-too and by-name", mine, err)
	}
}

// A boss resting while its workers work keeps state idle and carries workers_working, as the sidebar counts them: a
// worker in a planned wait doesn't count, and a boss in an ask (its own note), a dialog or a resume carries none.
func TestListWorkersWorking(t *testing.T) {
	held := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	type opts struct{ waitingFor, waitUntil, note, resume string }
	line := func(session, id, state, startedBy, herd string, o opts) string {
		return tmux.FormatRow(session, "1", "%"+id[1:], "/p/"+session, "t", "claude", state, "claude", "", "", "", id, startedBy, herd, "", "",
			"", "", o.waitingFor, "", o.waitUntil, "CI", "", "", "", o.note, o.resume)
	}
	out := line("boss", "$1", "idle", "", "1", opts{}) + line("w1", "$2", "working", "$1", "", opts{}) +
		line("w2", "$3", "working", "$1", "", opts{}) + line("w3", "$4", "working", "$1", "", opts{waitUntil: held}) +
		line("asking", "$5", "idle", "", "1", opts{note: "asks: VPN?"}) + line("w4", "$6", "working", "$5", "", opts{}) +
		line("deciding", "$7", "waiting", "", "1", opts{waitingFor: "permission_prompt"}) + line("w5", "$8", "working", "$7", "", opts{}) +
		line("resuming", "$9", "idle", "", "1", opts{resume: held}) + line("w6", "$10", "working", "$9", "", opts{})
	agents, _, err := list(tmux.NewFake(func([]string) (string, error) { return out, nil }))
	if err != nil {
		t.Fatal(err)
	}
	got, all := map[string]string{}, map[string]int{}
	for _, a := range agents {
		if a.Boss {
			all[a.Session] = a.AllWorking
		}
		data, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		got[a.Session] = strings.Join(regexp.MustCompile(`"state":"[^"]*"|"workers_working":\d+`).FindAllString(string(data), -1), ",")
	}
	want := map[string]string{"boss": `"state":"idle","workers_working":2`, "w1": `"state":"working"`, "w2": `"state":"working"`,
		"w3": `"state":"working"`, "asking": `"state":"idle"`, "w4": `"state":"working"`, "deciding": `"state":"waiting"`,
		"w5": `"state":"working"`, "resuming": `"state":"idle"`, "w6": `"state":"working"`}
	if !maps.Equal(got, want) {
		t.Errorf("state and workers_working = %v, want %v", got, want)
	}
	if want := map[string]int{"boss": 2, "asking": 1, "deciding": 1, "resuming": 1}; !maps.Equal(all, want) {
		t.Errorf("AllWorking = %v, want %v whatever the boss does", all, want)
	}
}

func TestBossPane(t *testing.T) {
	c := tmux.NewFake(func(args []string) (string, error) {
		target := args[len(args)-1]
		if args[0] == "display-message" {
			target = args[len(args)-2]
		}
		switch {
		case target == "=gone:":
			return "", errors.New("can't find session: gone")
		case args[0] == "has-session":
			return "", nil
		case target == "=boss:":
			return "%1\t1\n", nil
		case target == "=dying:":
			return "\t\n", nil
		}
		return "%2\t\n", nil
	})
	for session, want := range map[string]string{
		"boss":  "%1",
		"user":  "user is not a boss session (dev boss)",
		"gone":  `no session "gone": tmux has-session -t =gone:: can't find session: gone`,
		"dying": `no session "dying"`,
	} {
		got, err := BossPane(c, session)
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("BossPane(%s) = %q, want %q", session, got, want)
		}
	}
}

func TestListCostOff(t *testing.T) {
	row := tmux.FormatRow("app", "1", "%1", "/nonexistent/app", "t", "claude", "idle", "claude", "1.5", "", "", "$app", "", "", "off", "", "", "", "", "", "", "", "", "", "", "", "")
	got, err := List(tmux.NewFake(func([]string) (string, error) { return row, nil }))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].HideCost || got[0].CostUSD == nil || *got[0].CostUSD != 1.5 {
		t.Errorf("List = %+v, want HideCost with cost_usd 1.5 kept", got)
	}
}

// A boss carries its total with what closed under it (cost_total_usd, cost_closed_usd) beside its own cost_usd; a
// worker carries neither; an unreadable ledger gives cost_error in place of a total that would miss it.
func TestListCostTotal(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ended := tmux.NewFake(func([]string) (string, error) { return tmux.FormatRow("/s", "$1", "100", "1", "", "8", "closed"), nil })
	if err := spent.Ended(ended, "%1", "closed"); err != nil {
		t.Fatal(err)
	}
	rows := tmux.FormatRow("boss", "1", "%1", "/nonexistent/boss", "t", "claude", "idle", "claude", "2", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "/s", "100", "c-boss", "", "") +
		tmux.FormatRow("w", "1", "%2", "/nonexistent/w", "t", "claude", "idle", "claude", "4", "", "", "$2", "boss", "", "", "", "", "", "", "", "", "", "/s", "200", "c-w", "", "")
	list := func() string {
		t.Helper()
		got, _, err := list(tmux.NewFake(func([]string) (string, error) { return rows, nil }))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	out := list()
	for _, want := range []string{`"session":"boss","pane":"%1"`, `"cost_usd":2,"cost_total_usd":14,"cost_closed_usd":8`, `"session":"w"`} {
		if !strings.Contains(out, want) {
			t.Errorf("list --json = %s, want %s", out, want)
		}
	}
	if w := out[strings.Index(out, `"session":"w"`):]; strings.Contains(w, "cost_total_usd") || !strings.Contains(w, `"cost_usd":4`) {
		t.Errorf("worker: %s", w)
	}
	paths, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "spent", "*.json"))
	if len(paths) != 1 {
		t.Fatalf("ledgers %v", paths)
	}
	if err := os.WriteFile(paths[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := list(); strings.Contains(out, "cost_total_usd") || !strings.Contains(out, `"cost_error":"spent: `+paths[0]) {
		t.Errorf("unreadable ledger: %s", out)
	}
}

func TestSendText(t *testing.T) {
	for text, want := range map[string]string{
		"-R":     "send-keys -t %1 -l -- -R",
		"a;b":    "send-keys -t %1 -l -- a;b",
		"done;":  `send-keys -t %1 -l -- done\;`,
		"medium": "send-keys -t %1 -l -- medium",
	} {
		r := &promptRig{}
		if err := SendText(r.client(), "%1", text); err != nil || !slices.Equal(r.cmds, []string{marked, want}) {
			t.Errorf("SendText(%q) ran %q, %v; want the mark, then %q", text, r.cmds, err, want)
		}
	}
}

// A pane keeps when, from where, what kind and how much dev last gave its agent, and never the text: only the send itself has it.
func TestLastSent(t *testing.T) {
	t.Setenv("TMUX_PANE", "")
	options := map[string]string{}
	var marks []string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			return options[OptSent] + " " + options[optSentAs] + "\n", nil
		case "set-option":
			marks = append(marks, strings.Join(args, " "))
			options[args[4]], options[args[len(args)-2]] = args[5], args[len(args)-1]
		}
		return "", nil
	})
	if got, err := LastSent(c, "%1"); err != nil || got != nil {
		t.Fatalf("LastSent of a pane never sent to = %+v, %v", got, err)
	}
	for _, tt := range []struct {
		send   func() error
		kind   string
		length int
	}{
		{func() error { return MarkSent(c, "%1", "zażółć #{x}\n") }, sentPrompt, 12},
		{func() error { return SendText(c, "%1", "zażółć;") }, sentKeys, 7},
		{func() error { return SendKeys(c, "%1", []string{"ż", "enter"}) }, sentKeys, 2},
	} {
		before := time.Now()
		if err := tt.send(); err != nil {
			t.Fatal(err)
		}
		got, err := LastSent(c, "%1")
		if err != nil || got.Kind != tt.kind || got.Length != tt.length || got.By != "dev" || got.At.Before(before.Truncate(0)) {
			t.Errorf("LastSent = %+v, %v; want %s of %d", got, err, tt.kind, tt.length)
		}
	}
	if all := strings.Join(marks, "\n"); len(marks) != 3 || strings.Contains(all, "ż") || strings.Contains(all, "enter") {
		t.Errorf("the marks hold the text: %s", all)
	}
	options[optSentAs] = "keys"
	if got, err := LastSent(c, "%1"); err == nil {
		t.Errorf("a damaged mark read as %+v", got)
	}
}

// An agent pane's planned wait shows in list and get --json; none leaves "wait" out.
func TestListWait(t *testing.T) {
	row := tmux.FormatRow("app", "1", "%1", "/nonexistent/app", "t", "claude", "idle", "claude", "", "", "", "$app", "", "", "", "", "", "", "", "", "1700000000", "Codex limit resets", "", "", "", "", "") +
		tmux.FormatRow("web", "1", "%2", "/nonexistent/web", "t", "claude", "idle", "claude", "", "", "", "$web", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "")
	got, err := List(tmux.NewFake(func([]string) (string, error) { return row, nil }))
	if err != nil || len(got) != 2 {
		t.Fatalf("List = %+v, %v", got, err)
	}
	app, _ := json.Marshal(got[0])
	web, _ := json.Marshal(got[1])
	want := `"wait":{"until":"` + time.Unix(1700000000, 0).Format(time.RFC3339) + `","reason":"Codex limit resets"}`
	if !strings.Contains(string(app), want) || strings.Contains(string(web), `"wait"`) {
		t.Errorf("JSON\n%s\n%s\nwant %s on app only", app, web, want)
	}
}

// An agy pane waiting on a permission prompt settles from its screen once the prompt is gone (declined or cancelled:
// no hook); a question never does (its PostToolUse settles it, and its hook records it before agy draws it).
func TestReadCheckedAgy(t *testing.T) {
	screen := func(name string) string {
		raw, err := os.ReadFile("../screen/testdata/" + name + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(raw), `\x1b`, "\x1b")
	}
	const permission = `{"tool":"Bash","command":"echo hi"}`
	const question = `{"tool":"AskUserQuestion","questions":[{"question":"Red or blue?"}]}`
	stale := Status{Command: "agy", State: "waiting", StateCmd: "agy", Prompts: "2", WaitingFor: "permission_prompt", Since: "50"}
	fresh := stale
	fresh.Since = strconv.FormatInt(time.Now().Unix(), 10)
	settle := "if-shell -F -t %1 #{&&:#{==:#{@agent_state},waiting},#{==:#{@agent_since},50}} set-option -p -t %1 @agent_state "
	tests := []struct {
		name     string
		st       Status
		question string
		answered string // @agent_agy_answered
		screen   string
		settled  string // the state recorded, "" for none
	}{
		{"declined: idle", stale, permission, "", "agy-declined", "idle"},
		{"approved, no hook yet: working", stale, permission, "", "agy-working", "working"},
		{"still open", stale, permission, "", "agy-permission", ""},
		{"just recorded", fresh, permission, "", "agy-idle", ""},
		{"a question: left to its hook", stale, question, "", "agy-idle", ""},
		{"an earlier question's answer", stale, question, "40", "agy-idle", ""},
		{"a question answered, its PostToolUse before agy's input box came back: working", stale, question, "50", "agy-working", "working"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cmds []string
			c := tmux.NewFake(func(args []string) (string, error) {
				switch {
				case args[0] == "display-message" && args[len(args)-1] == "#{@agent_agy_answered} #{@agent_question}":
					return tt.answered + " " + tt.question + "\n", nil
				case args[0] == "display-message":
					st := tt.st
					return tmux.FormatRow(st.Command, st.State, st.StateCmd, st.Prompts, st.WaitingFor, st.Since, st.Session, st.Active), nil
				case args[0] == "capture-pane":
					return screen(tt.screen), nil
				}
				cmds = append(cmds, strings.Join(args, " "))
				return "", nil
			})
			if _, err := ReadChecked(c, "%1"); err != nil {
				t.Fatal(err)
			}
			var settled []string
			for _, cmd := range cmds {
				if rest, ok := strings.CutPrefix(cmd, settle); ok {
					settled = append(settled, rest)
				}
			}
			if tt.settled == "" && len(cmds) > 0 || tt.settled != "" && (len(settled) != 1 || !strings.HasPrefix(settled[0], tt.settled+" ; ")) {
				t.Errorf("cmds %q, want settled %q", cmds, tt.settled)
			}
		})
	}
}

// A permission prompt agy draws between the paste and its Enter doesn't get the Enter: no hook tells it. A footer agy
// hasn't drawn yet is waited for.
func TestPromptAgyDialogBeforeEnter(t *testing.T) {
	screen := func(name string) string {
		raw, err := os.ReadFile("../screen/testdata/" + name + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(raw), `\x1b`, "\x1b")
	}
	idle := Status{Command: "agy", State: "idle", StateCmd: "agy", Prompts: "1"}
	for _, tt := range []struct {
		name    string
		screens []string // after the paste, the last one repeated
		enter   bool
	}{
		{"its input box still there: Enter", []string{"agy-idle"}, true},
		{"just started, its footer not drawn yet: Enter once it is", []string{"agy-banner-blank-footer", "agy-banner-blank-footer", "agy-banner-draft"}, true},
		{"its footer never drawn: no Enter", []string{"agy-banner-blank-footer"}, false},
		{"a permission prompt drawn meanwhile: no Enter", []string{"agy-permission"}, false},
		{"a permission prompt drawn instead of its footer: no Enter", []string{"agy-banner-blank-footer", "agy-permission"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: []Status{idle}, screens: []string{screen("agy-idle")}}
			for _, name := range tt.screens {
				r.screens = append(r.screens, screen(name))
			}
			_, err := Prompt(r.client(), fakeClock(), "%1", "go on")
			entered := slices.Contains(r.cmds, "send-keys -t %1 Enter")
			if entered != tt.enter || (err == nil) != tt.enter || r.pasted != "go on" || err != nil && NotSent(err) {
				t.Errorf("Prompt = %v, Enter %v, pasted %q; cmds %q", err, entered, r.pasted, r.cmds)
			}
		})
	}
}

func TestPromptRefusesAgyFileAccessDialog(t *testing.T) {
	fileAccess := "File access\n──────────────────────────────────────\n\nRead:\n/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"
	generalMenu := "Approve this action?\n> 1. Yes, continue\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	working := Status{Command: "agy", State: "working", StateCmd: "agy", Prompts: "1", Since: "50", Active: "50"}
	for _, tt := range []struct {
		name   string
		screen string
	}{
		{"file access dialog", fileAccess},
		{"general numbered menu", generalMenu},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: []Status{working}, screens: []string{tt.screen, tt.screen}}
			_, err := Prompt(r.client(), fakeClock(), "%1", "keep going")
			if err == nil || !NotSent(err) || !strings.Contains(err.Error(), "permission dialog") || r.pasted != "" {
				t.Errorf("Prompt = %v (NotSent %v), pasted %q; want permission dialog refusal before paste", err, NotSent(err), r.pasted)
			}
		})
	}
}

func TestReadCheckedCodexRateLimit(t *testing.T) {
	working := Status{Command: "codex", State: "working", StateCmd: "codex", Prompts: "3", Since: "50", Active: "50"}
	withoutDialog := "■ You’ve hit your usage limit. Upgrade to Pro or try again at Dec 7th, 2026 2:29 AM.\n\n› Ask Codex to do anything\n\n  5h 0% left · weekly 84% left\n"
	withDialog := "■ You’ve hit your usage limit. Upgrade to Pro or try again at Dec 7th, 2026 2:29 AM.\n\n  Approaching rate limits\n  Switch to gpt-6-luna for lower credit usage?\n› 1. Switch to gpt-6-luna\n  2. Keep current model\n  enter select · esc back\n"
	normalWorking := "• Working (12s • esc to interrupt)\n\n› Ask Codex to do anything\n"

	for _, tt := range []struct {
		name       string
		screen     string
		wantSettle bool
	}{
		{"without dialog settles to idle and takeable", withoutDialog, true},
		{"with dialog settles to idle and takeable", withDialog, true},
		{"normal working stays working", normalWorking, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := working
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "display-message":
					return tmux.FormatRow(st.Command, st.State, st.StateCmd, st.Prompts, st.WaitingFor, st.Since, st.Session, st.Active), nil
				case "capture-pane":
					return tt.screen, nil
				case "if-shell":
					// Simulate tmux atomically setting @agent_state idle.
					st.State = "idle"
					st.Since = "100"
					return "", nil
				}
				return "", nil
			})
			err := settled(c, Agent{Session: "dev-w1", Pane: "%1"})
			if tt.wantSettle && (err != nil || st.State != "idle") {
				t.Fatalf("settled = %v, state = %q; want nil and idle", err, st.State)
			}
			if !tt.wantSettle && (err == nil || st.State != "working") {
				t.Fatalf("settled = %v, state = %q; want error and working", err, st.State)
			}
		})
	}
}

// A working Codex whose turn ended without its Stop hook (a refusal, an error, Esc) settles idle only when its rollout
// names the end of its own turn since its last hook and its input box is back; what its screen lacks proves nothing.
func TestReadCheckedCodexTurnEndedWithoutHook(t *testing.T) {
	prompted := time.Now().Add(-time.Minute).Truncate(time.Second)
	event := func(after time.Duration, payload string) string {
		return `{"timestamp":"` + prompted.Add(after).UTC().Format("2006-01-02T15:04:05.000Z") + `","type":"event_msg","payload":` + payload + "}\n"
	}
	started := event(-200*time.Millisecond, `{"type":"task_started","turn_id":"t2"}`)
	finished := event(5*time.Second, `{"type":"task_complete","turn_id":"t2","last_agent_message":"Done."}`)
	refused := event(5*time.Second, `{"type":"task_complete","turn_id":"t2","last_agent_message":null,"error":{"message":"This content was flagged for possible cybersecurity risk.","codex_error_info":"cyber_policy"}}`)
	settings := event(6*time.Second, `{"type":"thread_settings_applied"}`)
	aborted := event(5*time.Second, `{"type":"turn_aborted","turn_id":"t2","reason":"interrupted"}`)
	earlier := event(-10*time.Second, `{"type":"task_complete","turn_id":"t1","last_agent_message":"Done."}`)
	other := event(-time.Second, `{"type":"task_started","turn_id":"t1"}`)
	otherEnded := event(6*time.Second, `{"type":"task_complete","turn_id":"t1","last_agent_message":"Done."}`)
	quoted := event(5*time.Second, `{"type":"agent_message","message":"\"type\":\"task_complete\""}`)

	box := "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\n  \x1b[2mgpt-6 medium · 84% context left\x1b[0m\n"
	rested := "■ This content was flagged for possible cybersecurity risk.\n\n" + box
	wrapped := "• Working (30s • esc to\n  interrupt)\n\n" + box
	dialog := "• Working (30s • esc to interrupt)\n\n" + box + "\nPick one\n  Yes\n  No\n"
	for _, tt := range []struct {
		name, screen, rollout string
		turn                  string // "t2" unless set, "none" for none recorded
		active                time.Time
		wantSettle            bool
	}{
		{name: "refused", screen: rested, rollout: earlier + started + refused + settings, wantSettle: true},
		{name: "interrupted", screen: rested, rollout: started + aborted, wantSettle: true},
		{name: "finished", screen: "• Done.\n\n" + box, rollout: started + finished, wantSettle: true},
		{name: "refused in a narrow pane", screen: "■ This content was\n  flagged for possible\n\n\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do\x1b[0m\n\n  \x1b[2mgpt-6 medium\x1b[0m\n", rollout: started + refused, wantSettle: true},
		{name: "working, its hint wrapped", screen: wrapped, rollout: earlier + started},
		{name: "working, its hint cut off", screen: "• Running the tests\n\n" + box, rollout: earlier + started + quoted},
		{name: "working, a dialog below its box", screen: dialog, rollout: earlier + started},
		{name: "ended, a dialog below its box", screen: dialog, rollout: started + refused},
		{name: "ended, a menu in the box's place", screen: "  Pick one\n› 1. Yes\n  2. No\n", rollout: started + refused},
		{name: "only the turn before ended", screen: rested, rollout: earlier},
		{name: "the next turn started", screen: rested, rollout: started + refused + event(7*time.Second, `{"type":"task_started","turn_id":"t3"}`)},
		{name: "two panes on one rollout, the other's turn ended", screen: rested, rollout: other + started + otherEnded},
		{name: "two panes on one rollout, both turns ended", screen: rested, rollout: other + started + refused + otherEnded, wantSettle: true},
		{name: "two panes on one rollout, the other's whole turn after its own", screen: rested, rollout: started + refused + event(7*time.Second, `{"type":"task_started","turn_id":"t3"}`) + event(9*time.Second, `{"type":"task_complete","turn_id":"t3"}`), wantSettle: true},
		{name: "a later turn without an id started and ended", screen: rested, rollout: started + refused + event(7*time.Second, `{"type":"task_started"}`) + event(9*time.Second, `{"type":"task_complete"}`)},
		{name: "its turn unknown", screen: rested, rollout: started + refused, turn: "none"},
		{name: "its turn and the end's unknown", screen: rested, rollout: event(5*time.Second, `{"type":"task_complete"}`), turn: "none"},
		{name: "its last line half written", screen: rested, rollout: started + refused + `{"timestamp":"2026-12-14T14:45:21.420Z","type":"event_msg","payl`},
		{name: "its rollout gone", screen: rested},
		{name: "a hook a moment ago", screen: rested, rollout: started + refused, active: time.Now()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			if tt.rollout != "" {
				if err := os.WriteFile(path, []byte(tt.rollout), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.active.IsZero() {
				tt.active = prompted
			}
			active := strconv.FormatInt(tt.active.Unix(), 10)
			st := Status{Command: "codex", State: "working", StateCmd: "codex", Prompts: "3", Since: active, Active: active}
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "display-message":
					if format := args[len(args)-1]; strings.Contains(format, "@agent_codex_rollout") {
						turn := strings.TrimSuffix(cmp.Or(tt.turn, "t2"), "none")
						return strings.NewReplacer("#{@agent_codex_turn}", turn, "#{@agent_codex_rollout}", path).Replace(format) + "\n", nil
					}
					return tmux.FormatRow(st.Command, st.State, st.StateCmd, st.Prompts, st.WaitingFor, st.Since, st.Session, st.Active), nil
				case "capture-pane":
					if !slices.Contains(args, "-e") {
						return ansi.Strip(tt.screen), nil
					}
					return tt.screen, nil
				case "if-shell":
					st.State = "idle"
				}
				return "", nil
			})
			err := settled(c, Agent{Session: "dev-w1", Pane: "%1"})
			if tt.wantSettle != (err == nil) || tt.wantSettle != (st.State == "idle") {
				t.Errorf("settled = %v, state %q; want settled %v", err, st.State, tt.wantSettle)
			}
		})
	}
}

func TestPromptRefusesCodexRateLimitDialog(t *testing.T) {
	idle := Status{Command: "codex", State: "idle", StateCmd: "codex", Prompts: "3", Since: "50", Active: "50"}
	withDialog := "■ You’ve hit your usage limit. Upgrade to Pro or try again at Dec 7th, 2026 2:29 AM.\n\n  Approaching rate limits\n  Switch to gpt-6-luna for lower credit usage?\n› 1. Switch to gpt-6-luna\n  2. Keep current model\n  enter select · esc back\n"

	r := &promptRig{statuses: []Status{idle}, screens: []string{withDialog}}
	_, err := Prompt(r.client(), fakeClock(), "%1", "keep going")
	if err == nil || !NotSent(err) || !strings.Contains(err.Error(), "rate-limit") || r.pasted != "" {
		t.Fatalf("Prompt into codex dialog = %v (NotSent=%v, pasted=%q); want refused before paste", err, NotSent(err), r.pasted)
	}

	r2 := &promptRig{statuses: []Status{idle}, screens: []string{withDialog}}
	_, err = PromptWait(r2.client(), fakeClock(), "%1", "keep going", time.Second, time.Second)
	if err == nil || !NotSent(err) || !strings.Contains(err.Error(), "rate-limit") || r2.pasted != "" {
		t.Fatalf("PromptWait into codex dialog = %v (NotSent=%v, pasted=%q); want refused before paste", err, NotSent(err), r2.pasted)
	}
}

// Codex's menus (an update, a trust question) fire no hook: a prompt's Enter would pick their default.
func TestPromptCodexBox(t *testing.T) {
	const menu = "  Update available · 0.174.0 → 9.9.9\n\n› 1. Update now (runs `brew upgrade --cask codex`)\n  2. Skip\n  enter continue · esc skip\n"
	const trust = "Do you trust the contents of this directory?\n\n› 1. Yes, continue\n  2. No, quit\n"
	const box = "› Ask Codex to do anything\n\n  GPT-6.2-Sol medium · ~/x\n"
	idle := Status{Command: "codex", State: "idle", StateCmd: "codex", Prompts: "3"}
	taken := idle
	taken.Prompts = "4"
	for _, tt := range []struct {
		name, screen string
		sent         bool
	}{{"update", menu, false}, {"trust", trust, false}, {"input box", box, true}, {"numbered draft", "\x1b[1m›\x1b[0m 1. fix the bug\n\n  GPT-6.2-Sol medium · ~/x\n", true}} {
		for how, send := range map[string]func(*promptRig) error{
			"Prompt": func(r *promptRig) error { _, err := Prompt(r.client(), fakeClock(), "%1", "keep going"); return err },
			"PromptWait": func(r *promptRig) error {
				_, err := PromptWait(r.client(), fakeClock(), "%1", "keep going", time.Second, time.Second)
				return err
			},
		} {
			r := &promptRig{statuses: []Status{idle, taken}, screens: []string{tt.screen}}
			err := send(r)
			if tt.sent && (err != nil || r.pasted != "keep going") || !tt.sent && (!NotSent(err) || r.pasted != "") {
				t.Errorf("%s at its %s = %v, pasted %q; want sent %v", how, tt.name, err, r.pasted, tt.sent)
			}
		}
	}
}

func TestOpenCodePromptRefusesSlashCommands(t *testing.T) {
	err := openCodePrompt(nil, "%1", " /clear")
	if err == nil || !NotSent(err) {
		t.Fatalf("openCodePrompt(/clear) = %v, want a notSent refusal", err)
	}
	for text, want := range map[string]bool{"/compact now": true, "/Users/x/a.go fails, fix it": false, "/": false, "fix /clear": false} {
		if got := slashCommand(text); got != want {
			t.Errorf("slashCommand(%q) = %v, want %v", text, got, want)
		}
	}
}

// A subagent's permission request is answered on its worker's server, recorded under the worker's session.
func TestOpenCodeWorkersServer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, password, _ := r.BasicAuth()
		got = append(got, password+" "+r.URL.Path+" "+string(body))
		_, _ = w.Write([]byte(`{"data":{}}`))
	}))
	defer srv.Close()
	c := tmux.NewFake(func(args []string) (string, error) {
		if strings.Contains(strings.Join(args, " "), opencode.OptAsk) {
			return "ses_child per_1\n", nil
		}
		return "ses_root\n", nil
	})
	var unsent notSent
	if err := openCodePrompt(c, "%1", "hi"); !errors.As(err, &unsent) {
		t.Errorf("prompt without a server = %v, want it not sent", err)
	}
	if err := (opencode.Service{URL: srv.URL, Password: "pw", PID: 1}).Save("ses_root"); err != nil {
		t.Fatal(err)
	}
	if err := AnswerOpenCode(c, "%1", 2); err != nil {
		t.Error(err)
	}
	if err := openCodePrompt(c, "%1", "hi"); err != nil {
		t.Error(err)
	}
	if len(got) != 2 || got[0] != `pw /api/session/ses_child/permission/per_1/reply {"decision":"reject"}` || !strings.HasPrefix(got[1], "pw /api/session/ses_root/prompt ") {
		t.Errorf("the worker's server got %q", got)
	}
}

// A stuck mark older than the worker's last hook, or on one that stopped working, doesn't count.
func TestReadActivity(t *testing.T) {
	c := tmux.NewFake(func([]string) (string, error) {
		return tmux.FormatRow("%1", "100", "200", "200", `{"now":"tests","of":[3,5]}`) +
			tmux.FormatRow("%2", "100", "300", "200", "") +
			tmux.FormatRow("%3", "100", "90", "200", "") +
			tmux.FormatRow("%9", "1", "1", "", ""), nil
	})
	agents := []Agent{{Pane: "%1", State: "working"}, {Pane: "%2", State: "working"}, {Pane: "%3", State: "idle"}, {Pane: "%4"}}
	if err := ReadActivity(c, agents); err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct{ active, stuck int64 }{{200, 200}, {300, 0}, {100, 0}, {0, 0}} {
		if a := agents[i]; a.ActiveAt != want.active || a.StuckSince != want.stuck || (a.Progress != nil) != (i == 0) {
			t.Errorf("%s: active %d, stuck %d, progress %v, want %+v", a.Pane, a.ActiveAt, a.StuckSince, a.Progress, want)
		}
	}
}

// A worker that asks a question has no permission request to answer: the error says where the answer goes.
func TestAnswerOpenCodeForm(t *testing.T) {
	c := tmux.NewFake(func(args []string) (string, error) {
		if strings.Contains(args[len(args)-1], opencode.OptForm) {
			return "ses_root frm_1\n", nil
		}
		return "\n", nil
	})
	for _, n := range []int{1, 3} { // an option of the question's own too
		if err := AnswerOpenCode(c, "%1", n); err == nil || !strings.Contains(err.Error(), "asks a question") {
			t.Errorf("option %d: err = %v", n, err)
		}
	}
}
