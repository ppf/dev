package bossclear

import (
	"cmp"
	"fmt"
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
)

const (
	// IdleLimit is how long a boss rests before dev offers to clear it (Offer).
	IdleLimit = 30 * time.Minute
	// BigContext is the context share (percent) from which a boss is offered a clear after only QuietFor of rest.
	BigContext = 40
	// QuietFor is how long a boss rests, at BigContext or more, before dev offers its clear.
	QuietFor = 2 * time.Minute
	// OptOffered is the coordinator pane option holding the idle stretch (its @agent_since) a clear was last offered for.
	OptOffered = "@dev_clear_offered"
	// OptChecked is the coordinator pane option holding "<idle stretch> <unix time>" of the last offer refused by Check:
	// the full read waits CheckEvery after it
	OptChecked = "@dev_clear_checked"
	// OptOfferedAt is the coordinator pane option holding the unix time of the last offer: a boss's early offer
	// (QuietFor) waits IdleLimit after it, so a "Not now" isn't asked again after the next turn.
	OptOfferedAt = "@dev_clear_offered_at"
	// CheckEvery is how often a stretch Check refused is read again
	CheckEvery = time.Minute
	// OfferQuestion is the ask Offer puts on the manager's own list, for the user.
	OfferQuestion = "Clear the manager's context?"
)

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
	Offered    string `tmux:"@dev_clear_offered"`    // OptOffered
	OfferedAt  string `tmux:"@dev_clear_offered_at"` // OptOfferedAt
	Checked    string `tmux:"@dev_clear_checked"`    // OptChecked
	Created    string `tmux:"session_created"`
}

// Offer, run by the watch loop of the boss session pane is in, offers once per idle stretch to clear its boss once it
// has rested IdleLimit (at BigContext or more: QuietFor, unless the manager has one of its asks up) and Check passes without --force: a note to the
// manager that started or adopted it, or for the manager itself an ask on its own list, which the user's NEEDS YOU
// shows (they run dev agent clear from a shell). A boss with no workers (idle ones count), no open asks on its list
// and no unanswered question whose Check passes with --force is noted to its manager for a close instead, once it has
// rested IdleLimit, whatever its context share; its early clear waits for that.
// None for a boss without a live manager over it or a recorded transcript, or while a clear runs; a stretch is marked
// offered only once told.
func Offer(c *tmux.Client, clk control.Clock, pane string) error {
	if err := offer(c, clk, pane); err != nil {
		return fmt.Errorf("clear offer: %w", err)
	}
	return nil
}

func offer(c *tmux.Client, clk control.Clock, pane string) error {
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
	}
	// Cheap checks first: this runs every watch round. Unset: no hook yet
	if r.Since == "" || r.Offered == r.Since {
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
	mayClose := !manager && idle >= IdleLimit && r.Transcript != ""
	mayClear, early := false, false
	if r.Context != "" && r.Transcript != "" {
		used, err := strconv.Atoi(r.Context)
		if err != nil {
			return fmt.Errorf("%s %s: %w", r.Session, agent.OptContext, err)
		}
		limit := IdleLimit
		if at, err := strconv.ParseInt(r.OfferedAt, 10, 64); used >= BigContext && (err != nil || now.Sub(time.Unix(at, 0)) >= IdleLimit) {
			limit, early = QuietFor, true
		}
		mayClear = idle >= limit && used >= MinContext
	}
	if !mayClose && !mayClear {
		return nil
	}
	// Read captures every worker's screen: a stretch Check refused waits a while
	if stretch, at, ok := strings.Cut(r.Checked, " "); ok && stretch == r.Since {
		if t, err := strconv.ParseInt(at, 10, 64); err == nil && now.Sub(time.Unix(t, 0)) < CheckEvery {
			return nil
		}
	}
	var m inbox.Boss
	if !manager {
		var ok bool
		if m, ok, err = inbox.ManagerOver(c, r.Session); !ok || err != nil {
			return err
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
	checked := func() error {
		_, err := c.Run("set-option", "-p", "-t", r.Pane, OptChecked, r.Since+" "+strconv.FormatInt(now.Unix(), 10))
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
	closable = closable && len(workers) == 0 && Check(b, nil, true) == nil
	// A closable boss's early clear waits: at IdleLimit it is offered a close instead, never a clear then a close
	offerClose := closable && mayClose
	offerClear := !closable && mayClear && Check(b, workers, false) == nil
	if !offerClose && !offerClear {
		return checked()
	}
	switch {
	case offerClose:
		_, err = m.Box.Add(inbox.Note{Worker: r.Session, Kind: inbox.CloseIt, Key: inbox.CloseIt + "\x00" + r.Since,
			Text: "idle " + inbox.Span(idle) + ", no workers, no open asks: close it? (dev agent close " + r.Session + " --if-free " + r.Since + ")"}, now)
	case manager:
		err = offerUser(c, r.Pane, clearText(idle, *b.Context), now)
	default:
		_, err = m.Box.Add(inbox.Note{Worker: r.Session, Kind: inbox.ClearIt, Key: inbox.ClearIt + "\x00" + r.Since,
			Text: clearText(idle, *b.Context) + ": clear it? (dev agent clear " + r.Session + ", in the background)"}, now)
	}
	if err != nil {
		return err
	}
	// Marked once queued: a failed delivery leaves it queued for the next
	if _, err := c.Run("set-option", "-p", "-t", r.Pane, OptOfferedAt, strconv.FormatInt(now.Unix(), 10)); err != nil {
		return err
	}
	if _, err := c.Run("set-option", "-p", "-t", r.Pane, OptOffered, r.Since); err != nil || manager {
		return err
	}
	return inbox.Deliver(c, clk, m)
}

// clearText is why a clear is offered.
func clearText(idle time.Duration, context int) string {
	return fmt.Sprintf("idle %s, no worker running, context %d%%", inbox.Span(idle), context)
}

// closeFree reports boss a, under manager m, free of what its close would lose: no session it started, no open ask on
// its list, no question its last turn ended on left unanswered, no inbox note waiting for it.
func closeFree(c *tmux.Client, a control.Agent, m inbox.Boss, now time.Time) (bool, error) {
	why, err := closeBlock(c, a, m, now)
	return why == "", err
}

// closeBlock is what boss a's close would lose (closeFree), "" for nothing.
func closeBlock(c *tmux.Client, a control.Agent, m inbox.Boss, now time.Time) (string, error) {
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
	asking, err := m.Box.Unanswered(a.Session)
	if err != nil {
		return "", err
	}
	if asking {
		return "the question its last turn ended on is unanswered", nil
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

// CheckFree refuses the close a close offer named (dev agent close --if-free stretch) unless boss a, under its live
// manager, still rests in that idle stretch (its @agent_since) and its close loses nothing (closeFree).
func CheckFree(c *tmux.Client, a control.Agent, stretch string, now time.Time) error {
	since, err := c.Run("display-message", "-p", "-t", a.Pane, "#{@agent_since}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(since) != stretch {
		return fmt.Errorf("%s worked since the close offer (idle stretch %s, offered for %s): not closed", a.Session, cmp.Or(strings.TrimSpace(since), "unknown"), stretch)
	}
	m, ok, err := inbox.ManagerOver(c, a.Session)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s has no live manager over it: --if-free is for the manager's close offer", a.Session)
	}
	why, err := closeBlock(c, a, m, now)
	if err != nil {
		return err
	}
	if why != "" {
		return fmt.Errorf("%s not closed: %s", a.Session, why)
	}
	return nil
}

// hasOpenAsk reports whether boss a's list holds an open ask, not a test item's: a closed boss's can't be answered until
// it starts again.
func hasOpenAsk(c *tmux.Client, a control.Agent, now time.Time) (bool, error) {
	l, err := list(c, a, now)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return !it.Done && len(it.Options) > 0 && !it.Quiet }), nil
}

// offerOptions are OfferQuestion's options: with its text, they tell dev's offer from an ask someone wrote alike.
var offerOptions = []string{"Clear it | you run dev agent clear manager in a plain shell (Recommended)", "Not now | the manager keeps its context"}

// isOffer reports it is dev's open offer on the manager's list.
func isOffer(it todo.Shown) bool {
	return !it.Done && it.Text == OfferQuestion && slices.Equal(it.Options, offerOptions)
}

// Withdrawn is the Result of an offer dev withdrew: its stretch ended, so its numbers no longer hold.
const Withdrawn = "withdrawn by dev: the manager worked on"

// withdrawOffer withdraws dev's open offer on the manager's list (r its coordinator) once the idle stretch it was put
// in ended: the manager's state changed since (@agent_since), or its session is newer than the offer; not while the
// manager has it up in its dialog or the user's pick on it waits to be relayed, nor while a clear runs (its end answers
// it: answerOffer). The next stretch may offer
// anew, with its own numbers.
func withdrawOffer(c *tmux.Client, r offerRow, now time.Time) error {
	if held, err := inbox.ClearHeld(c, r.Pane); held || err != nil {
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
		if !isOffer(it) || since < it.Added && created <= it.Added {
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

// offerUser puts OfferQuestion on the list of the manager's pane for the user, with why (text), unless it is open still.
func offerUser(c *tmux.Client, pane, text string, now time.Time) error {
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return err
	}
	l, err := s.Read(now)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(l.Items, isOffer) {
		return nil
	}
	_, err = s.Add(todo.Item{
		Text:    OfferQuestion,
		Options: offerOptions,
		Context: []string{text, "In a plain shell (not a Claude session): dev agent clear manager; it takes minutes"},
		Details: "dev offers this once per idle stretch (" + text + "). The clear saves a handoff, clears " +
			"its context and checks a proof (dev agent clear --help); the manager never clears itself, so you run it. " +
			"Done when you cleared it or picked Not now.",
	}, now)
	return err
}

// answerOffer answers the open OfferQuestion on the manager's list (pane's) with "Clear it": the user just cleared it.
func answerOffer(c *tmux.Client, pane string, now time.Time) error {
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return err
	}
	l, err := s.Read(now)
	if err != nil {
		return err
	}
	for _, it := range l.Items {
		if isOffer(it) {
			if _, err := s.Answer(it.ID, OfferQuestion, "Clear it", 0, now); err != nil {
				return err
			}
		}
	}
	return nil
}
