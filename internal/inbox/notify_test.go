package inbox

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

type watchPane map[string]string

type watchRig struct {
	panes    []watchPane
	byID     map[string]watchPane
	captures map[string]string
	client   *tmux.Client
}

func newWatchRig(t *testing.T, panes []watchPane) *watchRig {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	r := &watchRig{panes: panes, byID: map[string]watchPane{}, captures: map[string]string{}}
	for _, p := range panes {
		r.byID[p["pane_id"]] = p
	}
	expand := func(fmtStr string, p watchPane) string {
		var vals []string
		for _, tok := range strings.Split(strings.TrimSuffix(fmtStr, tmux.Sep), tmux.Sep) {
			k := strings.TrimSuffix(strings.TrimPrefix(tok, "#{"), "}")
			vals = append(vals, p[k])
		}
		return tmux.FormatRow(vals...)
	}
	findTarget := func(target string) watchPane {
		if p, ok := r.byID[target]; ok {
			return p
		}
		name := strings.TrimSuffix(strings.TrimPrefix(target, "="), ":")
		for _, p := range r.panes {
			if p["session_name"] == name || p["session_id"] == target {
				return p
			}
		}
		return nil
	}
	r.client = tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message", "display":
			// display-message -p [-t <target>] <fmt>
			var target, fmtStr string
			for i := 1; i < len(args); i++ {
				if args[i] == "-t" && i+1 < len(args) {
					target = args[i+1]
					i++
				} else if !strings.HasPrefix(args[i], "-") {
					fmtStr = args[i]
					break
				}
			}
			p := findTarget(target)
			if p == nil && target == "" && len(r.panes) > 0 {
				p = r.panes[0]
			}
			if p == nil {
				return "", &tmux.Error{Args: args, Stderr: "can't find session: " + target, Err: errors.New("exit status 1")}
			}
			if strings.Contains(fmtStr, tmux.Sep) {
				return expand(fmtStr, p), nil
			}
			k := strings.TrimSuffix(strings.TrimPrefix(fmtStr, "#{"), "}")
			return p[k] + "\n", nil
		case "list-panes":
			var fmtStr string
			for i := 1; i < len(args); i++ {
				if args[i] == "-F" && i+1 < len(args) {
					fmtStr = args[i+1]
					break
				}
			}
			var out string
			for _, p := range r.panes {
				out += expand(fmtStr, p)
			}
			return out, nil
		case "show-options":
			p := findTarget(args[3])
			if p == nil {
				return "", nil
			}
			return p[args[4]] + "\n", nil
		case "set-option":
			// set-option -p [-u] -t <pane> <opt> [val]
			unset := slices.Contains(args, "-u") || slices.Contains(args, "-pu")
			ti := slices.Index(args, "-t")
			p := findTarget(args[ti+1])
			if p == nil {
				return "", &tmux.Error{Args: args, Stderr: "can't find pane", Err: errors.New("exit status 1")}
			}
			if unset {
				delete(p, args[ti+2])
			} else {
				p[args[ti+2]] = args[ti+3]
			}
			return "", nil
		case "capture-pane":
			ti := slices.Index(args, "-t")
			return r.captures[args[ti+1]], nil
		case "if-shell":
			// DialogGone settles @agent_state to idle when screen shows Claude's input box.
			ti := slices.Index(args, "-t")
			if p := findTarget(args[ti+1]); p != nil {
				p["@agent_state"] = agent.Idle
				p["@agent_since"] = strconv.FormatInt(time.Now().Unix(), 10)
			}
			return "", nil
		}
		return "", nil
	})
	return r
}

func makeWatchPane(session, sid, pid, herd, startedBy, state, waitingFor, since, note string) watchPane {
	return watchPane{
		"session_name":         session,
		"session_id":           sid,
		"session_created":      "1700000000",
		"window_index":         "1",
		"pane_id":              pid,
		"pane_current_command": "claude",
		"@agent_cmd":           "claude",
		"@agent_state":         state,
		"@agent_waiting_for":   waitingFor,
		"@agent_since":         since,
		"@dev_herd":            herd,
		"@dev_started_by":      startedBy,
		"@dev_boss_note":       note,
		"socket_path":          "/tmp/tmux-1/s",
	}
}

type fallbackCall struct {
	pane, since, msg string
}

func captureFallback(t *testing.T, r *watchRig) *[]fallbackCall {
	t.Helper()
	var calls []fallbackCall
	prev := notifyUnanswered
	notifyUnanswered = func(c *tmux.Client, pane, since, _, msg, _ string) error {
		calls = append(calls, fallbackCall{pane: pane, since: since, msg: msg})
		if p := r.byID[pane]; p != nil {
			p[notify.OptNotifiedSince] = since
		}
		return nil
	}
	t.Cleanup(func() { notifyUnanswered = prev })
	return &calls
}

func TestWatchUnansweredFallback(t *testing.T) {
	base := time.Unix(1700000000, 0)
	at := func(d time.Duration) control.Clock {
		return control.Clock{Now: func() time.Time { return base.Add(d) }, Sleep: func(time.Duration) {}}
	}
	ts := func(d time.Duration) string { return strconv.FormatInt(base.Add(d).Unix(), 10) }

	t.Run("before 3m silent, at 3m once, repeat and restart silent, new prompt notifies again", func(t *testing.T) {
		r := newWatchRig(t, []watchPane{
			makeWatchPane("manager", "$0", "%1", "1", "", agent.Working, "", ts(0), ""),
			makeWatchPane("boss-app", "$1", "%2", "1", "manager", agent.Waiting, agent.PermissionPrompt, ts(0), "needs a decision: Allow Bash: rm foo"),
		})
		calls := captureFallback(t, r)

		if err := Watch(r.client, at(StuckDecision-time.Second), "%1"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 0 {
			t.Fatalf("before 3m: %+v, want none", *calls)
		}

		if err := Watch(r.client, at(StuckDecision), "%1"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 1 || (*calls)[0].pane != "%2" || (*calls)[0].since != ts(0) ||
			(*calls)[0].msg != "Unanswered (3m): Allow Bash: rm foo" {
			t.Fatalf("at 3m: %+v", *calls)
		}

		if err := Watch(r.client, at(StuckDecision+time.Minute), "%1"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 1 {
			t.Fatalf("repeat round: %+v, want 1 total", *calls)
		}

		// Simulated dev restart (brand new state directory / inbox file): @dev_notify_since on the pane still suppresses.
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if err := Watch(r.client, at(StuckDecision+2*time.Minute), "%1"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 1 {
			t.Fatalf("after restart: %+v, want 1 total", *calls)
		}

		// A new prompt right after the old one (@agent_since advances): silent before 3m, then notifies once at 3m.
		r.byID["%2"]["@agent_since"] = ts(StuckDecision + 2*time.Minute)
		r.byID["%2"]["@dev_boss_note"] = "needs a decision: Allow Write: bar.go"
		if err := Watch(r.client, at(StuckDecision+3*time.Minute), "%1"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 1 {
			t.Fatalf("new prompt at 1m: %+v, want 1 total", *calls)
		}
		if err := Watch(r.client, at(2*StuckDecision+2*time.Minute), "%1"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 2 || (*calls)[1].since != ts(StuckDecision+2*time.Minute) ||
			(*calls)[1].msg != "Unanswered (3m): Allow Write: bar.go" {
			t.Fatalf("new prompt at 3m: %+v", *calls)
		}
	})

	t.Run("answered before 3m via hook or without hook (Esc) sends none", func(t *testing.T) {
		r := newWatchRig(t, []watchPane{
			makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Working, "", ts(0), ""),
			makeWatchPane("app-w1", "$2", "%3", "", "boss-app", agent.Waiting, agent.PermissionPrompt, ts(0), "needs a decision: Allow Bash"),
			makeWatchPane("app-w2", "$3", "%4", "", "boss-app", agent.Waiting, agent.PermissionPrompt, ts(0), "needs a decision: Allow Edit"),
		})
		calls := captureFallback(t, r)

		// w1 answered via hook before 3m.
		r.byID["%3"]["@agent_state"] = agent.Working
		// w2 answered via Esc (no hook): screen shows Claude's idle input box.
		r.captures["%4"] = "────────────────────\n❯ \n────────────────────\n"
		if err := Watch(r.client, at(StuckDecision+time.Minute), "%2"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 0 {
			t.Fatalf("answered before 3m sent %+v, want none", *calls)
		}
	})

	t.Run("two levels: boss watch notifies for worker, manager watch notifies for boss", func(t *testing.T) {
		r := newWatchRig(t, []watchPane{
			makeWatchPane("manager", "$0", "%1", "1", "", agent.Working, "", ts(0), ""),
			makeWatchPane("boss-app", "$1", "%2", "1", "manager", agent.Waiting, agent.PermissionPrompt, ts(0), "needs a decision: Boss Q"),
			makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Waiting, agent.PermissionPrompt, ts(0), "needs a decision: Worker Q"),
		})
		calls := captureFallback(t, r)

		if err := Watch(r.client, at(StuckDecision), "%2"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 1 || (*calls)[0].pane != "%3" {
			t.Fatalf("boss watch = %+v, want only worker %%3", *calls)
		}
		if err := Watch(r.client, at(StuckDecision), "%1"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 2 || (*calls)[1].pane != "%2" {
			t.Fatalf("manager watch = %+v, want boss %%2 second", *calls)
		}
	})

	t.Run("new prompt right after an answered one gets a full 3m window", func(t *testing.T) {
		r := newWatchRig(t, []watchPane{
			makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Working, "", ts(0), ""),
			makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Waiting, agent.PermissionPrompt, ts(0), "needs a decision: First"),
		})
		calls := captureFallback(t, r)

		// Answered at 2m and immediately replaced by a second prompt.
		r.byID["%3"]["@agent_since"] = ts(2 * time.Minute)
		r.byID["%3"]["@dev_boss_note"] = "needs a decision: Second"
		// At 3m from the first prompt, the second is only 1m old: still silent.
		if err := Watch(r.client, at(StuckDecision), "%2"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 0 {
			t.Fatalf("at 3m from first (1m from second): %+v, want none", *calls)
		}
		if err := Watch(r.client, at(2*time.Minute+StuckDecision), "%2"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 1 || (*calls)[0].since != ts(2*time.Minute) || (*calls)[0].msg != "Unanswered (3m): Second" {
			t.Fatalf("at 3m from second: %+v", *calls)
		}
	})

	t.Run("idle_prompt is not a decision and never triggers fallback", func(t *testing.T) {
		r := newWatchRig(t, []watchPane{
			makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Working, "", ts(0), ""),
			makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Waiting, agent.IdlePrompt, ts(0), ""),
		})
		calls := captureFallback(t, r)

		if err := Watch(r.client, at(10*time.Minute), "%2"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 0 {
			t.Fatalf("idle_prompt triggered fallback: %+v", *calls)
		}
	})

	t.Run("prompt replaced between list-panes and ReadChecked skips fallback", func(t *testing.T) {
		r := newWatchRig(t, []watchPane{
			makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Working, "", ts(0), ""),
			makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Waiting, agent.PermissionPrompt, ts(0), "needs a decision: Old"),
		})
		calls := captureFallback(t, r)
		// Wrap client so ReadChecked's display-message sees a newer @agent_since than list-panes saw.
		orig := r.client
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" && slices.Contains(args, "%3") && strings.Contains(args[len(args)-1], "@agent_since") {
				r.byID["%3"]["@agent_since"] = ts(StuckDecision)
			}
			return orig.Run(args...)
		})
		if err := Watch(c, at(StuckDecision+time.Minute), "%2"); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 0 {
			t.Fatalf("replaced prompt triggered fallback: %+v", *calls)
		}
	})

	t.Run("fallback error is returned by Watch", func(t *testing.T) {
		r := newWatchRig(t, []watchPane{
			makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Working, "", ts(0), ""),
			makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Waiting, agent.PermissionPrompt, ts(0), ""),
		})
		boom := errors.New("notifier failed")
		prev := notifyUnanswered
		notifyUnanswered = func(*tmux.Client, string, string, string, string, string) error { return boom }
		t.Cleanup(func() { notifyUnanswered = prev })
		if err := Watch(r.client, at(StuckDecision), "%2"); !errors.Is(err, boom) {
			t.Errorf("Watch = %v, want %v", err, boom)
		}
	})
}

func TestNotifyHeld(t *testing.T) {
	now := time.Unix(1700000180, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	const (
		since  = "1700000000"
		dialog = "────────────────────\n Bash command\n rm foo\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n"
		box    = "────────────────────\n❯ \n────────────────────\n"
	)
	resume := func(p watchPane) {
		p[OptResumeAt], p[OptResumePrompts], p[OptResumeSession] = strconv.FormatInt(now.Unix()+600, 10), "7", "s-1"
	}
	outage := func(in time.Duration) func(watchPane) {
		return func(p watchPane) {
			p[optOutageAt], p[optOutagePrompts], p[optOutageSession] = strconv.FormatInt(now.Add(in).Unix(), 10), "7", "s-1"
		}
	}
	planned := func(in time.Duration) func(watchPane) {
		return func(p watchPane) {
			p[wait.OptUntil], p[wait.OptReason] = strconv.FormatInt(now.Add(in).Unix(), 10), "a job ends"
		}
	}
	alongside := func(p watchPane) { p["@agent_state"], p["@agent_since"] = agent.Working, "1700000100" }
	codex := func(p watchPane) { p["pane_current_command"], p["@agent_cmd"] = "codex", "codex" }
	for _, tt := range []struct {
		name   string
		failed bool
		boss   bool
		screen string
		change func(p watchPane)
		err    error // the notification's
		want   int
		again  time.Duration // the next timer's
	}{
		{name: "still open, its boss gone", want: 1},
		{name: "answered", change: func(p watchPane) { p["@agent_state"] = agent.Working }, screen: box},
		{name: "answered, a screen dev doesn't know", change: alongside, screen: "● Running the tests\n"},
		{name: "Codex's answered, a screen dev doesn't know", change: func(p watchPane) { codex(p); alongside(p) }},
		{name: "open, a tool run alongside ended", change: alongside, screen: dialog, want: 1},
		{name: "open, its top scrolled off", change: alongside, screen: " rm foo\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n", want: 1},
		{name: "a newer one open, a tool run alongside ended", change: func(p watchPane) { alongside(p); p[notify.OptHeld] = "1700000090" }, screen: dialog},
		{name: "Codex's open, a tool run alongside ended", change: func(p watchPane) { codex(p); alongside(p) }, screen: "› 1. Yes, proceed\n", want: 1},
		{name: "a newer prompt has its own timer", change: func(p watchPane) { p["@agent_since"] = "1700000100" }},
		{name: "its agent exited", change: func(p watchPane) { p["pane_current_command"] = "zsh" }},
		{name: "Codex's open", change: codex, screen: "› 1. Yes, proceed\n", want: 1},
		{name: "Codex's approved, its command runs", change: codex, screen: "\x1b[1m›\x1b[0m draft\n"},
		{name: "in view", err: notify.ErrInView, want: 1, again: time.Minute},
		{name: "not sent", err: errors.New("fork failed"), want: 1, again: time.Minute},
		{name: "failure stands", failed: true, want: 1},
		{name: "failure stands, idle a minute", failed: true, change: func(p watchPane) { p["@agent_state"], p["@agent_waiting_for"] = agent.Waiting, agent.IdlePrompt }, want: 1},
		{name: "failure in view", failed: true, err: notify.ErrInView, want: 1, again: time.Minute},
		{name: "failure, prompted since", failed: true, change: func(p watchPane) { p["@agent_prompts"] = "8" }},
		{name: "failure, another conversation", failed: true, change: func(p watchPane) { p["@agent_session"] = "s-2" }},
		{name: "failure, dev resumes it", failed: true, boss: true, change: resume, again: 10 * time.Minute},
		{name: "failure, its boss gone before the resume", failed: true, change: resume, want: 1},
		{name: "outage, dev tries again", failed: true, boss: true, change: outage(2 * time.Minute), again: 10 * time.Minute},
		{name: "outage in a planned wait", failed: true, boss: true, change: planned(time.Hour), again: 10 * time.Minute},
		{name: "outage, its wake due", failed: true, boss: true, change: planned(0), again: 10 * time.Minute},
		{name: "outage in a planned wait, its boss gone", failed: true, change: planned(time.Hour), want: 1},
		{name: "outage, its wait over", failed: true, boss: true, change: planned(-resumeGrace), want: 1},
		{name: "outage, its retry never came", failed: true, boss: true, change: outage(-resumeGrace), want: 1},
		{name: "outage, its last try failed", failed: true, boss: true, change: func(p watchPane) { p[optOutageSession], p[optOutageTries] = "s-1", "3" }, want: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := notify.Held{Pane: "%3", Since: since, Prompts: "7", Session: "s-1"}
			p := makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Waiting, agent.PermissionPrompt, since, "needs a decision: Allow Bash")
			if tt.failed {
				h.Failed, p["@agent_state"], p["@agent_waiting_for"] = "server_error", agent.Idle, ""
			}
			p["@agent_prompts"], p["@agent_session"], p[notify.OptHeld] = "7", "s-1", since
			if tt.change != nil {
				tt.change(p)
			}
			panes := []watchPane{p}
			if tt.boss {
				panes = append(panes, makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Idle, "", since, ""))
			}
			r := newWatchRig(t, panes)
			r.captures["%3"] = tt.screen
			var sent []string
			var again time.Duration
			unanswered, failed, later := notifyUnanswered, notifyFailed, notifyLater
			t.Cleanup(func() { notifyUnanswered, notifyFailed, notifyLater = unanswered, failed, later })
			notifyUnanswered = func(_ *tmux.Client, _, at, seen, msg, _ string) error {
				if at != since || seen != p["@agent_since"] {
					t.Errorf("claims %s in stretch %s, want %s in the pane's %s", at, seen, since, p["@agent_since"])
				}
				sent = append(sent, msg)
				return tt.err
			}
			notifyFailed = func(_ *tmux.Client, _, msg, _ string) error { sent = append(sent, msg); return tt.err }
			notifyLater = func(_ *tmux.Client, got notify.Held, d time.Duration, _ string) error {
				if got != h {
					t.Errorf("next timer for %+v, want %+v", got, h)
				}
				again = d
				return nil
			}
			err := NotifyHeld(r.client, clk, h, "")
			if want := tt.err != nil && !errors.Is(tt.err, notify.ErrInView); (err != nil) != want {
				t.Errorf("NotifyHeld = %v, want an error: %v", err, want)
			}
			if len(sent) != tt.want || again != tt.again {
				t.Errorf("sent %q, again in %v; want %d, %v", sent, again, tt.want, tt.again)
			}
			text := "Unanswered (3m): Allow Bash"
			if tt.failed {
				text = "server_error"
			}
			if len(sent) == 1 && sent[0] != text {
				t.Errorf("text = %q, want %q", sent[0], text)
			}
		})
	}
	t.Run("pane closed", func(t *testing.T) {
		c := tmux.NewFake(func(args []string) (string, error) {
			return "", &tmux.Error{Args: args, Stderr: "can't find pane: %3", Err: errors.New("exit status 1")}
		})
		if err := NotifyHeld(c, clk, notify.Held{Pane: "%3", Since: since}, ""); err != nil {
			t.Error(err)
		}
	})
	t.Run("failure resume timer fails notifies immediately", func(t *testing.T) {
		h := notify.Held{Pane: "%3", Since: since, Failed: "server_error", Prompts: "7", Session: "s-1"}
		p := makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Idle, "", since, "")
		p["@agent_prompts"], p["@agent_session"] = "7", "s-1"
		resume(p)
		r := newWatchRig(t, []watchPane{p, makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Idle, "", since, "")})
		var sent []string
		failed, later := notifyFailed, notifyLater
		t.Cleanup(func() { notifyFailed, notifyLater = failed, later })
		notifyFailed = func(_ *tmux.Client, _, msg, _ string) error { sent = append(sent, msg); return nil }
		boom := errors.New("timer failed")
		notifyLater = func(_ *tmux.Client, _ notify.Held, _ time.Duration, _ string) error { return boom }
		err := NotifyHeld(r.client, clk, h, "")
		if !errors.Is(err, boom) {
			t.Errorf("NotifyHeld = %v, want %v", err, boom)
		}
		if len(sent) != 1 || sent[0] != "server_error" {
			t.Errorf("fallback sent = %q, want [server_error]", sent)
		}
	})
	t.Run("failure in view timer fails does not resend", func(t *testing.T) {
		h := notify.Held{Pane: "%3", Since: since, Failed: "server_error", Prompts: "7", Session: "s-1"}
		p := makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Idle, "", since, "")
		p["@agent_prompts"], p["@agent_session"] = "7", "s-1"
		r := newWatchRig(t, []watchPane{p})
		calls := 0
		failed, later := notifyFailed, notifyLater
		t.Cleanup(func() { notifyFailed, notifyLater = failed, later })
		notifyFailed = func(_ *tmux.Client, _, _, _ string) error { calls++; return notify.ErrInView }
		boom := errors.New("timer failed")
		notifyLater = func(_ *tmux.Client, _ notify.Held, _ time.Duration, _ string) error { return boom }
		if err := NotifyHeld(r.client, clk, h, ""); !errors.Is(err, boom) {
			t.Errorf("NotifyHeld = %v, want %v", err, boom)
		}
		if calls != 1 {
			t.Errorf("notifyFailed calls = %d, want 1", calls)
		}
	})
}

// A notification stays while its decision, idle session or failure still waits for the user, or when dev can't tell.
func TestNoticeOpen(t *testing.T) {
	const since = "1700000000"
	dialog := " Do you want to proceed?\n ❯ 1. Yes\n   2. No\n"
	box := "────────────────────\n❯ \n────────────────────\n"
	set := func(kv ...string) func(watchPane) {
		return func(p watchPane) {
			for i := 0; i < len(kv); i += 2 {
				p[kv[i]] = kv[i+1]
			}
		}
	}
	failure := set("@agent_state", agent.Idle, "@agent_waiting_for", "")
	for _, tt := range []struct {
		name   string
		change func(watchPane)
		screen string
		failed bool
		want   bool
	}{
		{name: "decision open", screen: dialog, want: true},
		{name: "a newer decision open", change: set("@agent_since", "1700000050"), screen: dialog, want: true},
		{name: "declined, no hook ran", screen: box},
		{name: "decided, at work", change: set("@agent_state", agent.Working), screen: box},
		{name: "decided, a tool run alongside ended", change: set("@agent_state", agent.Working), screen: dialog, want: true},
		{name: "decided, turn over", change: set("@agent_state", agent.Idle, "@agent_since", "1700000050")},
		{name: "idle reminder", change: set("@agent_waiting_for", agent.IdlePrompt), want: true},
		{name: "idle reminder, worked since", change: set("@agent_waiting_for", agent.IdlePrompt, "@agent_since", "1700000050")},
		{name: "Codex approval open", change: set("pane_current_command", "codex", "@agent_cmd", "codex"), screen: dialog, want: true},
		{name: "Codex approval decided, no hook yet", change: set("pane_current_command", "codex", "@agent_cmd", "codex"), screen: "\x1b[1m›\x1b[0m \n"},
		{name: "agy at work", change: set("pane_current_command", "agy", "@agent_cmd", "agy", "@agent_state", agent.Working)},
		{name: "agent ended", change: set("@agent_state", "", "@agent_cmd", "", "pane_current_command", "zsh")},
		{name: "another program in front", change: set("pane_current_command", "nvim"), want: true},
		{name: "failed", failed: true, change: failure, want: true},
		{name: "failed, then reminded", failed: true, change: set("@agent_waiting_for", agent.IdlePrompt, "@agent_since", "1700000060"), want: true},
		{name: "failed, from an older dev", failed: true, change: func(p watchPane) { failure(p); delete(p, notify.OptFailedAt) }, want: true},
		{name: "failed, at work", failed: true, change: set("@agent_state", agent.Working)},
		{name: "failed, worked since", failed: true, change: func(p watchPane) { failure(p); p["@agent_prompts"] = "8" }},
		{name: "failed, another conversation", failed: true, change: func(p watchPane) { failure(p); p["@agent_session"] = "s-2" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := makeWatchPane("app-w", "$2", "%3", "", "", agent.Waiting, agent.PermissionPrompt, since, "")
			p["@agent_prompts"], p["@agent_session"] = "7", "s-1"
			p[notify.OptNotifiedSince], p[notify.OptFailedAt] = since, notify.Turn("7", "s-1")
			if tt.change != nil {
				tt.change(p)
			}
			r := newWatchRig(t, []watchPane{p})
			r.captures["%3"] = tt.screen
			if got, err := NoticeOpen(r.client, "%3", tt.failed); err != nil || got != tt.want {
				t.Errorf("NoticeOpen = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
	boom := tmux.NewFake(func([]string) (string, error) { return "", errors.New("boom") })
	if open, err := NoticeOpen(boom, "%3", false); !open || err == nil {
		t.Errorf("tmux failing = %v, %v; want open and the error", open, err)
	}
	r := newWatchRig(t, []watchPane{makeWatchPane("app-w", "$2", "%3", "", "", agent.Working, "", since, "")})
	noScreen := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "capture-pane" {
			return "", errors.New("boom")
		}
		return r.client.Run(args...)
	})
	if open, err := NoticeOpen(noScreen, "%3", false); !open || err == nil {
		t.Errorf("the screen failing = %v, %v; want open and the error", open, err)
	}
}
