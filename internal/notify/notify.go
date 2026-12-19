// Package notify sends a macOS notification (terminal-notifier) when an agent needs input or a decision,
// or fails, unless its pane is in view or a running boss above it handles its news.
package notify

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// OptNotifiedSince is the pane option holding the @agent_since of the decision that already notified,
// so the fallback (the timer's and the boss watch loop's) notifies at most once, also across dev restarts.
const OptNotifiedSince = "@dev_notify_since"

// OptHeld is the pane option holding the @agent_since of the last decision held back: a tool call run alongside moves
// @agent_since with the dialog still open, and a newer decision has its own timer.
const OptHeld = "@dev_notify_held"

// OptFailedAt is the pane option holding the Turn whose failure last notified: a later one's means the session works again.
const OptFailedAt = "@dev_notify_failed"

// Turn names a pane's turn by its @agent_prompts and @agent_session.
func Turn(prompts, session string) string { return prompts + " " + session }

// AnswerLimit is how long a held back prompt or failure, or a new card, waits for the boss above before its own session notifies.
const AnswerLimit = 3 * time.Minute

// UnansweredCmd is the hidden dev command a held back notification's timer runs.
const UnansweredCmd = "notify-unanswered"

// ErrInView is a fallback or card notification not sent as the user looks at its pane: it is due once they look away.
var ErrInView = errors.New("notify: the pane is in view")

// Held is a notification held back for the boss above, as its timer gives it back.
type Held struct {
	Pane, Since      string
	Failed           string // a failure's text, "" for a decision
	Prompts, Session string // @agent_prompts and @agent_session then
}

// event is the part of a Claude, Codex or agy hook's stdin that notifications use.
type event struct {
	Name      string          `json:"hook_event_name"`
	Type      string          `json:"notification_type"`
	Title     string          `json:"title"`
	Message   string          `json:"message"`
	Error     string          `json:"error"`
	Tool      string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// note is a notification's text; Title and Group, when empty, are the session's name and the pane.
type note struct {
	Subtitle string
	Message  string
	Sound    bool
	Title    string
	Group    string
}

const maxText = 100

const failedSubtitle = "Failed"

// decide maps a hook event to its note; ok=false for events that never notify, a finished turn (Stop) among them.
func decide(e event) (note, bool) {
	switch e.Name {
	case "Notification":
		return note{Subtitle: cmp.Or(clean(e.Title), "Needs input"), Message: cmp.Or(clean(e.Message), "Needs input"), Sound: true}, true
	case "PermissionRequest":
		var in struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(e.ToolInput, &in) // tool_input may be a string (a patch) without a description
		return note{Subtitle: "Needs approval", Message: cmp.Or(clean(in.Description), clean(e.Tool), "Needs approval"), Sound: true}, true
	case "StopFailure":
		return note{Subtitle: failedSubtitle, Message: cmp.Or(clean(e.Error), "Stopped on an error")}, true
	}
	return note{}, false
}

// clean collapses whitespace, drops a leading plist delimiter or dash (terminal-notifier reads arguments
// through NSUserDefaults, which parses the first as a property list and drops a value starting with
// "-") and truncates.
func clean(s string) string {
	s = strings.TrimLeft(strings.Join(strings.Fields(s), " "), `[({"<- `)
	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText-1]) + "…"
	}
	return s
}

type paneView struct {
	Notify       string `tmux:"@dev_notify"`
	Activate     string `tmux:"@dev_notify_activate"`
	FocusEvents  bool   `tmux:"focus-events"`
	Session      string `tmux:"session_name"`
	SessionID    string `tmux:"session_id"`
	StartedBy    string `tmux:"@dev_started_by"`
	Outside      string `tmux:"@dev_started_outside"`
	Since        string `tmux:"@agent_since"`
	WindowActive bool   `tmux:"window_active"`
	PaneActive   bool   `tmux:"pane_active"`
	Zoomed       bool   `tmux:"window_zoomed_flag"`
	Socket       string `tmux:"socket_path"`
	ServerPID    string `tmux:"pid"`
	Prompts      string `tmux:"@agent_prompts"`
	Conversation string `tmux:"@agent_session"`
}

// off reports @dev_notify off; another value than on or off is an error.
func (p paneView) off() (bool, error) {
	switch p.Notify {
	case "", "on":
		return false, nil
	case "off":
		return true, nil
	}
	return false, fmt.Errorf("notify: @dev_notify is %q, want on or off", p.Notify)
}

type parentPane struct {
	Session   string `tmux:"session_name"`
	SessionID string `tmux:"session_id"`
	Window    int    `tmux:"window_index"`
	ID        string `tmux:"pane_id"`
	Sidebar   string `tmux:"@sidebar_pane"`
	Herd      string `tmux:"@dev_herd"`
	InboxOff  string `tmux:"@dev_boss_inbox"`
	Command   string `tmux:"pane_current_command"`
	State     string `tmux:"@agent_state"`
	StateCmd  string `tmux:"@agent_cmd"`
	Dead      bool   `tmux:"pane_dead"`
}

type clientView struct {
	Session string `tmux:"client_session"`
	Flags   string `tmux:"client_flags"`
}

// visible: the pane's window is current in its session and not zoomed onto another pane, and a focused
// client shows that session. Without focus-events a client stays "focused" after the terminal loses
// focus, so focus is unknown and the pane counts as not visible.
func visible(p paneView, clients []clientView) bool {
	if !p.FocusEvents || !p.WindowActive || p.Zoomed && !p.PaneActive {
		return false
	}
	return slices.ContainsFunc(clients, func(c clientView) bool {
		return c.Session == p.Session && slices.Contains(strings.Split(c.Flags, ","), "focused")
	})
}

// parentRuns reports whether p's session has a running boss above it (@dev_started_by) with its inbox on
// and a live agent pane; false for a worker started outside tmux (@dev_started_outside), which notifies itself.
func parentRuns(c *tmux.Client, p paneView) (bool, error) {
	if p.StartedBy == "" || p.Outside != "" {
		return false, nil
	}
	target := p.StartedBy
	if !sidebar.IsSessionID(target) {
		target = tmux.SessionTarget(target)
	}
	rows, err := tmux.Query[parentPane](c, "list-panes", "-s", "-t", target)
	if err != nil {
		if strings.Contains(err.Error(), "can't find session") {
			return false, nil
		}
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	head := rows[0]
	if head.SessionID != "" && head.SessionID == p.SessionID || head.Herd == "" || head.InboxOff == "off" ||
		!sidebar.Names(p.StartedBy, head.SessionID, head.Session, true) {
		return false, nil
	}
	var panes []agent.Pane
	for _, r := range rows {
		if r.Dead {
			continue
		}
		panes = append(panes, agent.Pane{
			Session: r.Session, Window: r.Window, ID: r.ID,
			Command: r.Command, State: r.State, StateCmd: r.StateCmd,
		})
	}
	_, ok := agent.Detect(panes, head.Sidebar)
	return ok, nil
}

// hold reports p's event e left to the running boss above, with a timer set to check on it after AnswerLimit. An
// error means not held: a double notification is better than none.
func hold(c *tmux.Client, pane string, p paneView, e event, n note, bundleID string) (bool, error) {
	runs, err := parentRuns(c, p)
	if !runs || err != nil {
		return false, err
	}
	if e.Type == agent.IdlePrompt {
		return true, nil // a finished turn's reminder: nothing to answer
	}
	// Reported now, by the hook: the timer's errors show nowhere
	if _, err := Notifier(); err != nil {
		return false, nil
	}
	h := Held{Pane: pane, Since: p.Since, Prompts: p.Prompts, Session: p.Conversation}
	if e.Name == "StopFailure" {
		h.Failed = n.Message
	} else if _, err := c.Run("set-option", "-p", "-t", pane, OptHeld, p.Since); err != nil {
		return false, err
	}
	if err := Later(c, h, AnswerLimit, bundleID); err != nil {
		if e.Name != "StopFailure" {
			if _, uerr := c.Run("set-option", "-pu", "-t", pane, OptHeld); uerr != nil && !strings.Contains(uerr.Error(), "can't find pane") {
				err = errors.Join(err, uerr)
			}
		}
		return false, err
	}
	return true, nil
}

// Later sets a timer that checks on h after d (UnansweredCmd): one of the tmux server's, which outlives the boss
// above, its watch loop and this dev.
func Later(c *tmux.Client, h Held, d time.Duration, bundleID string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	return runLater(c, h.Pane, d, "PATH="+os.Getenv("PATH"), "__CFBundleIdentifier="+bundleID, exe, UnansweredCmd,
		"--prompts="+h.Prompts, "--session="+h.Session, "--failed="+h.Failed, h.Pane, h.Since)
}

// Run notifies for the Claude, Codex or agy hook event in input; bundleID is the click's fallback for @dev_notify_activate.
// An event in a session whose news goes to a running boss or manager is held back (hold).
func Run(c *tmux.Client, pane string, input []byte, bundleID string) error {
	// A field of the wrong type only matters to events that notify; Unmarshal still fills the rest.
	var e event
	err := json.Unmarshal(input, &e)
	n, ok := decide(e)
	if !ok {
		return nil
	}
	if err != nil {
		return fmt.Errorf("notify: hook input: %w", err)
	}
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	var holdErr error
	args, since, ok, err := buildArgs(c, pane, n, tmuxBin, bundleID, func(p paneView) (held bool) {
		held, holdErr = hold(c, pane, p, e, n, bundleID)
		return held
	})
	if err != nil || !ok {
		return errors.Join(holdErr, err)
	}
	if e.Name == "StopFailure" {
		return errors.Join(holdErr, sendFailed(c, pane, args))
	}
	if err := send(args); err != nil {
		return errors.Join(holdErr, err)
	}
	return errors.Join(holdErr, markNotified(c, pane, since))
}

// OnPage notifies that what pane asks, its "question" or its "approval", waits on the manager page: at once, as no boss
// relays it.
func OnPage(c *tmux.Client, pane, what, bundleID string) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	n := note{Subtitle: "Needs input", Message: "Its " + what + " is on the manager page", Sound: true}
	args, since, ok, err := buildArgs(c, pane, n, tmuxBin, bundleID, func(paneView) bool { return false })
	if err != nil || !ok {
		return err
	}
	if err := send(args); err != nil {
		return err
	}
	return markNotified(c, pane, since)
}

// Unanswered sends the fallback notification for the decision that came to pane at since, at most once
// (OptNotifiedSince); none when @dev_notify is off or the pane moved on from stretch seen (@agent_since), ErrInView
// with it in view.
func Unanswered(c *tmux.Client, pane, since, seen, message, bundleID string) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	n := note{Subtitle: "Needs input", Message: cmp.Or(clean(message), "Needs input"), Sound: true}
	args, _, ok, err := buildArgs(c, pane, n, tmuxBin, bundleID, nil)
	if err != nil || !ok {
		return err
	}
	// Claimed in one tmux command: the timer and the watch loops may come at once
	out, err := c.Run("if-shell", "-F", "-t", pane,
		"#{&&:#{==:#{@agent_since},"+seen+"},#{!=:#{"+OptNotifiedSince+"},"+since+"}}",
		"set-option -p -t "+pane+" "+OptNotifiedSince+" "+since+" ; display-message -p claimed")
	if err != nil || strings.TrimSpace(out) != "claimed" {
		return err
	}
	if err := send(args); err != nil {
		// Given back: the timer or the next watch round tries again
		_, uerr := c.Run("set-option", "-pu", "-t", pane, OptNotifiedSince)
		return errors.Join(err, uerr)
	}
	return nil
}

// Failed sends the fallback notification for a failure on pane that was held back; ErrInView with it in view.
func Failed(c *tmux.Client, pane, message, bundleID string) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	args, _, ok, err := buildArgs(c, pane, note{Subtitle: failedSubtitle, Message: cmp.Or(clean(message), "Stopped on an error")}, tmuxBin, bundleID, nil)
	if err != nil || !ok {
		return err
	}
	return sendFailed(c, pane, args)
}

// sendFailed sends pane's failure, its turn marked first: the notification must not show with an earlier one's mark.
func sendFailed(c *tmux.Client, pane string, args []string) error {
	_, err := c.Run("set-option", "-pF", "-t", pane, OptFailedAt, Turn("#{@agent_prompts}", "#{@agent_session}"))
	return errors.Join(err, send(args))
}

func markNotified(c *tmux.Client, pane, since string) error {
	if since == "" {
		return nil
	}
	if _, err := c.Run("set-option", "-p", "-t", pane, OptNotifiedSince, since); err != nil && !strings.Contains(err.Error(), "can't find pane") {
		return err
	}
	return nil
}

// buildArgs returns the terminal-notifier arguments for n on pane (and its @agent_since), or ok=false when
// @dev_notify is off, held takes it, or the pane is in view (ErrInView for a fallback: held nil). A click runs tmuxBin to switch to the pane and
// raises the app @dev_notify_activate names, else bundleID, if any.
func buildArgs(c *tmux.Client, pane string, n note, tmuxBin, bundleID string, held func(paneView) bool) (args []string, since string, ok bool, err error) {
	out, err := c.Run("display", "-p", "-t", pane, tmux.Format[paneView](), ";", "list-clients", "-F", tmux.Format[clientView]())
	if err != nil {
		return nil, "", false, err
	}
	paneOut, clientsOut, _ := strings.Cut(out, tmux.Sep+"\n")
	panes, err := tmux.Parse[paneView](paneOut + tmux.Sep + "\n")
	if err != nil {
		return nil, "", false, err
	}
	clients, err := tmux.Parse[clientView](clientsOut)
	if err != nil {
		return nil, "", false, err
	}
	p := panes[0]
	if off, err := p.off(); off || err != nil {
		return nil, "", false, err
	}
	// Held before the view check: the user may look away from an open prompt
	if held != nil && held(p) {
		return nil, "", false, nil
	}
	if visible(p, clients) {
		if held == nil {
			return nil, "", false, ErrInView
		}
		return nil, "", false, nil
	}
	args = []string{"-title", clean(cmp.Or(n.Title, p.Session)), "-subtitle", n.Subtitle, "-message", n.Message, "-group", "dev-" + p.ServerPID + "-" + cmp.Or(n.Group, pane),
		"-execute", tmux.ShellJoin(tmuxBin, "-S", p.Socket, "switch-client", "-t", pane)}
	if app := cmp.Or(p.Activate, bundleID); app != "" {
		args = append(args, "-activate", app)
	}
	if n.Sound {
		args = append(args, "-sound", "default")
	}
	return args, p.Since, true, nil
}

// send starts terminal-notifier; tests may replace it.
var send = startNotifier

// startNotifier starts terminal-notifier without waiting for it: stdio is /dev/null (nothing holds the hook's
// pipes) and its own process group keeps it out of signals sent to the hook's group.
func startNotifier(args []string) error {
	bin, err := Notifier()
	if err != nil {
		return fmt.Errorf("notify: terminal-notifier not in PATH (brew install terminal-notifier, or tmux set -g @dev_notify off): %w", err)
	}
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	return cmd.Process.Release()
}
