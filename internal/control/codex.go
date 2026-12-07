package control

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/tmux"
)

// codexSettle is how long Codex's input box must stay empty before it counts: Codex draws it at once and may cover
// it seconds later with a dialog it loads meanwhile (hooks to review).
const codexSettle = 5 * time.Second

// CodexNoHooks and CodexNoState make CodexReady's note on a Codex whose hooks don't run: why, then what follows.
const (
	CodexNoHooks = "codex runs no dev state --codex hooks (see the README's Codex state)"
	CodexNoState = ": no state recorded; send with plain prompt and read"
)

// CodexReady waits up to timeout for a Codex pane's empty input box, shown for codexSettle (which may run past
// timeout), then records it idle:
// Codex fires its SessionStart hook only with the first prompt, and wait and prompt --wait need a state. Any other
// screen (a trust dialog, a login, hooks to review) is left alone once timeout passes: left says why, with the screen.
// With unhooked (why the Codex hooks don't run dev state --codex) its input box records nothing: no hook would ever move
// that state.
func CodexReady(c *tmux.Client, clk Clock, pane, unhooked string, timeout time.Duration) (left string, err error) {
	var idleSince time.Time
	for start := clk.Now(); ; clk.Sleep(pollInterval) {
		capture, err := c.Run("capture-pane", "-p", "-e", "-t", pane)
		if err != nil {
			return "", err
		}
		switch idle := screen.CodexIdle(capture); {
		case !idle:
			idleSince = time.Time{}
		case idleSince.IsZero():
			idleSince = clk.Now()
		}
		// Unhooked, it records nothing a dialog could hide: no settling
		if !idleSince.IsZero() && unhooked != "" {
			return unhooked + CodexNoState, nil
		}
		if !idleSince.IsZero() && clk.Now().Sub(idleSince) >= codexSettle {
			return "", agent.Ready(c, pane)
		}
		if idleSince.IsZero() && clk.Now().Sub(start) >= timeout {
			return fmt.Sprintf("codex shows no input box after %s: left as it is; once it's answered, run this start again to record codex idle; its screen:\n%s", timeout, strings.TrimSpace(ansi.Strip(capture))), nil
		}
	}
}
