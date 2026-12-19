package inbox

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// sessionView is what finding a session's inbox reads.
type sessionView struct {
	ID      string `tmux:"session_id"`
	Created string `tmux:"session_created"`
	Name    string `tmux:"session_name"`
	Herd    string `tmux:"@dev_herd"`
	Off     string `tmux:"@dev_boss_inbox"`
	Socket  string `tmux:"socket_path"`
}

func view(c *tmux.Client, target string) (sessionView, error) {
	return tmux.Display[sessionView](c, target)
}

// Boss is a boss session, its inbox on unless got by Coordinator or bossOf with inboxOff.
type Boss struct {
	Name string
	Box  Box
	// socket is its tmux server's, for its pending notes
	socket string
}

// boss is the boss in v, ok=false when v isn't one or its inbox is off.
func (v sessionView) boss() (Boss, bool, error) {
	if v.Herd == "" || v.Off == "off" {
		return Boss{}, false, nil
	}
	sessionKey := ""
	if v.ID != "" && v.Created != "" {
		sessionKey = v.ID + "-" + v.Created
	}
	if v.Name == Manager && v.Socket != "" && sessionKey != "" {
		if err := carryPriorManager(v.Socket, sessionKey); err != nil {
			return Boss{}, false, err
		}
	}
	box, err := Open(v.Socket, sessionKey)
	box.manager = v.Name == Manager
	return Boss{Name: v.Name, Box: box, socket: v.Socket}, err == nil, err
}

// workerView is a worker pane as BossOf reads it.
type workerView struct {
	StartedBy  string `tmux:"@dev_started_by"`
	Session    string `tmux:"session_name"`
	Since      string `tmux:"@agent_since"`
	WaitingFor string `tmux:"@agent_waiting_for"`
	Question   string `tmux:"@agent_question"`
	Outside    string `tmux:"@dev_started_outside"`
	Herd       string `tmux:"@dev_herd"` // set when the worker is itself a boss
	Answers    string `tmux:"@dev_user_answers"`
}

// BossOf is the boss that started pane's session (@dev_started_by), or the manager for an open non-manager boss whose
// inbox isn't off, and the worker pane itself.
func BossOf(c *tmux.Client, pane string) (b Boss, w workerView, ok bool, err error) {
	return bossOf(c, pane, false)
}

// bossOf is BossOf; with inboxOff it gives a boss whose inbox is off too.
func bossOf(c *tmux.Client, pane string, inboxOff bool) (b Boss, w workerView, ok bool, err error) {
	w, err = tmux.Display[workerView](c, pane)
	if err != nil {
		return Boss{}, w, false, err
	}
	target := w.StartedBy
	if target == "" {
		if w.Herd == "" || w.Session == Manager {
			return Boss{}, w, false, nil
		}
		if off, err := bossInboxOff(c, pane); err != nil || off {
			return Boss{}, w, false, err
		}
		target = Manager
	}
	if !sidebar.IsSessionID(target) {
		target = tmux.SessionTarget(target)
	}
	v, err := view(c, target)
	if err != nil {
		if strings.Contains(err.Error(), "can't find session") {
			// The boss is gone; its workers outlive it
			return Boss{}, w, false, nil
		}
		return Boss{}, w, false, err
	}
	if inboxOff {
		v.Off = ""
	}
	if w.StartedBy == "" && v.Name != Manager {
		return Boss{}, w, false, nil
	}
	b, ok, err = v.boss()
	return b, w, ok, err
}

// bossInboxOff reports whether target's boss session opted out of supervision via @dev_boss_inbox=off.
func bossInboxOff(c *tmux.Client, target string) (bool, error) {
	v, err := view(c, target)
	if err != nil {
		if strings.Contains(err.Error(), "can't find session") {
			return false, nil
		}
		return false, err
	}
	return v.Off == "off", nil
}

// Self is the boss whose own pane (the coordinator) pane is, ok=false for any other pane.
func Self(c *tmux.Client, pane string) (Boss, bool, error) {
	return self(c, pane, false)
}

// Coordinator is Self with the boss's inbox on or off, for the user's prompts (Arrived) kept either way.
func Coordinator(c *tmux.Client, pane string) (Boss, bool, error) {
	return self(c, pane, true)
}

func self(c *tmux.Client, pane string, inboxOff bool) (Boss, bool, error) {
	v, err := view(c, pane)
	if err != nil {
		return Boss{}, false, err
	}
	if inboxOff {
		v.Off = ""
	}
	b, ok, err := v.boss()
	if !ok || err != nil {
		return b, ok, err
	}
	a, err := control.Resolve(c, b.Name)
	if err != nil {
		return Boss{}, false, err
	}
	if a.Pane != pane {
		// The previews pane runs in the boss too
		return Boss{}, false, nil
	}
	return b, true, nil
}

// InputEmpty reports whether Claude's input box in capture (capture-pane -p -e) is empty: nothing in it but Claude
// Code's own dim text (screen.InputBox). Anything it doesn't recognise counts as not empty, so a paste never joins a draft.
func InputEmpty(capture string) bool {
	in, ok := screen.InputBox(capture)
	return ok && in.Empty()
}

// Deliver hands boss's pending notes to its coordinator as one prompt: sent over Claude's messaging socket, or queued
// to Codex (sendCodex), when send takes them, else pasted into its pane, only while the coordinator is idle with an
// empty input box, at most once per pasteGap. A batch that can't be pasted goes back to the inbox. A sent batch the
// coordinator hasn't shown flightTimeout into a rest goes back too (Expire), for the paste (left with only quiet notes:
// for its next turn), and is reported; one queued to Codex is queued again first (ExpireCodex). A coordinator a rate
// limit (a boss under a boss, OptResumeAt) or a model outage (optOutageAt) stopped gets none while its resume is ahead
// (resumeAhead): its resume prompt's hook hands them over. Only due notes start a delivery (Box.Due), which takes all
// that wait.
// First the notes that no longer hold go (withdrawStale); a failed lookup is reported, its note
// still sent.
func Deliver(c *tmux.Client, clk control.Clock, b Boss) error {
	werr := b.withdrawStale(c, clk.Now())
	_, lookup, err := deliver(c, clk, b)
	return errors.Join(err, lookup, werr)
}

// sameSession reports whether pane still belongs to the exact tmux session instance owning b.Box.
// A non-session box (b.Box.session == "") is unconstrained.
func sameSession(c *tmux.Client, pane string, b Boss) (bool, error) {
	if b.Box.session == "" {
		return true, nil
	}
	v, err := view(c, pane)
	if err != nil {
		if strings.Contains(err.Error(), "can't find pane") || strings.Contains(err.Error(), "can't find session") {
			return false, nil
		}
		return false, err
	}
	if v.ID == "" || v.Created == "" || v.ID+"-"+v.Created != b.Box.session {
		return false, nil
	}
	if b.socket != "" && v.Socket != "" && v.Socket != b.socket {
		return false, nil
	}
	return true, nil
}

// admit runs add, which writes to b's inbox. The manager's goes under the activity lock, so its auto-close sees what add
// wrote or has ended it before: gone reports that, add not run, and the note is for its pending queue.
func (b Boss) admit(c *tmux.Client, add func() error) (gone bool, err error) {
	if b.Name != Manager {
		return false, add()
	}
	err = b.underActivity(func() error {
		if gone = b.gone(c); gone {
			return nil
		}
		return add()
	})
	return gone, err
}

// gone reports that b's session ended since b was looked up; on doubt false.
func (b Boss) gone(c *tmux.Client) bool {
	if c == nil || b.Name == "" || b.Box.session == "" {
		return false
	}
	same, err := sameSession(c, tmux.SessionTarget(b.Name), b)
	// Its server ends with it when it was the last session
	return tmux.IsNoServer(err) || err == nil && !same
}

// underActivity runs fn under the activity lock when b is the manager.
func (b Boss) underActivity(fn func() error) error {
	if b.Name != Manager {
		return fn()
	}
	return managerwake.WithActivityLock(b.socket, fn)
}

// deliver is Deliver without withdrawStale; collecting reports a resting coordinator whose notes wait for more
// (collectWindow), or are all quiet; lookup is a failed WithdrawTicked of a batch that goes again, no failed delivery.
func deliver(c *tmux.Client, clk control.Clock, b Boss) (collecting bool, lookup, err error) {
	a, err := control.Resolve(c, b.Name)
	if err != nil {
		return false, nil, err
	}
	// Bind delivery to the exact session instance that owns b.Box: if the boss was replaced, let the
	// replacement's pull deliver its single copy from pending instead of flushing the old session's box.
	if same, err := sameSession(c, a.Pane, b); !same || err != nil {
		return false, nil, err
	}
	if held, err := resumeAhead(c, a.Pane, clk.Now()); held || err != nil {
		return false, nil, err
	}
	if _, _, held, err := clearing(c, a.Pane); held || err != nil {
		return false, nil, err
	}
	ready := func() (bool, error) {
		st, err := control.ReadChecked(c, a.Pane)
		if err != nil {
			return false, err
		}
		if !resting(st.Trusted(), st.WaitingFor) {
			return false, nil
		}
		capture, err := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
		if a.Label == "Codex" {
			return err == nil && screen.CodexIdle(capture), err
		}
		if a.Label == "Agy" {
			return err == nil && screen.AgyInputEmpty(capture), err
		}
		return err == nil && InputEmpty(capture), err
	}
	st, err := control.ReadChecked(c, a.Pane)
	if err != nil {
		return false, nil, err
	}
	var rest time.Time
	if resting(st.Trusted(), st.WaitingFor) {
		rest = time.Unix(unix(st.Since), 0)
	}
	// Before what came since
	unheld, err := b.Box.unhold()
	if err != nil {
		return false, nil, err
	}
	late, err := b.Box.expireHeld(clk.Now(), rest)
	if err != nil {
		return false, nil, err
	}
	unheld = unheld || late
	pasted, err := b.Box.pasting()
	if err != nil {
		return false, nil, err
	}
	var expired bool
	var droppedExpired []Note
	var lost string
	switch {
	case pasted:
		expired, droppedExpired, err = b.Box.expireWithDropped(clk.Now(), rest)
		lost = fmt.Sprintf("the pasted batch went unshown %s into a rest", flightTimeout)
	case a.Label == "Codex":
		expired, droppedExpired, err = b.Box.expireCodexWithDropped(clk.Now(), rest, b.inRollout(c, a.Pane))
		lost = fmt.Sprintf("the batch queued to Codex %d times went unshown %s into its rests each time", maxSends, flightTimeout)
	default:
		expired, droppedExpired, err = b.Box.expireWithDropped(clk.Now(), rest)
		lost = fmt.Sprintf("the batch sent over Claude's messaging socket went unshown %s into a rest", flightTimeout)
	}
	var dropPendingErr, reportExpiredErr error
	if len(droppedExpired) > 0 {
		dropPendingErr = b.dropPendingKeys(noteKeys(droppedExpired))
		reportExpiredErr = b.reportUnconfirmedApprovals(c, clk, droppedExpired)
	}
	var resend bool
	var resendErr error
	if err == nil {
		resend, resendErr = b.Box.resending()
	}
	var expiredErr error
	if expired || resend || unheld {
		// Its notes go again: what the user was on may have ticked since
		lookup = b.withdrawStale(c, clk.Now())
	}
	if expired || len(droppedExpired) > 0 {
		s, lerr := b.Box.locked()
		if len(droppedExpired) == 0 {
			next := "pasting it"
			if lerr == nil && !s.awake() {
				next = "kept for its next turn"
			}
			expiredErr = errors.Join(fmt.Errorf("inbox: %s: %s", lost, next), lerr)
		} else {
			if a.Label == "Codex" && !expired {
				lost = fmt.Sprintf("the batch queued to Codex went unshown %s into a rest", flightTimeout)
			}
			droppedMsg := fmt.Sprintf("%d approved order(s) dropped (delivery not confirmed, not sent again)", len(droppedExpired))
			var next string
			switch {
			case lerr == nil && a.Label == "Codex" && resend:
				next = "resending remaining notes; " + droppedMsg
			case lerr == nil && s.PasteNext && s.awake():
				next = "pasting remaining notes; " + droppedMsg
			case lerr == nil && s.PasteNext && len(s.Notes) > 0:
				next = "remaining notes kept for its next turn; " + droppedMsg
			default:
				next = droppedMsg
			}
			expiredErr = errors.Join(fmt.Errorf("inbox: %s: %s", lost, next), lerr)
		}
	}
	expiredErr = errors.Join(expiredErr, dropPendingErr, reportExpiredErr)
	if err != nil || resendErr != nil {
		return false, lookup, errors.Join(err, resendErr, expiredErr)
	}
	hold := !rest.IsZero()
	if due, err := b.Box.Due(clk.Now(), hold); !due || err != nil {
		return hold && err == nil, lookup, errors.Join(expiredErr, err)
	}
	if b.Name == Manager {
		dispatch, err := b.Box.lockDispatch()
		if errors.Is(err, errDayBusy) {
			return true, lookup, expiredErr
		}
		if err != nil {
			return false, lookup, errors.Join(expiredErr, err)
		}
		defer func() { _ = dispatch.Close() }()
		if same, err := sameSession(c, a.Pane, b); !same || err != nil {
			return false, lookup, errors.Join(expiredErr, err)
		}
	}
	done, sendErr := send(c, clk, b, a, hold)
	if done {
		return false, lookup, errors.Join(expiredErr, sendErr)
	}
	sendErr = errors.Join(expiredErr, sendErr)
	if ok, err := ready(); !ok || err != nil {
		return false, lookup, errors.Join(sendErr, err)
	}
	// ready: it rests now, even if it worked at the first read
	bt, err := b.Box.TakeForPaste(clk.Now(), true)
	if err != nil || len(bt.Notes) == 0 {
		return false, lookup, errors.Join(sendErr, err)
	}
	bt, droppedIDs, droppedAny, ferr := b.filterStoppedBatch(bt)
	if ferr != nil {
		return false, lookup, errors.Join(sendErr, ferr, b.Box.Restore(bt))
	}
	if droppedAny {
		confirmStoppedHandoffs(b.socket, droppedIDs)
		if empty, ferr := b.finishEmptyOrQuiet(bt, true); empty || ferr != nil {
			return false, lookup, errors.Join(sendErr, ferr)
		}
	}
	for range len(bt.Notes) + 1 {
		// The user may have started typing while the inbox was locked
		ok, err := ready()
		if !ok || err != nil {
			return false, lookup, errors.Join(sendErr, err, b.Box.Restore(bt))
		}
		hids := BatchHandoffIDs(bt)
		if len(hids) > 0 {
			if curP, pok := readPanePrompts(c, a.Pane); pok {
				MarkBossActiveHandoffs(c, a.Pane, hids, curP+1)
			}
		}
		aids := BatchApprovalIDs(bt)
		var attempted bool
		var transportErr error
		pasteClient := c
		if len(aids) > 0 {
			pasteClient = c.WithTimeout(approvalTmuxTimeout)
		}
		blocked, perr := b.withBatchApprovals(bt, clk.Now, func() (bool, error) {
			_, transportErr = control.Prompt(pasteClient, clk, a.Pane, bt.String())
			attempted = !control.NotSent(transportErr)
			return attempted, transportErr
		})
		if len(blocked) > 0 {
			if len(hids) > 0 {
				ClearBossActiveHandoff(c, a.Pane)
			}
			var unconfirmed []Note
			var derr error
			bt, unconfirmed, derr = b.dropBlockedApprovals(bt, blocked)
			rerr := b.reportUnconfirmedApprovals(c, clk, unconfirmed)
			if derr != nil {
				return false, lookup, errors.Join(sendErr, derr, rerr, b.Box.Restore(bt))
			}
			if empty, ferr := b.finishEmptyOrQuiet(bt, true); empty || ferr != nil {
				return false, lookup, errors.Join(sendErr, rerr, ferr)
			}
			sendErr = errors.Join(sendErr, rerr)
			continue
		}
		if perr != nil {
			if len(aids) > 0 && attempted && transportErr == nil {
				var gerr error
				if bt.id != "" {
					gerr = b.Box.got(bt.id)
				}
				return false, lookup, errors.Join(sendErr, perr, gerr)
			}
			if len(hids) > 0 {
				ClearBossActiveHandoff(c, a.Pane)
			}
			if len(aids) > 0 && attempted {
				// Unknown paste outcome: SentAt is stamped; never retry approval-gated notes.
				dropped, _, rerr := b.Box.restoreBatchWithoutApprovals(bt)
				return false, lookup, errors.Join(sendErr, perr, rerr, b.dropPendingKeys(noteKeys(dropped)), b.reportUnconfirmedApprovals(c, clk, dropped))
			}
			return false, lookup, errors.Join(sendErr, perr, b.Box.Restore(bt))
		}
		if bt.id != "" {
			perr = b.Box.got(bt.id)
		}
		return false, lookup, errors.Join(sendErr, perr)
	}
	return false, lookup, errors.Join(sendErr, errors.New("inbox: approval filter loop exhausted"), b.Box.Restore(bt))
}

// Here is the boss session pane is in, ok=false outside a boss or with its inbox off.
func Here(c *tmux.Client, pane string) (Boss, bool, error) {
	v, err := view(c, pane)
	if err != nil {
		return Boss{}, false, err
	}
	return v.boss()
}

// resumeView is the part of a pane's scheduled resume resumeAhead reads.
type resumeView struct {
	At            string `tmux:"@dev_resume_at"`
	Prompts       string `tmux:"@agent_prompts"`
	ResumePrompts string `tmux:"@dev_resume_prompts"`
	Session       string `tmux:"@agent_session"`
	ResumeSession string `tmux:"@dev_resume_session"`
	OutageAt      string `tmux:"@dev_outage_at"`
	OutagePrompts string `tmux:"@dev_outage_prompts"`
	OutageSession string `tmux:"@dev_outage_session"`
	OutageSent    string `tmux:"@dev_outage_sent"`
	Herd          string `tmux:"@dev_herd"`
}

// resumeGrace is how long past its resume time a boss's inbox waits on in resumeAhead for the Watch round that resumes it.
const resumeGrace = time.Minute

// ResumeAhead is resumeAhead, for dev agent clear and a close offer.
func ResumeAhead(c *tmux.Client, pane string, now time.Time) (bool, error) {
	return resumeAhead(c, pane, now)
}

// resumeAhead reports pane's resume still to come: due after now (resumeGrace past it), nobody prompted it since,
// it runs the same conversation (else resume drops it once due) and a boss with its inbox on is there to resume it;
// after a model outage a boss's own previews do.
func resumeAhead(c *tmux.Client, pane string, now time.Time) (bool, error) {
	ahead, needsBoss, err := scheduledResume(c, pane, now)
	if err != nil || !needsBoss {
		return ahead, err
	}
	_, _, ok, err := BossOf(c, pane)
	return ok, err
}

func scheduledResume(c *tmux.Client, pane string, now time.Time) (aheadSoon, needsBoss bool, err error) {
	r, err := tmux.Display[resumeView](c, pane)
	if err != nil {
		return false, false, err
	}
	ahead := func(at, prompts, session string) bool {
		return unix(at)+int64(resumeGrace/time.Second) > now.Unix() && r.Prompts == prompts && r.Session == session
	}
	// One being sent counts until its hook counts the prompt: a batch pasted meanwhile would join it in the input box
	outage := ahead(r.OutageAt, r.OutagePrompts, r.OutageSession) || ahead(r.OutageSent, r.OutagePrompts, r.OutageSession)
	if outage && r.Herd != "" {
		return true, false, nil
	}
	if !outage && !ahead(r.At, r.ResumePrompts, r.ResumeSession) {
		return false, false, nil
	}
	return true, true, nil
}
