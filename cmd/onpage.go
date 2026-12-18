package cmd

import (
	"encoding/json"
	"slices"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// claudeNotification is a Claude Notification hook's input for the boss's note, with inbox.OnPageField set by dev alone:
// for a permission prompt the user can answer on /manager (cardOnPage), and never as the input came. Any other
// hook's input is returned as it is.
func claudeNotification(c *tmux.Client, pane string, hook agent.Hook, input []byte) ([]byte, error) {
	if hook.Event != "Notification" {
		return input, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(input, &fields) != nil {
		return input, nil // makes no note
	}
	var on bool
	var err error
	if hook.NotificationType == agent.PermissionPrompt {
		on, err = cardOnPage(c, pane)
	}
	if _, had := fields[inbox.OnPageField]; !on && !had {
		return input, err
	}
	delete(fields, inbox.OnPageField)
	if on {
		fields[inbox.OnPageField] = json.RawMessage(`"1"`)
	}
	out, jerr := json.Marshal(fields)
	if jerr != nil {
		return input, jerr
	}
	return out, err
}

// cardOnPage reports that the user can answer the permission prompt on pane on /manager: a paired device has the
// right, a dev serve runs to show the page, and the prompt's card there has buttons now (dialogs.read). Anything less is
// false, so someone asks the user: a prompt nobody hears of is worse than one asked twice.
func cardOnPage(c *tmux.Client, pane string) (bool, error) {
	device, err := answersDevice()
	if !device || err != nil {
		return false, err
	}
	dir, err := authDir()
	if err != nil {
		return false, err
	}
	if alive, err := serve.AnyAlive(dir); !alive || err != nil {
		return false, err
	}
	detailDir, err := agent.QuestionDetailDir()
	if err != nil {
		return false, err
	}
	v, ok, err := newDialogs(c, "").read(pane, detailDir)
	return ok && err == nil && !v.dlg.ReadOnly, err
}

// pointRelays names, on each card in dlgs that relays a permission prompt (a question of the manager's or a boss's, kept
// in the terminal), the sessions under it whose own cards have the buttons: the answer is given there. It names none
// while a prompt under it has no buttons: the relay may be that one's.
func pointRelays(dlgs []serve.LiveDialog, rows []dialogPane) {
	for i, d := range dlgs {
		if d.Tool != agent.AskUserQuestion || !d.ReadOnly || len(d.Questions) > 0 {
			continue
		}
		if in, err := json.Marshal(map[string][]agent.Ask{"questions": {{Question: d.Title}}}); err != nil || !relaysPermission(in) {
			continue
		}
		var on []string
		for _, w := range dlgs {
			if len(w.Questions) > 0 || !startedUnder(rows, w.Session, d.Session) {
				continue
			}
			if w.ReadOnly {
				on = nil
				break
			}
			on = append(on, w.Session)
		}
		slices.Sort(on)
		dlgs[i].AnswerOn = slices.Compact(on)
	}
}

// startedUnder reports that session was started by of, itself or through others; under the manager is every other one.
func startedUnder(rows []dialogPane, session, of string) bool {
	if session == of {
		return false
	}
	if of == inbox.Manager {
		return true
	}
	seen := map[string]bool{}
	for !seen[session] {
		seen[session] = true
		i := slices.IndexFunc(rows, func(r dialogPane) bool { return r.Session == session })
		if i < 0 {
			return false
		}
		if session = startedBy(rows, rows[i].StartedBy); session == of {
			return true
		}
	}
	return false
}
