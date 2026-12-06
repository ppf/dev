package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// answerTick ticks ask id on boss name's list with the user's answer given via (todo.Store.AnswerPick) and returns it
// with the boss to send the note to and its pane; resolving the boss first, so an answer it can't send stays open.
// claim, when set, runs right before ticking and gives the user's pick; its undo runs when the tick is refused.
func answerTick(c *tmux.Client, name string, id int, question, answer, via string, before int64, claim func() (picked string, undo func() error, err error)) (todo.Item, inbox.Boss, string, error) {
	_, it, b, pane, err := answerTickStore(c, name, id, question, answer, via, before, claim)
	return it, b, pane, err
}

func answerTickStore(c *tmux.Client, name string, id int, question, answer, via string, before int64, claim func() (picked string, undo func() error, err error)) (todo.Store, todo.Item, inbox.Boss, string, error) {
	return answerTickStoreChecked(c, name, id, question, answer, via, before, claim, nil)
}

func answerTickStoreChecked(c *tmux.Client, name string, id int, question, answer, via string, before int64, claim func() (picked string, undo func() error, err error), expect *todo.HandOnExpect) (todo.Store, todo.Item, inbox.Boss, string, error) {
	b, err := inbox.Recipient(c, name)
	if err != nil {
		return todo.Store{}, todo.Item{}, b, "", err
	}
	pane, err := control.BossPane(c, name)
	if err != nil {
		return todo.Store{}, todo.Item{}, b, pane, err
	}
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return todo.Store{}, todo.Item{}, b, pane, err
	}
	var picked string
	undo := func() error { return nil }
	if claim != nil {
		if picked, undo, err = claim(); err != nil {
			return s, todo.Item{}, b, pane, err
		}
	}
	it, err := s.AnswerPickChecked(id, question, answer, picked, via, before, expect, time.Now())
	var already todo.Answered
	if errors.As(err, &already) && already.Same {
		// The pick is spent on the user's own answer, given elsewhere: nothing to undo
		return s, it, b, pane, err
	}
	if err != nil {
		return s, it, b, pane, errors.Join(err, undo())
	}
	return s, it, b, pane, nil
}

// issueHandOnIfNeeded issues a single-use approval when a HandOn ask is answered with HandItOn and attaches the token
// to note.
func issueHandOnIfNeeded(c *tmux.Client, s todo.Store, it todo.Item, via string, note *inbox.Note) error {
	if it.HandOn == nil || !inbox.IsPicked(it.Answer, inbox.HandItOn) {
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
	now := time.Now()
	appr, err := store.IssueApproval(it.HandOn.TargetBoss, it.HandOn.Brief, it.ID, cmp.Or(it.HandOn.Revision, 1), via, now)
	if err != nil {
		return err
	}
	_ = s.SetApprovalID(it.ID, appr.ID, now)
	if note != nil {
		sha := appr.BriefSHA256
		if len(sha) > 12 {
			sha = sha[:12]
		}
		note.Text += fmt.Sprintf(" [approval:%s target:%s sha:%s]", appr.ID, appr.TargetBoss, sha)
	}
	return nil
}

// tellAbove tells the boss above the one in pane (a boss under a boss, as under the manager) that the user answered
// item it there, note being what that boss got, so the one above drops its question for it; not for a test item. A
// failure is only reported, on warn: the item is answered.
func tellAbove(c *tmux.Client, pane string, it todo.Item, note inbox.Note, warn func(string)) {
	if it.Quiet {
		return
	}
	queued, noState, err := inbox.AnsweredUp(c, control.RealClock, pane, it, note)
	if noState != nil {
		warn("the boss above's note lacks the item's state: " + noState.Error())
	}
	switch {
	case err != nil && queued:
		warn("queued for the boss above, delivered when it next rests: " + err.Error())
	case err != nil:
		warn("the boss above wasn't told: " + err.Error())
	}
}

// settleAsk settles ask id of boss name's list, reading question, with its recommended option pick as the manager
// (todo.Store.Settle; an unmarked ask needs why) and sends the boss the note; only from the manager's coordinator pane.
func settleAsk(c *tmux.Client, out, stderr io.Writer, name string, id int, question, pick, why string) error {
	if err := inManagerPane(c); err != nil {
		return err
	}
	b, err := inbox.Recipient(c, name)
	if errors.Is(err, inbox.ErrNotBoss) {
		return fmt.Errorf("%w: --recommended settles only an ask on a boss's list, never a permission prompt or dialog", err)
	}
	if err != nil {
		return err
	}
	pane, err := control.BossPane(c, name)
	if err != nil {
		return err
	}
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return err
	}
	handOn := func(it todo.Item) bool {
		labels := make([]string, len(it.Options))
		for i, o := range it.Options {
			labels[i] = todo.Split(o).Label
		}
		return inbox.IsHandOn(it.Text, labels)
	}
	it, err := s.Settle(id, question, pick, why, handOn, time.Now())
	if err != nil {
		return err
	}
	queued, err := b.Send(c, control.RealClock, inbox.AnswerSettled(it.ID, it.Text, it.Answer))
	switch {
	case !queued:
		return fmt.Errorf("#%d settled with %q and ticked, not sent to %s (tell it yourself): %w", id, it.Answer, name, err)
	case err != nil:
		fmt.Fprintf(stderr, "⚠ dev todo: #%d queued in %s's inbox, delivered when it next rests: %v\n", id, name, err)
	}
	_, err = fmt.Fprintf(out, "#%d settled with %q, received by %s\n", id, it.Answer, name)
	return err
}

// inManagerPane refuses a run outside the manager's coordinator pane.
func inManagerPane(c *tmux.Client) error {
	_, err := managerSelf(c, "--via manager")
	return err
}
