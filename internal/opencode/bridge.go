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
	// Answered: no permission request is pending any more, and the turn goes on.
	Answered() error
	// Finished: the turn ended, last being its final text.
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
	// last is the root session's latest text; ended is set when the root's turn ended while a subagent still ran,
	// endDue once none runs either: a turn the server doesn't start again by then has ended.
	last   string
	ended  bool
	endDue time.Time
}

// subagentGrace is how long after its last subagent ended a worker whose own turn ended is still taken as
// working: the server starts its next turn then.
const subagentGrace = 5 * time.Second

// NewBridge is a Bridge for session root, acting through fx.
func NewBridge(root string, fx Effects) *Bridge {
	return &Bridge{Root: root, fx: fx, tree: map[string]bool{root: true}, running: map[string]bool{}}
}

// Pending is the permission requests the worker waits on, oldest first.
func (b *Bridge) Pending() []Permission { return slices.Clone(b.pending) }

// Handle acts on event e at now; an event of the worker's it can't read is an error, so the bridge's log shows it.
func (b *Bridge) Handle(e Event, now time.Time) error {
	var d struct {
		SessionID string          `json:"sessionID"`
		ParentID  string          `json:"parentID"`
		RequestID string          `json:"requestID"`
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
	if !b.tree[d.SessionID] {
		return nil
	}
	root := d.SessionID == b.Root
	mine := func(p Permission) bool { return p.SessionID == d.SessionID }
	switch e.Type {
	case "session.execution.started":
		wasBusy := b.busy()
		b.running[d.SessionID], b.endDue = true, time.Time{}
		if root {
			b.ended, b.last = false, ""
		}
		// Not again for a turn a resync started, or one the server starts again after its subagents
		if !wasBusy {
			return b.fx.Started()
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
		b.pending = append(b.pending, p)
		if len(b.pending) > 1 {
			// Shown once the one before it is answered
			return nil
		}
		return b.fx.Asked(p)
	case "permission.replied":
		return b.drop(func(p Permission) bool { return p.ID == d.RequestID })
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
			return b.fx.Failed(failure(d.Error), b.end())
		case "session.execution.interrupted":
			b.end()
			return b.fx.Interrupted()
		}
		if len(b.running) > 0 {
			// Its subagents run on, and the server starts the worker's next turn once they ended
			b.ended = true
			return b.drop(mine)
		}
		return b.fx.Finished(b.end())
	}
	return nil
}

// handled are the event types Handle reads.
var handled = []string{"session.created", "session.execution.started", "session.text.ended", "permission.asked", "permission.replied",
	"session.execution.succeeded", "session.execution.failed", "session.execution.interrupted"}

// Tick ends, at now, a turn the server didn't start again within subagentGrace after its last subagent ended.
func (b *Bridge) Tick(now time.Time) error {
	if b.endDue.IsZero() || now.Before(b.endDue) {
		return nil
	}
	return b.fx.Finished(b.end())
}

// busy reports a turn in the worker's tree running, or ended only for now.
func (b *Bridge) busy() bool { return len(b.running) > 0 || b.ended }

// end forgets the turn, returning its last text.
func (b *Bridge) end() string {
	last := b.last
	b.ended, b.endDue, b.running, b.pending, b.last = false, time.Time{}, map[string]bool{}, nil, ""
	return last
}

// drop removes the pending requests gone matches: the last one's removal tells Effects.Answered, and the removal of
// the one shown while others wait asks the next.
func (b *Bridge) drop(gone func(Permission) bool) error {
	if len(b.pending) == 0 {
		return nil
	}
	shown := b.pending[0].ID
	b.pending = slices.DeleteFunc(b.pending, gone)
	return b.show(shown)
}

// show tells Effects of the request shown now, the one before being shown.
func (b *Bridge) show(shown string) error {
	switch {
	case len(b.pending) == 0 && shown != "":
		return b.fx.Answered()
	case len(b.pending) > 0 && b.pending[0].ID != shown:
		return b.fx.Asked(b.pending[0])
	}
	return nil
}

// Sessions are the worker's session and its subagents'.
func (b *Bridge) Sessions() []string { return slices.Sorted(maps.Keys(b.tree)) }

// Resync takes the server's word, after the event stream broke or when the worker's TUI comes back to its session:
// sessions, the worker's session's subagents', running, the sessions that run a turn now, and pending, their
// permission requests. A turn that ended meanwhile ends, one that started starts.
func (b *Bridge) Resync(sessions []string, running map[string]bool, pending []Permission) error {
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
		return b.fx.Finished(b.end())
	}
	var err error
	if !wasBusy && len(now) > 0 {
		err = b.fx.Started()
	}
	b.running = now
	// Its turn ended, the worker's subagents may run on: the last one's end starts the grace
	b.endDue, b.ended = time.Time{}, len(now) > 0 && !now[b.Root]
	shown, known := "", map[string]int{}
	for i, p := range b.pending {
		known[p.ID] = i + 1
	}
	if len(b.pending) > 0 {
		shown = b.pending[0].ID
	}
	b.pending = slices.DeleteFunc(pending, func(p Permission) bool { return !b.tree[p.SessionID] })
	// Those known keep their order, oldest first; the new ones come after
	slices.SortStableFunc(b.pending, func(x, y Permission) int {
		return cmp.Compare(cmp.Or(known[x.ID], len(known)+1), cmp.Or(known[y.ID], len(known)+1))
	})
	return errors.Join(err, b.show(shown))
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
