package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

type relayReceipt struct {
	Seq      uint64 `json:"seq,omitempty"`
	Delivery string `json:"delivery,omitempty"`
}

func newBotRelayCmd() *cobra.Command {
	var in todo.Relay
	cmd := &cobra.Command{
		Use:   "relay <project> --ask <key> --rev <n> --pick <label-or-user-text> --quote <verbatim> [--why <text>]",
		Short: "Answer an ask with what the user told OpenBot",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerBot(todoTmux(), cmd.CommandPath()); err != nil {
				return botFailure(cmd, 3, err)
			}
			if !agent.InOpenBot() {
				return botFailure(cmd, 3, errors.New("OpenBot answers require OPENBOT_AGENT_PROCESS"))
			}
			request, err := relayInput(cmd, in)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			return runBotRelay(cmd, args[0], request)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return botFailure(cmd, 2, err) })
	cmd.Flags().StringVar(&in.Key, "ask", "", "the ask's key (ask_key in its event)")
	cmd.Flags().Uint64Var(&in.Rev, "rev", 0, "the revision the user answered")
	cmd.Flags().StringVar(&in.Pick, "pick", "", "the option's label or number, or the user's own answer")
	cmd.Flags().StringVar(&in.Quote, "quote", "", "the user's exact words (- reads stdin)")
	cmd.Flags().StringVar(&in.Why, "why", "", "the user's reason, only if they gave one")
	return cmd
}

func relayInput(cmd *cobra.Command, in todo.Relay) (todo.Relay, error) {
	if in.Key == "" || in.Rev == 0 {
		return in, errors.New("relay requires --ask <key> and --rev <n>")
	}
	var err error
	if in.Quote, err = botMessageText(cmd, in.Quote); err != nil {
		return in, err
	}
	for _, f := range []struct{ name, text string }{{"pick", in.Pick}, {"quote", in.Quote}, {"why", in.Why}} {
		if f.name == "why" && !cmd.Flags().Changed("why") {
			continue
		}
		if err := inbox.CheckBotText(f.text); err != nil {
			return in, fmt.Errorf("--%s: %w", f.name, err)
		}
	}
	return in, nil
}

func runBotRelay(cmd *cobra.Command, project string, in todo.Relay) error {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	p, err := todo.BotProject(project)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	c := tmux.New()
	// Off, the list refuses it and keeps that it saw the switch off: an ask then gets a new revision once it is on
	list, err := botList(c, project, socket, p.BotEnabled())
	if err != nil {
		return botReadFailure(cmd, err)
	}
	return relayTo(cmd, c, list, in)
}

func relayTo(cmd *cobra.Command, c *tmux.Client, list todo.Store, in todo.Relay) error {
	now := time.Now()
	// A closed boss gets it at its next start: its list keeps it until then
	live, closed, liveErr := relayBoss(c, list.Boss())
	r, committed, err := list.RelayBot(in, handOnAsk, func() error { return liveErr }, now)
	if committed == nil || !*committed {
		switch {
		case errors.As(err, new(todo.Refused)) || errors.Is(err, inbox.ErrInboxOff) || errors.Is(err, inbox.ErrNotBoss):
			return botFailure(cmd, 3, err)
		case committed == nil:
			return botReadFailure(cmd, err)
		}
		return relayFailure(cmd, relayReceipt{}, committed, err)
	}
	receipt := relayReceipt{r.Seq, "queued"}
	switch {
	case !r.Known:
		receipt.Delivery = "unknown"
		if live.Name != "" {
			if had, hadErr := live.Box.HasRelay(r.ID); hadErr == nil && had {
				receipt.Delivery = "queued"
			}
		}
	case r.Waits && !closed:
		if r.Item.ID != 0 {
			// Without the quote: a long one would cut off the answer
			note := inbox.Answer(r.Item.ID, r.Item.Text, r.Item.Answer)
			tellAbove(c, tmux.SessionTarget(list.Boss()), r.Item, note, func(s string) { fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev bot: "+s) })
		}
		queueErr := liveErr
		if queueErr == nil {
			queueErr = live.DeliverRelays(list, now)
		}
		if queueErr != nil {
			return relayFailure(cmd, relayReceipt{Seq: r.Seq}, committed, errors.Join(err, queueErr))
		}
		if deliveryErr := inbox.Deliver(c, control.RealClock, live); deliveryErr != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "OpenBot inbox delivery:", deliveryErr)
		}
	}
	if err != nil {
		return relayFailure(cmd, receipt, committed, err)
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(receipt)
}

// relayBoss is the boss's live inbox, closed for a boss with no session.
func relayBoss(c *tmux.Client, name string) (b inbox.Boss, closed bool, err error) {
	b, err = inbox.Recipient(c, name)
	if errors.Is(err, inbox.ErrNoRecipient) || err != nil && tmux.IsNoServer(err) {
		return inbox.Boss{}, true, nil
	}
	return b, false, err
}

func relayFailure(cmd *cobra.Command, r relayReceipt, committed *bool, err error) error {
	if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		relayReceipt
		Error     string `json:"error"`
		Committed *bool  `json:"committed"`
	}{r, err.Error(), committed}); writeErr != nil {
		return writeErr
	}
	return botExit{1, err}
}
