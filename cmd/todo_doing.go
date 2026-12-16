package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newTodoDoingCmd(boss *string) *cobra.Command {
	var question, seenJSON, nowText, count, of string
	var doneList, nextList []string
	var stop bool
	cmd := &cobra.Command{
		Use:   "doing [<boss>] <n> [text] [--stop]",
		Short: "Mark item n in progress with what is done now: the user on their own item (tells its boss), a boss on its own",
		Long: `Mark an open item in progress, with a short line of what is done now; --stop ends it.
The user: dev todo doing <boss> <n> ["text"] --question <the item's text>, only on their own item that is no ask:
the boss's inbox gets "the user is on #<n> \"<item>\": <text>" (for a closed boss's list, the manager's), so no worker
is started on it; a newer line replaces one still queued. No one running, or a desktop app boss: changed, no one told.
Refused in an agent's session, as dev todo start is.
A boss: dev todo doing <n> ["text"] [--done "a; b"] [--now "…"] [--next "a; b"] [--count "…"] [--of n/m] in its own session, only on its own items (--on boss); no one is told.
A tick, --stop or an --on change ends it; a --replaces keeps it.`,
		Args: cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf := doingProgressFlags{done: doneList, now: nowText, next: nextList, count: count, of: of}
			if _, err := strconv.Atoi(args[0]); err == nil {
				if question != "" || seenJSON != "" {
					return errors.New("--question and --seen are the user's form: dev todo doing <boss> <n> --question <the item's text>")
				}
				return bossDoing(cmd, *boss, args, pf, stop)
			}
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user marks their item doing (in a shell or a board); a boss marks its own: dev todo doing <n>")
			case question == "":
				return errors.New("--question <the item's text> is needed")
			case *boss != "":
				return errors.New("the boss is doing's first argument: leave out --boss")
			case len(args) < 2:
				return errors.New("no item number: dev todo doing <boss> <n>")
			}
			id, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("item number %q: %w", args[1], err)
			}
			d, err := buildDoing(args[2:], pf, stop)
			if err != nil {
				return err
			}
			var seen *todo.Seen
			if seenJSON != "" {
				seen = new(todo.Seen)
				if err := json.Unmarshal([]byte(seenJSON), seen); err != nil {
					return fmt.Errorf("--seen: %w", err)
				}
			}
			to, err := userDoingWith(tmux.New(), args[0], id, question, seen, d, stop, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "#%d %s, %s\n", id, doingDone(stop), toldOr(to))
			return nil
		},
	}
	cmd.Flags().StringVar(&question, "question", "", "the item's text: refuse when item n reads otherwise (the user's form)")
	cmd.Flags().BoolVar(&stop, "stop", false, "end it")
	cmd.Flags().StringArrayVar(&doneList, "done", nil, `completed stages, separated by ";" or repeated (at most 3, each <= 80 chars)`)
	cmd.Flags().StringVar(&nowText, "now", "", "what is done now (alternative to positional text)")
	cmd.Flags().StringArrayVar(&nextList, "next", nil, `next stages, separated by ";" or repeated (at most 3, each <= 80 chars)`)
	cmd.Flags().StringVar(&count, "count", "", `short count summary (<= 60 chars, e.g. "12 found, 4 filed")`)
	cmd.Flags().StringVar(&of, "of", "", `progress fraction done/total (e.g. 4/12) for progress bars`)
	oldBoardFlag(cmd)
	cmd.Flags().StringVar(&seenJSON, "seen", "", `a board's view of the item, {"doing", "started"}: refuse once either changed`)
	_ = cmd.Flags().MarkHidden("seen")
	return cmd
}

// toldOr is "<told> told", "no one told" for none.
func toldOr(told string) string {
	if told == "" {
		return "no one told"
	}
	return told + " told"
}

// doingDone is what a doing change did.
func doingDone(stop bool) string {
	if stop {
		return "stopped"
	}
	return "in progress"
}

// doingText is the doing line from the arguments after the item number: none, or one; --stop takes none.
func doingText(args []string, stop bool) (string, error) {
	switch {
	case len(args) > 1:
		return "", errors.New("one doing line: quote it")
	case len(args) == 1 && stop:
		return "", errors.New("--stop takes no doing line")
	case len(args) == 1:
		return args[0], nil
	}
	return "", nil
}

// doingOf is the Doing a change sets: none for stop.
func doingOf(text string, stop bool) *todo.Doing {
	if stop {
		return nil
	}
	return &todo.Doing{Text: text}
}

// noList is a doing or an answer refused before the list was read: no such list.
type noList struct{ error }

func (e noList) Unwrap() error { return e.error }

// notTold is a doing marked whose running receiver couldn't take its note.
type notTold struct{ error }

func (e notTold) Unwrap() error { return e.error }

type doingProgressFlags struct {
	done  []string
	now   string
	next  []string
	count string
	of    string
}

func (f doingProgressFlags) any() bool {
	return len(f.done) > 0 || f.now != "" || len(f.next) > 0 || f.count != "" || f.of != ""
}

// buildDoing builds the Doing value from positional args and progress flags; nil for stop.
func buildDoing(args []string, pf doingProgressFlags, stop bool) (*todo.Doing, error) {
	if stop {
		if len(args) > 0 || pf.any() {
			return nil, errors.New("--stop takes no doing line or progress flags")
		}
		return nil, nil
	}
	text, err := doingText(args, false)
	if err != nil {
		return nil, err
	}
	if text != "" && pf.now != "" {
		return nil, errors.New("give a doing line or --now, not both")
	}
	if pf.now != "" {
		text = pf.now
	}
	done, err := progress.SplitList(pf.done)
	if err != nil {
		return nil, fmt.Errorf("--done: %w", err)
	}
	next, err := progress.SplitList(pf.next)
	if err != nil {
		return nil, fmt.Errorf("--next: %w", err)
	}
	of, err := progress.ParseOf(pf.of)
	if err != nil {
		return nil, err
	}
	return &todo.Doing{Text: text, Done: done, Next: next, Count: pf.count, Of: of, Structured: pf.any()}, nil
}

// bossDoing is dev todo doing <n> [text] in a boss's own session: its own item, no one told.
func bossDoing(cmd *cobra.Command, boss string, args []string, pf doingProgressFlags, stop bool) error {
	if err := refuseCodexManagerTodoWrite(todoTmux(), boss, "dev todo doing"); err != nil {
		return err
	}
	id, _ := strconv.Atoi(args[0])
	d, err := buildDoing(args[1:], pf, stop)
	if err != nil {
		return err
	}
	s, err := todoStore(boss, true, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo doing"); err != nil {
		return err
	}
	if _, err := s.SetDoing(id, "", false, nil, d, time.Now()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "#%d %s\n", id, doingDone(stop))
	return err
}

// userDoing marks the user's own item id of boss name's list, while it reads question (and is as seen, when given), as theirs in progress with text,
// or ends it (stop), and tells the boss, or the manager for a closed boss: the one told, "" for no one (none running,
// its inbox off, a desktop app boss), said on warn. A running one whose inbox couldn't take the note is an error, as
// it could start a worker on the item.
func userDoing(c *tmux.Client, name string, id int, question string, seen *todo.Seen, text string, stop bool, warn io.Writer) (string, error) {
	return userDoingWith(c, name, id, question, seen, doingOf(text, stop), stop, warn)
}

func userDoingWith(c *tmux.Client, name string, id int, question string, seen *todo.Seen, d *todo.Doing, stop bool, warn io.Writer) (string, error) {
	s, closed, err := listStore(name, false, warn)
	if err != nil {
		return "", noList{err}
	}
	it, err := s.SetDoing(id, question, true, seen, d, time.Now())
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(name, "local_") {
		fmt.Fprintf(warn, "⚠ dev todo: #%d %s, no one told: a desktop app boss has no dev inbox\n", id, doingDone(stop))
		return "", nil
	}
	recipient := name
	if closed {
		recipient = inbox.Manager
	}
	to, err := inbox.Recipient(c, recipient)
	switch {
	case err != nil && running(c, recipient) && !errors.Is(err, inbox.ErrInboxOff):
		return "", notTold{fmt.Errorf("#%d %s, not sent to %s (tell it yourself): %w", id, doingDone(stop), recipient, err)}
	case err != nil:
		fmt.Fprintf(warn, "⚠ dev todo: #%d %s, no one told: %v\n", id, doingDone(stop), err)
		return "", nil
	}
	now := ""
	if it.Doing != nil {
		now = it.Doing.Text
	}
	queued, err := to.Send(c, control.RealClock, inbox.UserDoing(name, id, it.Text, now, stop, closed))
	switch {
	case !queued:
		return "", notTold{fmt.Errorf("#%d %s, not sent to %s (tell it yourself): %w", id, doingDone(stop), to.Name, err)}
	case err != nil:
		fmt.Fprintf(warn, "⚠ dev todo: #%d queued in %s's inbox, delivered when it next rests: %v\n", id, to.Name, err)
	}
	return to.Name, nil
}
