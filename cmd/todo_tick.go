package cmd

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// Where the user ticked from, besides sidebar.WhereBoard and sidebar.WhereSidebar.
const (
	wherePage  = "the web page"
	whereShell = "his shell"
)

func openItems(s todo.Store, ids []int, now time.Time) ([]todo.Shown, error) {
	l, err := s.Read(now)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(l.Items, func(it todo.Shown) bool { return it.Done || !slices.Contains(ids, it.ID) }), nil
}

// tellTicked tells the owner of boss name's list that the user ticked items, where; none for a quiet item.
func tellTicked(c *tmux.Client, name string, closed bool, items []todo.Shown, where string, warn io.Writer) {
	for _, it := range items {
		if it.Quiet {
			continue
		}
		note := inbox.UserTicked(name, it.ID, it.Text, where, closed)
		tellOwner(c, name, closed, warn, fmt.Sprintf("#%d ticked", it.ID), func(to inbox.Boss) (bool, error) {
			return to.Send(c, control.RealClock, note)
		}, func(string) (inbox.Note, error) { return note, nil })
	}
}

// tellWorkDone tells the manager (via durable inbox.DeliverOnce: running inbox or pending queue when closed) that boss
// name ticked completed items on its list. Skips the manager's own list, desktop lists, quiet items, asks that go to
// OpenBot, and auto-adopted bosses (no @dev_started_by) opted out via @dev_boss_inbox=off.
func tellWorkDone(c *tmux.Client, name string, items []todo.Shown, result string, now time.Time, warn io.Writer) {
	if name == "" || name == inbox.Manager || strings.HasPrefix(name, "local_") || len(items) == 0 {
		return
	}
	if v, err := tmux.Display[struct {
		StartedBy string `tmux:"@dev_started_by"`
		InboxOff  string `tmux:"@dev_boss_inbox"`
	}](c, tmux.SessionTarget(name)); err == nil && v.StartedBy == "" && v.InboxOff == "off" {
		return
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		if tmux.IsNoServer(err) {
			return
		}
		fmt.Fprintf(warn, "⚠ dev todo: work done not sent to %s: %v\n", inbox.Manager, err)
		return
	}
	for _, it := range items {
		if it.Quiet || len(it.Options) > 0 && todo.Own(it.On, it.Session, name) && todo.BotOn(name, socket) {
			continue
		}
		deliveryID := fmt.Sprintf("workdone:%s:%d:%d", name, it.ID, now.UnixNano())
		note := inbox.WorkDoneNote(name, it.ID, it.Text, result, deliveryID)
		to, err := inbox.Recipient(c, inbox.Manager)
		switch {
		case err == nil:
			f, _, derr := inbox.DeliverOnce(socket, inbox.Manager, to.Box.Session(), deliveryID, func() (inbox.Fate, error) {
				return to.Place(c, control.RealClock, note)
			})
			if !f.Queued {
				fmt.Fprintf(warn, "⚠ dev todo: #%d done, not sent to %s: %v\n", it.ID, inbox.Manager, derr)
			}
		case errors.Is(err, inbox.ErrInboxOff):
			return
		case errors.Is(err, inbox.ErrNoRecipient) || tmux.IsNoServer(err):
			f, _, derr := inbox.DeliverOnce(socket, inbox.Manager, "", deliveryID, func() (inbox.Fate, error) {
				aerr := inbox.AddPendingNote(socket, inbox.Manager, note)
				return inbox.Fate{Queued: aerr == nil}, aerr
			})
			if !f.Queued {
				fmt.Fprintf(warn, "⚠ dev todo: #%d done, not queued for %s: %v\n", it.ID, inbox.Manager, derr)
			}
		default:
			fmt.Fprintf(warn, "⚠ dev todo: #%d done, not sent to %s: %v\n", it.ID, inbox.Manager, err)
		}
	}
}

// tellReopened tells the owner of boss name's list that the user reopened its item id as it, unless it is quiet.
func tellReopened(c *tmux.Client, name string, closed bool, id int, it todo.Item, warn io.Writer) {
	if it.Quiet {
		return
	}
	tellOwner(c, name, closed, warn, fmt.Sprintf("#%d reopened", id), func(to inbox.Boss) (bool, error) {
		return to.SendReopened(c, control.RealClock, name, id, it.Text, it.ID, closed)
	}, func(socket string) (inbox.Note, error) {
		dropped, err := inbox.DropTick(socket, name, it.Text)
		return inbox.UserReopened(name, id, it.Text, it.ID, closed, dropped), err
	})
}

// tellOwner sends the boss of list name, or the manager for a closed boss's, what send queues in its inbox. The tick or
// reopen it tells of is done, so a failure is said on warn. A desktop app boss or a list with no boss has no dev inbox,
// nor has a session with its inbox off: no one is told. When the recipient is the closed manager, it queues
// pending's note in the manager's pending file (triggering auto-wake when enabled), also when pending fails.
func tellOwner(c *tmux.Client, name string, closed bool, warn io.Writer, what string, send func(to inbox.Boss) (queued bool, err error), pending func(socket string) (inbox.Note, error)) {
	if name == "" || strings.HasPrefix(name, "local_") {
		return
	}
	recipient := name
	if closed {
		recipient = inbox.Manager
	}
	to, err := inbox.Recipient(c, recipient)
	if errors.Is(err, inbox.ErrInboxOff) || errors.Is(err, inbox.ErrNotBoss) {
		return
	}
	if err != nil {
		if recipient == inbox.Manager && (errors.Is(err, inbox.ErrNoRecipient) || tmux.IsNoServer(err)) {
			socket, serr := tmuxSocket(c)
			if serr == nil {
				note, nerr := pending(socket)
				if serr = inbox.AddPendingNote(socket, inbox.Manager, note); serr == nil {
					if nerr != nil {
						fmt.Fprintf(warn, "⚠ dev todo: %s, queued for %s, but an older note of it may reach it too: %v\n", what, recipient, nerr)
					}
					return
				}
			}
			err = errors.Join(err, serr)
		}
		fmt.Fprintf(warn, "⚠ dev todo: %s, no one told: %v\n", what, err)
		return
	}
	queued, err := send(to)
	switch {
	case !queued:
		fmt.Fprintf(warn, "⚠ dev todo: %s, not sent to %s (tell it yourself): %v\n", what, to.Name, err)
	case err != nil:
		fmt.Fprintf(warn, "⚠ dev todo: %s, queued in %s's inbox, not delivered yet: %v\n", what, to.Name, err)
	}
}
