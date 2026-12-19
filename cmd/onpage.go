package cmd

import (
	"encoding/json"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

// hookOnPage is an agent hook's input for the boss's note, with inbox.OnPageField set by dev alone: for a permission
// prompt of Claude's (claude) with buttons on /manager (cardOnPage), and never as the input came. An input without the
// field, where dev sets none, or of another event is returned as it is.
func hookOnPage(c *tmux.Client, pane string, hook agent.Hook, input []byte, claude bool) ([]byte, error) {
	if hook.Event != "Notification" && hook.Event != "PermissionRequest" {
		return input, nil // no decision's note reads the field
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(input, &fields) != nil {
		return input, nil // makes no note
	}
	var on bool
	var err error
	if claude && hook.Event == "Notification" && hook.NotificationType == agent.PermissionPrompt {
		on, err = cardOnPage(c, pane)
	}
	had := false
	for k := range fields {
		if strings.EqualFold(k, inbox.OnPageField) { // as inbox.FromHook reads it: in any case
			delete(fields, k)
			had = true
		}
	}
	if !on && !had {
		return input, err
	}
	if on {
		fields[inbox.OnPageField] = json.RawMessage(`"1"`)
	}
	out, jerr := json.Marshal(fields)
	if jerr != nil {
		return input, jerr
	}
	return out, err
}

// cardOnPage reports that a device has the right to answer the permission prompt on pane on /manager and the prompt's
// card there has buttons (dialogs.read), whose key the pane would take (dialogs.press refuses a tmux mode and
// synchronize-panes). Not whether dev serve runs or the device reaches it: unanswered, the prompt is asked after
// inbox.PageWait.
func cardOnPage(c *tmux.Client, pane string) (bool, error) {
	device, err := answersDevice()
	if !device || err != nil {
		return false, err
	}
	dir, err := agent.QuestionDetailDir()
	if err != nil {
		return false, err
	}
	v, ok, err := newDialogs(c, "").read(pane, dir)
	return ok && err == nil && !v.dlg.ReadOnly && v.pane.InMode == 0 && !v.pane.Synced, err
}
