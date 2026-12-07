package control

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestCodexReady(t *testing.T) {
	idle := "\n\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\n  GPT-6.2-Sol medium · ~/x\n  ← for agents\n"
	tests := []struct {
		name     string
		unhooked bool
		screens  []string // capture-pane's replies in turn, the last one repeated
		left     string   // the start of CodexReady's note; "" when it recorded the pane idle
	}{
		{"idle at once", false, []string{idle}, ""},
		{"idle after a splash", false, []string{"booting\n", idle}, ""},
		{"without its hooks", true, []string{idle}, "codex runs no dev state --codex hooks"},
		{"without its hooks, a dialog", true, []string{"Do you trust this directory?\n› 1. Yes\n"}, "codex shows no input box after 5s"},
		{"a trust dialog", false, []string{"Do you trust this directory?\n› 1. Yes\n"}, "codex shows no input box after 5s: left as it is; once it's answered"},
		{"a dialog over the box", false, append(slices.Repeat([]string{idle}, 10), "Hooks need review\n› 1. Review hooks\n"), "codex shows no input box after 5s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captures, recorded := 0, false
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "capture-pane":
					s := tt.screens[min(captures, len(tt.screens)-1)]
					captures++
					return s, nil
				case "if-shell":
					recorded = recorded || strings.Contains(args[len(args)-1], "@agent_state idle")
				}
				return "", nil
			})
			why := ""
			if tt.unhooked {
				why = CodexNoHooks
			}
			left, err := CodexReady(c, fakeClock(), "%1", why, 5*time.Second)
			if err != nil || !strings.HasPrefix(left, tt.left) || (tt.left == "") != (left == "") {
				t.Errorf("CodexReady = %q, %v; want it to start %q", left, err, tt.left)
			}
			if recorded != (tt.left == "") {
				t.Errorf("state recorded %v, want %v", recorded, tt.left == "")
			}
			// Unhooked, it records nothing a dialog could hide: no settling
			if tt.unhooked && len(tt.screens) == 1 && tt.screens[0] == idle && captures != 1 {
				t.Errorf("unhooked idle box read %d times, want once", captures)
			}
		})
	}
}
