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
			unset := slices.Contains(args, "-u")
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
	notifyUnanswered = func(c *tmux.Client, pane, since, msg, _ string) error {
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
		notifyUnanswered = func(*tmux.Client, string, string, string, string) error { return boom }
		t.Cleanup(func() { notifyUnanswered = prev })
		if err := Watch(r.client, at(StuckDecision), "%2"); !errors.Is(err, boom) {
			t.Errorf("Watch = %v, want %v", err, boom)
		}
	})
}

func TestNotifyHeld(t *testing.T) {
	now := time.Unix(1700000180, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	const since = "1700000000"
	decision := Held{Pane: "%3", Since: since}
	for _, tt := range []struct {
		name   string
		change func(p watchPane)
		want   int
	}{
		{"still open, its boss gone", func(watchPane) {}, 1},
		{"answered", func(p watchPane) { p["@agent_state"] = agent.Working }, 0},
		{"a newer prompt has its own timer", func(p watchPane) { p["@agent_since"] = "1700000100" }, 0},
		{"its agent exited", func(p watchPane) { p["pane_current_command"] = "zsh" }, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newWatchRig(t, []watchPane{makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Waiting, agent.PermissionPrompt, since, "needs a decision: Allow Bash")})
			calls := captureFallback(t, r)
			tt.change(r.byID["%3"])
			if err := NotifyHeld(r.client, clk, decision, ""); err != nil || len(*calls) != tt.want {
				t.Errorf("NotifyHeld = %v, calls %+v; want %d", err, *calls, tt.want)
			}
			if tt.want == 1 && (*calls)[0].msg != "Unanswered (3m): Allow Bash" {
				t.Errorf("text = %q", (*calls)[0].msg)
			}
		})
	}
	t.Run("pane closed", func(t *testing.T) {
		c := tmux.NewFake(func(args []string) (string, error) {
			return "", &tmux.Error{Args: args, Stderr: "can't find pane: %3", Err: errors.New("exit status 1")}
		})
		if err := NotifyHeld(c, clk, decision, ""); err != nil {
			t.Error(err)
		}
	})
}
