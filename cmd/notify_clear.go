package cmd

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// clearLimit bounds one round of clearNotifications: what it leaves, the next takes.
const clearLimit = 30 * time.Second

// clearNotifications removes dev's macOS notifications whose matter is over: the card answered, the decision made, the
// failed session at work again, the session closed. One whose state it can't read stays.
func clearNotifications(ctx context.Context, c *tmux.Client) error {
	if _, err := notify.Notifier(); err != nil {
		return nil // Not installed: nothing to clear
	}
	ctx, cancel := context.WithTimeout(ctx, clearLimit)
	defer cancel()
	sent, err := notify.List(ctx, "ALL")
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range sent {
		if ctx.Err() != nil {
			break
		}
		over, err := noticeOver(c, s)
		if over && err == nil {
			err = clearNotice(ctx, c, s)
		}
		if err != nil && ctx.Err() == nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// clearNotice removes s unless a newer notification took its group since it was listed, or is about to.
func clearNotice(ctx context.Context, c *tmux.Client, s notify.Sent) error {
	now, err := notify.List(ctx, s.Group)
	if err != nil || !slices.Contains(now, s) {
		return err
	}
	if over, err := noticeOver(c, s); !over || err != nil {
		return err
	}
	return notify.Remove(ctx, s.Group)
}

// noticeOver reports s's matter over; one of another running tmux server never is, as its state isn't c's to read.
func noticeOver(c *tmux.Client, s notify.Sent) (bool, error) {
	if s.Server == "" {
		return true, nil // A real server always gives its pid: a test sent it
	}
	panes, err := tmux.Query[struct {
		Server string `tmux:"pid"`
		ID     string `tmux:"pane_id"`
	}](c, "list-panes", "-a")
	if err != nil && !tmux.IsNoServer(err) {
		return false, err
	}
	own := len(panes) > 0 && panes[0].Server == s.Server
	if !own && !serverGone(s.Server) {
		return false, nil
	}
	if s.Pane == "" {
		open, known, err := todo.AskOpen(s.Card.Boss, s.Card.ID, s.At, time.Now())
		return known && !open, err
	}
	for _, p := range panes {
		if own && p.ID == s.Pane {
			open, err := inbox.NoticeOpen(c, s.Pane, s.Failed)
			return !open, err
		}
	}
	return true, nil
}

// serverGone reports the tmux server of pid ended: no such process.
func serverGone(pid string) bool {
	n, err := strconv.Atoi(pid)
	return err == nil && errors.Is(syscall.Kill(n, 0), syscall.ESRCH)
}
