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
