package cmd

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newTodoReopenCmd(boss *string) *cobra.Command {
	var question string
	cmd := &cobra.Command{
		Use:   "reopen <boss> <n> --question <text>",
		Short: "Put the user's ticked item n of a dev boss's list back on it, as the user: Done back to To do",
		Long: `Put item n of the list of dev boss session <boss>, ticked in the last day, back on the list as an open item, as
the user: only their own (no --on), the newest ticked one by that number that reads --question's text. It keeps its
number, unless an item has it now (numbers restart once a list empties): then it gets the next one, printed; its added
time is now, so its checks and age start afresh. Its text,
link, context and options come back; a passed --until, --done-on, an ask's answer, a doing line, a start and a
--part-of link do not. Works for a closed boss's list. Refused in an agent's session, as dev
todo start is.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user reopens an item (in a shell or a board)")
			case question == "":
				return errors.New("--question <the item's text> is needed")
			case *boss != "":
				return errors.New("the boss is reopen's first argument: leave out --boss")
			}
			id, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("item number %q: %w", args[1], err)
			}
			it, note, err := reopenItemDetailed(tmux.New(), args[0], id, question, "cli", nil, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			suffix := ""
			if note != "" {
				suffix = " (" + note + ")"
			}
			if it.ID != id {
				fmt.Fprintf(cmd.OutOrStdout(), "#%d reopened as #%d: #%d is another item now%s\n", id, it.ID, id, suffix)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "#%d reopened%s\n", id, suffix)
			return nil
		},
	}
	cmd.Flags().StringVar(&question, "question", "", "the item's text: refuse when ticked item n reads otherwise")
	oldBoardFlag(cmd)
	return cmd
}

// noReopenList is a reopen that failed before a list was found.
type noReopenList struct{ error }

func (e noReopenList) Unwrap() error { return e.error }

// reopenItemDetailed reopens the user's ticked item id of boss name's list, a closed boss's too, while it reads text;
// a queued answer or settled note of it goes, as does an answer waiting for the boss's next start, and its owner is told.
func reopenItemDetailed(c *tmux.Client, name string, id int, text, via string, device *openbot.Device, warn io.Writer) (todo.Item, string, error) {
	s, closed, err := listStoreOf(name, false, true, warn)
	if err != nil && !errors.Is(err, errDesktopWorker) {
		// Any list dev bot todo done closes on reopens too: a closed boss's while tmux runs no session, an app
		// session's with no record left
		bl, ok, berr := reopenBotList(name)
		if ok {
			s, closed, err = todoJournalCaller(bl.Store), bl.Kind == todo.KindTmux, nil
		} else {
			err = errors.Join(err, berr)
		}
	}
	if err != nil {
		return todo.Item{}, "", noReopenList{err}
	}
	var orig todo.Item
	var revStatus inbox.RevokeStatus
	var revErr error
	it, err := s.WithJournalActor("user", via).WithJournalDevice(device).
		ReopenWith(id, text, time.Now(), func(was todo.Item) {
			orig = was
			revStatus, revErr = revokeHandOnStatus(c, was)
			if revErr != nil {
				fmt.Fprintf(warn, "⚠ dev todo: the manager may still hand #%d on: %v\n", was.ID, revErr)
			}
		})
	var note string
	if err == nil || errors.As(err, new(todo.StillDone)) {
		resetAutoModeOnUserIntervention(warn, name, id)
		note = handleReopenedHandOn(c, warn, orig, revStatus, revErr)
		withdrawAnswerItem(c, warn, name, orig)
		// Started meanwhile, it may have the answer already: it is told, not the manager
		closed = closed && !running(c, name)
		tellReopened(c, name, closed, id, it, warn)
	}
	return it, note, err
}

// reopenBotList is the list named exactly name on this server's lists dev bot todo done takes (botNamed).
func reopenBotList(name string) (todo.BotList, bool, error) {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return todo.BotList{}, false, err
	}
	return botNamed(socket, name)
}

func handOnReopened(c *tmux.Client, warn io.Writer) func(todo.Item) {
	return func(it todo.Item) {
		if err := revokeHandOn(c, it); err != nil {
			fmt.Fprintf(warn, "⚠ dev todo: the manager may still hand #%d on: %v\n", it.ID, err)
		}
	}
}

func revokeHandOn(c *tmux.Client, it todo.Item) error {
	_, err := revokeHandOnStatus(c, it)
	return err
}

func revokeHandOnStatus(c *tmux.Client, it todo.Item) (inbox.RevokeStatus, error) {
	if it.HandOn == nil || it.HandOn.ApprovalID == "" {
		return inbox.RevokeStatus{}, nil
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return inbox.RevokeStatus{}, err
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return inbox.RevokeStatus{}, err
	}
	return store.RevokeApprovalWithStatus(it.HandOn.ApprovalID)
}

// handleReopenedHandOn withdraws any queued/taken order for a reopened hand-on card and reports "already sent"
// (with a stop note to the target boss) when the order had already been sent before reopen.
func handleReopenedHandOn(c *tmux.Client, warn io.Writer, orig todo.Item, st inbox.RevokeStatus, revErr error) string {
	if orig.HandOn == nil || orig.HandOn.ApprovalID == "" || revErr != nil {
		return ""
	}
	approvalID := orig.HandOn.ApprovalID
	targetBoss := st.TargetBoss
	if targetBoss == "" {
		targetBoss = orig.HandOn.TargetBoss
	}
	socket, serr := inbox.Socket(c)
	var cancelledQueued, taken bool
	var owner inbox.Box
	if serr == nil && targetBoss != "" {
		var werr error
		cancelledQueued, taken, owner, werr = inbox.WithdrawApproval(socket, targetBoss, approvalID)
		if werr != nil {
			fmt.Fprintf(warn, "⚠ dev todo: withdrawing queued order for #%d (%s): %v\n", orig.ID, targetBoss, werr)
		}
		if !cancelledQueued && !taken {
			if box, ok, berr := inbox.BossBox(c, targetBoss); berr == nil && ok {
				rem, tk, berr := box.WithdrawApprovalNote(approvalID)
				if berr != nil {
					fmt.Fprintf(warn, "⚠ dev todo: withdrawing inbox order for #%d (%s): %v\n", orig.ID, targetBoss, berr)
				} else {
					cancelledQueued = rem
					taken = tk
					if tk {
						owner = box
					}
				}
			}
		}
	}
	sentInHandoffs := false
	if serr == nil && !st.AlreadySent && !cancelledQueued && (st.Consumed || !st.Found) {
		if store, oerr := inbox.OpenHandoffs(socket); oerr == nil {
			sentInHandoffs, _ = store.HasSentApprovalHandoff(approvalID)
		}
	}
	alreadySent := st.AlreadySent || taken || sentInHandoffs
	if alreadySent {
		noteSent := queueApprovalStopNote(c, targetBoss, owner, orig.ID, approvalID, time.Now())
		if targetBoss != "" {
			if noteSent {
				fmt.Fprintf(warn, "⚠ dev todo: #%d was already sent to %s; stop note queued\n", orig.ID, targetBoss)
				return fmt.Sprintf("already sent to %s; stop note queued", targetBoss)
			}
			fmt.Fprintf(warn, "⚠ dev todo: #%d was already sent to %s\n", orig.ID, targetBoss)
			return fmt.Sprintf("already sent to %s", targetBoss)
		}
		fmt.Fprintf(warn, "⚠ dev todo: #%d was already sent\n", orig.ID)
		return "already sent"
	}
	if cancelledQueued && targetBoss != "" {
		return fmt.Sprintf("queued order to %s cancelled before delivery", targetBoss)
	}
	return ""
}

func queueApprovalStopNote(c *tmux.Client, targetBoss string, owner inbox.Box, itemID int, approvalID string, now time.Time) bool {
	if targetBoss == "" {
		return false
	}
	n := inbox.Note{
		Key:    "stop:approval:" + approvalID,
		Kind:   inbox.Message,
		Worker: inbox.Manager,
		Text:   fmt.Sprintf("[dev stop] User reopened hand-on card #%d (approval %s was already sent). Stop work on it immediately and leave any uncommitted or unpushed local branch/worktree paused without touching main.", itemID, approvalID),
		At:     now.Unix(),
	}
	if owner.Base() != "" {
		if _, err := owner.Add(n, now); err == nil {
			return true
		}
	}
	if box, ok, err := inbox.BossBox(c, targetBoss); err == nil && ok {
		if _, err := box.Add(n, now); err == nil {
			return true
		}
	}
	return false
}

// withdrawAnswer drops the answer to item id, text from boss name's pending notes and, when not already cleaned there
// (e.g. after an older dev deleted the pending file in a mixed-version release), from the running boss's inbox.
func withdrawAnswer(c *tmux.Client, warn io.Writer, name string, id int, text string) {
	withdrawAnswerItem(c, warn, name, todo.Item{ID: id, Text: text})
}

// withdrawAnswerItem is withdrawAnswer targeting the exact reopened todo item revision when orig carries Done and Answer,
// so a delayed reopen never removes a newer replacement answer.
func withdrawAnswerItem(c *tmux.Client, warn io.Writer, name string, orig todo.Item) {
	if name == "" || strings.HasPrefix(name, "local_") {
		return
	}
	if orig.Done != 0 && orig.Answer == "" {
		// Plain ticked todo item (not an ask): it never queued an Answered note.
		return
	}
	var goneBox string
	var withdrawn bool
	socket, err := inbox.Socket(c)
	if err == nil {
		goneBox, withdrawn, err = inbox.WithdrawPendingItem(socket, name, orig)
	}
	if err != nil {
		fmt.Fprintf(warn, "⚠ dev todo: the answer to #%d may still reach %s: %v\n", orig.ID, name, err)
	}
	box, ok, berr := inbox.BossBox(c, name)
	if berr != nil {
		fmt.Fprintf(warn, "⚠ dev todo: the answer to #%d may still reach %s: %v\n", orig.ID, name, berr)
		return
	}
	if !ok {
		return
	}
	if !withdrawn || goneBox == "" || goneBox != box.Base() {
		if werr := box.WithdrawAnswerItem(orig); werr != nil {
			fmt.Fprintf(warn, "⚠ dev todo: the answer to #%d may still reach %s: %v\n", orig.ID, name, werr)
		}
	}
}
