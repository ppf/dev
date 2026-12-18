package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// askOnPage asks the AskUserQuestion call in a PreToolUse hook's input on the manager page and prints the answer for
// Claude. It prints nothing when the page can't take it, so the dialog opens in the terminal, and never fails the hook.
func askOnPage(cmd *cobra.Command) {
	warn := func(err error) {
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev question: "+err.Error())
		}
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" || os.Getenv("GROK_HOOK_EVENT") != "" {
		return
	}
	input, err := io.ReadAll(cmd.InOrStdin())
	if err != nil {
		warn(err)
		return
	}
	id, toolInput, ok := pageask.HookCall(input)
	if !ok {
		return
	}
	if relaysPermission(toolInput) {
		return
	}
	dir, err := authDir()
	if err != nil {
		warn(err)
		return
	}
	c := tmux.New()
	if call, err := inbox.CallPane(c, pane); err != nil || call {
		warn(err)
		return
	}
	if open, err := promptBelow(c, pane); err != nil || open {
		warn(err)
		return
	}
	socket, err := c.Run("display-message", "-p", "-t", pane, "#{socket_path}")
	if err != nil {
		warn(err)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, pageask.Limit)
	defer cancel()
	held := false
	_, let, err := pageask.Hold(ctx, pageask.Waiting{
		Dir: dir, Socket: strings.TrimSpace(socket), Pane: pane, ID: id, Input: toolInput,
		OnHeld: func() {
			held = true
			warn(waitOnPage(c, pane, id, input))
		},
		Take: func(out []byte) error {
			_, err := cmd.OutOrStdout().Write(append(out, '\n'))
			return err
		},
	})
	if !held {
		if err != nil && !pageask.NoServe(err) {
			warn(fmt.Errorf("the question opens in the terminal: %w", err))
		}
		return
	}
	// No boss relays a question the user took to the terminal; any other goes the way it did before the page had it
	if let == pageask.LetTerminal {
		warn(agent.SetUserAnswers(c, pane, id, agent.InTerminal))
	}
	warn(err)
}

// waitOnPage records pane as waiting on the user's answer to the call id, in the PreToolUse hook's input, on the page, as
// its dialog would in the terminal, and notifies the Mac: no boss hears of it.
func waitOnPage(c *tmux.Client, pane, id string, input []byte) error {
	q, ok := agent.HookQuestion(input)
	if !ok {
		return nil
	}
	// Each on its own: the question waits on the page whatever fails here
	err := errors.Join(agent.RecordQuestion(c, pane, q), agent.SetUserAnswers(c, pane, id, strconv.Itoa(os.Getpid())))
	h := agent.ParseHook(input)
	h.Event, h.NotificationType = "Notification", agent.PermissionPrompt
	h.Socket, h.PID = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"), os.Getenv("CLAUDE_PID")
	return errors.Join(err, agent.Record(c, pane, agent.Waiting, agent.HookSession(input), h), notify.OnPage(c, pane, os.Getenv("__CFBundleIdentifier")))
}

// relaysPermission reports whether a question of the call relays a permission prompt (inbox.PermissionRelay): its answer
// approves a command, which the right to answer questions doesn't cover, so it stays in the terminal.
func relaysPermission(toolInput json.RawMessage) bool {
	var in struct {
		Questions []agent.Ask `json:"questions"`
	}
	if json.Unmarshal(toolInput, &in) != nil {
		return false // refused as a form dev doesn't know (pageask.Parse)
	}
	prefix := strings.ToLower(strings.TrimSpace(inbox.PermissionRelay))
	noLetter := func(r rune) bool { return !unicode.IsLetter(r) }
	return slices.ContainsFunc(in.Questions, func(a agent.Ask) bool {
		return strings.HasPrefix(strings.ToLower(strings.TrimLeftFunc(a.Question, noLetter)), prefix) ||
			slices.Index(strings.FieldsFunc(strings.ToLower(a.Header), noLetter), strings.TrimSuffix(prefix, ":")) == 0
	})
}

// promptBelow reports whether a session that pane's started, itself or through others, shows a permission prompt now; for
// the manager, any other session. A question asked meanwhile may relay it, whatever its words, so it stays in the terminal.
func promptBelow(c *tmux.Client, pane string) (bool, error) {
	type row struct {
		ID         string `tmux:"session_id"`
		Name       string `tmux:"session_name"`
		Pane       string `tmux:"pane_id"`
		StartedBy  string `tmux:"@dev_started_by"`
		Herd       string `tmux:"@dev_herd"`
		Command    string `tmux:"pane_current_command"`
		State      string `tmux:"@agent_state"`
		StateCmd   string `tmux:"@agent_cmd"`
		WaitingFor string `tmux:"@agent_waiting_for"`
		Since      string `tmux:"@agent_since"`
		Question   string `tmux:"@agent_question"`
	}
	rows, err := tmux.Query[row](c, "list-panes", "-a")
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(rows, func(r row) bool { return r.Pane == pane })
	if i < 0 {
		return false, fmt.Errorf("pane %s isn't listed", pane)
	}
	below := map[string]bool{rows[i].ID: true}
	for grew := true; grew; {
		grew = false
		for _, r := range rows {
			if below[r.ID] {
				continue
			}
			if rows[i].Name == inbox.Manager || slices.ContainsFunc(rows, func(by row) bool {
				return below[by.ID] && sidebar.Names(r.StartedBy, by.ID, by.Name, by.Herd != "")
			}) {
				below[r.ID], grew = true, true
			}
		}
	}
	for _, r := range rows {
		if r.Pane == pane || !below[r.ID] {
			continue
		}
		open, err := inbox.PermissionOpen(c, r.Pane, r.Question, control.Status{Command: r.Command, State: r.State, StateCmd: r.StateCmd, WaitingFor: r.WaitingFor, Since: r.Since})
		if err != nil || open {
			return open, err
		}
	}
	return false, nil
}
