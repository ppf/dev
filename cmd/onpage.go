package cmd

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// The Manager's reminder of a prompt the page could answer reads its card again.
func init() { inbox.OnPageNow = cardOnPage }

// hookOnPage is an agent hook's input for the boss's note, with inbox.OnPageField set by dev alone: for a permission
// prompt of Claude's (claude) the user can answer on /manager (cardOnPage), and never as the input came. An input without
// the field, where dev sets none, is returned as it is.
func hookOnPage(c *tmux.Client, pane string, hook agent.Hook, input []byte, claude bool) ([]byte, error) {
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

// cardOnPage reports that the user can answer the permission prompt on pane on /manager: a paired device has the
// right, the prompt's card there has buttons now (dialogs.read), its pane would take the key (no tmux mode, no
// synchronize-panes, which dialogs.press refuses; an OpenCode request needs no key) and a dev serve takes the answer
// (pageServes). Anything less is false: a prompt nobody hears of is worse than one asked twice.
func cardOnPage(c *tmux.Client, pane string) (bool, error) {
	device, err := answersDevice()
	if !device || err != nil {
		return false, err
	}
	detailDir, err := agent.QuestionDetailDir()
	if err != nil {
		return false, err
	}
	v, ok, err := newDialogs(c, "").read(pane, detailDir)
	if !ok || err != nil || v.dlg.ReadOnly || v.ask == nil && (v.pane.InMode > 0 || v.pane.Synced) {
		return false, err
	}
	return pageServes(v.pane.Socket)
}

// pageServeWait is how long a hook, or a watch round's second look (inbox.OnPageNow), waits for a dev serve to answer.
const pageServeWait = time.Second

// pageServes reports a dev serve that answers now, reads the tmux server on socket and takes the page's answers: one on
// a LAN address refuses them.
func pageServes(socket string) (bool, error) {
	dir, err := authDir()
	if err != nil {
		return false, err
	}
	running, err := serve.Served(dir, ownIP, pageServeWait)
	if errors.Is(err, serve.ErrNotRunning) {
		return false, nil
	}
	return slices.ContainsFunc(running, func(r serve.Running) bool { return takesAnswers(r, socket) }), err
}

// takesAnswers reports that dev serve r reads the tmux server on socket, whatever links lead to it, and isn't bound to a
// LAN address.
func takesAnswers(r serve.Running, socket string) bool {
	real := func(path string) string {
		if r, err := filepath.EvalSymlinks(path); err == nil {
			return r
		}
		return path
	}
	_, kind, err := serve.Check(r.Addr.String())
	return err == nil && kind != serve.LAN && r.Socket != "" && real(r.Socket) == real(socket)
}

// pointRelays names, on each card in dlgs that relays a permission prompt (a question of the manager's or a boss's, kept
// in the terminal), the sessions whose own cards have the buttons (answeredOn): the answer is given there. What makes a
// relay is the call its pane recorded, as for relaysPermission: the screen's title is only its last paragraph.
func pointRelays(dlgs []serve.LiveDialog, rows []dialogPane) {
	for i, d := range dlgs {
		if d.Tool != agent.AskUserQuestion || !d.ReadOnly || len(d.Questions) > 0 || d.OpenedAt == 0 {
			continue
		}
		for _, r := range rows {
			q, ok := agent.ParseQuestion(r.Question)
			if !ok || r.Session != d.Session || q.Nonce != d.Nonce {
				continue
			}
			if in, err := json.Marshal(map[string][]agent.Ask{"questions": q.Questions}); err == nil && relaysPermission(in) {
				dlgs[i].AnswerOn = answeredOn(d, q.Questions, dlgs, rows)
			}
		}
	}
}

// answeredOn is the sessions under relay's whose prompts, open when the relay was asked, have buttons on their own
// cards; none while one of those prompts has no buttons or no known start: the relay may be that one's. Which of them
// it repeats dev can't tell. Under the manager is every session, so there only those of the projects its questions
// name count ("Permission: <project>, …", as its rules have it).
func answeredOn(relay serve.LiveDialog, asks []agent.Ask, dlgs []serve.LiveDialog, rows []dialogPane) []string {
	var projects []string
	for _, a := range asks {
		_, rest, _ := strings.Cut(a.Question, strings.TrimSpace(inbox.PermissionRelay))
		if project, _, named := strings.Cut(rest, ","); named && strings.TrimSpace(project) != "" {
			projects = append(projects, strings.TrimSpace(project))
		}
	}
	var on []string
	for _, w := range dlgs {
		switch {
		case len(w.Questions) > 0 || !startedUnder(rows, w.Session, relay.Session) || w.OpenedAt > relay.OpenedAt:
		case relay.Session == inbox.Manager && !slices.Contains(projects, w.Project):
		case w.ReadOnly || w.OpenedAt == 0:
			return nil
		default:
			on = append(on, w.Session)
		}
	}
	slices.Sort(on)
	return slices.Compact(on)
}

// startedUnder reports that of started session, directly or through others; under the manager is every other session.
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
