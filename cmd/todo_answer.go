package cmd

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// answered is an ask just ticked (answerTick); boss and pane are empty for a closed boss, socket for a running one.
type answered struct {
	name   string
	store  todo.Store
	item   todo.Item
	boss   inbox.Boss
	pane   string
	socket string
}

// answerTick ticks ask id on boss name's list with the user's answer given via (todo.Store.AnswerPick), reason
// why they picked it ("" for none); resolving the boss first, so an answer it can't send stays open.
// claim, when set, runs right before ticking and gives the user's pick; its undo runs when the tick is refused.
func answerTick(c *tmux.Client, name string, id int, question, answer, reason, via string, before int64, claim func() (picked string, undo func() error, err error), expect *todo.HandOnExpect, device *openbot.Device) (answered, error) {
	a, err := answerStore(c, name)
	if err != nil {
		return a, err
	}
	var picked string
	undo := func() error { return nil }
	if claim != nil {
		if todo.BotOn(name) {
			// Before the pick is spent; the store checks again
			return a, todo.ErrBotAsk
		}
		if picked, undo, err = claim(); err != nil {
			return a, err
		}
	}
	a.store = a.store.WithReason(reason).WithJournalActor("user", via).WithJournalDevice(device)
	a.item, err = a.store.AnswerPickChecked(id, question, answer, picked, via, before, expect, time.Now())
	var already todo.Answered
	if errors.As(err, &already) && already.Same {
		// The pick is spent on the user's own answer, given elsewhere: nothing to undo
		return a, err
	}
	if err != nil {
		return a, errors.Join(err, undo())
	}
	return a, nil
}

// answerStore is boss name's list and how to reach it, nothing ticked yet; noList when it has none.
func answerStore(c *tmux.Client, name string) (answered, error) {
	a := answered{name: name}
	var err error
	if !running(c, name) {
		var ok bool
		a.store, ok, err = todo.ClosedStore(c, name, time.Now(), true)
		switch {
		case err != nil:
			return a, err
		case !ok:
			return a, noList{fmt.Errorf("no session %s, and no list of a closed boss by that name (one is found only while tmux has a session)", name)}
		}
		a.socket, err = inbox.Socket(c)
		return a, err
	}
	if a.boss, err = inbox.Recipient(c, name); err != nil {
		return a, err
	}
	if a.pane, err = control.BossPane(c, name); err != nil {
		return a, err
	}
	a.store, err = todo.ForPane(c, a.pane)
	return a, err
}

// send sends the boss note on its answered item. A closed one gets it at its next start, and the item is open again when
// the note can't be kept for that.
func (a answered) send(c *tmux.Client, note inbox.Note) (inbox.Fate, error) {
	if a.pane != "" {
		fate, err := a.boss.Place(c, control.RealClock, note)
		if !fate.Queued {
			err = fmt.Errorf("#%d answered %q and ticked, not sent to %s (tell it yourself): %w", a.item.ID, a.item.Answer, a.name, err)
		}
		return fate, err
	}
	if err := inbox.AddPendingNote(a.socket, a.name, note); err != nil {
		return inbox.Fate{}, a.takeBack(fmt.Errorf("not kept for %s's next start: %w", a.name, err))
	}
	// One started meanwhile gets it from its own hooks or previews
	return inbox.Fate{Queued: true, Waits: "it is closed: it gets it at its next start"}, nil
}

// takeBack opens the item again, as why kept its answer from the boss, and returns why with what became of the item. A
// pick relayed for it stays spent: the reopened ask is newer than it.
func (a answered) takeBack(why error) error {
	revokeHandOn(tmux.New(), os.Stderr, a.item.ID, a.item)
	_, err := a.store.WithJournalActor("dev", "cli").WithJournalDevice(nil).Reopen(a.item.ID, a.item.Text, time.Now())
	if err != nil && !errors.As(err, new(todo.StillDone)) {
		return fmt.Errorf("#%d answered %q and ticked, but %s doesn't know (tell it yourself): %w", a.item.ID, a.item.Answer, a.name, errors.Join(why, fmt.Errorf("opening it again: %w", err)))
	}
	again := ""
	if a.item.Via == todo.ViaManager {
		again = ", its card waits for the user"
	}
	return fmt.Errorf("#%d not answered, it is open again%s: %w", a.item.ID, again, errors.Join(why, err))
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

// showBrief prints the whole brief of open hand-on card id on boss name's list and gives what was shown, for the answer
// to be pinned to; one that hands it on needs the user's yes in a terminal. An empty one for any other item.
func showBrief(c *tmux.Client, in io.Reader, out io.Writer, name string, id int, question, answer string) (*todo.HandOnExpect, error) {
	a, err := answerStore(c, name)
	if err != nil {
		return nil, err
	}
	l, err := a.store.Read(time.Now())
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool {
		return it.ID == id && !it.Done && it.HandOn != nil && (question == "" || it.Text == question)
	})
	if i < 0 {
		return &todo.HandOnExpect{}, nil
	}
	it := l.Items[i]
	picked, err := todo.Pick(it.Options, answer)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "#%d %s\n", it.ID, it.Text)
	printBrief(out, it.HandOn)
	if inbox.IsPicked(picked, inbox.HandItOn) {
		if !hasTerminal() {
			return nil, errors.New("not handed on: that needs your yes in a terminal")
		}
		fmt.Fprintf(out, "Hand it on to %s? [y/N] ", it.HandOn.TargetBoss)
		line, err := bufio.NewReader(in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if yes := strings.ToLower(strings.TrimSpace(line)); yes != "y" && yes != "yes" {
			return nil, fmt.Errorf("not handed on: #%d stays open", id)
		}
	}
	return &todo.HandOnExpect{Revision: cmp.Or(it.HandOn.Revision, 1), BriefSHA256: inbox.ExactSum(it.HandOn.Brief), Options: it.Options}, nil
}

// recordCard counts a hand-on card the user dropped or corrected in dev agent handoffs, as a pick in the manager's
// dialog is; one handed on counts when its work is sent.
func recordCard(c *tmux.Client, it todo.Item) error {
	if it.HandOn == nil || it.Quiet || inbox.IsPicked(it.Answer, inbox.HandItOn) {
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
	kind := inbox.Corrected
	if inbox.IsPicked(it.Answer, inbox.DropIt) {
		kind = inbox.Dropped
	}
	return store.Add(inbox.Handoff{Kind: kind, At: time.Now().Unix(), Line: inbox.FirstLine(it.Text)})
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
	it, err := s.Settle(id, question, pick, why, handOnAsk, time.Now())
	if err != nil {
		return err
	}
	fate, err := b.Place(c, control.RealClock, inbox.AnswerSettled(it.ID, it.Text, it.Answer))
	switch {
	case !fate.Queued:
		return fmt.Errorf("#%d settled with %q and ticked, not sent to %s (tell it yourself): %w", id, it.Answer, name, err)
	case err != nil:
		fmt.Fprintf(stderr, "⚠ dev todo: #%d %s: %v\n", id, fate.Despite(name), err)
	}
	_, err = fmt.Fprintf(out, "#%d settled with %q, %s\n", id, it.Answer, fate.Receipt("received by "+name, name))
	return err
}

func handOnAsk(it todo.Item) bool {
	labels := make([]string, len(it.Options))
	for i, o := range it.Options {
		labels[i] = todo.Split(o).Label
	}
	return inbox.IsHandOn(it.Text, labels)
}

// inManagerPane refuses a run outside the manager's coordinator pane.
func inManagerPane(c *tmux.Client) error {
	_, err := managerSelf(c, "--via manager")
	return err
}
