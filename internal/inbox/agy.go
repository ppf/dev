package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/tmux"
)

const agyBlindNote = " (command/file text not visible; read the pane)"

func agyPermissionMessage(q agent.Question) string {
	msg := strings.Join(strings.Fields(q.Ask()), " ")
	if q.Command != "" || q.File != "" || q.URL != "" {
		return msg
	}
	suffixRunes := len([]rune(agyBlindNote))
	if r := []rune(msg); len(r) > maxText-suffixRunes {
		msg = string(r[:maxText-suffixRunes-1]) + "…"
	}
	return msg + agyBlindNote
}

// AgyCardOnPage reports whether pane's Antigravity permission prompt has answer buttons on /manager.
// Wired by cmd (cardOnPage) so Watch can mark on-page notes without importing cmd or herd.
var AgyCardOnPage func(c *tmux.Client, pane string) (bool, error)

// AgyPermission records agy pane st, working, as waiting on the permission prompt its screen (capture) shows
// (agent.AgyPermission), and gives its boss the needs-a-decision note and the user the notification that Claude's
// Notification hook would. recorded=false when the screen shows none or the pane moved on meanwhile.
func AgyPermission(c *tmux.Client, clk control.Clock, pane string, st control.Status, capture string) (recorded bool, err error) {
	var onPage func() (bool, error)
	if AgyCardOnPage != nil {
		onPage = func() (bool, error) { return AgyCardOnPage(c, pane) }
	}
	return AgyPermissionOnPage(c, clk, pane, st, capture, onPage)
}

// AgyPermissionOnPage is AgyPermission, calling onPage (after recording the question on pane, unless pane is a
// private call) to decide whether the boss's note carries OnPageField.
func AgyPermissionOnPage(c *tmux.Client, clk control.Clock, pane string, st control.Status, capture string, onPage func() (bool, error)) (recorded bool, err error) {
	tool, what, title, ok := screen.AgyPermission(capture)
	if !ok {
		return false, nil
	}
	call, err := CallPane(c, pane)
	if err != nil {
		return false, err
	}
	if call {
		tool, what, title = "private call", "", "approval required"
	}
	q, recorded, err := agent.AgyPermission(c, pane, st.Since, st.Prompts, st.Active, tool, what, title)
	if !recorded || err != nil {
		return false, err
	}
	fields := map[string]string{
		"hook_event_name":   "Notification",
		"notification_type": agent.PermissionPrompt,
		"title":             "Needs approval",
		"message":           agyPermissionMessage(q),
	}
	var pageErr error
	if !call && onPage != nil {
		var on bool
		if on, pageErr = onPage(); on {
			fields[OnPageField] = "1"
		}
	}
	input, err := json.Marshal(fields)
	if err != nil {
		return true, errors.Join(pageErr, err)
	}
	return true, errors.Join(pageErr, WorkerHook(c, clk, pane, input), notify.Run(c, pane, input, os.Getenv("__CFBundleIdentifier")))
}
