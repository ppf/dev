package control

import (
	"fmt"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/tmux"
)

// CodexReady waits up to timeout for a Codex pane's empty input box, then records it idle: Codex fires its
// SessionStart hook only with the first prompt, and wait and prompt --wait need a state. Any other screen (a trust
// dialog, a login) is left alone once timeout passes: left says why, with the screen. Without hooked (the Codex
// hooks don't run dev state --codex) its input box records nothing: no hook would ever move that state.
func CodexReady(c *tmux.Client, clk Clock, pane string, hooked bool, timeout time.Duration) (left string, err error) {
	for start := clk.Now(); ; clk.Sleep(pollInterval) {
		capture, err := c.Run("capture-pane", "-p", "-e", "-t", pane)
		if err != nil {
			return "", err
		}
		if screen.CodexIdle(capture) && !hooked {
			return "codex runs no dev state --codex hooks (see the README's Codex state): no state recorded; send with plain prompt and read", nil
		}
		if screen.CodexIdle(capture) {
			return "", agent.Record(c, pane, agent.Idle, agent.Session{}, agent.Hook{})
		}
		if clk.Now().Sub(start) >= timeout {
			return fmt.Sprintf("codex shows no input box after %s: left as it is; once it's answered, run this start again to record codex idle; its screen:\n%s", timeout, strings.TrimSpace(capture)), nil
		}
	}
}
