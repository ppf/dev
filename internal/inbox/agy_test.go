package inbox

import (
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
