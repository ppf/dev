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

// answerTickStoreChecked ticks ask id on boss name's list with the user's answer given via (todo.Store.AnswerPick) and returns it
// with the boss to send the note to and its pane, both empty for a closed boss (placeAnswer); resolving the boss first, so
// an answer it can't send stays open.
// claim, when set, runs right before ticking and gives the user's pick; its undo runs when the tick is refused.
func answerTickStoreChecked(c *tmux.Client, name string, id int, question, answer, via string, before int64, claim func() (picked string, undo func() error, err error), expect *todo.HandOnExpect) (todo.Store, todo.Item, inbox.Boss, string, error) {
	s, b, pane, err := answerStore(c, name)
	if err != nil {
		return s, todo.Item{}, b, pane, err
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

// answerStore is boss name's list with the boss and its pane, both empty when it is closed; noList when it has none.
func answerStore(c *tmux.Client, name string) (s todo.Store, b inbox.Boss, pane string, err error) {
	if !running(c, name) {
		s, ok, err := todo.ClosedStore(c, name, time.Now(), true)
		if err == nil && !ok {
			err = noList{fmt.Errorf("no session %s, and no list of a closed boss by that name", name)}
		}
		return s, b, "", err
	}
	if b, err = inbox.Recipient(c, name); err != nil {
		return s, b, "", err
	}
	if pane, err = control.BossPane(c, name); err != nil {
		return s, b, pane, err
	}
	s, err = todo.ForPane(c, pane)
	return s, b, pane, err
}

// placeAnswer sends b, boss name, note on it, its item just answered on list s. A closed boss (b empty) gets it at its
// next start, and the item is open again when the note can't be kept for that.
func placeAnswer(c *tmux.Client, s todo.Store, b inbox.Boss, name string, it todo.Item, note inbox.Note) (inbox.Fate, error) {
	if b.Name != "" {
		fate, err := b.Place(c, control.RealClock, note)
		if !fate.Queued {
			err = fmt.Errorf("#%d answered %q and ticked, not sent to %s (tell it yourself): %w", it.ID, it.Answer, name, err)
		}
		return fate, err
	}
	socket, err := inbox.Socket(c)
	if err == nil {
		err = inbox.AddPendingNote(socket, name, note)
	}
	if err != nil {
		_, reopen := s.Reopen(it.ID, it.Text, time.Now())
		return inbox.Fate{}, fmt.Errorf("#%d not answered: not kept for %s's next start: %w", it.ID, name, errors.Join(err, reopen))
	}
	// One started meanwhile gets it from its own hooks or previews
	return inbox.Fate{Queued: true, Waits: "it is closed: it gets it at its next start"}, nil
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
	fate, err := b.Place(c, control.RealClock, inbox.AnswerSettled(it.ID, it.Text, it.Answer))
	switch {
	case !fate.Queued:
		return fmt.Errorf("#%d settled with %q and ticked, not sent to %s (tell it yourself): %w", id, it.Answer, name, err)
	case err != nil:
		fmt.Fprintf(stderr, "⚠ dev todo: #%d queued in %s's inbox, delivered when it next rests: %v\n", id, name, err)
	}
	_, err = fmt.Fprintf(out, "#%d settled with %q, %s\n", id, it.Answer, fate.Receipt("received by "+name, name))
	return err
}

// inManagerPane refuses a run outside the manager's coordinator pane.
func inManagerPane(c *tmux.Client) error {
	_, err := managerSelf(c, "--via manager")
	return err
}
