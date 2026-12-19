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

	"github.com/ppf/dev/internal/agent"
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
		if a.store.BotOn() {
			// Before the pick is spent; the store checks again
			return a, todo.ErrBotAsk
		}
		if picked, undo, err = claim(); err != nil {
			return a, err
		}
	}
	a.store = a.store.WithReason(reason).WithJournalActor("user", via).WithJournalDevice(device)
	if via == todo.ViaManager {
		a.store = a.store.WithJournalDecider(deciderMeta(c, os.Getenv("TMUX_PANE")))
	}
	a.item, err = a.store.AnswerPickWithApproval(id, question, answer, picked, via, before, expect, time.Now(),
		func(it todo.Item) (string, error) { return issueHandOn(c, it) })
	var already todo.Answered
	if errors.As(err, &already) && already.Same {
		// The pick is spent on the user's own answer, given elsewhere: nothing to undo
		return a, err
	}
	if err != nil {
		return a, errors.Join(err, undo(), revokeHandOn(c, a.item))
	}
	resetAutoModeOnUserIntervention(os.Stderr, name, id)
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
// the note can't be kept for that. The exact answered revision is re-verified under the pending lock so a concurrent
// reopen or overrule that already finished cannot be followed by an obsolete answer.
func (a answered) send(c *tmux.Client, note inbox.Note) (inbox.Fate, error) {
	if note.Kind == inbox.Answered && note.AnswerRev == "" {
		note.AnswerRev = inbox.AnswerRev(a.item)
	}
	check := func() (bool, error) { return a.store.AnswerCurrent(a.item, time.Now()) }
	if a.pane != "" {
		fate, err := a.boss.PlaceIf(c, control.RealClock, note, check)
		if errors.Is(err, inbox.ErrSuperseded) {
			return inbox.Fate{}, fmt.Errorf("#%d not sent to %s: %w", a.item.ID, a.name, err)
		}
		if !fate.Queued {
			err = fmt.Errorf("#%d answered %q and ticked, not sent to %s (tell it yourself): %w", a.item.ID, a.item.Answer, a.name, err)
		}
		return fate, err
	}
	if err := inbox.AddPendingNoteIf(a.socket, a.name, note, check); err != nil {
		if errors.Is(err, inbox.ErrSuperseded) {
			return inbox.Fate{}, fmt.Errorf("#%d not kept for %s: %w", a.item.ID, a.name, err)
		}
		return inbox.Fate{}, a.takeBack(fmt.Errorf("not kept for %s's next start: %w", a.name, err))
	}
	// One started meanwhile gets it from its own hooks or previews
	return inbox.Fate{Queued: true, Waits: "it is closed: it gets it at its next start"}, nil
}

// takeBack opens the item again, as why kept its answer from the boss, and returns why with what became of the item. A
// pick relayed for it stays spent: the reopened ask is newer than it.
func (a answered) takeBack(why error) error {
	_, err := a.store.WithJournalActor("dev", "cli").WithJournalDevice(nil).
		ReopenAnswer(a.item, time.Now(), handOnReopened(tmux.New(), os.Stderr))
	if err != nil && !errors.As(err, new(todo.StillDone)) {
		return fmt.Errorf("#%d answered %q and ticked, but %s doesn't know (tell it yourself): %w", a.item.ID, a.item.Answer, a.name, errors.Join(why, fmt.Errorf("opening it again: %w", err)))
	}
	again := ""
	if a.item.Via == todo.ViaManager {
		again = ", its card waits for the user"
	}
	return fmt.Errorf("#%d not answered, it is open again%s: %w", a.item.ID, again, errors.Join(why, err))
}

func issueHandOn(c *tmux.Client, it todo.Item) (string, error) {
	if !inbox.IsPicked(it.Answer, inbox.HandItOn) {
		return "", nil
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return "", err
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return "", err
	}
	appr, err := store.IssueApproval(it.HandOn.TargetBoss, it.HandOn.Brief, it.ID, cmp.Or(it.HandOn.Revision, 1), it.Via, time.Now())
	if err != nil {
		return "", fmt.Errorf("issuing hand-on approval for #%d: %w", it.ID, err)
	}
	return appr.ID, nil
}

func addHandOnApproval(it todo.Item, note *inbox.Note) {
	if it.HandOn != nil && it.HandOn.ApprovalID != "" {
		sha := it.HandOn.BriefSHA256
		if len(sha) > 12 {
			sha = sha[:12]
		}
		note.Text += fmt.Sprintf(" [approval:%s target:%s sha:%s]", it.HandOn.ApprovalID, it.HandOn.TargetBoss, sha)
	}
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
// (todo.Store.SettleWithRule; requires all four structured reason fields) and sends the boss the
// note; only from the manager's coordinator pane.
func settleAsk(c *tmux.Client, out, stderr io.Writer, name string, id int, question, pick string, reason todo.DecisionReason, ruleNum int) error {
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
	agentKind, model := deciderMeta(c, os.Getenv("TMUX_PANE"))
	it, err := s.WithJournalDecider(agentKind, model).SettleWithRule(id, question, pick, reason, ruleNum, handOnAsk, time.Now())
	if err != nil {
		return err
	}
	ruleID := 0
	if it.Decided != nil && it.Decided.Rule != nil {
		ruleID = it.Decided.Rule.ID
	}
	check := func() (bool, error) { return s.AnswerCurrent(it, time.Now()) }
	note := inbox.AnswerSettledByRule(it.ID, it.Text, it.Answer, ruleID)
	note.AnswerRev = inbox.AnswerRev(it)
	fate, err := b.PlaceIf(c, control.RealClock, note, check)
	switch {
	case errors.Is(err, inbox.ErrSuperseded):
		return fmt.Errorf("#%d settlement not sent to %s: %w", id, name, err)
	case !fate.Queued:
		return fmt.Errorf("#%d settled with %q and ticked, not sent to %s (tell it yourself): %w", id, it.Answer, name, err)
	case err != nil:
		fmt.Fprintf(stderr, "⚠ dev todo: #%d %s: %v\n", id, fate.Despite(name), err)
	}
	byRule := ""
	if ruleID > 0 {
		byRule = fmt.Sprintf(" (rule #%d)", ruleID)
	}
	_, err = fmt.Fprintf(out, "#%d settled%s with %q, %s\n", id, byRule, it.Answer, fate.Receipt("received by "+name, name))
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

// readChatManagerPane checks that pane is a Claude- or agy-backed manager (refusing codex and other non-Claude
// agents) and returns its transcript path, conversation ID, and whether it runs on agy (which permits --chat ONLY
// for authenticated /manager page messages with per-delivery correlation).
func readChatManagerPane(c *tmux.Client, pane, flag string) (transcript, convID string, isAgy bool, err error) {
	if codexMgr, cerr := isCodexManagerHandoffPane(c, pane); cerr != nil {
		return "", "", false, cerr
	} else if codexMgr {
		return "", "", false, fmt.Errorf("%s: unavailable on %s (Claude transcript provenance doesn't apply): the card stays open", flag, agent.Codex)
	}
	isAgyPane := inbox.IsAgyManagerPane(c, pane)
	rawPane, err := c.Run("display-message", "-p", "-t", pane, "#{@agent_transcript}\x1f#{@agent_session}\x1f#{@agent_cmd}\x1f#{pane_current_command}\x1f#{"+inbox.OptAgyPrompt+"}\x1f#{"+inbox.OptAgyInit+"}")
	if err != nil {
		return "", "", false, err
	}
	fields := strings.Split(strings.TrimSuffix(rawPane, "\n"), "\x1f")
	field := func(i int) string {
		if i < len(fields) {
			return strings.TrimSpace(fields[i])
		}
		return ""
	}
	transcript, convID = field(0), field(1)
	agentCmd, paneCmd, agyPrompt, agyInit := field(2), field(3), field(4), field(5)
	nonClaude := nonClaudeManagerKind(agentCmd, paneCmd, agyPrompt, agyInit, os.Getenv(agent.MarkerEnv))
	if nonClaude == "" && isAgyPane {
		nonClaude = agent.Agy
	}
	if nonClaude != "" && nonClaude != agent.Agy {
		return "", "", false, fmt.Errorf("%s: unavailable on %s (Claude transcript provenance doesn't apply): the card stays open", flag, nonClaude)
	}
	return transcript, convID, nonClaude == agent.Agy, nil
}

// chatAfterReadyHook is a test-only hook invoked right after Ready() succeeds before AnswerChat writes to disk,
// allowing deterministic tests of concurrent transcript appends during the write window.
var chatAfterReadyHook func()

// answerFromChat closes open ask id on boss name's list from the user's latest provenance-verified message in manager
// chat (--via manager --chat '<quoted words>'), enforcing every #736 guard, commit-boundary revalidation, durable
// cross-restart claims, page submission timestamp bounds, and retryable handoff delivery.
func answerFromChat(c *tmux.Client, out, stderr io.Writer, name string, id int, question, answerArg, quoted string) error {
	manager, err := managerSelf(c, "--via manager")
	if err != nil {
		return err
	}
	pane := os.Getenv("TMUX_PANE")
	transcript, convID, isAgy, err := readChatManagerPane(c, pane, "--chat")
	if err != nil {
		return err
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return err
	}
	// Snapshot user-sends and manager prompt count BEFORE reading the transcript so any page withdrawal or terminal
	// prompt recorded during or after the transcript read is caught before committing card closure.
	commitSnap, err := inbox.SnapshotCommitOrder(socket, convID, manager.Box)
	if err != nil {
		return err
	}

	var msg inbox.Go
	if isAgy {
		msg, err = inbox.LatestAgyChatAnswer(transcript, convID, quoted)
	} else {
		msg, err = inbox.LatestChatAnswer(transcript, quoted)
	}
	if err != nil {
		return err
	}

	a, err := answerStore(c, name)
	if errors.Is(err, inbox.ErrNotBoss) {
		return fmt.Errorf("%w: --chat closes only an open ask on a boss's list, never a permission prompt or dialog", err)
	}
	if err != nil {
		return err
	}
	if a.store.BotOn() {
		return todo.ErrBotAsk
	}
	hstore, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return err
	}

	now := time.Now()
	orig, ok, err := a.store.OpenItem(id, now)
	if err != nil {
		return err
	}
	if !ok {
		// Recoverable, idempotent retry when an earlier attempt closed the card (persisted in Item.ChatDelivery or a
		// Pending handoff record) and boss delivery or handoff persistence failed, without spending another message.
		if was, found, aerr := a.store.AnsweredItem(id, question, now); aerr == nil && found && was.Via == todo.ViaManager && was.ViaChannel != "" {
			wantAns, pickErr := todo.Pick(was.Options, answerArg)
			expectedLine := fmt.Sprintf("#%d %s: %s", was.ID, inbox.FirstLine(was.Text), was.Answer)
			if pickErr == nil && wantAns == was.Answer {
				// The same message again after its answer was handed on (a retry that lost the race, or a repeat): nothing
				// is left to send, and "the card stays open" would be false. Delivered says queued, not read by the boss.
				if was.ChatDelivery != nil && was.ChatDelivery.Delivered && was.ChatDelivery.MsgUUID == msg.UUID {
					fmt.Fprintf(out, "#%d was answered (via %s) by this message already: not sent to %s again\n", id, was.ChatDelivery.Channel, name)
					return nil
				}
				var retryQuote, retrySource, retryPageID string
				recoverable := false
				if was.ChatDelivery != nil && !was.ChatDelivery.Delivered && was.ChatDelivery.MsgUUID == msg.UUID {
					recoverable = true
					retryQuote, retrySource, retryPageID = was.ChatDelivery.Quote, was.ChatDelivery.Channel, was.ChatDelivery.PageMsgID
				} else if pendingH, hasPending, herr := hstore.FindPendingChatAnswer(name, expectedLine, msg.UUID); herr == nil && hasPending {
					recoverable = true
					retryQuote, retrySource, retryPageID = pendingH.Go, pendingH.Source, pendingH.PageMsgID
				}
				if recoverable {
					var receipt string
					if name == inbox.Manager {
						receipt = "closed on " + name + "'s list"
					} else {
						deliveryID := fmt.Sprintf("chat-answer:%s:%s:%d", msg.UUID, name, was.ID)
						a.item = was
						note := inbox.AnswerChatDelivery(was.ID, was.Text, was.Answer, retryQuote, retrySource, deliveryID)
						fate, _, sendErr := inbox.DeliverOnce(socket, name, a.boss.Box.Session(), deliveryID, func() (inbox.Fate, error) {
							return a.send(c, note)
						})
						switch {
						case !fate.Queued:
							return sendErr
						case sendErr != nil:
							fmt.Fprintf(stderr, "⚠ dev todo: #%d %s: %v\n", id, fate.Despite(name), sendErr)
						}
						receipt = fate.Receipt("received by "+name, name)
					}
					if _, herr := hstore.EnsureChatAnswer(inbox.Handoff{
						Kind:      inbox.ChatAnswer,
						At:        now.Unix(),
						Boss:      name,
						Line:      expectedLine,
						Go:        retryQuote,
						Source:    retrySource,
						MsgUUID:   msg.UUID,
						PageMsgID: retryPageID,
					}, true); herr != nil {
						fmt.Fprintf(stderr, "⚠ dev todo: #%d not recorded in dev agent handoffs: %v\n", id, herr)
					} else if merr := a.store.MarkChatDelivered(was.ID, was.Text, msg.UUID, now); merr != nil {
						fmt.Fprintf(stderr, "⚠ dev todo: #%d delivery mark not updated: %v\n", id, merr)
					}
					fmt.Fprintf(out, "#%d answered (via %s), %s\n", id, retrySource, receipt)
					return nil
				}
			}
		}
		return fmt.Errorf("--chat: no open item %d on %s: the card stays open", id, name)
	}
	checkPolicy := func() error {
		policy, _, perr := hstore.EffectivePolicy(now)
		if perr != nil {
			return fmt.Errorf("--chat: %w", perr)
		}
		if policy.RequireCards {
			reason := policy.Reason
			if reason == "" {
				reason = "cards required"
			}
			return fmt.Errorf("--chat: selective card-skipping is disabled (%s): the card stays open", reason)
		}
		return nil
	}
	if err := checkPolicy(); err != nil {
		return err
	}
	switch {
	case orig.Text != question:
		return fmt.Errorf("item %d changed since it was opened: it reads %q now, not %q: the card stays open", id, orig.Text, question)
	case !todo.Own(orig.On, orig.Session, name):
		return fmt.Errorf("item %d is on %s, not the user's to answer", id, orig.On)
	case len(orig.Options) == 0:
		return fmt.Errorf("item %d is no question (dev todo ask): tick it with dev todo done", id)
	case orig.HandOn != nil || handOnAsk(orig):
		return todo.ErrHandOnRelay
	case orig.ClearOffer:
		return fmt.Errorf("item %d offers to clear the manager: the user answers it on the board", id)
	case orig.Type == "":
		return fmt.Errorf("item %d has no decision --type (unclassified cards stay on their card): the card stays open", id)
	case !todo.ChatEligibleType(orig.Type):
		return fmt.Errorf("item %d (%s) cannot be closed from chat: the card stays open", id, orig.Type)
	case strings.HasPrefix(strings.ToLower(strings.TrimSpace(orig.Text)), "permission:"):
		return fmt.Errorf("item %d is a permission prompt: the card stays open", id)
	case orig.Added == 0:
		return fmt.Errorf("item %d has no time added (an older dev's): the user answers it", id)
	case orig.Added >= msg.At.Unix() || (orig.Asked != 0 && orig.Asked >= msg.At.Unix()):
		return fmt.Errorf("item %d was opened or edited at or after the user's message: the card stays open", id)
	}

	allLists, err := todo.All(c, now, nil, true, false)
	if err != nil {
		return fmt.Errorf("--chat: checking open lists for card number collisions: %w", err)
	}
	var colliders, allBosses []string
	var otherOpenIDs []int
	seenOtherID := map[int]bool{}
	for _, bl := range allLists {
		allBosses = append(allBosses, bl.Boss)
		if bl.Err != nil {
			if bl.Boss != name {
				colliders = append(colliders, "")
			}
			continue
		}
		for _, item := range bl.Items {
			if item.Done {
				continue
			}
			if item.ID != id && !seenOtherID[item.ID] {
				seenOtherID[item.ID] = true
				otherOpenIDs = append(otherOpenIDs, item.ID)
			}
			if bl.Boss != name && item.ID == id {
				colliders = append(colliders, bl.Boss)
			}
		}
	}

	resolved, verifiedQuote, err := inbox.VerifyChatAnswer(inbox.ChatVerifyInput{
		RawText:      msg.RawText,
		TargetBoss:   name,
		CardID:       id,
		Options:      orig.Options,
		CardType:     orig.Type,
		AnswerArg:    answerArg,
		Quoted:       quoted,
		Colliders:    colliders,
		AllBosses:    allBosses,
		OtherOpenIDs: otherOpenIDs,
	})
	if err != nil {
		return err
	}

	baseUUID := msg.UUID
	// Pre-upgrade replay check: consult existing handoffs records even if manager session was recreated across an upgrade.
	if spent, herr := hstore.HasSpentMessage(baseUUID, name, false); herr != nil {
		return fmt.Errorf("--chat: %w", herr)
	} else if spent {
		return errors.New("--chat: the user's latest message was already used: the card stays open")
	}

	effectiveBefore := msg.At.Unix()
	var pageMsgID, pageToken string
	if isAgy || msg.Source != inbox.SourceSuggestion {
		rec, tok, perr := inbox.ClaimPageUserSend(socket, inbox.PageMatchInput{
			ConversationID:         convID,
			RawText:                msg.RawText,
			CleanedText:            msg.Text,
			BaseUUID:               baseUUID,
			MsgAt:                  msg.At,
			HasImage:               msg.HasImage,
			Offset:                 msg.Offset,
			PrevHumanOffset:        msg.PrevHumanOffset,
			PriorHumans:            msg.PriorHumans,
			PageNonce:              msg.PageNonce,
			RequirePageCorrelation: isAgy,
		})
		if perr != nil {
			return fmt.Errorf("--chat: %w: the card stays open", perr)
		}
		if rec != nil {
			msg.Source = inbox.SourcePage
			msg.PageMsgID = rec.ClientMsgID
			msg.PageDevice = rec.DeviceID
			pageMsgID, pageToken = rec.ClientMsgID, tok
			if rec.At <= 0 {
				_ = inbox.UnclaimPageUserSend(socket, pageMsgID, baseUUID, pageToken)
				return errors.New("--chat: page send record has no submission timestamp: the card stays open")
			}
			if rec.At < effectiveBefore {
				effectiveBefore = rec.At
			}
		} else if isAgy {
			return errors.New("--chat: on agy only authenticated /manager page messages can close a card (no matching /manager send for this turn): the card stays open")
		}
	}
	unclaimPage := func() error {
		if pageMsgID == "" || pageToken == "" {
			return nil
		}
		return inbox.UnclaimPageUserSend(socket, pageMsgID, baseUUID, pageToken)
	}
	if orig.Added >= effectiveBefore || (orig.Asked != 0 && orig.Asked >= effectiveBefore) {
		return errors.Join(fmt.Errorf("item %d was opened or edited at or after the user's submission: the card stays open", id), unclaimPage())
	}

	durableBox, err := inbox.OpenMessageClaims()
	if err != nil {
		return errors.Join(fmt.Errorf("--chat: %w", err), unclaimPage())
	}
	// Check both raw baseUUID (for pre-upgrade migrated session GoSpent) and conversation-scoped key.
	if convID != "" {
		if err := durableBox.ClaimChatAnswerForever(msg); err != nil {
			return errors.Join(fmt.Errorf("--chat: %w", err), unclaimPage())
		}
		_ = durableBox.UnclaimGo(msg)
	}
	durableGo := msg
	durableGo.UUID = inbox.DurableClaimKey(convID, baseUUID)
	if err := durableBox.ClaimChatAnswerForever(durableGo); err != nil {
		return errors.Join(fmt.Errorf("--chat: %w", err), unclaimPage())
	}
	if err := manager.Box.ClaimChatAnswer(msg); err != nil {
		return errors.Join(fmt.Errorf("--chat: %w", err), durableBox.UnclaimGo(durableGo), unclaimPage())
	}
	undo := func() error {
		return errors.Join(manager.Box.UnclaimGo(msg), durableBox.UnclaimGo(durableGo), unclaimPage())
	}

	// Serialize card closure against concurrent /manager page submissions and terminal UserPromptSubmit hooks
	// (strict lock order: user-sends -> manager.Box -> todo store), revalidating latest input both immediately before
	// and immediately after the list write while still holding all locks.
	var it todo.Item
	a.store = a.store.WithJournalActor("user", todo.ViaManager).WithJournalDecider(deciderMeta(c, pane))
	bounds := inbox.CommitBounds{Offset: msg.Offset, MsgAt: msg.At, ClaimedPageMsgID: pageMsgID}
	commitErr := inbox.WithCommitOrder(socket, convID, manager.Box, commitSnap, bounds, func(verifyNoNewerInput func() error) error {
		checkLatest := func() error {
			if err := verifyNoNewerInput(); err != nil {
				return err
			}
			curTranscript, curConvID, curIsAgy, rerr := readChatManagerPane(c, pane, "--chat")
			if rerr != nil {
				return rerr
			}
			if curTranscript != transcript || curConvID != convID || curIsAgy != isAgy {
				return errors.New("--chat: manager conversation changed before closing the card: the card stays open")
			}
			var latest inbox.Go
			var lerr error
			if curIsAgy {
				latest, lerr = inbox.LatestAgyChatAnswer(curTranscript, curConvID, quoted)
			} else {
				latest, lerr = inbox.LatestChatAnswer(curTranscript, quoted)
			}
			if lerr != nil {
				return fmt.Errorf("--chat: latest message changed before closing the card: %w", lerr)
			}
			if latest.UUID != baseUUID || latest.Offset != msg.Offset || latest.RawText != msg.RawText || latest.PageNonce != msg.PageNonce {
				return errors.New("--chat: a newer message arrived before closing the card: the card stays open")
			}
			return nil
		}
		ready := func() error {
			if err := checkLatest(); err != nil {
				return err
			}
			if err := checkPolicy(); err != nil {
				return err
			}
			if chatAfterReadyHook != nil {
				chatAfterReadyHook()
			}
			return nil
		}
		var aerr error
		it, aerr = a.store.AnswerChat(id, todo.ChatAnswer{
			Question:    question,
			Answer:      resolved,
			Quote:       verifiedQuote,
			Channel:     msg.Source,
			MsgUUID:     baseUUID,
			PageMsgID:   pageMsgID,
			Before:      effectiveBefore,
			ExpectAdded: orig.Added,
			ExpectOpts:  slices.Clone(orig.Options),
			HandOn:      handOnAsk,
			Ready:       ready,
			AfterCommit: checkLatest,
		}, now)
		return aerr
	})
	var already todo.Answered
	if errors.As(commitErr, &already) && already.Same {
		fmt.Fprintf(out, "#%d not sent to %s: %v\n", id, name, already)
		return nil
	}
	if commitErr != nil {
		return errors.Join(commitErr, undo())
	}
	resetAutoModeOnUserIntervention(stderr, name, id)
	a.item = it

	// Record handoff idempotently (recoverable even if this fails, because Item.ChatDelivery was persisted atomically).
	hEntry := inbox.Handoff{
		Kind:      inbox.ChatAnswer,
		At:        now.Unix(),
		Boss:      name,
		Line:      fmt.Sprintf("#%d %s: %s", it.ID, inbox.FirstLine(it.Text), it.Answer),
		Go:        verifiedQuote,
		Source:    msg.Source,
		MsgUUID:   baseUUID,
		PageMsgID: pageMsgID,
	}
	savedHandoff, herr := hstore.EnsureChatAnswer(hEntry, name == inbox.Manager)
	if herr != nil {
		fmt.Fprintf(stderr, "⚠ dev todo: #%d not recorded in dev agent handoffs: %v\n", id, herr)
	}

	var receipt string
	if name == inbox.Manager {
		if herr == nil {
			if merr := a.store.MarkChatDelivered(it.ID, it.Text, baseUUID, now); merr != nil {
				fmt.Fprintf(stderr, "⚠ dev todo: #%d delivery mark not updated: %v\n", id, merr)
			}
		}
		receipt = "closed on " + name + "'s list"
	} else {
		deliveryID := fmt.Sprintf("chat-answer:%s:%s:%d", baseUUID, name, it.ID)
		note := inbox.AnswerChatDelivery(it.ID, it.Text, it.Answer, verifiedQuote, msg.Source, deliveryID)
		fate, _, sendErr := inbox.DeliverOnce(socket, name, a.boss.Box.Session(), deliveryID, func() (inbox.Fate, error) {
			return a.send(c, note)
		})
		switch {
		case !fate.Queued:
			if a.pane == "" && herr == nil {
				_ = hstore.Drop(savedHandoff)
			}
			return sendErr
		case sendErr != nil:
			fmt.Fprintf(stderr, "⚠ dev todo: #%d %s: %v\n", id, fate.Despite(name), sendErr)
		}
		// Only mark the card delivered once the handoff record is durably finalized; if handoff persistence fails,
		// ChatDelivery.Delivered stays false so a retry can recover the missing handoff without duplicating boss delivery.
		if _, serr := hstore.EnsureChatAnswer(hEntry, true); serr != nil {
			fmt.Fprintf(stderr, "⚠ dev todo: #%d handoff still marked pending: %v\n", id, serr)
		} else if merr := a.store.MarkChatDelivered(it.ID, it.Text, baseUUID, now); merr != nil {
			fmt.Fprintf(stderr, "⚠ dev todo: #%d delivery mark not updated: %v\n", id, merr)
		}
		receipt = fate.Receipt("received by "+name, name)
	}

	fmt.Fprintf(out, "#%d answered (via %s), %s\n", id, msg.Source, receipt)
	return nil
}
