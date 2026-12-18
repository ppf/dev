package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/pageask"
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
	answered, let, err := pageask.Hold(ctx, pageask.Waiting{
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
	if held && !answered {
		// No boss relays a question the user took to the terminal; any other goes the way it did before the page had it
		if let == pageask.LetTerminal {
			warn(agent.SetUserAnswers(c, pane, id, agent.InTerminal))
		}
	}
	if held {
		warn(err) // without a dev serve the dial's error is no news
	}
}

// waitOnPage records pane as waiting on the user's answer to the call id, in the PreToolUse hook's input, on the page, as
// its dialog would in the terminal, and notifies the Mac: no boss hears of it.
func waitOnPage(c *tmux.Client, pane, id string, input []byte) error {
	q, ok := agent.HookQuestion(input)
	if !ok {
		return nil
	}
	if err := agent.RecordQuestion(c, pane, q); err != nil {
		return err
	}
	if err := agent.SetUserAnswers(c, pane, id, strconv.Itoa(os.Getpid())); err != nil {
		return err
	}
	h := agent.ParseHook(input)
	h.Event, h.NotificationType = "Notification", agent.PermissionPrompt
	h.Socket, h.PID = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"), os.Getenv("CLAUDE_PID")
	if err := agent.Record(c, pane, agent.Waiting, agent.HookSession(input), h); err != nil {
		return err
	}
	return notify.OnPage(c, pane, os.Getenv("__CFBundleIdentifier"))
}
