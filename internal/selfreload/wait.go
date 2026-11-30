package selfreload

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

// canaryWaitMax bounds WaitCanary: past it the other panes take the claim over anyway.
const canaryWaitMax = canaryOKAt + pollEvery

// waitStep is WaitCanary's poll (a var for tests).
var waitStep = time.Second

// sleep is WaitCanary's sleep (a var for tests).
var sleep = time.Sleep

// WaitCanary waits, up to canaryWaitMax, while a live canary claim names a pane in session, so
// killing session doesn't make the other panes start a new canary. say gets a line when it starts waiting and
// one if it gives up.
func WaitCanary(c *tmux.Client, session string, say func(string)) error {
	out, err := c.Run("list-panes", "-s", "-t", tmux.SessionTarget(session), "-F", "#{pane_id}")
	if tmux.IsNoServer(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("selfreload: canary check of %s: %w", session, err)
	}
	panes := strings.Fields(out)
	for waited := time.Duration(0); ; waited += waitStep {
		opt, err := canaryIn(c, panes)
		if err != nil {
			return fmt.Errorf("selfreload: canary check of %s: %w", session, err)
		}
		if opt == "" {
			return nil
		}
		if waited >= canaryWaitMax {
			say(fmt.Sprintf("The reload canary (%s) still runs in %s after %s: closing anyway, the other panes take it over", opt, session, canaryWaitMax))
			return nil
		}
		if waited == 0 {
			say(fmt.Sprintf("The reload canary (%s) runs in %s: waiting up to %s for it to confirm the release", opt, session, canaryWaitMax))
		}
		sleep(waitStep)
	}
}

// canaryIn returns the canary claim option naming one of panes with its process alive, or "".
func canaryIn(c *tmux.Client, panes []string) (string, error) {
	out, err := c.Run("show-options", "-g")
	if tmux.IsNoServer(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	okd := ""
	for line := range strings.Lines(out) {
		if v, found := strings.CutPrefix(strings.TrimSpace(line), optOK+" "); found {
			okd = canaryOption(strings.Trim(v, `"`))
		}
	}
	for name, claim := range claims(out) {
		cl, ok := parseClaim(claim)
		// A claim whose version is already confirmed is left from an unset that failed
		if ok && name != okd && slices.Contains(panes, cl.pane) && alive(cl.pid) {
			return name, nil
		}
	}
	return "", nil
}
