package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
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

// cardOnPage reports that the user can answer the permission prompt on pane on /manager: a device with the right
// reaches a dev serve (serve.Answering: seen there within serve.AnswerSeenFor), the prompt's card there has buttons now
// (dialogs.read), its pane would take the key (no tmux mode, no synchronize-panes, which dialogs.press refuses; an
// OpenCode request needs no key) and that dev serve takes the answer (pageServes). Anything less is false: a prompt
// nobody hears of is worse than one asked twice.
func cardOnPage(c *tmux.Client, pane string) (bool, error) {
	dir, err := authDir()
	if err != nil {
		return false, err
	}
	seen, err := serve.Answering(dir, time.Now())
	if len(seen) == 0 || err != nil {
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
	return pageServes(dir, v.pane.Socket, seen)
}

// pageServeWait is how long a hook, or a watch round's second look (inbox.OnPageNow), waits for a dev serve to answer.
const pageServeWait = time.Second

// pageServes reports a dev serve recorded in dir that answers now on one of the addresses seen (where an answering
// device showed itself), reads the tmux server on socket and takes the page's answers: one on a LAN address refuses
// them, and so does any that can't open the log of answers, an error here.
func pageServes(dir, socket string, seen []string) (bool, error) {
	running, err := serve.Served(dir, ownIP, pageServeWait)
	if errors.Is(err, serve.ErrNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(running, func(r serve.Running) bool {
		return slices.Contains(seen, r.Addr.String()) && takesAnswers(r, socket)
	}) {
		return false, nil
	}
	log, err := openAnswers(filepath.Join(dir, answersLog))
	if err == nil {
		err = log.Close()
	}
	if err != nil {
		return false, fmt.Errorf("the log of answers: %w", err)
	}
	return true, nil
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
