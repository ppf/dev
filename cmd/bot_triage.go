package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/triage"
)

// maxTriageInput is the most bytes --input reads.
const maxTriageInput = 512 << 10

func newBotTriageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "triage",
		Short: "Hand the manager a batch of uncertain To Do cards and read its verdicts",
		Long:  "Hand the manager a batch of uncertain To Do cards and read its verdicts. " + botCallerHelp,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return botFailure(cmd, 2, errors.New("use dev bot triage send, get or list"))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.AddCommand(newBotTriageSendCmd(), newBotTriageGetCmd(), newBotTriageListCmd())
	return cmd
}

// readInput is --input's bytes: a file, or stdin for -.
func readInput(cmd *cobra.Command, path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("--input <file|-> is required")
	}
	r := cmd.InOrStdin()
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, maxTriageInput+1))
	if err == nil && len(data) > maxTriageInput {
		err = fmt.Errorf("--input is over %d bytes", maxTriageInput)
	}
	return data, err
}

// triageStore is the batches of c's tmux server, by the socket path it reports as the manager's hooks read it; with
// no server running, the one TMUX names, else tmux's default.
func triageStore(c *tmux.Client) (triage.Store, string, error) {
	socket, err := tmuxSocket(c)
	if err != nil {
		return triage.Store{}, "", err
	}
	s, err := triage.Open(socket)
	return s, socket, err
}

// triageCardsErr is why a bot may not hand over or read cards, both nil when bot_todo_done is on for the project of
// each card's list: hidden for a card it may not see (errBotAbsent before errStatesUnread, whatever the order),
// switchErr the first refusal naming a switch it has. It looks each list up once.
func triageCardsErr(projects []config.Project) func([]triage.Card) (hidden, switchErr error) {
	lists := map[string]error{}
	return func(cards []triage.Card) (hidden, switchErr error) {
		for _, c := range cards {
			err, known := lists[c.List]
			if !known {
				project, perr := botListProject(projects, c.List)
				err = botListErr(projects, project, config.BotTodoDone)
				if perr != nil {
					err = fmt.Errorf("%s's project not known: %w", c.List, perr)
				} else if errors.Is(err, errBotAbsent) {
					err = fmt.Errorf("%s is %w", c.List, err)
				}
				lists[c.List] = err
			}
			switch {
			case errors.Is(err, errBotAbsent) && !errors.Is(hidden, errBotAbsent):
				hidden = err
			case errors.Is(err, errStatesUnread):
				hidden = cmp.Or(hidden, err)
			case err != nil && !errors.Is(err, errBotAbsent):
				switchErr = cmp.Or(switchErr, err)
			}
		}
		return hidden, switchErr
	}
}

func newBotTriageSendCmd() *cobra.Command {
	var rawBy, requestID, input string
	cmd := &cobra.Command{
		Use:   "send --by <agent> --request-id <id> --input <file|->",
		Short: "Hand the manager a batch of uncertain cards: one note in its session, none on its To Do list",
		Long: `Keep the cards of --input (a JSON array, each card with project, list, id, title, created_at, due, done_when and
why_uncertain; due and done_when may be "") as a pending batch, and put one short note in the manager's inbox (its
next start's, when it is closed) naming the batch. The same --request-id again returns the same batch and delivers the
note only if it wasn't, and none once the batch is answered or expired (dropped 14 days after get read its verdicts,
its request id kept); other cards under it are refused. Prints batch_id, status, count, again, delivery (queued,
pending: at the manager's next start, none, failed) and committed. Every card's list must be in a project with
bot_todo_done = true in projects.toml (off by default); the list decides that, not the card's project field.
` + botCallerHelp,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			by, projects, err := botTidier(cmd, rawBy)
			if err != nil {
				return err
			}
			if err := triage.CheckRequestID(requestID); err != nil {
				return botFailure(cmd, 2, err)
			}
			data, err := readInput(cmd, input)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			cards, err := triage.ParseCards(data)
			if err == nil {
				err = triage.CheckCards(cards)
			}
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			// The hint for a switch to set comes first: it tells nothing of the cards the bot may not see
			if hidden, switchErr := triageCardsErr(projects)(cards); switchErr != nil || hidden != nil {
				return botFailure(cmd, 3, cmp.Or(switchErr, hidden))
			}
			return runBotTriageSend(cmd, todoTmux(), by, requestID, cards)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "the bot's name, its signature (required)")
	cmd.Flags().StringVar(&requestID, "request-id", "", "the batch's id on the bot's side: a retry sends nothing twice (required)")
	cmd.Flags().StringVar(&input, "input", "", "JSON array of cards, a file or - for stdin (required)")
	return cmd
}

func runBotTriageSend(cmd *cobra.Command, c *tmux.Client, by, requestID string, cards []triage.Card) error {
	s, socket, err := triageStore(c)
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	b, again, err := s.Send(requestID, by, cards, time.Now())
	if err != nil {
		if errors.As(err, new(triage.Refused)) {
			return botFailure(cmd, 3, err)
		}
		return botFailure(cmd, 1, err)
	}
	// An answered or expired batch needs the manager no more: a late retry tells it nothing
	delivery, derr := "none", error(nil)
	if b.Status == triage.StatusPending {
		delivery, derr = deliverTriage(c, socket, b)
	}
	out := struct {
		BatchID   string `json:"batch_id"`
		Status    string `json:"status"`
		Count     int    `json:"count"`
		Again     bool   `json:"again"`
		Delivery  string `json:"delivery"`
		Error     string `json:"error,omitempty"`
		Committed bool   `json:"committed"`
	}{b.ID, b.Status, len(b.Cards), again, delivery, "", true}
	if derr != nil {
		out.Error = "note to the manager not delivered, send again with the same --request-id: " + derr.Error()
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(out); err != nil {
		return err
	}
	if derr != nil {
		return botExit{1, derr}
	}
	return nil
}

// triageNote is the manager's note on batch b.
func triageNote(b triage.Batch, deliveryID string) inbox.Note {
	return inbox.Note{Kind: inbox.Triage, Key: deliveryID, DeliveryID: deliveryID,
		Text: fmt.Sprintf("%s handed you uncertain cards: batch %s (%d cards) to check with their bosses: read it with dev agent triage show %s, give a verdict on each card with dev agent triage verdict %s --input <file|->",
			b.By, b.ID, len(b.Cards), b.ID, b.ID)}
}

// deliverTriage puts batch b's note in the manager's inbox once (inbox.DeliverOnce): its session's when it runs
// (queued), else its next start's (pending). It never starts the manager.
func deliverTriage(c *tmux.Client, socket string, b triage.Batch) (string, error) {
	deliveryID := "triage:" + b.ID + ":" + b.RequestID
	note := triageNote(b, deliveryID)
	to, err := inbox.Recipient(c, inbox.Manager)
	switch {
	case err == nil:
		f, _, err := inbox.DeliverOnce(socket, inbox.Manager, to.Box.Session(), deliveryID, func() (inbox.Fate, error) {
			return to.Place(c, control.RealClock, note)
		})
		if !f.Queued {
			return "failed", errors.Join(errors.New("not queued for the manager"), err)
		}
		return "queued", nil
	case errors.Is(err, inbox.ErrNoRecipient) || tmux.IsNoServer(err):
		f, _, err := inbox.DeliverOnce(socket, inbox.Manager, "", deliveryID, func() (inbox.Fate, error) {
			err := inbox.AddPendingNote(socket, inbox.Manager, note)
			return inbox.Fate{Queued: err == nil}, err
		})
		if !f.Queued {
			return "failed", errors.Join(errors.New("not queued for the manager's next start"), err)
		}
		return "pending", nil
	}
	return "failed", err
}

func newBotTriageGetCmd() *cobra.Command {
	var rawBy string
	cmd := &cobra.Command{
		Use:   "get <batch-id> --by <agent>",
		Short: "Print a triage batch as JSON: its cards, status (pending or answered) and verdicts; an answered one's are read",
		Long: `Print a triage batch as JSON: its cards, status (pending or answered), verdicts and read_at. The first get of an
answered batch marks its verdicts read: it is kept 14 days from then, never dropped unread. Refused unless
bot_todo_done is on for the project of every card in it; one with a card in no project with a bot switch on answers as
absent.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			_, projects, err := botTidier(cmd, rawBy)
			if err != nil {
				return err
			}
			s, _, err := triageStore(todoTmux())
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			// Before Collect marks it read; a batch's cards never change
			// One with a card the bot may not see answers as an absent one; a refusal naming a switch it has is told
			b, err := s.Get(args[0])
			if err == nil {
				switch hidden, switchErr := triageCardsErr(projects)(b.Cards); {
				case hidden != nil:
					return botFailure(cmd, 3, fmt.Errorf("%w %q", triage.ErrNoBatch, args[0]))
				case switchErr != nil:
					return botFailure(cmd, 3, fmt.Errorf("batch %s: %w", b.ID, switchErr))
				}
				b, err = s.Collect(b.ID, time.Now())
			}
			switch {
			case errors.Is(err, triage.ErrNoBatch):
				return botFailure(cmd, 3, err)
			case err != nil:
				return botFailure(cmd, 1, err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(b)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "the bot's name, its signature (required)")
	return cmd
}

func newBotTriageListCmd() *cobra.Command {
	var rawBy string
	cmd := &cobra.Command{
		Use:   "list --by <agent>",
		Short: "Print the triage batches kept as JSON, oldest first",
		Long: `Print the triage batches kept as JSON, oldest first: those whose every card is in a project with bot_todo_done on.
error beside batches says why some may be missing, when app sessions weren't read.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, projects, err := botTidier(cmd, rawBy)
			if err != nil {
				return err
			}
			s, _, err := triageStore(todoTmux())
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			all, err := s.List()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			batches, unread := []triage.Batch{}, ""
			cardsErr := triageCardsErr(projects)
			for _, b := range all {
				if hidden, switchErr := cardsErr(b.Cards); hidden == nil && switchErr == nil {
					batches = append(batches, b)
				} else if errors.Is(hidden, errStatesUnread) {
					unread = "app sessions not read, so batches with their cards may be missing"
				}
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Batches []triage.Batch `json:"batches"`
				Error   string         `json:"error,omitempty"`
			}{batches, unread})
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "the bot's name, its signature (required)")
	return cmd
}
