// Package notify sends a macOS notification (terminal-notifier) when an agent needs input or a decision,
// or fails, unless its pane is in view or a running boss above it handles its news.
package notify

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// OptNotifiedSince is the pane option holding the @agent_since of the decision that already notified,
// so the boss watch loop's unanswered fallback notifies at most once across rounds and dev restarts.
const OptNotifiedSince = "@dev_notify_since"

// event is the part of a Claude, Codex, Grok or agy hook's stdin that notifications use.
type event struct {
	Name      string          `json:"hook_event_name"`
	Title     string          `json:"title"`
	Message   string          `json:"message"`
	Error     string          `json:"error"`
	Tool      string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// note is a notification's text, without its title (the session name).
type note struct {
	Subtitle string
	Message  string
	Sound    bool
}

const maxText = 100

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
		return note{Subtitle: "Failed", Message: cmp.Or(clean(e.Error), "Stopped on an error")}, true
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
	NotifySince  string `tmux:"@dev_notify_since"`
	WindowActive bool   `tmux:"window_active"`
	PaneActive   bool   `tmux:"pane_active"`
	Zoomed       bool   `tmux:"window_zoomed_flag"`
	Socket       string `tmux:"socket_path"`
	ServerPID    string `tmux:"pid"`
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
// and a live agent pane. Workers started outside tmux (@dev_started_outside) are left to that coordinator.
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

// Run notifies for the Claude, Codex, Grok or agy hook event in input; bundleID is the click's fallback for @dev_notify_activate.
// Events in a session whose news goes to a running boss or manager are skipped; the boss's watch loop
// sends the fallback notification (Unanswered) if a decision stays open past the unanswered limit.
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
	args, since, ok, err := buildArgs(c, pane, n, tmuxBin, bundleID, true, "")
	if err != nil || !ok {
		return err
	}
	if err := send(args); err != nil {
		return err
	}
	if e.Name == "StopFailure" {
		return nil
	}
	return markNotified(c, pane, since)
}

// Unanswered sends the fallback notification for a decision on pane that stayed open past the unanswered
// limit despite a running parent boss, at most once per stretch (since, @agent_since). It skips when
// @dev_notify is off, the pane is in view, the pane moved on, or OptNotifiedSince already holds since.
func Unanswered(c *tmux.Client, pane, since, message, bundleID string) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	n := note{Subtitle: "Needs input", Message: cmp.Or(clean(message), "Needs input"), Sound: true}
	args, _, ok, err := buildArgs(c, pane, n, tmuxBin, bundleID, false, since)
	if err != nil || !ok {
		return err
	}
	if err := send(args); err != nil {
		return err
	}
	return markNotified(c, pane, since)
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
// @dev_notify is off, the pane is in view, onlySince no longer matches or was already notified, or
// checkParent finds a running parent boss. A click runs tmuxBin to switch to the pane and raises the app
// @dev_notify_activate names, else bundleID, if any.
func buildArgs(c *tmux.Client, pane string, n note, tmuxBin, bundleID string, checkParent bool, onlySince string) (args []string, since string, ok bool, err error) {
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
	switch p.Notify {
	case "", "on":
	case "off":
		return nil, "", false, nil
	default:
		return nil, "", false, fmt.Errorf("notify: @dev_notify is %q, want on or off", p.Notify)
	}
	if visible(p, clients) {
		return nil, "", false, nil
	}
	if onlySince != "" && (p.Since != onlySince || p.NotifySince == onlySince) {
		return nil, "", false, nil
	}
	if checkParent {
		runs, err := parentRuns(c, p)
		if err != nil || runs {
			return nil, "", false, err
		}
	}
	args = []string{"-title", clean(p.Session), "-subtitle", n.Subtitle, "-message", n.Message, "-group", "dev-" + p.ServerPID + "-" + pane,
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
	bin, err := exec.LookPath("terminal-notifier")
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
