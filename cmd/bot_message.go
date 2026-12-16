package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newBotMessageCmd(reply bool) *cobra.Command {
	var in inbox.BotMessageInput
	n, use, short := 1, "message <project>", "Send a message or work proposal to an OpenBot project's boss"
	if reply {
		n, use, short = 2, "reply <project> <message-id>", "Reply to an OpenBot project's boss in a message thread"
	}
	cmd := &cobra.Command{
		Use: use, Short: short,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(n)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerBot(todoTmux(), cmd.CommandPath()); err != nil {
				return botFailure(cmd, 3, err)
			}
			if !agent.InOpenBot() {
				return botFailure(cmd, 3, errors.New("OpenBot messages require OPENBOT_AGENT_PROCESS"))
			}
			request := in
			text, quote := cmd.Flags().Changed("text"), cmd.Flags().Changed("quote")
			if text == quote || quote && request.FYI {
				return botFailure(cmd, 2, errors.New("use --text, or --quote for a new non-FYI proposal"))
			}
			if reply {
				if args[1] == "" {
					return botFailure(cmd, 2, errors.New("a message ID is required"))
				}
				request.ReplyTo = args[1]
			}
			var err error
			if quote {
				request.Quote, err = botMessageText(cmd, in.Quote)
				if err == nil && request.Quote == "" {
					err = errors.New("empty quote")
				}
			} else {
				request.Text, err = botMessageText(cmd, in.Text)
			}
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			return runBotMessage(cmd, args[0], "", true, request)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return botFailure(cmd, 2, err) })
	cmd.Flags().StringVar(&in.Text, "text", "", "message text (- reads stdin)")
	cmd.Flags().StringVar(&in.RequestID, "request-id", "", "stable ID for retries with identical input")
	if reply {
		cmd.Flags().BoolVar(&in.More, "more", false, "keep the thread open")
	} else {
		cmd.Flags().StringVar(&in.Quote, "quote", "", "the user's exact words proposing work (- reads stdin)")
		cmd.Flags().BoolVar(&in.FYI, "fyi", false, "for information: it takes no reply")
	}
	return cmd
}

// botMessageText preserves stdin bytes for comparison and for the user's quote.
func botMessageText(cmd *cobra.Command, arg string) (string, error) {
	if arg != "-" {
		return arg, nil
	}
	data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxDetailsBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxDetailsBytes {
		return "", errors.New("message stdin is too long")
	}
	return string(data), nil
}

func agentBotForm(cmd *cobra.Command, args []string) bool {
	return cmd.Flags().Changed("json") || cmd.Flags().Changed("request-id") ||
		cmd.Name() == "message" && len(args) != 0 && args[0] == inbox.OpenBotPeer
}

func agentMessageArgs(cmd *cobra.Command, args []string) error {
	err := cobra.ExactArgs(2)(cmd, args)
	if agentBotForm(cmd, args) {
		if err != nil {
			return botFailure(cmd, 2, err)
		}
		if cmd.Flags().Changed("done") {
			return botFailure(cmd, 2, errors.New("--done is unavailable for OpenBot replies"))
		}
	}
	return err
}

func agentMessageFlagError(cmd *cobra.Command, err error) error {
	if agentBotForm(cmd, cmd.Flags().Args()) {
		return botFailure(cmd, 2, err)
	}
	return err
}

func agentBotMessage(cmd *cobra.Command, target, text string, in inbox.BotMessageInput) error {
	if err := refuseCodexManager(tmux.New(), "dev agent "+cmd.Name()); err != nil {
		return botFailure(cmd, 3, err)
	}
	if json, _ := cmd.Flags().GetBool("json"); !json || !cmd.Flags().Changed("request-id") {
		return botFailure(cmd, 2, inbox.ErrBotMessageFlags)
	}
	for _, name := range []string{"kind", "go", "command", "screenshot", "approval"} {
		if cmd.Flags().Changed(name) {
			return botFailure(cmd, 2, errors.New("--"+name+" is unavailable for OpenBot messages"))
		}
	}
	if in.ReplyTo == "" && target != inbox.OpenBotPeer {
		return botFailure(cmd, 3, errors.New("the OpenBot message recipient must be bot:openbot-manager"))
	}
	var err error
	in.Text, err = botMessageText(cmd, text)
	if err != nil {
		return botFailure(cmd, 2, err)
	}
	return runBotMessage(cmd, "", os.Getenv("TMUX_PANE"), false, in)
}

func runBotMessage(cmd *cobra.Command, project, pane string, fromBot bool, in inbox.BotMessageInput) error {
	if err := in.Validate(); err != nil {
		return botFailure(cmd, 2, err)
	}
	c := tmux.New()
	var socket string
	var err error
	if fromBot {
		socket, err = tmuxEnvSocket()
		if err != nil {
			return botFailure(cmd, 1, err)
		}
	} else {
		var boss string
		boss, socket, err = inbox.Peer(c, pane)
		if err != nil {
			return botFailure(cmd, 3, err)
		}
		var ok bool
		project, ok = strings.CutPrefix(boss, "boss-")
		if !ok {
			return botFailure(cmd, 3, errors.New("only the project's boss can message OpenBot"))
		}
	}
	p, err := todo.BotProject(project)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	if !p.BotEnabled() {
		return botFailure(cmd, 3, todo.ErrBotDisabled)
	}
	list, err := botList(c, project, socket, true)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	messages, err := inbox.OpenMessages(socket)
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	var live inbox.Boss
	r, committed, err := messages.SendBot(list, fromBot, in, time.Now(), func() (inbox.Boss, error) {
		b, err := inbox.Recipient(c, list.Boss())
		live = b
		return b, err
	})
	if r.Delivery == "queued" && live.Name != "" {
		// The inbox watcher retries delivery to the pane. The receipt is for enqueue.
		if deliveryErr := inbox.Deliver(c, control.RealClock, live); deliveryErr != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "OpenBot inbox delivery:", deliveryErr)
		}
	}
	if err == nil {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(r)
	}
	if r.ID == "" && (errors.As(err, new(inbox.BotMessageRefused)) || errors.Is(err, inbox.ErrNoRecipient) ||
		errors.Is(err, inbox.ErrInboxOff) || errors.Is(err, inbox.ErrNotBoss) || tmux.IsNoServer(err)) {
		return botFailure(cmd, 3, err)
	}
	if r.ID == "" && committed == nil {
		return botReadFailure(cmd, err)
	}
	if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		inbox.BotMessageReceipt
		Error     string `json:"error"`
		Committed *bool  `json:"committed"`
	}{r, err.Error(), committed}); writeErr != nil {
		return writeErr
	}
	return botExit{1, err}
}
