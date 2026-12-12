package inbox

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

// optLimitStopped is the pane option with a worker's prompt count when a usage limit stopped its turn (StopFailure).
const optLimitStopped = "@dev_limit_stopped"

// FinishRefusal distinguishes an ordinary wait or limit from a failed lookup.
type FinishRefusal struct {
	Reason string
	error
}

// CheckFinished refuses the close of resting worker a, naming the way on, while it has a planned wait or, unless
// stopped, a resume ahead or a turn a usage limit stopped that nothing continued since. An exited agent has only the last.
func CheckFinished(c *tmux.Client, a control.Agent, stopped bool, now time.Time) error {
	return checkFinished(c, a, stopped, now, ResumeAhead)
}

// RestBlock also counts a scheduled resume whose coordinator isn't available.
// Looking up the live coordinator would migrate its pending notes.
func RestBlock(c *tmux.Client, a control.Agent, now time.Time) (string, error) {
	err := checkFinished(c, a, false, now, func(c *tmux.Client, pane string, now time.Time) (bool, error) {
		ahead, _, err := scheduledResume(c, pane, now)
		return ahead, err
	})
	if r, ok := errors.AsType[FinishRefusal](err); ok {
		return r.Reason, nil
	}
	return "", err
}

func checkFinished(c *tmux.Client, a control.Agent, stopped bool, now time.Time, resume func(*tmux.Client, string, time.Time) (bool, error)) error {
	v, err := tmux.Display[struct {
		Until       string `tmux:"@dev_wait_until"`   // wait.OptUntil
		Reason      string `tmux:"@dev_wait_reason"`  // wait.OptReason
		WaitPrompts string `tmux:"@dev_wait_prompts"` // wait.OptPrompts
		Prompts     string `tmux:"@agent_prompts"`
		Limit       string `tmux:"@dev_limit_stopped"` // optLimitStopped
		CodexLimit  string `tmux:"@dev_codex_limit"`   // optCodexLimit
	}](c, a.Pane)
	if err != nil {
		return err
	}
	// One a prompt came since is over (wake)
	if w := wait.FromOptions(v.Until, v.Reason); !a.Exited && w.Held() && (v.WaitPrompts == "" || v.WaitPrompts == v.Prompts) {
		return FinishRefusal{"planned wait", fmt.Errorf("%s not closed: it has a planned wait %s: end it first (dev agent wait-until --cancel --on %s)", a.Session, w.Phrase(now), a.Session)}
	}
	if stopped {
		return nil
	}
	wayOn := fmt.Sprintf("take over with dev agent start --from %s, or close it all the same with --stopped", a.Session)
	if !a.Exited {
		wayOn = "prompt it to go on, " + wayOn
		if ahead, err := resume(c, a.Pane, now); ahead || err != nil {
			return cmp.Or[error](err, FinishRefusal{"resume scheduled", fmt.Errorf("%s not closed: it has a resume ahead (rate limit or model outage): wait for it, %s", a.Session, wayOn)})
		}
	}
	limited := v.Limit == cmp.Or(v.Prompts, "0") || strings.HasPrefix(v.CodexLimit, v.Prompts+":")
	if !limited && !a.Exited && a.Label == "Codex" {
		// It runs no hook at its limit: a watch round may not have seen it yet
		capture, err := c.Run("capture-pane", "-p", "-t", a.Pane)
		if err != nil {
			return err
		}
		_, _, limited = screen.CodexRateLimit(capture)
	}
	if limited {
		return FinishRefusal{"usage limit", fmt.Errorf("%s not closed: its last turn stopped at a usage limit and nothing continued it: %s", a.Session, wayOn)}
	}
	return nil
}

// markLimited records that a usage limit stopped pane's turn (optLimitStopped).
func markLimited(c *tmux.Client, pane string) error {
	_, err := c.Run("set-option", "-pF", "-t", pane, optLimitStopped, "#{?@agent_prompts,#{@agent_prompts},0}")
	return err
}
