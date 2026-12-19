package inbox

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

func TestAgyPermissionFileAccessNotifiesBoss(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fileAccess := strings.Join([]string{
		"File access",
		"──────────────────────────────────────",
		"",
		"Read:",
		"/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git",
		"",
		"Allow access to this file?",
		"> 1. Yes, allow access",
		"  2. No, deny access",
		"",
		"  ↑/↓ Navigate",
		"esc to cancel",
	}, "\n") + "\n"

	var claim string
	var setCmd string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "if-shell":
			setCmd = args[len(args)-1]
			if _, after, ok := strings.Cut(setCmd, "@agent_agy_claim "); ok {
				claim = strings.Fields(after)[0]
			}
			return "", nil
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case fmtStr == "#{@agent_agy_claim}":
				return claim + "\n", nil
			case strings.Contains(fmtStr, "@dev_started_by"):
				return tmux.FormatRow("boss-dev", "dev-serve-test-mode", "", "", "", "", ""), nil
			default:
				return tmux.FormatRow("$1", "1700000000", "boss-dev", "1", "", "/tmp/tmux-1/default"), nil
			}
		}
		return "", nil
	})
	clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
	st := control.Status{Since: "1700000050", Prompts: "1", Active: "1700000055"}
	recorded, _ := AgyPermission(c, clk, "%5", st, fileAccess)
	if !recorded {
		t.Fatal("AgyPermission(fileAccess) = false, want true")
	}
	if !strings.Contains(setCmd, "@agent_state waiting") || !strings.Contains(setCmd, "@agent_waiting_for permission_prompt") || !strings.Contains(setCmd, `\"file\":\"/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git\"`) {
		t.Errorf("unexpected state write: %s", setCmd)
	}
	b, _, ok, err := BossOf(c, "%5")
	if !ok || err != nil {
		t.Fatalf("BossOf = %v, %v", ok, err)
	}
	bt, err := b.Box.Take()
	if err != nil {
		t.Fatal(err)
	}
	wantNote := "dev-serve-test-mode needs a decision: allow Read: /Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git"
	if got := bt.String(); !strings.Contains(got, wantNote) {
		t.Errorf("boss inbox = %q, want substring %q", got, wantNote)
	}
}

func TestAgyPermissionIgnoresWorkingSpinner(t *testing.T) {
	working := "⣷  Generating...\n" + strings.Repeat("─", 40) + "\n>\n" + strings.Repeat("─", 40) + "\nesc to cancel     auto · Gemini 4 Neon · high\n"
	called := false
	c := tmux.NewFake(func(args []string) (string, error) {
		called = true
		return "", nil
	})
	clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
	st := control.Status{Since: "1700000050", Prompts: "1", Active: "1700000055"}
	recorded, err := AgyPermission(c, clk, "%5", st, working)
	if err != nil || recorded || called {
		t.Errorf("AgyPermission(working) = %v, %v (tmux called=%v); want false, nil, false", recorded, err, called)
	}
}

func TestAgyPermissionBlindNoteSaysTextNotVisible(t *testing.T) {
	tests := []struct {
		name     string
		capture  string
		wantSub  string
		wantNone string
	}{
		{
			name: "clipped command dialog without visible command",
			capture: strings.Join([]string{
				"Run this command?",
				"> 1. Yes, run command",
				"  2. No, cancel",
				"",
				"  ↑/↓ Navigate",
				"esc to cancel",
			}, "\n") + "\n",
			wantSub: "dev-agy-w1 needs a decision: allow dialog: Run this command? (command/file text not visible; read the pane)",
		},
		{
			name: "clipped file access dialog without visible path",
			capture: strings.Join([]string{
				"Allow access to this file?",
				"> 1. Yes, allow access",
				"  2. No, deny access",
				"",
				"  ↑/↓ Navigate",
				"esc to cancel",
			}, "\n") + "\n",
			wantSub: "dev-agy-w1 needs a decision: allow dialog: Allow access to this file? (command/file text not visible; read the pane)",
		},
		{
			name: "clipped active Write label without path keeps blind warning and drops stale Read path",
			capture: strings.Join([]string{
				"Read:",
				"/tmp/old.txt",
				"Write:",
				"",
				"Allow access to this file?",
				"> 1. Yes, allow access",
				"  2. No, deny access",
				"",
				"  ↑/↓ Navigate",
				"esc to cancel",
			}, "\n") + "\n",
			wantSub:  "dev-agy-w1 needs a decision: allow dialog: Allow access to this file? (command/file text not visible; read the pane)",
			wantNone: "/tmp/old.txt",
		},
		{
			name: "clipped plain wrapped Report: path stays visible without blind warning",
			capture: strings.Join([]string{
				"Read:",
				"/tmp/example/",
				"Report:",
				"",
				"Allow access to this file?",
				"> 1. Yes, allow access",
				"  2. No, deny access",
				"",
				"  ↑/↓ Navigate",
				"esc to cancel",
			}, "\n") + "\n",
			wantSub:  "dev-agy-w1 needs a decision: allow Read: /tmp/example/Report:",
			wantNone: "not visible",
		},
		{
			name: "clipped styled wrapped Report: path stays visible without blind warning",
			capture: strings.Join([]string{
				"\x1b[1mRead:\x1b[0m",
				"\x1b[37m/tmp/example/\x1b[39m",
				"\x1b[37mReport:\x1b[39m",
				"",
				"\x1b[1mAllow access to this file?\x1b[0m",
				"\x1b[94m> 1. Yes, allow access\x1b[39m",
				"  2. No, deny access",
				"",
				"  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m",
				"\x1b[90mesc to cancel\x1b[39m",
			}, "\n") + "\n",
			wantSub:  "dev-agy-w1 needs a decision: allow Read: /tmp/example/Report:",
			wantNone: "not visible",
		},
		{
			name: "unclipped command dialog without visible body keeps blind warning through asked",
			capture: strings.Join([]string{
				"Command",
				"──────────────────────────────────────",
				"",
				"Run this command?",
				"> 1. Yes, run command",
				"  2. No, cancel",
				"",
				"  ↑/↓ Navigate",
				"esc to cancel",
			}, "\n") + "\n",
			wantSub: "dev-agy-w1 needs a decision: allow dialog: Run this command? (command/file text not visible; read the pane)",
		},
		{
			name: "clipped command with visible navigate text omits blind warning",
			capture: strings.Join([]string{
				"Requesting permission for:",
				"   echo '↑/↓ Navigate'",
				"",
				"Run this command?",
				"> 1. Yes, run command",
				"  2. No, cancel",
				"",
				"  ↑/↓ Navigate",
				"esc to cancel",
			}, "\n") + "\n",
			wantSub:  "dev-agy-w1 needs a decision: allow command: echo '↑/↓ Navigate'",
			wantNone: "not visible",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			var claim, questionJSON string
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "if-shell":
					setCmd := args[len(args)-1]
					if _, after, ok := strings.Cut(setCmd, "@agent_agy_claim "); ok {
						claim = strings.Fields(after)[0]
					}
					if _, after, ok := strings.Cut(setCmd, `@agent_question "`); ok {
						if raw, _, ok := strings.Cut(after, `" ; `); ok {
							questionJSON = strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\$`, `$`).Replace(raw)
						}
					}
					return "", nil
				case "capture-pane":
					return tt.capture, nil
				case "display-message":
					fmtStr := args[len(args)-1]
					switch {
					case fmtStr == "#{@agent_agy_claim}":
						return claim + "\n", nil
					case strings.Contains(fmtStr, "@dev_started_by"):
						return tmux.FormatRow("boss-dev", "dev-agy-w1", "1700000100", "permission_prompt", questionJSON, "", ""), nil
					default:
						return tmux.FormatRow("$1", "1700000000", "boss-dev", "1", "", "/tmp/tmux-1/default"), nil
					}
				}
				return "", nil
			})
			clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
			st := control.Status{Since: "1700000050", Prompts: "1", Active: "1700000055"}
			recorded, _ := AgyPermission(c, clk, "%5", st, tt.capture)
			if !recorded {
				t.Fatal("AgyPermission = false, want true")
			}
			b, _, ok, err := BossOf(c, "%5")
			if !ok || err != nil {
				t.Fatalf("BossOf = %v, %v", ok, err)
			}
			bt, err := b.Box.Take()
			if err != nil {
				t.Fatal(err)
			}
			got := bt.String()
			if !strings.Contains(got, tt.wantSub) {
				t.Errorf("boss inbox = %q, want substring %q", got, tt.wantSub)
			}
			if tt.wantNone != "" && strings.Contains(got, tt.wantNone) {
				t.Errorf("boss inbox = %q, must not contain %q", got, tt.wantNone)
			}
		})
	}
}

func TestAgyPermissionAutoRunSafetyCheckNotifiesBoss(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	safetyPrompt := strings.Join([]string{
		"● Bash(go test ./...) (ctrl+o to expand)",
		"",
		"Command",
		"──────────────────────────────────────",
		"",
		"Requesting permission for:",
		"   go test ./...",
		"",
		"Reason: the auto-run safety check did not complete",
		"",
		"Run this command?",
		"> 1. Yes, run command",
		"  2. Yes, and always allow in this conversation for commands that start with 'go'",
		"  3. No, cancel",
		"",
		"  ↑/↓ navigate · 1-3 select · enter confirm · esc deny",
		"     auto · Gemini 4 Neon · high",
	}, "\n") + "\n"

	var claim, setCmd string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "if-shell":
			setCmd = args[len(args)-1]
			if _, after, ok := strings.Cut(setCmd, "@agent_agy_claim "); ok {
				claim = strings.Fields(after)[0]
			}
			return "", nil
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case fmtStr == "#{@agent_agy_claim}":
				return claim + "\n", nil
			case strings.Contains(fmtStr, "@dev_started_by"):
				return tmux.FormatRow("boss-dev", "dev-fix-p6-1258", "", "", "", "", ""), nil
			default:
				return tmux.FormatRow("$1", "1700000000", "boss-dev", "1", "", "/tmp/tmux-1/default"), nil
			}
		}
		return "", nil
	})
	clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
	st := control.Status{Since: "1700000090", Prompts: "1", Active: "1700000095"}
	recorded, _ := AgyPermission(c, clk, "%5", st, safetyPrompt)
	if !recorded {
		t.Fatal("AgyPermission(safetyPrompt) = false, want true")
	}
	if !strings.Contains(setCmd, "@agent_state waiting") || !strings.Contains(setCmd, "@agent_waiting_for permission_prompt") {
		t.Errorf("unexpected state write: %s", setCmd)
	}
	b, _, ok, err := BossOf(c, "%5")
	if !ok || err != nil {
		t.Fatalf("BossOf = %v, %v", ok, err)
	}
	bt, err := b.Box.Take()
	if err != nil {
		t.Fatal(err)
	}
	wantNote := "dev-fix-p6-1258 needs a decision: allow Bash: go test ./... Reason: the auto-run safety check did not complete"
	if got := bt.String(); !strings.Contains(got, wantNote) {
		t.Errorf("boss inbox = %q, want substring %q", got, wantNote)
	}
}

func TestAgyPermissionIgnoresAutoRunSafetyCheckProse(t *testing.T) {
	prose := strings.Join([]string{
		"  Fixed allow Bash: auto-run safety check did not complete detection.",
		"  Reason: the auto-run safety check did not complete",
		"  Run this command?",
		"  > 1. Yes, run command",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"? for shortcuts     auto · Gemini 4 Neon · high",
	}, "\n") + "\n"
	called := false
	c := tmux.NewFake(func(args []string) (string, error) {
		called = true
		return "", nil
	})
	clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
	st := control.Status{Since: "1700000090", Prompts: "1", Active: "1700000095"}
	recorded, err := AgyPermission(c, clk, "%5", st, prose)
	if err != nil || recorded || called {
		t.Errorf("AgyPermission(prose) = %v, %v (tmux called=%v); want false, nil, false", recorded, err, called)
	}
}

func TestAgyPermissionOnPage(t *testing.T) {
	shellPrompt := strings.Join([]string{
		"● Bash(echo one) (ctrl+o to expand)",
		"",
		"Command",
		strings.Repeat("─", 40),
		"",
		"Requesting permission for:",
		"   echo one",
		"",
		"Run this command?",
		"> 1. Yes, run command",
		"  2. No, cancel",
		"",
		"  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command",
		"esc to cancel   accept-edits · Gemini Neon · low",
	}, "\n") + "\n"
	boom := errors.New("onPage boom")

	for _, tt := range []struct {
		name       string
		call       bool
		onPage     func(called *bool) func() (bool, error)
		wantPage   bool
		wantCalled bool
		wantErr    error
	}{
		{
			name: "on page",
			onPage: func(called *bool) func() (bool, error) {
				return func() (bool, error) { *called = true; return true, nil }
			},
			wantPage:   true,
			wantCalled: true,
		},
		{
			name: "not on page",
			onPage: func(called *bool) func() (bool, error) {
				return func() (bool, error) { *called = true; return false, nil }
			},
			wantPage:   false,
			wantCalled: true,
		},
		{
			name:       "nil callback",
			onPage:     func(*bool) func() (bool, error) { return nil },
			wantPage:   false,
			wantCalled: false,
		},
		{
			name: "onPage error still sends note without on-page",
			onPage: func(called *bool) func() (bool, error) {
				return func() (bool, error) { *called = true; return false, boom }
			},
			wantPage:   false,
			wantCalled: true,
			wantErr:    boom,
		},
		{
			name: "private call skips onPage",
			call: true,
			onPage: func(called *bool) func() (bool, error) {
				return func() (bool, error) { *called = true; return true, nil }
			},
			wantPage:   false,
			wantCalled: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			r := newPageRig(t, false)
			r.watch("%2", 0)
			w := r.byID["%3"]
			w["pane_current_command"], w["@agent_cmd"], w["@agent_since"], w["@agent_prompts"], w["@agent_active"], w["@dev_notify"] = "agy", "agy", r.ts(0), "1", r.ts(0), "off"
			if tt.call {
				w["@dev_call"] = "1"
			}
			var claim string
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "if-shell":
					setCmd := args[len(args)-1]
					if _, after, ok := strings.Cut(setCmd, "@agent_agy_claim "); ok {
						claim = strings.Fields(after)[0]
					}
					w["@agent_state"], w["@agent_waiting_for"], w["@agent_since"] = "waiting", "permission_prompt", r.ts(time.Second)
					return "", nil
				case "display-message":
					if args[len(args)-1] == "#{@agent_agy_claim}" {
						return claim + "\n", nil
					}
				}
				return r.client.Run(args...)
			})
			called := false
			st := control.Status{Since: r.ts(0), Prompts: "1", Active: r.ts(0)}
			recorded, err := AgyPermissionOnPage(c, r.clock(time.Second), "%3", st, shellPrompt, tt.onPage(&called))
			if !recorded {
				t.Fatalf("AgyPermissionOnPage = false, %v; want true", err)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("err = %v, want %v", err, tt.wantErr)
				}
			} else if err != nil {
				t.Errorf("unexpected err = %v", err)
			}
			if called != tt.wantCalled {
				t.Errorf("onPage called = %v, want %v", called, tt.wantCalled)
			}
			bt, err := r.box("%2").Take()
			if err != nil {
				t.Fatal(err)
			}
			got := bt.String()
			if !strings.Contains(got, "needs a decision:") {
				t.Fatalf("boss inbox missing decision note: %q", got)
			}
			wantSub := "the user can answer it on the /manager page"
			if strings.Contains(got, wantSub) != tt.wantPage {
				t.Errorf("boss inbox = %q, want on-page=%v", got, tt.wantPage)
			}
		})
	}

	// AgyCardOnPage hook wires Watch/AgyPermission to on-page marking without importing cmd.
	t.Run("Watch uses AgyCardOnPage hook", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		prev := AgyCardOnPage
		t.Cleanup(func() { AgyCardOnPage = prev })
		var gotPane string
		AgyCardOnPage = func(_ *tmux.Client, pane string) (bool, error) {
			gotPane = pane
			return true, nil
		}
		r := newPageRig(t, false)
		r.watch("%2", 0)
		w := r.byID["%3"]
		w["pane_current_command"], w["@agent_cmd"], w["@agent_since"], w["@agent_prompts"], w["@agent_active"], w["@dev_notify"] = "agy", "agy", r.ts(0), "1", r.ts(0), "off"
		var claim string
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "capture-pane":
				return shellPrompt, nil
			case "if-shell":
				setCmd := args[len(args)-1]
				if _, after, ok := strings.Cut(setCmd, "@agent_agy_claim "); ok {
					claim = strings.Fields(after)[0]
				}
				w["@agent_state"], w["@agent_waiting_for"], w["@agent_since"] = "waiting", "permission_prompt", r.ts(time.Second)
				return "", nil
			case "display-message":
				if args[len(args)-1] == "#{@agent_agy_claim}" {
					return claim + "\n", nil
				}
			}
			return r.client.Run(args...)
		})
		if err := Watch(c, r.clock(time.Second), "%2"); err != nil {
			t.Fatalf("Watch: %v", err)
		}
		if gotPane != "%3" {
			t.Errorf("AgyCardOnPage pane = %q, want %%3", gotPane)
		}
		bt, err := r.box("%2").Take()
		if err != nil {
			t.Fatal(err)
		}
		if got := bt.String(); !strings.Contains(got, "the user can answer it on the /manager page") {
			t.Errorf("boss inbox = %q, want on-page note", got)
		}
	})
}

func TestWatchAgyAutoRunSafetyCheckNotifiesImmediately(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	safetyPrompt := strings.Join([]string{
		"● Bash(git status) (ctrl+o to expand)",
		"",
		"Command",
		"──────────────────────────────────────",
		"",
		"Requesting permission for:",
		"   git status",
		"",
		"Reason: the auto-run safety check did not complete",
		"",
		"Run this command?",
		"> 1. Yes, run command",
		"  2. No, cancel",
		"",
		"  ↑/↓ navigate · 1-2 select · enter confirm · esc deny",
		"     auto · Gemini 4 Neon · high",
	}, "\n") + "\n"

	panes := []watchPane{
		{
			"session_id": "$1", "session_created": "1700000000", "session_name": "boss-dev",
			"window_index": "0", "pane_id": "%1", "@dev_herd": "1",
			"pane_current_command": "claude", "@agent_state": "working", "@agent_cmd": "claude",
			"@agent_since": "1700000000", "@agent_active": "1700000000",
			"pane_current_path": "/tmp/dev", "@agent_prompts": "1", "@project": "dev",
			"socket_path": "/tmp/tmux-1/default",
		},
		{
			"session_id": "$2", "session_created": "1700000010", "session_name": "dev-fix-p6-1258",
			"window_index": "0", "pane_id": "%5", "@dev_started_by": "boss-dev",
			"pane_current_command": "agy", "@agent_state": "working", "@agent_cmd": "agy",
			"@agent_since": "1700000090", "@agent_active": "1700000095",
			"pane_current_path": "/tmp/dev", "@agent_prompts": "1", "@project": "dev",
			"socket_path": "/tmp/tmux-1/default",
		},
	}
	byID := map[string]watchPane{"%1": panes[0], "%5": panes[1]}
	expand := func(fmtStr string, p watchPane) string {
		var vals []string
		for _, tok := range strings.Split(strings.TrimSuffix(fmtStr, tmux.Sep), tmux.Sep) {
			k := strings.TrimSuffix(strings.TrimPrefix(tok, "#{"), "}")
			vals = append(vals, p[k])
		}
		return tmux.FormatRow(vals...)
	}
	findTarget := func(target string) watchPane {
		if p, ok := byID[target]; ok {
			return p
		}
		name := strings.TrimSuffix(strings.TrimPrefix(target, "="), ":")
		for _, p := range panes {
			if p["session_name"] == name || p["session_id"] == target {
				return p
			}
		}
		return panes[0]
	}

	var setCmd string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message", "display":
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
			for _, p := range panes {
				out += expand(fmtStr, p)
			}
			return out, nil
		case "capture-pane":
			return safetyPrompt, nil
		case "if-shell":
			setCmd = args[len(args)-1]
			if _, after, ok := strings.Cut(setCmd, "@agent_agy_claim "); ok {
				panes[1]["@agent_agy_claim"] = strings.Fields(after)[0]
			}
			return "", nil
		}
		return "", nil
	})

	// Only 10s since working started (far below StuckWorking = 15m): must classify waiting and notify boss immediately.
	clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
	_ = Watch(c, clk, "%1")
	if !strings.Contains(setCmd, "@agent_state waiting") || !strings.Contains(setCmd, "@agent_waiting_for permission_prompt") {
		t.Errorf("Watch did not mark agy pane waiting: %s", setCmd)
	}
	b, ok, err := Here(c, "%1")
	if !ok || err != nil {
		t.Fatalf("Here = %v, %v", ok, err)
	}
	bt, err := b.Box.Take()
	if err != nil {
		t.Fatal(err)
	}
	wantNote := "dev-fix-p6-1258 needs a decision: allow Bash: git status Reason: the auto-run safety check did not complete"
	if got := bt.String(); !strings.Contains(got, wantNote) {
		t.Errorf("boss inbox = %q, want substring %q", got, wantNote)
	}
}
