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
			it, err := reopenItem(args[0], id, question, "cli", nil, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if it.ID != id {
				fmt.Fprintf(cmd.OutOrStdout(), "#%d reopened as #%d: #%d is another item now\n", id, it.ID, id)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "#%d reopened\n", id)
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

// reopenItem reopens the user's ticked item id of boss name's list, a closed boss's too, while it reads text; a queued
// answer or settled note of it goes, as does an answer waiting for the boss's next start, and its owner is told.
func reopenItem(name string, id int, text, via string, device *openbot.Device, warn io.Writer) (todo.Item, error) {
	return reopenItemWith(tmux.New(), name, id, text, via, device, warn)
}

func reopenItemWith(c *tmux.Client, name string, id int, text, via string, device *openbot.Device, warn io.Writer) (todo.Item, error) {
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
		return todo.Item{}, noReopenList{err}
	}
	var orig todo.Item
	it, err := s.WithJournalActor("user", via).WithJournalDevice(device).
		ReopenWith(id, text, time.Now(), func(was todo.Item) {
			orig = was
			handOnReopened(c, warn)(was)
		})
	if err == nil || errors.As(err, new(todo.StillDone)) {
		withdrawAnswerItem(c, warn, name, orig)
		// Started meanwhile, it may have the answer already: it is told, not the manager
		closed = closed && !running(c, name)
		tellReopened(c, name, closed, id, it, warn)
	}
	return it, err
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
	if it.HandOn == nil || it.HandOn.ApprovalID == "" {
		return nil
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return err
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return err
	}
	return store.RevokeApproval(it.HandOn.ApprovalID)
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
