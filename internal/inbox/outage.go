package inbox

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

// Pane options of a Claude whose turn ended because the model couldn't be reached: when dev tries again (unix seconds),
// its @agent_prompts and @agent_session then, the tries in a row, and when the last was taken to be sent. Not a
// rate limit's (OptResumeAt): an older dev's previews would send those too, as a rate limit's.
const (
	optOutageAt      = "@dev_outage_at"
	optOutagePrompts = "@dev_outage_prompts"
	optOutageSession = "@dev_outage_session"
	optOutageTries   = "@dev_outage_tries"
	optOutageSent    = "@dev_outage_sent"
)

// OutagePrompt is what dev sends a Claude whose turn ended because the model couldn't be reached.
const OutagePrompt = "Continue where you left off: your last turn stopped because the model could not be reached."

// outageDelays is how long after each failure in a row dev tries again; after the last it stops.
var outageDelays = [...]time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// outageHook keeps r's retry to hook event e: a turn the model couldn't be reached for (no connection, a server error,
// overloaded) schedules one when a watch loop is there to send it, of the boss above or its own (it is a boss); a prompt
// or another failure drops it, a finished turn resets the count too. A planned wait's wake is its retry. note is what
// the failed note adds.
func outageHook(c *tmux.Client, now time.Time, r paneRow, e bossEvent, above, own bool) (note string, err error) {
	if !agent.ClaudeCommand(r.Command) {
		return "", nil // Codex runs no hook on a failed turn, agy's error is free text
	}
	switch {
	case e.Name == "StopFailure" && outageError(strings.Trim(string(e.Error), `"`)) && (above || own):
		if w := wait.FromOptions(r.WaitUntil, r.WaitReason); w.Held() && !w.Due(now) && above {
			return "dev tries again at " + wait.Clock(w.Until, now), unsetOutage(c, r.Pane, false)
		} else if w.Held() {
			// Over, or nobody is there to wake it: it would hold the retry back
			if err := wait.Unset(c, r.Pane); err != nil {
				return "", err
			}
		}
		tries, _ := strconv.Atoi(r.OutageTries)
		if r.OutageSession != r.AgentSession {
			tries = 0
		}
		if tries >= len(outageDelays) {
			return fmt.Sprintf("dev tried again %d times in a row and stopped trying", tries), unsetOutage(c, r.Pane, false)
		}
		at := now.Add(outageDelays[tries])
		if _, err := c.Run("set-option", "-p", "-t", r.Pane, optOutageAt, strconv.FormatInt(at.Unix(), 10), ";",
			"set-option", "-p", "-t", r.Pane, optOutagePrompts, r.Prompts, ";",
			"set-option", "-p", "-t", r.Pane, optOutageSession, r.AgentSession, ";",
			"set-option", "-p", "-t", r.Pane, optOutageTries, strconv.Itoa(tries)); err != nil {
			return "", err
		}
		return "dev tries again at " + wait.Clock(at, now), nil
	case e.Name == "Stop" && (r.OutageAt != "" || r.OutageTries != ""):
		return "", unsetOutage(c, r.Pane, true)
	case (e.Name == "StopFailure" || e.Name == "UserPromptSubmit") && r.OutageAt != "":
		return "", unsetOutage(c, r.Pane, false)
	}
	return "", nil
}

// outageError reports a StopFailure's error as one of a model that couldn't be reached.
func outageError(errType string) bool { return errType == "server_error" || errType == "overloaded" }

// TurnWorked resets pane's count of tries in a row for a finished turn WorkerHook doesn't get: one blocked with inbox
// notes, or waiting on background tasks.
func TurnWorked(c *tmux.Client, pane string) error { return unsetOutage(c, pane, true) }

// unsetOutage drops pane's scheduled retry, and its count of tries in a row when all is set.
func unsetOutage(c *tmux.Client, pane string, all bool) error {
	args := []string{"set-option", "-pu", "-t", pane, optOutageAt, ";", "set-option", "-pu", "-t", pane, optOutagePrompts}
	if all {
		args = append(args, ";", "set-option", "-pu", "-t", pane, optOutageSession, ";", "set-option", "-pu", "-t", pane, optOutageTries)
	}
	_, err := c.Run(args...)
	return err
}

// retryOutages retries, from the boss session pane is in, what is due of its own coordinator and, with its inbox on, of
// the workers it started (retryOutage); retried holds the panes sent the prompt, self reports its own among them. A
// failed send is told the boss above, who was told dev tries again.
func retryOutages(c *tmux.Client, clk control.Clock, pane string, inboxOn bool) (retried map[string]bool, self bool, err error) {
	v, err := view(c, pane)
	if err != nil || v.Herd == "" {
		return nil, false, err
	}
	rows, err := tmux.Query[paneRow](c, "list-panes", "-a")
	if err != nil {
		return nil, false, err
	}
	retried = map[string]bool{}
	var errs []error
	for _, r := range rows {
		if r.OutageAt == "" || r.Session != v.Name && !(inboxOn && sidebar.Names(r.StartedBy, v.ID, v.Name, true)) {
			continue
		}
		sent, err := retryOutage(c, clk, r)
		if err != nil && !strings.Contains(err.Error(), "can't find pane") {
			errs = append(errs, err)
			b, _, above, berr := BossOf(c, r.Pane)
			errs = append(errs, berr)
			if above {
				_, err := b.Box.Add(Note{Worker: r.Session, Kind: Failed, Text: clean("trying it again after a model outage: " + err.Error()),
					Key: Failed + "\x00outage" + r.OutageAt, Outside: r.Outside != ""}, clk.Now())
				errs = append(errs, err)
			}
		}
		retried[r.Pane] = sent
		self = self || sent && r.Session == v.Name
	}
	return retried, self, errors.Join(errs...)
}

// retryOutage sends OutagePrompt to r's Claude once its retry (optOutageAt) is due. One prompted since, in another
// conversation or not idle has its retry dropped; a draft or a dialog on its screen keeps it for the next round. A boss
// under a boss is in both their watch loops: whoever takes the retry out of the pane's options, in one tmux command,
// sends it.
func retryOutage(c *tmux.Client, clk control.Clock, r paneRow) (sent bool, err error) {
	at, err := strconv.ParseInt(r.OutageAt, 10, 64)
	if err != nil {
		return false, fmt.Errorf("inbox: %s on %s: %w", optOutageAt, r.Pane, err)
	}
	now := clk.Now()
	if now.Before(time.Unix(at, 0)) {
		return false, nil
	}
	if w := wait.FromOptions(r.WaitUntil, r.WaitReason); w.Held() {
		// Planned since: the boss above wakes it, unless it's gone by then
		if _, _, above, err := BossOf(c, r.Pane); above || !w.Due(now) || err != nil {
			return false, err
		}
	}
	st, err := control.ReadChecked(c, r.Pane)
	if err != nil {
		return false, err
	}
	same := "#{==:#{" + optOutageAt + "}," + r.OutageAt + "}"
	drop := func() error {
		_, err := c.Run("if-shell", "-F", "-t", r.Pane, same, "set-option -pu -t "+r.Pane+" "+optOutageAt)
		return err
	}
	if !resting(st.Trusted(), st.WaitingFor) || st.Prompts != r.OutagePrompts || st.Session != r.OutageSession {
		return false, drop()
	}
	shot, err := c.Run("capture-pane", "-p", "-e", "-t", r.Pane)
	if err != nil {
		return false, err
	}
	if _, below, _ := strings.Cut(failureLines(shot), "Interrupted"); screen.ClaudeInterrupted(shot) && !strings.Contains(below, "API Error") {
		// The user's Esc, which fires no hook, on a turn started as the last one failed, its hooks crossing
		return false, drop()
	}
	if screen.ClaudeState(shot) != agent.Idle || !InputEmpty(shot) {
		return false, nil
	}
	tries, _ := strconv.Atoi(r.OutageTries)
	// Before the prompt: a turn failing again at once must see the count and schedule its own retry
	out, err := c.Run("if-shell", "-F", "-t", r.Pane, "#{&&:"+same+",#{&&:#{==:#{@agent_prompts},"+st.Prompts+"},#{==:#{@agent_session},"+st.Session+"}}}",
		"set-option -pu -t "+r.Pane+" "+optOutageAt+" ; set-option -p -t "+r.Pane+" "+optOutageSent+" "+strconv.FormatInt(now.Unix(), 10)+
			" ; set-option -p -t "+r.Pane+" "+optOutageTries+" "+strconv.Itoa(tries+1)+
			" ; display-message -p claimed")
	if err != nil || strings.TrimSpace(out) != "claimed" {
		return false, err
	}
	if _, err := control.Prompt(c, clk, r.Pane, OutagePrompt); err != nil {
		if control.NotSent(err) {
			// Given back: the next round tries again
			_, rerr := c.Run("set-option", "-p", "-t", r.Pane, optOutageAt, r.OutageAt, ";", "set-option", "-p", "-t", r.Pane, optOutageTries, strconv.Itoa(tries))
			if rerr != nil {
				err = fmt.Errorf("%w; its retry is lost: %w", err, rerr)
			} else {
				err = fmt.Errorf("not sent yet, dev goes on trying: %w", err)
			}
		}
		return false, fmt.Errorf("inbox: %s after a model outage: %w", r.Session, err)
	}
	return true, nil
}
