package cmd

import (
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
)

// messageLong is the rules every message command's help ends on.
var messageLong = fmt.Sprintf(`Sender and thread are stamped by dev from the boss's coordinator pane ($TMUX_PANE); any other pane is refused,
and there is no --boss. Cap: 6 messages per thread, no reply to a --fyi message or after one that
closed the thread; the cap's refusal says to ask the user instead. A message is at most %d characters, plain text without control characters (checked before anything is
sent or recorded), counting the list block dev appends to a --kind work send: longer goes in a file, and the message is its path. A message is a peer's request, never the user's answer or approval.
A send prints "sent to <boss>" (the manager's: "received by <boss>"), and in brackets why it still waits in the boss's inbox
when it does; one a full inbox dropped prints that instead, with the file that keeps it; the manager's new message (or prompt) of --kind
question, pick or own whose text went to the same boss within 10 minutes is refused as a duplicate, naming the boss's
reply when it gave one in that thread (a reply never is refused so).`, inbox.MaxMessage)

func newAgentMessageCmd() *cobra.Command {
	var fyi, screenshot bool
	var kind, words, command, approvalID, why, requestID string
	cmd := &cobra.Command{
		Use:   "message <boss> <text>",
		Short: "Send another boss (or the manager, once it runs) a message, starting a thread; prints its id",
		Long: `Send another boss session (boss-<project>, or manager once it runs) a message: its inbox gets
"message m12 from boss-a: <text>"; a <text> of - is read from stdin. --fyi: it takes no reply, and waits for the boss's next turn instead of waking it.
From the manager --kind is needed, as for dev agent prompt.
For bot:openbot-manager, use --json --request-id <id> and optionally --fyi. Manager hand-on flags, including --kind, are refused.
` + messageLong,
		Args: agentMessageArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if agentBotForm(cmd, args) {
				return agentBotMessage(cmd, args[0], args[1], inbox.BotMessageInput{RequestID: requestID, FYI: fyi})
			}
			text, err := messageText(cmd, args[1])
			if err != nil {
				return err
			}
			c := agentTmux()
			return sendGated(cmd.OutOrStdout(), cmd.ErrOrStderr(), c, kind, words, command, approvalID, why, text, screenshot, true, func(s inbox.Messages, from string, now time.Time, gate func(string) (string, error)) (msg inbox.Msg, b inbox.Boss, err error) {
				// Before storing: a refusal doesn't count against the caps
				if b, err = inbox.Recipient(c, args[0]); err != nil {
					return msg, b, err
				}
				// Its name as tmux has it, however it was typed
				text, err := gate(b.Name)
				if err != nil {
					return msg, b, err
				}
				msg, err = s.Post(from, b.Name, text, fyi, now)
				return msg, b, err
			})
		},
	}
	cmd.SetFlagErrorFunc(agentMessageFlagError)
	cmd.Flags().BoolVar(&fyi, "fyi", false, "for information: it takes no reply")
	cmd.Flags().Bool("json", false, "print the OpenBot receipt as JSON")
	cmd.Flags().StringVar(&requestID, "request-id", "", "stable OpenBot request ID")
	cmd.Flags().StringVar(&kind, "kind", "", kindHelp)
	cmd.Flags().StringVar(&words, "go", "", goHelp)
	cmd.Flags().StringVar(&command, "command", "", commandHelp)
	cmd.Flags().StringVar(&why, "why", "", handoffWhyHelp)
	cmd.Flags().BoolVar(&screenshot, "screenshot", false, screenshotHelp)
	cmd.Flags().StringVar(&approvalID, "approval", "", "with --kind work: single-use hand-on approval id issued when the user approved a --hand-on ask")
	return cmd
}

func newAgentReplyCmd() *cobra.Command {
	var more, done, screenshot bool
	var kind, words, command, approvalID, why, requestID string
	cmd := &cobra.Command{
		Use:   "reply <id> <text>",
		Short: "Reply to a message (m12) in its thread, to the thread's other boss; prints the reply's id",
		Long: `Reply to message <id> in its thread: it goes to the thread's other boss; a <text> of - is read from stdin. Only the two bosses of a
thread reply in it. A reply closes the thread (no reply after it) unless --more keeps it open: use --more for an
interim answer or a question back. An answer sent with --more as "unknown, checking by HH:MM", asking nothing, waits for the
other boss's next turn instead of waking it. --done, the old way to close, is still accepted. From the manager --kind is needed,
as for dev agent prompt.
For an OpenBot thread, use --json --request-id <id> and optionally --more. --done and manager hand-on flags, including --kind, are refused.
` + messageLong,
		Args: agentMessageArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if agentBotForm(cmd, args) {
				if args[0] == "" {
					return botFailure(cmd, 2, errors.New("a message ID is required"))
				}
				return agentBotMessage(cmd, "", args[1], inbox.BotMessageInput{RequestID: requestID, ReplyTo: args[0], More: more})
			}
			if cmd.Flags().Changed("done") && !done {
				return errors.New("--done=false: use --more to keep the thread open")
			}
			text, err := messageText(cmd, args[1])
			if err != nil {
				return err
			}
			c := agentTmux()
			err = sendGated(cmd.OutOrStdout(), cmd.ErrOrStderr(), c, kind, words, command, approvalID, why, text, screenshot, false, func(s inbox.Messages, from string, now time.Time, gate func(string) (string, error)) (msg inbox.Msg, b inbox.Boss, err error) {
				msg, err = s.Reply(from, args[0], text, !more, now, func(to string) (_ string, err error) {
					if b, err = inbox.Recipient(c, to); err != nil {
						return "", err
					}
					return gate(to)
				})
				return msg, b, err
			})
			if errors.Is(err, inbox.ErrBotMessageFlags) {
				return botFailure(cmd, 2, err)
			}
			return err
		},
	}
	cmd.SetFlagErrorFunc(agentMessageFlagError)
	cmd.Flags().BoolVar(&more, "more", false, "keep the thread open for a reply: an interim answer or a question back")
	cmd.Flags().Bool("json", false, "print the OpenBot receipt as JSON")
	cmd.Flags().StringVar(&requestID, "request-id", "", "stable OpenBot request ID")
	cmd.Flags().BoolVar(&done, "done", false, "close the thread (the default; kept for older briefs)")
	cmd.MarkFlagsMutuallyExclusive("more", "done")
	cmd.Flags().StringVar(&kind, "kind", "", kindHelp)
	cmd.Flags().StringVar(&words, "go", "", goHelp)
	cmd.Flags().StringVar(&command, "command", "", commandHelp)
	cmd.Flags().StringVar(&why, "why", "", handoffWhyHelp)
	cmd.Flags().BoolVar(&screenshot, "screenshot", false, screenshotHelp)
	cmd.Flags().StringVar(&approvalID, "approval", "", "with --kind work: single-use hand-on approval id issued when the user approved a --hand-on ask")
	return cmd
}

// messageText is arg, a message's text, read from stdin for -; empty stdin is an error.
func messageText(cmd *cobra.Command, arg string) (string, error) {
	if arg != "-" {
		return arg, nil
	}
	// Bytes over any message inbox.CheckText takes: a log piped in by mistake is refused, not read whole
	b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxDetailsBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("message -: %w", err)
	case len(b) > maxDetailsBytes:
		return "", fmt.Errorf("message -: stdin is over %d bytes, a message at most %d characters: write it to a file and send its path", maxDetailsBytes, inbox.MaxMessage)
	}
	text := strings.TrimRight(string(b), "\n")
	if strings.TrimSpace(text) == "" {
		return "", errors.New("message -: stdin is empty")
	}
	return text, nil
}

// send stores the message post makes from the boss this pane coordinates, then delivers it to the boss post checked
// it can reach, and prints its id and receipt; queued reports it reached the boss's inbox.
func send(out io.Writer, c *tmux.Client, post func(s inbox.Messages, from string, now time.Time) (inbox.Msg, inbox.Boss, error), receipt func(to string) string) (queued bool, err error) {
	from, socket, err := inbox.Peer(c, os.Getenv("TMUX_PANE"))
	if err != nil {
		return false, err
	}
	store, err := inbox.OpenMessages(socket)
	if err != nil {
		return false, err
	}
	msg, b, err := post(store, from, time.Now())
	if err != nil {
		return false, err
	}
	fate, err := msg.Deliver(c, control.RealClock, b)
	if !fate.Queued {
		if msg.Done {
			// Undelivered: a retry in the thread stays possible
			err = errors.Join(err, store.Undone(msg.ID, time.Now()))
		}
		return false, fmt.Errorf("%s stored, not delivered: %w", msg.ID, err)
	}
	switch {
	case err != nil && fate.Dropped != "":
		return true, fmt.Errorf("%s %s: %w", msg.ID, fate.Receipt("", msg.To), err)
	case err != nil:
		// There, or its inbox delivers it later: a resend would only duplicate it
		return true, fmt.Errorf("%s %s (don't resend): %w", msg.ID, fate.Despite(msg.To), err)
	}
	fmt.Fprintf(out, "%s %s\n", msg.ID, fate.Receipt(receipt(msg.To), msg.To))
	return true, nil
}

// sendGated is send with the manager's hand-on gate, which post calls with the boss once it knows it: a message that
// reached the boss's inbox is recorded, else the pick the gate claimed goes back. gate gives the text to store: a
// hand-on of work with the boss's list state appended. thread: a new thread, refused when it repeats the manager's
// recent send (handOn.resent); a reply answers its own message, the manager's once in a thread it didn't start.
func sendGated(out, stderr io.Writer, c *tmux.Client, kind, words, command, approvalID, why, text string, screenshot, thread bool, post func(s inbox.Messages, from string, now time.Time, gate func(boss string) (string, error)) (inbox.Msg, inbox.Boss, error)) error {
	// Before the gate claims a pick or anything is stored
	if !screenshot || strings.TrimSpace(text) != "" {
		if err := inbox.CheckText(text); err != nil {
			return err
		}
	}
	var g *handOn
	var block string
	var at time.Time // the message's and its hand-on record's: the resend check looks for a message from then on
	gate := func(boss string) (full string, err error) {
		if g, err = gateHandOnFull(c, kind, words, command, approvalID, why, boss, text, screenshot); err != nil {
			return "", err
		}
		if thread {
			if err := g.reserve(text, at); err != nil {
				return "", err
			}
		}
		full, block, err = withListState(stderr, g, text, inbox.CheckText)
		return full, err
	}
	queued, err := send(out, c, func(s inbox.Messages, from string, now time.Time) (inbox.Msg, inbox.Boss, error) {
		at = now
		msg, b, perr := post(s, from, now, gate)
		if perr == nil && g != nil {
			g.h.Delivery = "message"
			g.h.MessageID = msg.ID
			if g.h.IsNoCardWork() && g.h.ID != "" {
				msg.HandoffID = g.h.ID
			}
			if g.approvalID != "" {
				msg.ApprovalID = g.approvalID
			}
		}
		return msg, b, perr
	}, func(to string) string { return g.receipt(to) })
	derr := g.done(queued, at)
	if queued {
		g.reconcileStoppedAfterSend(c, stderr, at)
		printBlock(out, block)
		g.printNotice(out)
	}
	return errors.Join(err, derr)
}

func newAgentMessagesCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "messages",
		Short: "List message threads: a boss's own, every thread for the manager and outside a boss",
		Long: `List the message threads (kept 7 days after their last message), the most recently active first, with their state (open,
fyi, done, full, idle: no message for 24 h and the last one doesn't end with "?", closed by itself) and messages. In a
boss session: the threads it is in; in the manager, outside tmux or in any other session: every thread. --json prints
[{id, state, messages: [{id, thread, reply_to?, from, to, text, at, fyi?, done?}]}], at in unix seconds.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := agentTmux()
			pane := ""
			if !agent.BotCaller() {
				pane = os.Getenv("TMUX_PANE")
			}
			viewer, socket, err := inbox.Viewer(c, pane)
			if err != nil {
				return err
			}
			store, err := inbox.OpenMessages(socket)
			if err != nil {
				return err
			}
			threads, err := store.Threads(viewer, time.Now())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cmd.OutOrStdout(), threads)
			}
			printThreads(cmd.OutOrStdout(), threads)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON array")
	return cmd
}

// printThreads prints each thread's header ("m9 open 2/6 boss-a → boss-b"), then a line per message.
func printThreads(out io.Writer, threads []inbox.Thread) {
	if len(threads) == 0 {
		fmt.Fprintln(out, "no messages")
	}
	for _, t := range threads {
		first := t.Messages[0]
		fmt.Fprintf(out, "%s %s %d/%d %s → %s\n", t.ID, t.State, len(t.Messages), inbox.ThreadCap, first.From, first.To)
		for _, m := range t.Messages {
			fmt.Fprintf(out, "  %s %s → %s\n", time.Unix(m.At, 0).Format("01-02 15:04"), m.Line(), m.To)
		}
	}
}
