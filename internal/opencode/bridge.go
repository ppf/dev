package opencode

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Effects are what a worker's Bridge does about its session's events: record its state on its pane, tell its boss.
type Effects interface {
	// Started: a turn starts (a prompt, or the server going on after a subagent ended).
	Started() error
	// Asked: the session (or one of its subagents') waits on permission request p.
	Asked(p Permission) error
	// AskedForm: it waits on the answers to form f, the questions of its question tool, and on no permission request.
	AskedForm(f Form) error
	// Answered: no permission request and no form is pending any more, and the turn goes on. As of Asked and AskedForm,
	// a PaneError is of a pane that doesn't show it: the Bridge calls again, and nobody was told yet.
	Answered() error
	// Finished: the turn ended, last being its final text. A PaneError of this and the two below is of a pane that
	// doesn't show the end: the Bridge calls again, unless the next turn starts first, and nobody was told yet.
	Finished(last string) error
	// Failed: the turn ended on an error.
	Failed(why, last string) error
	// Interrupted: the turn was stopped (Esc, or dev's interrupt) before it ended.
	Interrupted() error
}

// Bridge turns the server's events for one worker's session, and the subagent sessions it starts, into Effects.
// The worker's turn ends once its session and every subagent session ended: the server ends the session's turn
// while a background subagent still runs, and starts a new one when it ends.
type Bridge struct {
	Root    string
	fx      Effects
	tree    map[string]bool
	running map[string]bool
	pending []Permission
	forms   []Form
	// onPane is the ID of the request or form the pane was last told it waits on, "" for neither; stale after a write
	// that failed, which may have gone through in part
	onPane string
	stale  bool
	// last is the root session's latest text; ended is set when the root's turn ended while a subagent still ran,
	// endDue once none runs either: a turn the server doesn't start again by then has ended.
	last   string
	ended  bool
	endDue time.Time
	// down is set while the event stream is down, lost from then until a Resync with the stream back: the server's next
	// turn can't be seen, so endDue ends none
	down, lost bool
	// unwritten tells the pane again of a turn's end it didn't get
	unwritten func() error
}

// PaneError is an Effects error of a pane that wasn't written, or not all of it.
type PaneError struct{ Err error }

func (e PaneError) Error() string { return e.Err.Error() }
func (e PaneError) Unwrap() error { return e.Err }

// subagentGrace is how long after its last subagent ended a worker whose own turn ended is still taken as
// working: the server starts its next turn then.
const subagentGrace = 5 * time.Second

// NewBridge is a Bridge for session root, acting through fx.
func NewBridge(root string, fx Effects) *Bridge {
	return &Bridge{Root: root, fx: fx, tree: map[string]bool{root: true}, running: map[string]bool{}}
}

// Pending is the permission requests the worker waits on, oldest first.
func (b *Bridge) Pending() []Permission { return slices.Clone(b.pending) }

// Forms is the forms the worker waits on, oldest first.
func (b *Bridge) Forms() []Form { return slices.Clone(b.forms) }

// Handle acts on event e at now; an event of the worker's it can't read is an error, so the bridge's log shows it.
func (b *Bridge) Handle(e Event, now time.Time) error {
	var d struct {
		SessionID string          `json:"sessionID"`
		ParentID  string          `json:"parentID"`
		RequestID string          `json:"requestID"`
		ID        string          `json:"id"`
		Form      *Form           `json:"form"`
		Text      string          `json:"text"`
		Error     json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		if !slices.Contains(handled, e.Type) {
			return nil
		}
		return fmt.Errorf("opencode: %s event: %w", e.Type, err)
	}
	if e.Type == "session.created" && b.tree[d.ParentID] {
		b.tree[d.SessionID] = true
		return nil
	}
	if e.Type == "form.created" {
		// A form's event names its session in the form
		if d.Form == nil || d.Form.ID == "" {
			return fmt.Errorf("opencode: form.created without a form: %s", e.Data)
		}
		d.SessionID = d.Form.SessionID
	}
	if !b.tree[d.SessionID] {
		return nil
	}
	root := d.SessionID == b.Root
	mine := func(_, session string) bool { return session == d.SessionID }
	switch e.Type {
	case "session.execution.started":
		wasBusy := b.busy()
		b.running[d.SessionID], b.endDue = true, time.Time{}
		if root {
			b.ended, b.last = false, ""
		}
		// Not again for a turn a resync started, or one the server starts again after its subagents
		if !wasBusy {
			return b.start()
		}
	case "session.text.ended":
		if root {
			b.last = d.Text
		}
	case "permission.asked":
		var p Permission
		if err := json.Unmarshal(e.Data, &p); err != nil || p.ID == "" {
			return fmt.Errorf("opencode: permission.asked without a request: %s", e.Data)
		}
		if slices.ContainsFunc(b.pending, func(q Permission) bool { return q.ID == p.ID }) {
			// A resync took it
			return nil
		}
		// Shown once those before it are answered, but before a form
		b.pending = append(b.pending, p)
		return b.show()
	case "permission.replied":
		return b.drop(func(id, _ string) bool { return id == d.RequestID })
	case "form.created":
		if slices.ContainsFunc(b.forms, func(f Form) bool { return f.ID == d.Form.ID }) {
			return nil
		}
		b.forms = append(b.forms, *d.Form)
		return b.show()
	case "form.replied", "form.cancelled":
		return b.drop(func(id, _ string) bool { return id == d.ID })
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		if !b.running[d.SessionID] {
			// Ended by a resync already, or begun before the bridge followed it
			return nil
		}
		delete(b.running, d.SessionID)
		if !root {
			// A stopped turn takes its pending requests along, without a reply event, while the worker's turn goes on
			if b.ended && len(b.running) == 0 {
				b.endDue = now.Add(subagentGrace)
			}
			return b.drop(mine)
		}
		switch e.Type {
		case "session.execution.failed":
			why, last := failure(d.Error), b.end()
			return b.tellEnd(func() error { return b.fx.Failed(why, last) })
		case "session.execution.interrupted":
			b.end()
			return b.tellEnd(b.fx.Interrupted)
		}
		if len(b.running) > 0 {
			// Its subagents run on, and the server starts the worker's next turn once they ended
			b.ended = true
			return b.drop(mine)
		}
		return b.finish()
	}
	return nil
}

// handled are the event types Handle reads.
var handled = []string{"session.created", "session.execution.started", "session.text.ended", "permission.asked", "permission.replied",
	"form.created", "form.replied", "form.cancelled",
	"session.execution.succeeded", "session.execution.failed", "session.execution.interrupted"}

// Tick ends, at now, a turn the server didn't start again within subagentGrace after its last subagent ended; before
// that it tells the pane again of what it waits on, or of the turn's end, when that failed.
func (b *Bridge) Tick(now time.Time) error {
	switch {
	case b.unwritten != nil:
		return b.tellEnd(b.unwritten)
	case b.lost || b.endDue.IsZero() || now.Before(b.endDue):
		return b.show()
	}
	return b.finish()
}

// Lost says the event stream broke: until a Resync after Back a turn that waits for the server's next one isn't ended.
func (b *Bridge) Lost() { b.down, b.lost = true, true }

// Back says the event stream is there again.
func (b *Bridge) Back() { b.down = false }

// start tells Effects of a new turn. The pane may still show the prompt of one whose end it didn't get: the next show
// writes it anew.
func (b *Bridge) start() error {
	if b.unwritten != nil {
		b.unwritten, b.stale = nil, true
	}
	return b.fx.Started()
}

func (b *Bridge) finish() error {
	last := b.end()
	return b.tellEnd(func() error { return b.fx.Finished(last) })
}

// tellEnd tells Effects of a turn's end, and after a PaneError the next Tick does again.
func (b *Bridge) tellEnd(end func() error) error {
	err := end()
	b.unwritten = nil
	if errors.As(err, new(PaneError)) {
		b.unwritten = end
	}
	return err
}

// busy reports a turn in the worker's tree running, or ended only for now.
func (b *Bridge) busy() bool { return len(b.running) > 0 || b.ended }

// end forgets the turn, returning its last text.
func (b *Bridge) end() string {
	last := b.last
	b.ended, b.endDue, b.running, b.pending, b.forms, b.last = false, time.Time{}, map[string]bool{}, nil, nil, ""
	// The turn's end clears the pane (tellEnd)
	b.onPane, b.stale = "", false
	return last
}

// drop removes the pending requests and forms gone matches, by ID and session: the last one's removal tells
// Effects.Answered, and the removal of the one shown while others wait asks the next.
func (b *Bridge) drop(gone func(id, session string) bool) error {
	b.pending = slices.DeleteFunc(b.pending, func(p Permission) bool { return gone(p.ID, p.SessionID) })
	b.forms = slices.DeleteFunc(b.forms, func(f Form) bool { return gone(f.ID, f.SessionID) })
	return b.show()
}

// shown is the ID of what the worker's pane is to show it waits on: its oldest permission request, without one its oldest
// form; "" for neither.
func (b *Bridge) shown() string {
	switch {
	case len(b.pending) > 0:
		return b.pending[0].ID
	case len(b.forms) > 0:
		return b.forms[0].ID
	}
	return ""
}

// show tells Effects of what is shown now, unless the pane has it. After a PaneError the next show tells it again. A
// turn's end the pane didn't get goes first: written later it would clear what is shown.
func (b *Bridge) show() error {
	now := b.shown()
	if b.unwritten != nil || now == b.onPane && !b.stale {
		return nil
	}
	var err error
	switch {
	case now == "":
		err = b.fx.Answered()
	case len(b.pending) > 0:
		err = b.fx.Asked(b.pending[0])
	default:
		err = b.fx.AskedForm(b.forms[0])
	}
	if b.stale = errors.As(err, new(PaneError)); !b.stale {
		b.onPane = now
	}
	return err
}

// Sessions are the worker's session and its subagents'.
func (b *Bridge) Sessions() []string { return slices.Sorted(maps.Keys(b.tree)) }

// Resync takes the server's word, after the event stream broke or when the worker's TUI comes back to its session:
// sessions, the worker's session's subagents', running, the sessions that ran a turn when asked at time at, and pending
// and forms, their permission requests and forms. A turn that ended meanwhile ends, after the subagentGrace if a subagent
// may have ended last, and one that started starts.
func (b *Bridge) Resync(sessions []string, running map[string]bool, pending []Permission, forms []Form, at time.Time) error {
	wasLost := b.lost
	b.lost = b.down
	for _, id := range sessions {
		b.tree[id] = true
	}
	wasBusy := b.busy()
	now := map[string]bool{}
	for id := range b.tree {
		if running[id] {
			now[id] = true
		}
	}
	if wasBusy && len(now) == 0 {
		delete(b.running, b.Root)
		if b.endDue.IsZero() && (wasLost && len(sessions) > 0 || len(b.running) > 0) {
			// The last subagent's end may have been missed, and its start too
			b.ended, b.endDue = true, at.Add(subagentGrace)
		}
		if !at.Before(b.endDue) {
			return b.finish()
		}
	}
	var err error
	if !wasBusy && len(now) > 0 {
		err = b.start()
	}
	b.running = now
	if len(now) > 0 {
		// Its turn ended, the worker's subagents may run on: the last one's end starts the grace
		b.endDue, b.ended = time.Time{}, !now[b.Root]
	}
	known := map[string]int{}
	for i, p := range b.pending {
		known[p.ID] = i + 1
	}
	for i, f := range b.forms {
		known[f.ID] = i + 1
	}
	b.pending = slices.DeleteFunc(pending, func(p Permission) bool { return !b.tree[p.SessionID] })
	b.forms = slices.DeleteFunc(forms, func(f Form) bool { return !b.tree[f.SessionID] })
	// Those known keep their order, oldest first; the new ones come after
	age := func(id string) int { return cmp.Or(known[id], len(known)+1) }
	slices.SortStableFunc(b.pending, func(x, y Permission) int { return cmp.Compare(age(x.ID), age(y.ID)) })
	slices.SortStableFunc(b.forms, func(x, y Form) int { return cmp.Compare(age(x.ID), age(y.ID)) })
	return errors.Join(err, b.show())
}

// failure is a failed turn's error in one line: its status (a limit's 429 tells it from another error), type and
// message, or the error as given when it has another shape.
func failure(raw json.RawMessage) string {
	var e struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Status  int    `json:"status"`
	}
	if json.Unmarshal(raw, &e) != nil {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return strings.TrimSpace(string(raw))
		}
		return text
	}
	why := strings.TrimSpace(e.Type + " " + e.Message)
	if e.Status != 0 {
		why = fmt.Sprintf("%d %s", e.Status, why)
	}
	return why
}
