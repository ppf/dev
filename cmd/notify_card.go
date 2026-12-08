package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newNotifyCardCmd() *cobra.Command {
	return &cobra.Command{
		Use:    notify.CardCmd + " <pane> <boss> <n> <created>",
		Short:  "Timer of a new card's notification: send it if the user hasn't answered the card",
		Hidden: true,
		Args:   cobra.ExactArgs(4),
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := strconv.Atoi(args[2])
			if err != nil {
				return err
			}
			created, err := strconv.ParseInt(args[3], 10, 64)
			if err != nil {
				return err
			}
			return notifyCard(tmux.New(), args[0], notify.Card{Boss: args[1], ID: id, Created: created}, os.Getenv("__CFBundleIdentifier"))
		},
	}
}

// cardAgain is how soon a card's notification that couldn't go out is tried again.
const cardAgain = time.Minute

// notifyCard sends card's notification while it is open, its question as it reads now. With the pane in view or on an
// error it sets the timer again; for a pane gone since it takes one the boss has now, else the manager's, if any.
func notifyCard(c *tmux.Client, pane string, card notify.Card, bundleID string) error {
	// Empty for a gone pane, without failing
	if out, _ := c.Run("display-message", "-p", "-t", pane, "#{pane_id}"); strings.TrimSpace(out) == "" {
		for _, boss := range []string{card.Boss, sidebar.Manager} {
			if p, err := control.BossPane(c, boss); err == nil {
				pane = p
				break
			}
		}
	}
	it, err := openCard(c, card)
	if err == nil {
		if it == nil {
			return nil
		}
		card.Text = it.Text
		err = notify.SendCard(c, pane, card, bundleID)
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, notify.ErrInView) {
		err = nil
	}
	return errors.Join(err, notify.CardLater(c, pane, card, cardAgain, bundleID))
}

// openCard is card's item while the user still has to answer it, nil once not.
func openCard(c *tmux.Client, card notify.Card) (*todo.Shown, error) {
	s, ok, err := cardStore(c, card.Boss)
	if err != nil || !ok {
		return nil, err
	}
	l, err := s.Read(time.Now())
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool {
		return it.ID == card.ID && it.OpenAsk(card.Boss) && cmp.Or(it.Created, it.Added) == card.Created
	})
	if i < 0 {
		return nil, nil
	}
	return &l.Items[i], nil
}

// cardStore is boss's list, also with its inbox off, which takes no answer; ok is false when it has none.
func cardStore(c *tmux.Client, boss string) (s todo.Store, ok bool, err error) {
	if !running(c, boss) {
		return todo.ClosedStore(c, boss, time.Now(), true)
	}
	if _, err := inbox.Recipient(c, boss); errors.Is(err, inbox.ErrNotBoss) {
		return s, false, nil
	}
	pane, err := control.BossPane(c, boss)
	if err != nil {
		return s, false, err
	}
	s, err = todo.ForPane(c, pane)
	return s, err == nil, err
}

// notifyAsk notifies the user of ask id just put on the list of boss (--boss, "" for the one it runs in); a desktop app
// boss's has its own session in the app. A failure is only reported: the ask is on the list.
func notifyAsk(boss string, stderr io.Writer, s todo.Store, id int, now time.Time) {
	pane := os.Getenv("TMUX_PANE")
	c := tmux.New()
	if boss != "" {
		// A closed boss's: from here
		if p, err := control.BossPane(c, boss); err == nil {
			pane = p
		}
	}
	if pane == "" || strings.HasPrefix(boss, "local_") {
		return
	}
	it := shownItem(s, id, now)
	if it == nil {
		return
	}
	if boss == "" {
		boss = bossOfPane(c, pane)
	}
	card := notify.Card{Boss: boss, ID: id, Text: it.Text, Created: cmp.Or(it.Created, it.Added)}
	if err := notify.NewCard(c, pane, card, os.Getenv("__CFBundleIdentifier")); err != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: the user may get no notification of it: "+err.Error())
	}
}
