package inbox

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

// Pane options of a worker a rate limit stopped: when dev resumes it (unix seconds), its @agent_prompts
// and @agent_session then, and how many times in a row it was resumed.
const (
	OptResumeAt      = "@dev_resume_at"
	OptResumePrompts = "@dev_resume_prompts"
	OptResumeSession = "@dev_resume_session"
	OptResumes       = "@dev_resumes"
)

const (
	// maxResumes stops resuming a worker that keeps hitting its limit: each resume's failure is a new note.
	maxResumes = 3
	// ResumeMargin is how long after its reset a worker is resumed.
	ResumeMargin = time.Minute
	// ResumePrompt is what dev sends a worker once its rate limit reset.
	ResumePrompt = "Continue where you left off: your last turn stopped on a rate limit, which has reset."
	// OutageResumePrompt is what dev sends after a model outage.
	OutageResumePrompt = "Continue where you left off: your last turn stopped because the model could not be reached."
)

// Older watchers only see rate-limit schedules, so outage retries have their own pane options.
const (
	optOutageAt      = "@dev_outage_at"
	optOutagePrompts = "@dev_outage_prompts"
	optOutageSession = "@dev_outage_session"
	optOutageRetries = "@dev_outage_retries"
)

var outageDelays = [...]time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

var connectionFailure = regexp.MustCompile(`(?i)\b(ECONNREFUSED|ECONNRESET|ETIMEDOUT|EHOSTUNREACH|ENETUNREACH|ENOTFOUND|EAI_AGAIN|unable to connect to (the )?API|connection error)\b`)
var credentialFailure = regexp.MustCompile(`(?i)\bcredentials?\b`)

func modelOutage(e hookEvent) bool {
	if e.Name != "StopFailure" {
		return false
	}
	details := e.ErrorDetails + " " + e.Last
	switch e.Error {
	case "server_error": // Claude also reports HTTP 529 overload under this type.
		return !credentialFailure.MatchString(details) // Older Claude also used it for credential-load failures.
	case "unknown":
		return connectionFailure.MatchString(details) && !credentialFailure.MatchString(details)
	}
	return false
}

// outageHook updates the retry after Claude recorded the end of the turn or a new prompt.
func outageHook(c *tmux.Client, now time.Time, r paneRow, input []byte) (string, error) {
	var e hookEvent
	if !agent.ClaudeCommand(r.Command) || json.Unmarshal(input, &e) != nil {
		return "", nil
	}
	switch {
	case modelOutage(e):
		retries := 0
		if r.AgentSession == r.OutageSession && r.OutageRetries != "" {
			n, err := strconv.Atoi(r.OutageRetries)
			if err != nil || n < 0 {
				return "", fmt.Errorf("invalid outage retry count %q on %s", r.OutageRetries, r.Pane)
			}
			retries = n
		}
		if retries >= len(outageDelays) {
			return "dev stopped trying", unsetOutage(c, r, false)
		}
		at := now.Add(outageDelays[retries])
		_, err := c.Run("set-option", "-p", "-t", r.Pane, optOutageAt, strconv.FormatInt(at.Unix(), 10), ";",
			"set-option", "-p", "-t", r.Pane, optOutagePrompts, r.Prompts, ";",
			"set-option", "-p", "-t", r.Pane, optOutageSession, r.AgentSession, ";",
			"set-option", "-p", "-t", r.Pane, optOutageRetries, strconv.Itoa(retries))
		if err != nil {
			return "", err
		}
		return "dev tries again at " + wait.Clock(at, now), nil
	case e.Name == "Stop" && (r.OutageAt != "" || r.OutageRetries != ""):
		return "", unsetOutage(c, r, true)
	case (e.Name == "UserPromptSubmit" || e.Name == "StopFailure") && r.OutageAt != "":
		return "", unsetOutage(c, r, false)
	}
	return "", nil
}

func unsetOutage(c *tmux.Client, r paneRow, reset bool) error {
	args := []string{"set-option", "-pu", "-t", r.Pane, optOutageAt}
	if reset {
		args = append(args, ";", "set-option", "-pu", "-t", r.Pane, optOutageRetries,
			";", "set-option", "-pu", "-t", r.Pane, optOutageSession,
			";", "set-option", "-pu", "-t", r.Pane, optOutagePrompts)
	}
	_, err := c.Run(args...)
	return err
}

func retryOutage(c *tmux.Client, now time.Time, r paneRow) error {
	at, err := strconv.ParseInt(r.OutageAt, 10, 64)
	if err != nil {
		return fmt.Errorf("outage retry on %s: %w", r.Pane, err)
	}
	current := fmt.Sprintf("#{==:#{%s},%d}", optOutageAt, at)
	drop := "set-option -pu -t " + r.Pane + " " + optOutageAt
	if r.Prompts != r.OutagePrompts || r.AgentSession != r.OutageSession ||
		!resting(agent.Trusted(r.State, r.StateCmd, r.Command), r.WaitingFor) {
		_, err := c.Run("if-shell", "-F", "-t", r.Pane, current, drop)
		return err
	}
	if now.Unix() < at {
		return nil
	}
	shot, err := c.Run("capture-pane", "-p", "-e", "-t", r.Pane)
	if err != nil {
		return err
	}
	if screen.ClaudeInterrupted(shot) {
		_, err := c.Run("if-shell", "-F", "-t", r.Pane, current, drop)
		return err
	}
	if screen.ClaudeState(shot) != agent.Idle || screen.ClaudeQueued(shot) || !InputEmpty(shot) {
		return nil
	}
	matchTurn := "#{&&:#{==:#{@agent_prompts},#{" + optOutagePrompts + "}},#{==:#{@agent_session},#{" + optOutageSession + "}}}"
	ready := "#{&&:#{==:#{@agent_cmd},#{pane_current_command}},#{!:#{pane_in_mode}}}"
	idle := "#{||:#{==:#{@agent_state},idle},#{&&:#{==:#{@agent_state},waiting},#{==:#{@agent_waiting_for},idle_prompt}}}"
	// Tmux claims and sends in one queue so concurrent or restarted watchers can't send twice.
	guard := fmt.Sprintf("#{&&:%s,#{&&:%s,#{&&:%s,%s}}}", current, matchTurn, ready, idle)
	_, err = c.Run("if-shell", "-F", "-t", r.Pane, guard, strings.Join([]string{
		drop,
		"set-option -pF -t " + r.Pane + " " + optOutageRetries + " '#{e|+:#{" + optOutageRetries + "},1}'",
		"send-keys -l -t " + r.Pane + " '" + OutageResumePrompt + "'",
		"send-keys -t " + r.Pane + " Enter",
	}, " ; "))
	return err
}

// resetsAt is a rate limit message's reset: "resets 7:10pm (Europe/Warsaw)", "resets Oct 22 at 8pm (Europe/Warsaw)".
var resetsAt = regexp.MustCompile(`resets (?:([A-Z][a-z]{2}) (\d{1,2}) at )?(\d{1,2})(?::(\d\d))?\s?([ap]m)(?: \(([^)]+)\))?`)

// ResetTime is when the last reset in msg falls, in its time zone (else now's): the next such time from an
// hour before now, as it is shown to the minute. ok=false without one, or with a zone or date Go can't read.
func ResetTime(msg string, now time.Time) (time.Time, bool) {
	all := resetsAt.FindAllStringSubmatch(msg, -1)
	if all == nil {
		return time.Time{}, false
	}
	m := all[len(all)-1]
	loc := now.Location()
	if m[6] != "" {
		l, err := time.LoadLocation(m[6])
		if err != nil {
			return time.Time{}, false
		}
		loc = l
	}
	hour, _ := strconv.Atoi(m[3])
	minute, _ := strconv.Atoi(m[4])
	if hour < 1 || hour > 12 || minute > 59 {
		return time.Time{}, false
	}
	hour %= 12
	if m[5] == "pm" {
		hour += 12
	}
	// The day (or year) of the earliest time taken, so a reset just past midnight resolves to the day before
	from := now.Add(-time.Hour)
	local := from.In(loc)
	if m[1] == "" {
		t := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc)
		if t.Before(from) {
			t = t.AddDate(0, 0, 1)
		}
		return t, true
	}
	month, err := time.Parse("Jan", m[1])
	day, _ := strconv.Atoi(m[2])
	if err != nil || day < 1 || day > 31 {
		return time.Time{}, false
	}
	t := time.Date(local.Year(), month.Month(), day, hour, minute, 0, 0, loc)
	if t.Before(from) {
		t = t.AddDate(1, 0, 0)
	}
	return t, true
}

// scheduleResume records when dev resumes pane after a rate limit stopped its turn (a StopFailure of
// error rate_limit): the reset in the hook's message, else in the failure's lines on its screen (failureLines),
// plus ResumeMargin. note is what
// the worker's failed note adds: when it resumes, or why it doesn't; "" for another event.
func scheduleResume(c *tmux.Client, now time.Time, pane string, input []byte) (note string, err error) {
	var e hookEvent
	if json.Unmarshal(input, &e) != nil || e.Name != "StopFailure" || e.Error != "rate_limit" {
		return "", nil
	}
	reset, ok := ResetTime(e.Last+" "+e.ErrorDetails, now)
	if !ok {
		out, err := c.Run("capture-pane", "-p", "-J", "-t", pane)
		if err != nil {
			return "", err
		}
		if reset, ok = ResetTime(failureLines(out), now); !ok {
			return "no reset time read, not resuming it", nil
		}
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{"+OptResumes+"}")
	if err != nil {
		return "", err
	}
	if n, _ := strconv.Atoi(strings.TrimSpace(out)); n >= maxResumes {
		return fmt.Sprintf("resumed %d times in a row, not resuming it again", n), unsetResume(c, pane, false)
	}
	at := reset.Add(ResumeMargin)
	if _, err := c.Run("set-option", "-p", "-t", pane, OptResumeAt, strconv.FormatInt(at.Unix(), 10), ";",
		"set-option", "-pF", "-t", pane, OptResumePrompts, "#{@agent_prompts}", ";",
		"set-option", "-pF", "-t", pane, OptResumeSession, "#{@agent_session}"); err != nil {
		return "", err
	}
	return "dev resumes it at " + wait.Clock(at, now), nil
}

// failureLines is the end of the conversation on a captured screen, where Claude shows the turn's error: the
// last few lines above its input box (else the screen's), not an earlier limit's message further up.
func failureLines(capture string) string {
	plain := screen.Plain(strings.Split(strings.TrimRight(capture, "\n"), "\n"))
	end := len(plain)
	if top, _, ok := screen.ClaudeInput(plain); ok {
		end = top
	}
	return strings.Join(plain[max(0, end-failureRows):end], "\n")
}

// failureRows is how many lines above Claude's input box failureLines takes: the error, maybe wrapped, and
// a status line.
const failureRows = 4

// unsetResume drops pane's scheduled resume, and its count of resumes in a row when all is set.
func unsetResume(c *tmux.Client, pane string, all bool) error {
	args := []string{"set-option", "-pu", "-t", pane, OptResumeAt, ";", "set-option", "-pu", "-t", pane, OptResumePrompts,
		";", "set-option", "-pu", "-t", pane, OptResumeSession}
	if all {
		args = append(args, ";", "set-option", "-pu", "-t", pane, OptResumes)
	}
	_, err := c.Run(args...)
	return err
}

// resume sends ResumePrompt to r's worker once its scheduled resume (OptResumeAt) is due, if nobody
// prompted it since its rate limit (its @agent_prompts unchanged), it still runs that conversation, it's idle
// and its input box is empty; ok reports a resume. A worker prompted since, in another conversation, or not
// idle (working, on a decision, exited) has its schedule dropped. One whose input box holds a draft waits for the next round.
func resume(c *tmux.Client, clk control.Clock, r paneRow) (ok bool, err error) {
	at, err := strconv.ParseInt(r.ResumeAt, 10, 64)
	if err != nil || clk.Now().Before(time.Unix(at, 0)) {
		return false, nil
	}
	st, err := control.ReadChecked(c, r.Pane)
	if err != nil {
		return false, err
	}
	if !resting(st.Trusted(), st.WaitingFor) || st.Prompts != r.ResumePrompts || r.AgentSession != r.ResumeSession {
		return false, unsetResume(c, r.Pane, false)
	}
	shot, err := c.Run("capture-pane", "-p", "-e", "-t", r.Pane)
	if err != nil || !InputEmpty(shot) {
		return false, err
	}
	// Before the prompt: a turn failing again at once must see the count and schedule its own resume
	n, _ := strconv.Atoi(r.Resumes)
	if _, err := c.Run("set-option", "-p", "-t", r.Pane, OptResumes, strconv.Itoa(n+1), ";",
		"set-option", "-pu", "-t", r.Pane, OptResumeAt, ";", "set-option", "-pu", "-t", r.Pane, OptResumePrompts,
		";", "set-option", "-pu", "-t", r.Pane, OptResumeSession); err != nil {
		return false, err
	}
	if _, err := control.Prompt(c, clk, r.Pane, ResumePrompt); err != nil {
		// Not sent: the next round tries again
		_, rerr := c.Run("set-option", "-p", "-t", r.Pane, OptResumes, cmp.Or(r.Resumes, "0"), ";",
			"set-option", "-p", "-t", r.Pane, OptResumeAt, r.ResumeAt, ";", "set-option", "-p", "-t", r.Pane, OptResumePrompts, r.ResumePrompts,
			";", "set-option", "-p", "-t", r.Pane, OptResumeSession, r.ResumeSession)
		return false, errors.Join(err, rerr)
	}
	return true, nil
}

// WakePrompt is what dev sends a worker once its planned wait ended.
func WakePrompt(w wait.Wait, now time.Time) string {
	return "Your planned wait " + w.Phrase(now) + " is over: continue where you left off."
}

// errDraft is why a due wake waits: a draft in the worker's input box.
var errDraft = errors.New("its input box holds a draft, not woken yet")

// wake sends WakePrompt to r's worker once its planned wait (wait.OptUntil) is due, if it's idle with an empty
// input box; woke reports it, held that the wait still holds before its time (no stuck note meanwhile). A worker
// prompted since it was set has it dropped, as has one not idle when it's due: on a decision, or working (its
// own background wait ended), the usual rules apply. Due, a draft in its input box (errDraft) or a prompt not sent
// keeps it for the next round, though no longer held.
func wake(c *tmux.Client, clk control.Clock, r paneRow) (woke, held bool, err error) {
	w := wait.FromOptions(r.WaitUntil, r.WaitReason)
	if !w.Held() || r.WaitPrompts != "" && r.Prompts != r.WaitPrompts {
		return false, false, wait.Unset(c, r.Pane)
	}
	now := clk.Now()
	if !w.Due(now) {
		return false, true, nil
	}
	st, err := control.ReadChecked(c, r.Pane)
	if err != nil {
		return false, false, err
	}
	// Read again: a prompt since list-panes, its turn over, dropped the wait
	if !resting(st.Trusted(), st.WaitingFor) || r.WaitPrompts != "" && st.Prompts != r.WaitPrompts {
		return false, false, wait.Unset(c, r.Pane)
	}
	shot, err := c.Run("capture-pane", "-p", "-e", "-t", r.Pane)
	if err != nil {
		return false, false, err
	}
	if !InputEmpty(shot) {
		return false, false, errDraft
	}
	// Before the prompt, whose UserPromptSubmit would drop it anyway
	if err := wait.Unset(c, r.Pane); err != nil {
		return false, false, err
	}
	if _, err := control.Prompt(c, clk, r.Pane, WakePrompt(w, now)); err != nil {
		// Not sent: the next round tries again
		_, rerr := c.Run("set-option", "-p", "-t", r.Pane, wait.OptUntil, r.WaitUntil, ";", "set-option", "-p", "-t", r.Pane, wait.OptReason, r.WaitReason,
			";", "set-option", "-p", "-t", r.Pane, wait.OptPrompts, r.WaitPrompts)
		return false, false, errors.Join(err, rerr)
	}
	return true, false, nil
}
