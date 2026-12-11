package opencode

import (
	"encoding/json"
	"slices"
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

// Handle acts on event e at now.
func (b *Bridge) Handle(e Event, now time.Time) error {
	var d struct {
		SessionID string `json:"sessionID"`
		ParentID  string `json:"parentID"`
		RequestID string `json:"requestID"`
		Text      string `json:"text"`
		Error     struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(e.Data, &d) != nil {
		return nil
	}
	if e.Type == "session.created" && b.tree[d.ParentID] {
		b.tree[d.SessionID] = true
		return nil
	}
	if !b.tree[d.SessionID] {
		return nil
	}
	root := d.SessionID == b.Root
	switch e.Type {
	case "session.execution.started":
		wasBusy := b.busy()
		b.running[d.SessionID] = true
		if root {
			b.ended, b.endDue = false, time.Time{}
			return b.fx.Started()
		}
		if !wasBusy {
			return b.fx.Started()
		}
	case "session.text.ended":
		if root {
			b.last = d.Text
		}
	case "permission.asked":
		var p Permission
		if json.Unmarshal(e.Data, &p) != nil || p.ID == "" {
			return nil
		}
		b.pending = append(b.pending, p)
		if len(b.pending) > 1 {
			// Shown once the one before it is answered
			return nil
		}
		return b.fx.Asked(p)
	case "permission.replied":
		return b.drop(func(p Permission) bool { return p.ID == d.RequestID }, true)
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		delete(b.running, d.SessionID)
		// A stopped turn takes its pending requests along, without a reply event; a subagent's, while the worker's
		// turn goes on
		if err := b.drop(func(p Permission) bool { return p.SessionID == d.SessionID }, !root); err != nil {
			return err
		}
		if !root {
			if b.ended && len(b.running) == 0 {
				b.endDue = now.Add(subagentGrace)
			}
			return nil
		}
		switch e.Type {
		case "session.execution.failed":
			b.reset()
			return b.fx.Failed(d.Error.Message, b.last)
		case "session.execution.interrupted":
			b.reset()
			return b.fx.Interrupted()
		}
		if len(b.running) > 0 {
			b.ended = true
			return nil
		}
		b.reset()
		return b.fx.Finished(b.last)
	}
	return nil
}

// Tick ends, at now, a turn the server didn't start again within subagentGrace after its last subagent ended.
func (b *Bridge) Tick(now time.Time) error {
	if b.endDue.IsZero() || now.Before(b.endDue) {
		return nil
	}
	b.reset()
	return b.fx.Finished(b.last)
}

// busy reports a turn in the worker's tree running, or ended only for now.
func (b *Bridge) busy() bool { return len(b.running) > 0 || b.ended }

func (b *Bridge) reset() {
	b.ended, b.endDue, b.running = false, time.Time{}, map[string]bool{}
	b.pending = nil
}

// drop removes the pending requests gone matches; answered, the last one's removal tells Effects.Answered, and
// the removal of the one shown while others wait asks the next.
func (b *Bridge) drop(gone func(Permission) bool, answered bool) error {
	if len(b.pending) == 0 {
		return nil
	}
	shown := b.pending[0].ID
	b.pending = slices.DeleteFunc(b.pending, gone)
	switch {
	case len(b.pending) == 0 && answered:
		return b.fx.Answered()
	case len(b.pending) > 0 && b.pending[0].ID != shown:
		// The next one is now the one shown
		return b.fx.Asked(b.pending[0])
	}
	return nil
}

// Sync replaces the pending requests with those the server lists (after the event stream broke), telling Effects
// what changed.
func (b *Bridge) Sync(pending []Permission) error {
	had := len(b.pending)
	b.pending = slices.DeleteFunc(pending, func(p Permission) bool { return !b.tree[p.SessionID] })
	switch {
	case len(b.pending) > 0:
		return b.fx.Asked(b.pending[0])
	case had > 0:
		return b.fx.Answered()
	}
	return nil
}
