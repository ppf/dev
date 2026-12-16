package bossclear

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/wait"
)

const (
	// IdleLimit is how long a boss rests before dev offers to clear it (Offer).
	IdleLimit = 30 * time.Minute
	// BigContext is the context share (percent) from which a boss is offered a clear after only QuietFor of rest.
	BigContext = 40
	// QuietFor is how long a boss rests, at BigContext or more, before dev offers its clear.
	QuietFor = 2 * time.Minute
	// OptOffered is the coordinator pane option holding the idle stretch (its @agent_since) last offered a clear, or,
	// with closeOffered after it, a close
	OptOffered = "@dev_clear_offered"
	// closeOffered marks a stretch offered a close: no second one, but a clear still, once its close would be refused
	closeOffered = " close"
	// bothOffered marks a stretch offered one, then the other: nothing more
	bothOffered = " both"
	// OptChecked is the coordinator pane option holding "<idle stretch> <unix time>" of the last round that could offer nothing:
	// the full read waits CheckEvery after it
	OptChecked = "@dev_clear_checked"
	// OptOfferedAt is the coordinator pane option holding the unix time of the last offer: a boss's early offer
	// (QuietFor) waits IdleLimit after it, so a "Not now" isn't asked again after the next turn.
	OptOfferedAt = "@dev_clear_offered_at"
	// OptOfferedContext is the manager's coordinator pane option holding "<conversation> <context share>" of its last
	// offer, unset once the share moved by OfferStep or the conversation changed: no early offer (QuietFor) while set
	OptOfferedContext = "@dev_clear_offered_context"
	// OfferStep is how far (percent points) the manager's context share moves, up or (a compaction) down, before its next early offer.
	OfferStep = 20
	// CheckEvery is how often a stretch that could be offered nothing is read again
	CheckEvery = time.Minute
	// OfferQuestion is the ask Offer puts on the manager's own list, for the user.
	OfferQuestion = "Clear the manager's context?"
	// ManagerAutoCloseIdleEnv overrides IdleLimit for auto-started manager auto-close (for tests).
	ManagerAutoCloseIdleEnv = "DEV_MANAGER_AUTO_CLOSE_IDLE"
)

func managerAutoCloseIdle() time.Duration {
	if v := strings.TrimSpace(os.Getenv(ManagerAutoCloseIdleEnv)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return IdleLimit
}

// offerRow is what Offer reads of each pane of the boss session.
type offerRow struct {
	Pane       string `tmux:"pane_id"`
	Role       string `tmux:"@dev_boss_pane"`
	Session    string `tmux:"session_name"`
	State      string `tmux:"@agent_state"`
	StateCmd   string `tmux:"@agent_cmd"`
	Command    string `tmux:"pane_current_command"`
	WaitingFor string `tmux:"@agent_waiting_for"`
	Since      string `tmux:"@agent_since"`
	Context    string `tmux:"@agent_context"`
	Transcript string `tmux:"@agent_transcript"`
	// CodexTranscript is a Codex coordinator's, which records no @agent_transcript
	CodexTranscript string `tmux:"@dev_codex_transcript"` // inbox.OptCodexTranscript
	Prompts         string `tmux:"@agent_prompts"`
	Offered         string `tmux:"@dev_clear_offered"`         // OptOffered
	OfferedAt       string `tmux:"@dev_clear_offered_at"`      // OptOfferedAt
	OfferedContext  string `tmux:"@dev_clear_offered_context"` // OptOfferedContext
	Checked         string `tmux:"@dev_clear_checked"`         // OptChecked
	Created         string `tmux:"session_created"`
	Conversation    string `tmux:"@agent_session"`
	ChannelBoss     string `tmux:"@dev_channel_boss"`         // control.OptChannelBoss
	AutoManager     string `tmux:"@dev_auto_started_manager"` // control.OptAutoStartedManager
	StartedBy       string `tmux:"@dev_started_by"`
	SessionID       string `tmux:"session_id"`
	Attached        string `tmux:"session_attached"`
	LastAttached    string `tmux:"session_last_attached"`
}

// Offer, run by the watch loop of the boss session pane is in, offers once per idle stretch to clear its boss once it
// has rested IdleLimit (at BigContext or more: QuietFor, unless the manager has one of its asks up; the manager itself:
// again only once its share moved by OfferStep) and Check passes without --force: a note to the manager that started
// or adopted it, or for the manager itself an ask on its own list, which the user's NEEDS YOU shows (they run it
// from a paired web page or a shell). A boss whose close loses nothing (closeFree, restsEmpty) is noted to
// its manager for a close instead, once it has rested IdleLimit, whatever its context share or agent; its early clear
// waits for that. One offered a close that then would be refused (a new ask) is still offered its clear, and one offered
// a clear its close, once nothing holds that any more: each once, the later one taking the earlier's unread note back.
// None for a boss without a live manager over it or a recorded transcript, or while a clear runs; a stretch is marked
// offered only once told. An unreadable context share stops only the clear offer, and is the error returned.
func Offer(c *tmux.Client, clk control.Clock, pane string) error {
	if err := offer(c, clk, pane); err != nil {
		return fmt.Errorf("clear or close offer: %w", err)
	}
	return nil
}

func offer(c *tmux.Client, clk control.Clock, pane string) (err error) {
	rows, err := tmux.Query[offerRow](c, "list-panes", "-s", "-t", pane)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(rows, func(r offerRow) bool { return r.Role == "coordinator" })
	if i < 0 {
		return nil
	}
	r, now := rows[i], clk.Now()
	manager := r.Session == sidebar.Manager
	if manager {
		// Before any other check: an offer whose stretch ended goes whatever the manager does now
		if err := withdrawOffer(c, r, now); err != nil {
			return err
		}
		if r.AutoManager != "" {
			if !control.AutoManagerOwned(r.AutoManager, r.SessionID, r.Created, r.Attached, r.LastAttached) {
				// User attached (or restored/different session): hand over to manual ownership and unset mark.
				if _, err := c.Run("set-option", "-u", "-t", tmux.SessionTarget(r.Session), control.OptAutoStartedManager); err != nil {
					return err
				}
				r.AutoManager = ""
			} else {
				return autoManager(c, clk, r)
			}
		}
	}
	// In every round, also at work: a compaction's low share may be gone by the next rest
	if used, err := strconv.Atoi(r.Context); manager && err == nil && r.OfferedContext != "" && !offeredNear(r.OfferedContext, r.Conversation, used) {
		if _, err := c.Run("set-option", "-pu", "-t", r.Pane, OptOfferedContext); err != nil {
			return err
		}
		r.OfferedContext = ""
	}
	// Cheap checks first: this runs every watch round. Unset: no hook yet
	cleared, closed := r.Offered == r.Since, r.Offered == r.Since+closeOffered
	if r.Since == "" || manager && cleared || r.Offered == r.Since+bothOffered {
		return nil
	}
	since, err := strconv.ParseInt(r.Since, 10, 64)
	if err != nil {
		return fmt.Errorf("%s @agent_since: %w", r.Session, err)
	}
	idle := now.Sub(time.Unix(since, 0))
	st := agent.Trusted(r.State, r.StateCmd, r.Command)
	if st != agent.Idle && (st != agent.Waiting || agent.Deciding(st, r.WaitingFor)) {
		return nil
	}
	// A boss's close needs no context share; a clear does (unset: no dev statusline). Both need the hook's transcript
	mayClose := !manager && idle >= IdleLimit && cmp.Or(r.Transcript, r.CodexTranscript) != "" && !closed
	mayClear, early := false, false
	used, contextErr := readContext(r.Session, r.Context)
	if contextErr != nil {
		defer func() { err = errors.Join(contextErr, err) }()
	}
	if used != nil && r.Transcript != "" && !cleared {
		limit := IdleLimit
		if at, err := strconv.ParseInt(r.OfferedAt, 10, 64); *used >= BigContext && (err != nil || now.Sub(time.Unix(at, 0)) >= IdleLimit) && r.OfferedContext == "" {
			limit, early = QuietFor, true
		}
		mayClear = idle >= limit && *used >= MinContext
	}
	if !mayClose && !mayClear {
		return nil
	}
	// Read captures every worker's screen: a stretch that could be offered nothing waits a while
	if stretch, at, ok := strings.Cut(r.Checked, " "); ok && stretch == r.Since {
		if t, err := strconv.ParseInt(at, 10, 64); err == nil && now.Sub(time.Unix(t, 0)) < CheckEvery {
			return nil
		}
	}
	checked := func() error {
		_, err := c.Run("set-option", "-p", "-t", r.Pane, OptChecked, r.Since+" "+strconv.FormatInt(now.Unix(), 10))
		return err
	}
	var m inbox.Boss
	if !manager {
		var ok bool
		if m, ok, err = inbox.ManagerOver(c, r.Session); err != nil {
			return err
		}
		if !ok {
			return errors.Join(channelBoss(c, clk, r, st, idle), checked())
		}
		if r.StartedBy == "" && r.Attached != "0" {
			return nil
		}
	}
	if held, err := inbox.ClearHeld(c, r.Pane); held || err != nil {
		return err
	}
	// A boss's early offer waits for the manager to finish asking the user one of its asks
	if early && !manager && idle < IdleLimit {
		asking, err := inbox.ManagerAsking(c, now)
		if err != nil || slices.ContainsFunc(asking, func(a inbox.Asking) bool { return a.Boss == r.Session }) {
			return err
		}
	}
	a, err := control.Resolve(c, r.Session)
	if err != nil {
		return err
	}
	closable := false
	if !manager {
		if closable, err = closeFree(c, a, m, now); err != nil {
			return err
		}
		// Read captures screens: skipped while there is nothing to offer (a close not due yet waits for its stretch)
		if closable && !mayClose || !closable && !mayClear {
			return checked()
		}
	}
	b, workers, err := Read(c, a, now)
	if err != nil {
		return err
	}
	b.Context = used
	closable = closable && len(workers) == 0
	if closable {
		if closable, err = restsEmpty(c, a, b); err != nil {
			return err
		}
	}
	// A closable boss's early clear waits: at IdleLimit it is offered a close instead
	offerClose := closable && mayClose
	offerClear := !closable && mayClear && Check(b, workers, false) == nil
	if !offerClose && !offerClear {
		return checked()
	}
	clearKey, closeKey := inbox.ClearIt+"\x00"+r.Since, inbox.CloseIt+"\x00"+r.Since
	if cleared || closed {
		// Never both in one batch
		earlier := clearKey
		if closed {
			earlier = closeKey
		}
		if _, err := m.Box.RemoveNote(earlier); err != nil {
			return err
		}
	}
	switch {
	case offerClose:
		_, err = m.Box.Add(inbox.Note{Worker: r.Session, Kind: inbox.CloseIt, Key: closeKey,
			Text: "idle " + inbox.Span(idle) + ", no workers, no open asks: close it? (dev agent close " + r.Session + " --if-free " + stretch(r.Created, r.Prompts) + ")"}, now)
	case manager:
		err = offerUser(c, r.Pane, fmt.Sprintf("idle %s, context %d%%", inbox.Span(idle), *b.Context), now)
	default:
		text := fmt.Sprintf("idle %s, no worker running, context %d%%: clear it? (dev agent clear %s, in the background)", inbox.Span(idle), *b.Context, r.Session)
		if inbox.ManagerAgent(c) == agent.Codex {
			text = fmt.Sprintf("idle %s, no worker running, context %d%%: clear it? (pass to the user to run dev agent clear %s)", inbox.Span(idle), *b.Context, r.Session)
		}
		_, err = m.Box.Add(inbox.Note{Worker: r.Session, Kind: inbox.ClearIt, Key: clearKey, Text: text}, now)
	}
	if err != nil {
		return err
	}
	// Marked once queued: a failed delivery leaves it queued for the next
	if _, err := c.Run("set-option", "-p", "-t", r.Pane, OptOfferedAt, strconv.FormatInt(now.Unix(), 10)); err != nil {
		return err
	}
	if manager {
		if _, err := c.Run("set-option", "-p", "-t", r.Pane, OptOfferedContext, r.Conversation+" "+strconv.Itoa(*b.Context)); err != nil {
			return err
		}
	}
	offered := r.Since
	switch {
	case cleared || closed:
		offered += bothOffered
	case offerClose:
		offered += closeOffered
	}
	if _, err := c.Run("set-option", "-p", "-t", r.Pane, OptOffered, offered); err != nil || manager {
		return err
	}
	return inbox.Deliver(c, clk, m)
}

// offeredNear reports that last (OptOfferedContext) is an offer in conversation less than OfferStep from share used.
func offeredNear(last, conversation string, used int) bool {
	in, share, ok := strings.Cut(last, " ")
	at, err := strconv.Atoi(share)
	return ok && err == nil && in == conversation && max(used-at, at-used) < OfferStep
}

// stretch is the token a close offer names a boss's idle stretch by: its session's creation time, as a boss started
// again under its name counts its prompts anew, and its prompts so far, as a hook may move @agent_since without a turn.
func stretch(created, prompts string) string { return created + "." + cmp.Or(prompts, "0") }

// restsEmpty reports that boss a, read as b, rests with an empty input box, nothing waiting for it or ahead: Check for
// a close, which needs no conversation to confirm and takes any agent's box.
func restsEmpty(c *tmux.Client, a control.Agent, b Boss) (bool, error) {
	capture, err := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
	if err != nil {
		return false, err
	}
	b.InputEmpty = control.InputEmpty(a.Label, capture)
	return b.IsBoss && len(blocks(b, nil)) == 0, nil
}

// closeFree reports boss a, under manager m, free of what its close would lose: no session it started, no open ask on
// its list, no question its last turn ended on left unanswered, no inbox note waiting for it, no fresh open thread it
// started.
func closeFree(c *tmux.Client, a control.Agent, m inbox.Boss, now time.Time) (bool, error) {
	why, err := closeBlock(c, a, &m, now)
	return why == "", err
}

// channelBoss is offer's end for boss r with no live manager over it, at rest (st) for idle. A boss dev channels poll
// made (control.OptChannelBoss) that no session started or adopted since is the user's once a client attached to it,
// ever, else made the manager's while the manager runs, for its close offer; with no manager it closes once it rested
// IdleLimit, idle, and its close loses nothing (channelBlock).
func channelBoss(c *tmux.Client, clk control.Clock, r offerRow, st string, idle time.Duration) error {
	if r.ChannelBoss == "" || r.StartedBy != "" {
		return nil
	}
	target := tmux.SessionTarget(r.Session)
	// The user took it over, if only for a while, or the mark is another session's (a restored one): theirs to close
	if !control.ChannelOwned(r.ChannelBoss, r.SessionID, r.Created, r.StartedBy, r.Attached, r.LastAttached) {
		_, err := c.Run("set-option", "-u", "-t", target, control.OptChannelBoss)
		return err
	}
	live, err := ManagerLive(c)
	if err != nil {
		return err
	}
	if live {
		_, err := c.Run("set-option", "-t", target, "@dev_started_by", sidebar.Manager)
		return err
	}
	if idle < IdleLimit || st != agent.Idle || cmp.Or(r.Transcript, r.CodexTranscript) == "" {
		return nil
	}
	a, err := control.Resolve(c, r.Session)
	if err != nil {
		return err
	}
	// Again after the canary wait: the user may attach, the boss work or the manager start meanwhile
	free := func() error {
		v, err := tmux.Display[struct {
			ChannelBoss  string `tmux:"@dev_channel_boss"`
			StartedBy    string `tmux:"@dev_started_by"`
			SessionID    string `tmux:"session_id"`
			Created      string `tmux:"session_created"`
			Attached     string `tmux:"session_attached"`
			LastAttached string `tmux:"session_last_attached"`
			Since        string `tmux:"@agent_since"`
		}](c, a.Pane)
		if err != nil {
			return err
		}
		if !control.ChannelOwned(v.ChannelBoss, v.SessionID, v.Created, v.StartedBy, v.Attached, v.LastAttached) {
			return fmt.Errorf("%s not closed: taken over since", a.Session)
		}
		if v.Since != r.Since {
			return fmt.Errorf("%s not closed: no longer at the same rest", a.Session)
		}
		if live, err := ManagerLive(c); live || err != nil {
			return cmp.Or(err, fmt.Errorf("%s not closed: the manager runs", a.Session))
		}
		why, err := channelBlock(c, a, clk.Now())
		if err == nil && why != "" {
			err = fmt.Errorf("%s not closed: %s", a.Session, why)
		}
		return err
	}
	why, err := channelBlock(c, a, clk.Now())
	if why != "" || err != nil {
		return err
	}
	b, workers, err := Read(c, a, clk.Now())
	if err != nil || len(workers) > 0 {
		return err
	}
	if empty, err := restsEmpty(c, a, b); !empty || err != nil {
		return err
	}
	return control.CloseChannelBoss(c, a, r.Since, free)
}

// autoManager closes an auto-started manager session (control.OptAutoStartedManager) once it has rested idle
// for managerAutoCloseIdle() (default IdleLimit = 30m) with nobody attached, no open asks, no pending/urgent
// notes, no active user conversation, no planned wait or resume ahead, and an empty input box.
func autoManager(c *tmux.Client, clk control.Clock, r offerRow) error {
	if r.Since == "" {
		return nil
	}
	since, err := strconv.ParseInt(r.Since, 10, 64)
	if err != nil {
		return fmt.Errorf("%s @agent_since: %w", r.Session, err)
	}
	now := clk.Now()
	idleLimit := managerAutoCloseIdle()
	idle := now.Sub(time.Unix(since, 0))
	st := agent.Trusted(r.State, r.StateCmd, r.Command)
	if idle < idleLimit || st != agent.Idle {
		return nil
	}
	checkEvery := min(CheckEvery, idleLimit)
	if stretch, at, ok := strings.Cut(r.Checked, " "); ok && stretch == r.Since {
		if t, err := strconv.ParseInt(at, 10, 64); err == nil && now.Sub(time.Unix(t, 0)) < checkEvery {
			return nil
		}
	}
	checked := func() error {
		_, err := c.Run("set-option", "-p", "-t", r.Pane, OptChecked, r.Since+" "+strconv.FormatInt(now.Unix(), 10))
		return err
	}
	a, err := control.Resolve(c, r.Session)
	if err != nil {
		return err
	}
	free := func() error {
		v, err := tmux.Display[struct {
			AutoManager  string `tmux:"@dev_auto_started_manager"`
			SessionID    string `tmux:"session_id"`
			Created      string `tmux:"session_created"`
			Attached     string `tmux:"session_attached"`
			LastAttached string `tmux:"session_last_attached"`
			Since        string `tmux:"@agent_since"`
		}](c, a.Pane)
		if err != nil {
			return err
		}
		if !control.AutoManagerOwned(v.AutoManager, v.SessionID, v.Created, v.Attached, v.LastAttached) {
			return fmt.Errorf("%s not closed: taken over since", a.Session)
		}
		if v.Since != r.Since {
			return fmt.Errorf("%s not closed: no longer at the same rest", a.Session)
		}
		why, err := autoManagerBlock(c, a, clk.Now(), idleLimit)
		if err == nil && why != "" {
			err = fmt.Errorf("%s not closed: %s", a.Session, why)
		}
		return err
	}
	why, err := autoManagerBlock(c, a, now, idleLimit)
	if err != nil {
		return err
	}
	if why != "" {
		return checked()
	}
	b, _, err := Read(c, a, now)
	if err != nil {
		return err
	}
	if empty, err := restsEmpty(c, a, b); err != nil {
		return err
	} else if !empty {
		return checked()
	}
	// Read before the close: killing the server's last session takes the server with it
	socket, err := inbox.Socket(c)
	if err != nil {
		return err
	}
	if err := control.CloseAutoManager(c, a, r.Since, free); err != nil {
		return err
	}
	return wakeForCarried(socket, now)
}

// wakeForCarried wakes the manager again when its close carried urgent notes that reached its inbox after the last check.
func wakeForCarried(socket string, now time.Time) error {
	if inbox.OnManagerPendingWake == nil {
		return nil
	}
	sum, err := inbox.ManagerPending(socket, now)
	if err != nil || sum.Urgent == 0 {
		return err
	}
	inbox.OnManagerPendingWake(socket, inbox.Note{Kind: "auto-close"})
	return nil
}

// autoManagerBlock returns why auto-started manager a must stay open, or "" when it is free to close.
func autoManagerBlock(c *tmux.Client, a control.Agent, now time.Time, idleLimit time.Duration) (string, error) {
	if held, err := inbox.ClearHeld(c, a.Pane); held || err != nil {
		return "a clear is running", err
	}
	asks, err := hasOpenAsk(c, a, now)
	if err != nil {
		return "", err
	}
	if asks {
		return "an open ask is on its list", nil
	}
	asking, err := inbox.ManagerAsking(c, now)
	if err != nil {
		return "", err
	}
	if len(asking) > 0 {
		return "an ask dialog is up", nil
	}
	v, err := tmux.Display[struct {
		Until  string `tmux:"@dev_wait_until"`  // wait.OptUntil
		Reason string `tmux:"@dev_wait_reason"` // wait.OptReason
	}](c, a.Pane)
	if err != nil {
		return "", err
	}
	if w := wait.FromOptions(v.Until, v.Reason); w.Held() {
		return "it has a planned wait (" + w.Text(now) + ")", nil
	}
	if ahead, err := inbox.ResumeAhead(c, a.Pane, now); ahead || err != nil {
		return "it has a resume ahead (rate limit or model outage)", err
	}
	open, err := inbox.OpenThreads(c, a.Session, now)
	if err != nil {
		return "", err
	}
	fresh, _ := inbox.FreshThreads(open, now)
	for _, t := range fresh {
		if t.Messages[0].From == a.Session {
			return "a thread it started is open (" + t.Brief(a.Session) + ")", nil
		}
	}
	box, ok, err := inbox.Coordinator(c, a.Pane)
	if err != nil {
		return "", err
	}
	if ok {
		queued, err := box.Box.Pending()
		if err != nil {
			return "", err
		}
		if queued {
			return "inbox notes wait for it", nil
		}
		prompt, err := box.Box.UserPrompt()
		if err != nil {
			return "", err
		}
		if prompt != nil && now.Sub(time.Unix(prompt.At, 0)) < idleLimit {
			return "active user conversation", nil
		}
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return "", err
	}
	if socket == "" {
		return "its server's socket is unknown", nil
	}
	{
		sum, err := inbox.ManagerPending(socket, now)
		if err != nil {
			return "", err
		}
		if sum.Total > 0 {
			return "pending notes wait for it", nil
		}
		recent, err := inbox.RecentUserSend(socket, now, idleLimit)
		if err != nil {
			return "", err
		}
		if recent {
			return "active /manager conversation", nil
		}
	}
	return "", nil
}

// ManagerLive reports the manager's coordinator running in a live pane.
func ManagerLive(c *tmux.Client) (bool, error) {
	// Any exit status is no such session or no server
	if _, err := c.Run("has-session", "-t", tmux.SessionTarget(sidebar.Manager)); err != nil {
		return false, nil
	}
	a, err := control.Resolve(c, sidebar.Manager)
	if control.NoAgent(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dead, err := c.Run("display-message", "-p", "-t", a.Pane, "#{pane_dead}")
	return err == nil && strings.TrimSpace(dead) != "1", err
}

// channelBlock is what closing boss a with no manager would lose, "" for nothing: what closeBlock checks but the
// manager's view of its last question (it must be idle instead), a planned wait or a resume ahead.
func channelBlock(c *tmux.Client, a control.Agent, now time.Time) (string, error) {
	why, err := closeBlock(c, a, nil, now)
	if why != "" || err != nil {
		return why, err
	}
	v, err := tmux.Display[struct {
		Until  string `tmux:"@dev_wait_until"`  // wait.OptUntil
		Reason string `tmux:"@dev_wait_reason"` // wait.OptReason
	}](c, a.Pane)
	if err != nil {
		return "", err
	}
	if w := wait.FromOptions(v.Until, v.Reason); w.Held() {
		return "it has a planned wait (" + w.Text(now) + ")", nil
	}
	if ahead, err := inbox.ResumeAhead(c, a.Pane, now); ahead || err != nil {
		return "it has a resume ahead (rate limit or model outage)", err
	}
	return "", nil
}

// closeBlock is what boss a's close would lose (closeFree), "" for nothing; with no manager m (nil), the question its
// last turn ended on isn't asked.
func closeBlock(c *tmux.Client, a control.Agent, m *inbox.Boss, now time.Time) (string, error) {
	owned, err := startedBy(c, a)
	if err != nil {
		return "", err
	}
	if len(owned) > 0 {
		return "it has workers (" + strings.Join(owned, ", ") + ")", nil
	}
	asks, err := hasOpenAsk(c, a, now)
	if err != nil {
		return "", err
	}
	if asks {
		return "an open ask is on its list", nil
	}
	if m != nil {
		asking, err := m.Box.Unanswered(a.Session)
		if err != nil {
			return "", err
		}
		if asking {
			return "the question its last turn ended on is unanswered", nil
		}
	}
	if t, err := OpenThread(c, a.Session, now); err != nil {
		return "", err
	} else if t != nil {
		return "a thread it started is open (" + t.Brief(a.Session) + ")", nil
	}
	// Its inbox switched off still keeps what was queued
	box, ok, err := inbox.Coordinator(c, a.Pane)
	if err != nil || !ok {
		return "", err
	}
	queued, err := box.Box.Pending()
	if err != nil {
		return "", err
	}
	if queued {
		return "inbox notes wait for it", nil
	}
	return "", nil
}

// CheckFree refuses the close a close offer named (dev agent close --if-free <stretch>, offered) unless boss a, under its
// live manager, took no prompt and wasn't started again since, has no planned wait or rate-limit resume ahead and its close loses nothing (closeFree).
// That it rests is the close's own check (control.CloseBoss).
func CheckFree(c *tmux.Client, a control.Agent, offered string, now time.Time) error {
	type view struct {
		Created string `tmux:"session_created"`
		Prompts string `tmux:"@agent_prompts"`
		Until   string `tmux:"@dev_wait_until"`  // wait.OptUntil
		Reason  string `tmux:"@dev_wait_reason"` // wait.OptReason
	}
	out, err := c.Run("display-message", "-p", "-t", a.Pane, tmux.Format[view]())
	if err != nil {
		return err
	}
	rows, err := tmux.Parse[view](out)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("%d rows for %s", len(rows), a.Pane)
	}
	v := rows[0]
	if current := stretch(v.Created, v.Prompts); current != offered {
		return fmt.Errorf("%s took a prompt or was started again since the close offer (idle stretch %s, offered for %s): not closed", a.Session, current, offered)
	}
	if w := wait.FromOptions(v.Until, v.Reason); w.Held() {
		return fmt.Errorf("%s not closed: it has a planned wait (%s)", a.Session, w.Text(now))
	}
	if ahead, err := inbox.ResumeAhead(c, a.Pane, now); ahead || err != nil {
		return cmp.Or(err, fmt.Errorf("%s not closed: it has a resume ahead (rate limit or model outage)", a.Session))
	}
	m, ok, err := inbox.ManagerOver(c, a.Session)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s has no live manager over it: --if-free is for the manager's close offer", a.Session)
	}
	why, err := closeBlock(c, a, &m, now)
	if err != nil {
		return err
	}
	if why != "" {
		return fmt.Errorf("%s not closed: %s", a.Session, why)
	}
	return nil
}

// hasOpenAsk reports whether boss a's list holds an open ask, not a test item's: a closed boss's has no
// button on the boards, only dev todo answer and the web Manager page answer it.
func hasOpenAsk(c *tmux.Client, a control.Agent, now time.Time) (bool, error) {
	l, err := list(c, a, now)
	if err != nil {
		return false, err
	}
	return OpenAsk(l), nil
}

func OpenAsk(l todo.List) bool {
	return slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return !it.Done && len(it.Options) > 0 && !it.Quiet })
}

// OpenThread finds a fresh open thread the boss started, as for --if-free.
func OpenThread(c *tmux.Client, session string, now time.Time) (*inbox.Thread, error) {
	open, err := inbox.OpenThreads(c, session, now)
	if err != nil {
		return nil, err
	}
	fresh, _ := inbox.FreshThreads(open, now)
	for _, t := range fresh {
		if t.Messages[0].From == session {
			return &t, nil
		}
	}
	return nil, nil
}

const clearIt = "Clear it"

var offerOptions = []string{clearIt + " | it saves first, takes a few minutes (Recommended)", "Not now | the manager keeps its context"}

// oldOfferOptions are those up to v0.122: an offer open over the update has them, and no Item.ClearOffer.
var oldOfferOptions = []string{"Clear it | you run dev agent clear manager in a plain shell (Recommended)", "Not now | the manager keeps its context"}

// isOffer reports it is dev's open offer on the manager's list, an older dev's told by its words.
func isOffer(it todo.Shown) bool {
	return !it.Done && (it.ClearOffer || it.Text == OfferQuestion && slices.Equal(it.Options, oldOfferOptions))
}

// PicksClear reports answer to it, an item of the manager's list, as the pick that clears the manager: dev's own offer
// only (Item.ClearOffer), whatever another ask says.
func PicksClear(it todo.Shown, answer string) bool {
	if it.Done || !it.ClearOffer {
		return false
	}
	pick, err := todo.Pick(it.Options, answer)
	return err == nil && pick == clearIt
}

// Withdrawn is the Result of an offer dev withdrew: its stretch ended, so its numbers no longer hold.
const Withdrawn = "withdrawn by dev: the manager worked on"

// withdrawOffer withdraws dev's open offer on the manager's list (r its coordinator) once the idle stretch it was put
// in ended: the manager's state changed since (@agent_since), or its session is newer than the offer; not while the
// manager has it up in its dialog or the user's pick on it waits to be relayed, nor while a clear runs (its end answers
// it: settleOffer), nor after one that failed and left the manager its conversation. The next stretch may offer
// anew, with its own numbers.
func withdrawOffer(c *tmux.Client, r offerRow, now time.Time) error {
	if held, err := inbox.ClearHeld(c, r.Pane); held || err != nil {
		return err
	}
	last, err := ReadStatus(r.Session)
	if err != nil || last != nil && last.State == Running {
		return err
	}
	since, err := unixOr0(r.Since)
	if err != nil {
		return fmt.Errorf("%s @agent_since: %w", r.Session, err)
	}
	created, err := unixOr0(r.Created)
	if err != nil {
		return fmt.Errorf("%s session_created: %w", r.Session, err)
	}
	s, err := todo.ForPane(c, r.Pane)
	if err != nil {
		return err
	}
	l, err := s.Read(now)
	if err != nil {
		return err
	}
	var asking []inbox.Asking
	var picked bool
	read := false
	for _, it := range l.Items {
		if !isOffer(it) {
			continue
		}
		if failedOn(last, it) && last.Conversation != "" && last.Conversation == r.Conversation {
			// A clear whose process is gone couldn't say why itself
			if err := keepOffer(s, it, *last, now); err != nil {
				return err
			}
			continue
		}
		if since < it.Added && created <= it.Added {
			continue
		}
		if !read {
			if asking, err = inbox.ManagerAsking(c, now); err != nil {
				return err
			}
			if picked, err = pickOwed(c, r.Pane); err != nil {
				return err
			}
			read = true
		}
		if picked || slices.ContainsFunc(asking, func(a inbox.Asking) bool { return a.Boss == sidebar.Manager && a.ID == it.ID }) {
			continue
		}
		if err := s.Withdraw(it.ID, it.Text, Withdrawn, now); err != nil {
			return err
		}
	}
	return nil
}

// failedOn reports last, the manager's latest clear, as one that failed with offer it open and cleared nothing dev saw.
func failedOn(last *Status, it todo.Shown) bool {
	// Created: the save may have the manager replace its details, with a new Added
	return last != nil && last.Kept() && last.Started >= cmp.Or(it.Created, it.Added)
}

// pickOwed reports the user's latest pick in the manager (pane) unrelayed and answering OfferQuestion: its relay
// (dev todo answer --via manager) is on its way.
func pickOwed(c *tmux.Client, pane string) (bool, error) {
	b, ok, err := inbox.Here(c, pane)
	if !ok || err != nil {
		return false, err
	}
	p, err := b.Box.LatestPick()
	if err != nil || p == nil || !p.Pick {
		return false, err
	}
	offer := func(question string, spent bool) bool { return !spent && strings.Contains(question, OfferQuestion) }
	return offer(p.Question, p.Spent) || slices.ContainsFunc(p.Asks, func(a inbox.Asked) bool { return offer(a.Question, a.Spent) }), nil
}

// unixOr0 is unix seconds v, 0 for unset.
func unixOr0(v string) (int64, error) {
	if v == "" {
		return 0, nil
	}
	return strconv.ParseInt(v, 10, 64)
}

// offerUser puts OfferQuestion on the list of the manager's pane for the user, with why (text), unless it is open still;
// one a clear failed on gives way to it.
func offerUser(c *tmux.Client, pane, text string, now time.Time) error {
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return err
	}
	l, err := s.Read(now)
	if err != nil {
		return err
	}
	last, err := ReadStatus(sidebar.Manager)
	if err != nil {
		return err
	}
	for _, it := range l.Items {
		if !isOffer(it) {
			continue
		}
		if !failedOn(last, it) {
			return nil
		}
		if err := s.Withdraw(it.ID, it.Text, "offered again by dev", now); err != nil {
			return err
		}
	}
	_, err = s.Add(todo.Item{
		Text:    OfferQuestion,
		Options: offerOptions,
		Context: []string{text, "A web page paired for the manager runs it. Elsewhere: dev agent clear manager in a shell"},
		Details: "dev offers this after a 30-minute rest, or after a short one once the context moved " + strconv.Itoa(OfferStep) + " points since the last offer (" + text + "). The clear saves a handoff, clears " +
			"its context and checks a proof (dev agent clear --help); the manager never clears itself, so you run it: " +
			"the pick or Clear context on a web page paired for the manager, or dev agent clear manager in a plain shell. Done when you cleared it or picked Not now.",
		ClearOffer: true,
	}, now)
	return err
}

// settleOffer settles dev's open offer on the manager's list (pane's) once its clear ended as s: passed, it is answered
// "Clear it"; cleared without its proof, ticked saying so, as a second clear would be refused; else it stays open with
// the reason in its context.
func settleOffer(c *tmux.Client, pane string, s Status, now time.Time) error {
	list, err := todo.ForPane(c, pane)
	if err != nil {
		return err
	}
	l, err := list.Read(now)
	if err != nil {
		return err
	}
	for _, it := range l.Items {
		if !isOffer(it) {
			continue
		}
		switch {
		case s.State == Passed:
			_, err = list.Answer(it.ID, it.Text, clearIt, 0, now)
		case !s.Kept():
			err = list.Withdraw(it.ID, it.Text, "cleared, proof failed", now)
		default:
			err = keepOffer(list, it, s, now)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// keepOffer puts why clear s failed in the place of offer it's first context line, whose numbers are old.
func keepOffer(list todo.Store, it todo.Shown, s Status, now time.Time) error {
	why := "Not cleared: "
	if s.Step == StepClear {
		why = "Not sure if it was cleared: "
	}
	context := append([]string{short(why + s.Reason)}, it.Context[min(1, len(it.Context)):]...)
	if slices.Equal(context, it.Context) {
		return nil
	}
	return list.SetContext(it.ID, it.Text, context, now)
}

// short is s on one line of at most 200 characters.
func short(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > 200 {
		return string(r[:199]) + "…"
	}
	return string(r)
}
