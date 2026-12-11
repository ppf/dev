package opencode

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

type fakeFx struct{ got []string }

func (f *fakeFx) Started() error { f.got = append(f.got, "started"); return nil }
func (f *fakeFx) Asked(p Permission) error {
	f.got = append(f.got, "asked "+p.ID+" "+p.Action)
	return nil
}
func (f *fakeFx) Answered() error               { f.got = append(f.got, "answered"); return nil }
func (f *fakeFx) Finished(last string) error    { f.got = append(f.got, "finished "+last); return nil }
func (f *fakeFx) Failed(why, last string) error { f.got = append(f.got, "failed "+why); return nil }
func (f *fakeFx) Interrupted() error            { f.got = append(f.got, "interrupted"); return nil }

func ev(typ string, data map[string]any) Event {
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return Event{Type: typ, Data: raw}
}

func sid(s string) map[string]any { return map[string]any{"sessionID": s} }

var t0 = time.Unix(1_800_000_000, 0)

func run(t *testing.T, b *Bridge, events ...Event) {
	t.Helper()
	for _, e := range events {
		if err := b.Handle(e, t0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBridgeTurnWithPermission(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_root", "action": "edit", "resources": []string{"hello.txt"}}),
		ev("permission.replied", map[string]any{"sessionID": "ses_root", "requestID": "per_1", "reply": "once"}),
		ev("session.text.ended", map[string]any{"sessionID": "ses_root", "text": "DONE"}),
		ev("session.execution.succeeded", sid("ses_root")),
	)
	want := []string{"started", "asked per_1 edit", "answered", "finished DONE"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestBridgeIgnoresOtherSessions(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_other")),
		ev("permission.asked", map[string]any{"id": "per_9", "sessionID": "ses_other", "action": "shell"}),
		ev("session.execution.succeeded", sid("ses_other")),
	)
	if len(fx.got) != 0 {
		t.Fatalf("got %q for another session", fx.got)
	}
}

func TestBridgeInterruptDropsPending(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_root", "action": "shell"}),
		ev("session.execution.interrupted", map[string]any{"sessionID": "ses_root", "reason": "user"}),
	)
	want := []string{"started", "asked per_1 shell", "interrupted"}
	if !slices.Equal(fx.got, want) || len(b.Pending()) != 0 {
		t.Fatalf("got %q pending %v, want %q none", fx.got, b.Pending(), want)
	}
}

func TestBridgeFailed(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.execution.failed", map[string]any{"sessionID": "ses_root", "error": map[string]any{"type": "quota", "message": "monthly allowance used up"}}),
	)
	want := []string{"started", "failed monthly allowance used up"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

// The server ends the root's turn while a background subagent runs, and starts a new one once it ended.
func TestBridgeBackgroundSubagent(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_kid")),
		ev("session.execution.succeeded", sid("ses_root")),
		ev("permission.asked", map[string]any{"id": "per_2", "sessionID": "ses_kid", "action": "edit"}),
		ev("permission.replied", map[string]any{"sessionID": "ses_kid", "requestID": "per_2", "reply": "once"}),
		ev("session.execution.succeeded", sid("ses_kid")),
		ev("session.execution.started", sid("ses_root")),
		ev("session.text.ended", map[string]any{"sessionID": "ses_root", "text": "FIN"}),
		ev("session.execution.succeeded", sid("ses_root")),
	)
	want := []string{"started", "asked per_2 edit", "answered", "started", "finished FIN"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestBridgeSubagentEndsWithoutRestart(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_kid")),
		ev("session.text.ended", map[string]any{"sessionID": "ses_root", "text": "waiting"}),
		ev("session.execution.succeeded", sid("ses_root")),
		ev("session.execution.succeeded", sid("ses_kid")),
	)
	if err := b.Tick(t0.Add(subagentGrace - time.Second)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"started"}; !slices.Equal(fx.got, want) {
		t.Fatalf("before the grace: got %q, want %q", fx.got, want)
	}
	if err := b.Tick(t0.Add(subagentGrace)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"started", "finished waiting"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestBridgeSubagentInterruptedWithPending(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_kid")),
		ev("permission.asked", map[string]any{"id": "per_3", "sessionID": "ses_kid", "action": "shell"}),
		ev("session.execution.interrupted", sid("ses_kid")),
	)
	want := []string{"started", "asked per_3 shell", "answered"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestBridgeNextPendingShown(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b, ev("session.execution.started", sid("ses_root")))
	for i := 1; i <= 2; i++ {
		run(t, b, ev("permission.asked", map[string]any{"id": fmt.Sprintf("per_%d", i), "sessionID": "ses_root", "action": "shell"}))
	}
	run(t, b, ev("permission.replied", map[string]any{"sessionID": "ses_root", "requestID": "per_1"}))
	want := []string{"started", "asked per_1 shell", "asked per_2 shell"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestBridgeSync(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_root", "action": "shell"}),
	)
	if err := b.Sync(nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Sync([]Permission{{ID: "per_x", SessionID: "ses_other"}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"started", "asked per_1 shell", "answered"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestRulesAskByDefault(t *testing.T) {
	rules := Rules()
	if len(rules) == 0 || rules[0] != (Rule{Action: "*", Resource: "*", Effect: "ask"}) {
		t.Fatalf("first rule %v, want ask for everything", rules[0])
	}
	for _, r := range rules {
		if !slices.Contains([]string{"allow", "ask", "deny"}, r.Effect) || r.Action == "" || r.Resource == "" {
			t.Errorf("bad rule %+v", r)
		}
		if r.Effect == "allow" && slices.Contains([]string{"edit", "subagent", "*"}, r.Action) {
			t.Errorf("rule %+v allows a change", r)
		}
	}
}
