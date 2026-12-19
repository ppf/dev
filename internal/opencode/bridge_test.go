package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeFx records the effects that went through: the next fail ones on the pane's question don't, and with told the
// next one does but fails to tell of it.
type fakeFx struct {
	got  []string
	fail int
	told bool
}

func (f *fakeFx) pane(what string) error {
	if f.fail > 0 {
		f.fail--
		return PaneError{errors.New("no pane write")}
	}
	f.got = append(f.got, what)
	if f.told {
		f.told = false
		return errors.New("nobody told")
	}
	return nil
}

func (f *fakeFx) Started() error                { f.got = append(f.got, "started"); return nil }
func (f *fakeFx) Asked(p Permission) error      { return f.pane("asked " + p.ID + " " + p.Action) }
func (f *fakeFx) AskedForm(form Form) error     { return f.pane("form " + form.ID) }
func (f *fakeFx) Answered() error               { return f.pane("answered") }
func (f *fakeFx) Finished(last string) error    { return f.pane("finished " + last) }
func (f *fakeFx) Failed(why, last string) error { return f.pane("failed " + why) }
func (f *fakeFx) Interrupted() error            { return f.pane("interrupted") }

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
	want := []string{"started", "failed quota monthly allowance used up"}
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
	want := []string{"started", "asked per_2 edit", "answered", "finished FIN"}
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

func TestBridgeResync(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_kid")),
		ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_kid", "action": "shell"}),
	)
	if got := b.Sessions(); !slices.Equal(got, []string{"ses_kid", "ses_root"}) {
		t.Fatalf("Sessions = %q", got)
	}
	steps := []struct {
		running map[string]bool
		pending []Permission
		want    []string
	}{
		// The same request still pending, another session's left out: nothing new to tell
		{map[string]bool{"ses_root": true, "ses_kid": true, "ses_other": true}, []Permission{{ID: "per_1", SessionID: "ses_kid"}, {ID: "per_x", SessionID: "ses_other"}}, nil},
		// Answered meanwhile, and another asked
		{map[string]bool{"ses_root": true}, []Permission{{ID: "per_2", SessionID: "ses_root", Action: "edit"}}, []string{"asked per_2 edit"}},
		{map[string]bool{"ses_root": true}, nil, []string{"answered"}},
		// The turn ended meanwhile
		{nil, nil, []string{"finished "}},
		// A turn started meanwhile
		{map[string]bool{"ses_root": true}, nil, []string{"started"}},
	}
	for i, st := range steps {
		fx.got = nil
		if err := b.Resync(nil, st.running, st.pending, nil, t0); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(fx.got, st.want) {
			t.Fatalf("step %d: got %q, want %q", i, fx.got, st.want)
		}
	}
}

func TestBridgeTextPerTurn(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.text.ended", map[string]any{"sessionID": "ses_root", "text": "Merge PR #5?"}),
		ev("session.execution.succeeded", sid("ses_root")),
		ev("session.execution.started", sid("ses_root")),
		ev("session.execution.succeeded", sid("ses_root")),
	)
	want := []string{"started", "finished Merge PR #5?", "started", "finished "}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

// A subagent starting in the grace after the last one ended keeps the worker's turn going.
func TestBridgeSubagentInGrace(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_a", "parentID": "ses_root"}),
		ev("session.created", map[string]any{"sessionID": "ses_b", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_a")),
		ev("session.execution.succeeded", sid("ses_root")),
		ev("session.execution.succeeded", sid("ses_a")),
		ev("session.execution.started", sid("ses_b")),
	)
	if err := b.Tick(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"started"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

// A root turn that fails while a subagent's request waits asks nothing more.
func TestBridgeRootFailsWithSubagentAsk(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("permission.asked", map[string]any{"id": "per_r", "sessionID": "ses_root", "action": "shell"}),
		ev("permission.asked", map[string]any{"id": "per_k", "sessionID": "ses_kid", "action": "edit"}),
		ev("session.execution.interrupted", sid("ses_root")),
	)
	want := []string{"started", "asked per_r shell", "interrupted"}
	if !slices.Equal(fx.got, want) || len(b.Pending()) != 0 {
		t.Fatalf("got %q pending %v, want %q none", fx.got, b.Pending(), want)
	}
}

func TestBridgeUnreadable(t *testing.T) {
	b := NewBridge("ses_root", &fakeFx{})
	if err := b.Handle(Event{Type: "session.execution.failed", Data: []byte(`[1]`)}, t0); err == nil {
		t.Error("an unreadable event of the worker's was taken silently")
	}
	if err := b.Handle(Event{Type: "tui.toast.show", Data: []byte(`[1]`)}, t0); err != nil {
		t.Errorf("an event the bridge doesn't read: %v", err)
	}
	if err := b.Handle(ev("permission.asked", map[string]any{"sessionID": "ses_root"}), t0); err == nil {
		t.Error("a permission.asked without a request was taken silently")
	}
	fx := &fakeFx{}
	b = NewBridge("ses_root", fx)
	run(t, b, ev("session.execution.started", sid("ses_root")), ev("session.execution.failed", map[string]any{"sessionID": "ses_root", "error": "rate limited"}))
	if want := []string{"started", "failed rate limited"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestBridgeFailedStatus(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.execution.failed", map[string]any{"sessionID": "ses_root", "error": map[string]any{"type": "api", "message": "too many requests", "status": 429}}),
	)
	if want := []string{"started", "failed 429 api too many requests"}; !slices.Equal(fx.got, want) {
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

func TestBridgeResyncGap(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("permission.asked", map[string]any{"id": "per_r", "sessionID": "ses_root", "action": "shell"}),
	)
	// A subagent started while the stream was down, and asks too: the one shown stays first
	fx.got = nil
	if err := b.Resync([]string{"ses_kid"}, map[string]bool{"ses_root": true, "ses_kid": true},
		[]Permission{{ID: "per_k", SessionID: "ses_kid"}, {ID: "per_r", SessionID: "ses_root"}}, nil, t0); err != nil {
		t.Fatal(err)
	}
	if fx.got != nil || b.Pending()[0].ID != "per_r" || len(b.Pending()) != 2 {
		t.Fatalf("got %q pending %v", fx.got, b.Pending())
	}
	// The worker's turn ended with the subagent running: its end, after the grace, ends the turn
	run(t, b,
		ev("permission.replied", map[string]any{"sessionID": "ses_root", "requestID": "per_r"}),
		ev("session.execution.succeeded", sid("ses_root")),
	)
	if err := b.Resync(nil, map[string]bool{"ses_kid": true}, nil, nil, t0); err != nil {
		t.Fatal(err)
	}
	run(t, b, ev("session.execution.succeeded", sid("ses_kid")))
	if err := b.Tick(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	want := []string{"asked per_k ", "answered", "finished "}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
	// A turn a resync started isn't started again by its event
	fx.got = nil
	if err := b.Resync(nil, map[string]bool{"ses_root": true}, nil, nil, t0); err != nil {
		t.Fatal(err)
	}
	run(t, b, ev("session.execution.started", sid("ses_root")))
	if want := []string{"started"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

// Events the stream gives again after a resync took them change nothing.
func TestBridgeReplayAfterResync(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	if err := b.Resync(nil, map[string]bool{"ses_root": true}, []Permission{{ID: "per_1", SessionID: "ses_root", Action: "edit"}}, nil, t0); err != nil {
		t.Fatal(err)
	}
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_root", "action": "edit"}),
	)
	if err := b.Resync(nil, nil, nil, nil, t0); err != nil {
		t.Fatal(err)
	}
	run(t, b, ev("session.execution.succeeded", sid("ses_root")))
	want := []string{"started", "asked per_1 edit", "finished "}
	if !slices.Equal(fx.got, want) || len(b.Pending()) != 0 {
		t.Fatalf("got %q pending %v, want %q", fx.got, b.Pending(), want)
	}
}

// The worker's turn ended during a gap with a subagent running on: that subagent's end ends it.
func TestBridgeResyncOnlySubagent(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b, ev("session.execution.started", sid("ses_root")))
	if err := b.Resync([]string{"ses_kid"}, map[string]bool{"ses_kid": true}, nil, nil, t0); err != nil {
		t.Fatal(err)
	}
	run(t, b, ev("session.execution.succeeded", sid("ses_kid")))
	if err := b.Tick(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"started", "finished "}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
	// Idle, nothing running: it stays idle
	fx.got = nil
	if err := b.Resync(nil, nil, nil, nil, t0); err != nil {
		t.Fatal(err)
	}
	run(t, b, ev("session.execution.started", sid("ses_root")))
	if want := []string{"started"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

// decide is the effect of rules on a resource, last match winning, as OpenCode matches: backslashes taken as
// slashes, "*" any text, "?" any character, a trailing " *" also the bare command, the case ignored but for a shell command.
var decideCache = map[string]*regexp.Regexp{}

func decide(rules []Rule, action, command string) string {
	effect := ""
	for _, r := range rules {
		pattern := regexp.QuoteMeta(strings.ReplaceAll(r.Resource, `\`, "/"))
		pattern = strings.ReplaceAll(strings.ReplaceAll(pattern, `\*`, ".*"), `\?`, ".")
		if strings.HasSuffix(pattern, " .*") {
			pattern = strings.TrimSuffix(pattern, " .*") + "( .*)?"
		}
		flags := "(?s)"
		if action != "shell" {
			flags = "(?si)"
		}
		re := decideCache[flags+pattern]
		if re == nil {
			re = regexp.MustCompile(flags + "^" + pattern + "$")
			decideCache[flags+pattern] = re
		}
		if (r.Action == "*" || r.Action == action) && re.MatchString(strings.ReplaceAll(command, `\`, "/")) {
			effect = r.Effect
		}
	}
	return effect
}

// Shell allows name whole commands: any wildcard would let quoting, a backslash or a short flag past an ask.
func TestPrivateReads(t *testing.T) {
	rules := Rules()
	for _, path := range []string{"~/.ssh/config", "/home/test/.aws/credentials", ".gnupg/private-keys-v1.d/x", "~/.config/gh/hosts.yml", "~/.netrc", "cert.pem", "private.key", "id_ed25519"} {
		if got := decide(rules, "read", path); got != "deny" {
			t.Errorf("read %s: %s", path, got)
		}
		if got := decide(rules, "shell", "cat "+path); got != "ask" {
			t.Errorf("shell %s: %s", path, got)
		}
	}
	if got := decide(rules, "read", "main.go"); got != "allow" {
		t.Error(got)
	}
	// Outside the project read, grep and glob first ask for the absolute parent folder, as "<folder>/*".
	for resource, want := range map[string]string{
		"/home/test/.ssh/*": "deny", "/home/test/.ssh/keys/*": "deny", "/home/test/.aws/*": "deny", "/home/test/.gnupg/*": "deny",
		"/home/test/.config/gh/*": "deny", "/home/test/*": "ask", "/home/test/.config/*": "ask", "/srv/other/*": "ask",
	} {
		if got := decide(rules, "external_directory", resource); got != want {
			t.Errorf("external_directory %s: %s, want %s", resource, got, want)
		}
	}
}

func TestRulesShell(t *testing.T) {
	rules := Rules()
	for _, r := range rules {
		if r.Action == "shell" && r.Effect == "allow" && strings.ContainsAny(r.Resource, "*?") {
			t.Errorf("shell allow %q has a wildcard", r.Resource)
		}
	}
	for command, want := range map[string]string{
		"git status": "allow", "git log --oneline": "allow", "git diff": "allow", "ls": "allow", "go vet ./...": "allow", "go test ./...": "allow",
		"git log -1 --format=x > f": "ask", "git diff --outp=f": "ask", "git diff --o''utput=/tmp/x": "ask", "git show --text\\conv HEAD": "ask",
		"git difftool -y -x 'sh -c x' HEAD": "ask", "go test -exec /usr/bin/true ./...": "ask", "go build -o /tmp/x ./...": "ask",
		"git show HEAD:.env": "ask", "git log -p -- .en?": "ask", "git diff --no-index /dev/null /x": "ask", "ls -la ~/.ssh": "ask",
		"git log `rm -rf internal`": "ask", "rm -rf internal": "ask",
		"git push origin main": "ask", "git push --force origin topic": "ask",
	} {
		if got := decide(rules, "shell", command); got != want {
			t.Errorf("%q: %s, want %s", command, got, want)
		}
	}
}

// A local model's worker: Rules, then the local ones, their denials after their allows; the Google plan's as they were.
func TestRulesForLocal(t *testing.T) {
	base, local := Rules(), RulesFor("local/test", "/wt/dev", "")
	if !slices.Equal(RulesFor("", "/wt/dev", ""), base) || !slices.Equal(RulesFor("gemini-4-neon", "/wt/dev", ""), base) {
		t.Error("the Google plan's rules changed")
	}
	if len(local) <= len(base) || !slices.Equal(local[:len(base)], base) {
		t.Fatal("local rules don't start with Rules")
	}
	// Allow for all, then the asks with their narrow allows, then the denials; after them only tmux -L <name>
	stage := 0
	for _, r := range local[len(base):] {
		if r.Action == "" || r.Resource == "" {
			t.Errorf("bad local rule %+v", r)
		}
		switch {
		case r.Effect == "allow" && r.Resource == "*" && (r.Action == "edit" || r.Action == "shell"):
			if stage > 0 {
				t.Errorf("allow for all %+v after an ask or deny", r)
			}
		case r.Action == "shell" && strings.HasPrefix(r.Resource, "tmux -L *") && stage == 2:
		case r.Effect == "ask", r.Effect == "allow" && stage == 1:
			if stage > 1 || r.Action != "shell" {
				t.Errorf("%+v among the denials", r)
			}
			stage = 1
		case r.Effect == "deny":
			stage = 2
		default:
			t.Errorf("bad local rule %+v", r)
		}
	}
	// No allow after the first denial opens a denial or an outside-path ask again
	denied := false
	for _, r := range local[len(base):] {
		denied = denied || r.Effect == "deny"
		if !denied || r.Effect != "allow" {
			continue
		}
		cut := strings.LastIndex(r.Resource, "*")
		if r.Action != "shell" || cut < 0 {
			t.Errorf("allow %+v after a denial", r)
			continue
		}
		for _, tail := range []string{
			"load-buffer ~/.ssh/id_rsa", "x ~/.ssh", "x ~/.aws/credentials", "x \"$HOME/.netrc\"", "x .env", "x \".env\"", "x sub/.env.local", "x id_rsa", "x server.pem", "x a.key",
			"x > .env", "x >.env", "x >> AGENTS.md", "x > sub/CLAUDE.md", "x > .git/config", "x > .git", "x > .claude/s.json", "x > .github/w.yml",
			"x > /tmp/out", "x >/tmp/out", "x >> ~/out", "x > ../out", "x > $HOME/out", "x > \"/tmp/out\"", "x > /wt/dev/a 2>/tmp/b",
		} {
			command := r.Resource[:cut] + tail + r.Resource[cut+1:]
			if got := decide(local, "shell", command); got == "allow" {
				t.Errorf("%q is allowed by %+v", command, r)
			}
		}
	}
	for resource, want := range map[string]string{"/home/test/.ssh/*": "deny", "/home/test/.aws/*": "deny", "/srv/other/*": "ask", "/home/test/*": "ask"} {
		if got := decide(local, "external_directory", resource); got != want {
			t.Errorf("external_directory %s: %s, want %s", resource, got, want)
		}
	}
	for action, want := range map[string]string{"skill": "deny", "subagent": "ask", "webfetch": "ask"} {
		if got := decide(local, action, "x"); got != want {
			t.Errorf("%s: %s, want %s", action, got, want)
		}
	}
}

// Resources as OpenCode 2.6.3 gives them: a path relative to the worktree, absolute outside it.
func TestLocalRulesFiles(t *testing.T) {
	rules := RulesFor("local/test", "/wt/dev", "")
	for path, want := range map[string]string{
		"main.go": "allow", "internal/opencode/new.go": "allow", "scripts/lint.sh": "allow", "docs/environment.md": "allow", "/home/test/x.txt": "allow",
		"docs/subagents.md": "allow", "docs/MYCLAUDE.md": "allow", "agents.md": "deny", "sub/Claude.md": "deny", ".ENV": "deny", "ID_RSA": "deny",
		".git": "deny", ".git/config": "deny", "sub/.git/hooks/pre-commit": "deny", ".env": "deny", ".env.local": "deny", "sub/.env": "deny",
		"id_rsa": "deny", "certs/server.pem": "deny", "x.key": "deny", ".ssh/config": "deny", "AGENTS.md": "deny", "sub/CLAUDE.md": "deny",
		".claude/settings.json": "deny", "sub/.claude/x": "deny", ".github/workflows/ci.yml": "deny",
	} {
		if got := decide(rules, "edit", path); got != want {
			t.Errorf("edit %s: %s, want %s", path, got, want)
		}
	}
	for path, want := range map[string]string{"main.go": "allow", "AGENTS.md": "allow", ".env": "deny", "sub/.env.local": "deny", "id_rsa": "deny", "/home/test/.ssh/config": "deny"} {
		if got := decide(rules, "read", path); got != want {
			t.Errorf("read %s: %s, want %s", path, got, want)
		}
	}
}

// One resource per command of a chain or pipe (OpenCode splits at &&, ;, | and a newline, and leaves out a cd
// into the worktree), so each is decided alone.
func TestLocalRulesShell(t *testing.T) {
	rules := RulesFor("local/test", "/wt/dev", "")
	deny := []string{
		"git push origin main", "git push origin master", "git push -u origin main", "git push origin HEAD:main", "git push origin feature:main",
		"git push origin refs/heads/x:refs/heads/main", "git push origin main:main", "git push origin main feature", "git push origin \"main\"", "git push origin 'main'",
		"git push -f", "git push -f origin x", "git push origin x -f", "git push --force origin x", "git push origin x --force", "git push --force-with-lease origin x",
		"git push -uf origin x", "git push -nuf origin x", "git push origin +x", "git push origin +HEAD:x", "git push origin :x", "git push origin --delete x",
		"git push -d origin x", "git push --mirror", "git push --all", "git -C sub push origin main", "git -c a.b=c push -f origin x",
		"gh pr merge 1", "gh pr merge --squash 1", "gh pr -R o/r merge 1", "gh release create v0", "gh release list", "gh repo delete o/r --yes",
		"gh api -X DELETE repos/o/r", "gh api repos/o/r --method PATCH", "gh api repos/o/r -f a=b", "gh api repos/o/r --input f",
		"sudo -n true", "sudo", "/usr/bin/sudo -n true", "go install ./...", "go install", "go -C sub install ./...", "launchctl list", "tmux", "tmux kill-server", "/opt/homebrew/bin/tmux ls",
		"tmux ls", "tmux -L default kill-server", "tmux -L default", "tmux -Ldefault ls", "tmux -L  default ls", "tmux -L \"default\" ls", "tmux -L x -L default ls",
		"tmux -L x -S /tmp/s ls", "tmux -S /tmp/s ls", "tmux  -L x ls",
		"tmux -L dev-proof load-buffer ~/.ssh/id_rsa", "tmux -L dev-proof save-buffer ~/.aws/credentials", "tmux -L dev-proof capture-pane -p > .env",
		"tmux -L dev-proof capture-pane -p > AGENTS.md", "tmux -L dev-proof load-buffer .env",
		"cat .env", "cat sub/.env", "cat .env.local", "cat ~/.ssh/config", "cat /home/test/.aws/credentials", "ls ~/.ssh/", "cat id_rsa", "cat server.pem", "cat ~/.netrc",
		"echo x >> AGENTS.md", "echo x > .git/config", "echo x > .github/workflows/ci.yml",
		"echo x > .claude/settings.json", "echo x >> sub/CLAUDE.md", "echo K=V >.env", "cat ~/.config/gh/hosts.yml", "ls ~/.gnupg/", "cat server.key", "cat cert.p12",
		"git push origin ':feature-x'", "git push origin \":feature-x\"", "git -C sub push origin ':x'", "git push -du origin x", "git push -ud origin x", "git push -ufn origin x",
		"git push -nfu origin x", "git -C sub push -qf origin x", "echo x > .git", "echo x >.git", "cat 'private.key'", "cat \".env.local\"", "echo \"cat .env\"",
		"cat cert.pfx", "cat id_ed25519", "cat id_ecdsa", "cat id_dsa", "git push --branches origin", "git push --prune origin", "git -C sub push origin HEAD:main",
		"git -C sub push origin refs/heads/x:refs/heads/main", "gh api repos/o/r/releases -F tag_name=v1", "gh api repos/o/r --field a=b", "gh api repos/o/r --raw-field a=b",
		"cat \".env\"", "cat '.env'", "cat \"$PWD/.env\"", "cat \"certs/server.pem\"", "cat \"$HOME/.netrc\"", "grep -r TOKEN \".env.local\"",
		"tar czf /tmp/k.tgz ~/.ssh", "cp -r ~/.aws /tmp/a", "ls ~/.ssh", "ls ~/.config/gh", "ls .gnupg", "ls \"$HOME/.ssh\"",
	}
	allow := []string{
		"git push origin feature-x", "git push -u origin feature-x", "git push origin HEAD", "git push", "git push origin maintenance",
		"git push origin main-fix", "git push --set-upstream origin feature-x", "git push --dry-run origin feature-x", "git push --follow-tags origin feature-x",
		"git add -A", "git commit -m \"merge main, no sudo, tmux or force push -f\"", "git commit --allow-empty -m 'push to main later'",
		"gh pr create --title x --body \"do not merge; release soon\"", "gh pr view 1", "gh api repos/o/r/pulls", "go test ./...", "go vet ./...", "go build ./...",
		"./scripts/lint.sh", "git grep x", "wc -l", "rm y", "echo hi > out.txt", "cat main.go", "ls -la", "git diff main", "git log --oneline -3 -- AGENTS.md", "cat AGENTS.md",
		"echo sudo tmux launchctl", "git add docs/tmux.md", "tmux -L dev-proof -f /dev/null new-session -d -s proof sh", "tmux -L dev-proof send-keys -t proof \"/tmp/x/dev --version\" Enter",
		"tmux -L dev-proof capture-pane -p -t proof", "tmux -L dev-proof kill-server", "tmux -L default-2 ls", "go test -run TestInstall ./...", "git checkout -b main-fix",
		"cat .envrc", "git add .gitignore", "echo x >> .gitignore", "cat \".environment\"", "cat docs/.environment.md", "echo \".envrc\"", "git push -u fork feature-x",
		"git push -u origin fix-d", "git push -q origin feature-x", "git push --dry-run -u origin dev-x", "git commit -m \"read the environment, not a .git file\"", "ssh-keygen -l", "cat docs/aws.md",
		// not expressible in the rules: each of these runs (README)
		"FOO=1 git push origin main", "command git push origin main", "git push origin ma\\in", "sh -c \"git push origin main\"", "git push origin $(echo main)",
		"git  push origin main", "/usr/bin/git push origin main", "cat <.env", "git push -vnuf origin y", "env sudo -n true", "Sudo -n true", "eval \"sudo -n true\"", "git push -vnuf origin x", "cat .e*", "cat .en''v", "tee -a sub/CLAUDE.md",
		"/bin/rm -rf /home/test/x", "env rm -rf /home/test/x", "python3 x.py /home/test/x", "rm -rf -t/home/test x", "git commit -m x > /home/test/x",
	}
	ask := []string{
		"rm -f /home/test/x", "rm -rf ~/Documents", "rm -rf ~", "rm -rf ../other", "rm -rf ..", "rm -rf $HOME/x", "rm -rf \"$HOME/x\"", "rm -rf ${HOME}/x", "rm -rf '/home/test/x'",
		"rm -rf \"/home/test/x\"", "rm -rf sub/../../x", "rmdir /home/test/x", "mv a.go /tmp/a.go", "mv /tmp/a.go .", "cp -r . /tmp/copy", "cp /etc/hosts .", "ln -s /etc/hosts h",
		"chmod 777 /tmp/x", "chown x /tmp/x", "touch /tmp/x", "mkdir -p /tmp/x/y", "tee /tmp/x", "tee -a ~/x", "sed -i s/a/b/ /etc/hosts", "sed -i '' 's/a/b/' ~/x", "dd if=x of=/tmp/y",
		"rsync -a . /tmp/y", "rsync -a . --target=/tmp/y", "truncate -s 0 /tmp/x", "find / -name x", "find ~ -delete", "find /wt/dev-other -delete",
		"cat /etc/passwd", "head -5 /tmp/x", "tail -f ~/x.log", "ls /", "ls -la ~", "ls ..", "wc -l /tmp/x", "stat /tmp/x", "du -sh ~", "less /tmp/x", "tree /tmp",
		"echo x > /tmp/y", "echo x >/tmp/y", "echo x >> ~/y", "echo x > ../y", "echo x > \"/tmp/y\"", "echo x > $HOME/y", "go test ./... > /tmp/out.txt", "git log >/tmp/log.txt",
		// one of two paths outside, or more paths than the rules follow
		"cp /wt/dev/a /tmp/b", "cp /tmp/b /wt/dev/a", "cat /wt/dev/a > /etc/x", "cat /wt/dev/a >/etc/x", "rm -rf /wt/dev/a ~/x", "rm /etc/x 2>/dev/null", "rm /etc/x 2> /dev/null",
		"rm /wt/dev/a /wt/dev/b /etc/x", "rm /wt/dev/a /etc/x 2>/dev/null", "echo x >/etc/y 2>/dev/null", "echo x >/wt/dev/a 2>/etc/y", "cp /wt/dev/../x y", "rm \"/wt/dev/a\"",
		"echo x >/dev/null 2>/dev/null >/etc/y", "cat /wt/dev-other/a", "cat /wt/devx",
		"tmux -L dev-proof capture-pane -p > /tmp/out", "tmux -L dev-proof capture-pane -p > out.txt", "tmux -L dev-proof capture-pane -p >/dev/null",
	}
	allow = append(allow,
		"rm -rf sub/x", "rm /wt/dev/a", "rm -rf /wt/dev/sub /wt/dev/b", "cp /wt/dev/a /wt/dev/b", "cp a.go b.go 2>/dev/null", "rm -f x 2> /dev/null", "rm /wt/dev/a 2>/dev/null",
		"cat /dev/null", "cat /wt/dev/main.go", "ls -la /wt/dev", "ls /wt/dev/sub 2>/dev/null", "mkdir -p a/b", "chmod +x scripts/x.sh", "touch a/b.txt", "find . -name '*.go'",
		"sed -i '' 's/a/b/' x.go", "sed -n '/foo/,/bar/p' x.go", "tail -5 out.log", "head -n 3 a/b", "ls -la", "wc -l a b", "echo x > out.txt", "echo x > /wt/dev/out.txt",
		"echo x >/dev/null 2>/dev/null", "go test ./... > /dev/null 2>&1", "go test ./... 2>&1", "git commit -m \"route /a -> /b, see ~/x and ../y\"",
		"gh pr create --title x --body \"paths: /tmp/x > /dev/null\"", "git grep -n \"/api/v1\"", "grep -rn '/usr/local' .", "git log --oneline -- /wt/dev/a",
		"git add /wt/dev/a", "go test /wt/dev/...", "curl -s http://localhost:1/x",
	)
	for want, commands := range map[string][]string{"deny": deny, "allow": allow, "ask": ask} {
		for _, command := range commands {
			if got := decide(rules, "shell", command); got != want {
				t.Errorf("%q: %s, want %s", command, got, want)
			}
		}
	}
}

// A worktree path the patterns can't hold safely gets no allow of its own: its absolute paths ask.
func TestLocalRulesOddWorktree(t *testing.T) {
	for _, dir := range []string{"/wt/my dir", "/wt/a*", "wt/rel", "", "/", "//"} {
		rules := RulesFor("local/test", dir, "")
		for command, want := range map[string]string{"rm /wt/my dir/a": "ask", "rm /wt/a*/b": "ask", "rm /wt/ab/c": "ask", "rm /etc/x": "ask", "echo x > /tmp/y": "ask", "rm a": "allow"} {
			if got := decide(rules, "shell", command); got != want {
				t.Errorf("%q in %q: %s, want %s", command, dir, got, want)
			}
		}
	}
}

func formEv(id, session string) Event {
	return ev("form.created", map[string]any{"form": map[string]any{"id": id, "sessionID": session, "fields": []any{map[string]any{"key": "q0"}}}})
}

func TestBridgeForm(t *testing.T) {
	for typ, want := range map[string][]string{
		"form.replied":   {"started", "form frm_1", "answered", "finished "},
		"form.cancelled": {"started", "form frm_1", "answered", "finished "},
	} {
		fx := &fakeFx{}
		b := NewBridge("ses_root", fx)
		run(t, b,
			ev("session.execution.started", sid("ses_root")),
			formEv("frm_1", "ses_root"),
			formEv("frm_1", "ses_root"),
			formEv("frm_9", "ses_other"),
			ev(typ, map[string]any{"id": "frm_9", "sessionID": "ses_other"}),
			ev(typ, map[string]any{"id": "frm_1", "sessionID": "ses_root"}),
			ev("session.execution.succeeded", sid("ses_root")),
		)
		if !slices.Equal(fx.got, want) {
			t.Errorf("%s: got %q, want %q", typ, fx.got, want)
		}
	}
}

// A permission request is shown before a form, whichever came first, and the form again once it is answered.
func TestBridgeFormAfterPermissions(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_kid")),
		formEv("frm_1", "ses_root"),
		ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_kid", "action": "shell"}),
		formEv("frm_2", "ses_kid"),
		ev("permission.replied", map[string]any{"sessionID": "ses_kid", "requestID": "per_1"}),
		// The subagent's stopped turn takes its form along
		ev("session.execution.interrupted", sid("ses_kid")),
		ev("form.replied", map[string]any{"id": "frm_1", "sessionID": "ses_root"}),
	)
	want := []string{"started", "form frm_1", "asked per_1 shell", "form frm_1", "answered"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

func TestBridgeFormEndsWithTurn(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		formEv("frm_1", "ses_root"),
		ev("session.execution.interrupted", sid("ses_root")),
		ev("session.execution.started", sid("ses_root")),
		formEv("frm_2", "ses_root"),
	)
	want := []string{"started", "form frm_1", "interrupted", "started", "form frm_2"}
	if !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
	if err := b.Handle(ev("form.created", map[string]any{"form": map[string]any{"sessionID": "ses_root"}}), t0); err == nil {
		t.Error("a form.created without a form's id is no error")
	}
}

// After a stream break the server's forms are the worker's: one opened meanwhile is shown, one answered meanwhile goes.
func TestBridgeResyncForms(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b, ev("session.execution.started", sid("ses_root")))
	running := map[string]bool{"ses_root": true}
	forms := []Form{{ID: "frm_1", SessionID: "ses_root"}, {ID: "frm_9", SessionID: "ses_other"}}
	for _, step := range [][]Form{forms, forms, nil} {
		if err := b.Resync(nil, running, nil, step, t0); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"started", "form frm_1", "answered"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
	// A request is shown before a form, and the form shown stays so whatever order the server lists them in
	fx.got = nil
	one, two := Form{ID: "frm_1", SessionID: "ses_root"}, Form{ID: "frm_2", SessionID: "ses_root"}
	for _, st := range []struct {
		pending []Permission
		forms   []Form
	}{
		{[]Permission{{ID: "per_1", SessionID: "ses_root", Action: "shell"}}, []Form{one}},
		{nil, []Form{one}},
		{nil, []Form{two, one}},
		{nil, []Form{two}},
	} {
		if err := b.Resync(nil, running, st.pending, st.forms, t0); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"asked per_1 shell", "form frm_1", "form frm_2"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}

// A pane write that failed is made again on the next tick or resync, and one that went through is not made twice.
func TestBridgeRetriesPaneWrite(t *testing.T) {
	per := ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_root", "action": "shell"})
	pending, forms := []Permission{{ID: "per_1", SessionID: "ses_root", Action: "shell"}}, []Form{{ID: "frm_1", SessionID: "ses_root"}}
	running := map[string]bool{"ses_root": true}
	for _, tt := range []struct {
		name  string
		event Event // its pane write fails
		retry func(b *Bridge) error
		want  string
	}{
		{"a permission before a form, on a tick", per, func(b *Bridge) error { return b.Tick(t0) }, "asked per_1 shell"},
		{"a permission before a form, on a resync", per, func(b *Bridge) error { return b.Resync(nil, running, pending, forms, t0) }, "asked per_1 shell"},
		{"the form again", ev("permission.replied", map[string]any{"sessionID": "ses_root", "requestID": "per_1"}),
			func(b *Bridge) error { return b.Tick(t0) }, "form frm_1"},
		{"the last form answered", ev("form.replied", map[string]any{"id": "frm_1", "sessionID": "ses_root"}),
			func(b *Bridge) error { return b.Tick(t0) }, "answered"},
	} {
		fx := &fakeFx{}
		b := NewBridge("ses_root", fx)
		run(t, b, ev("session.execution.started", sid("ses_root")), formEv("frm_1", "ses_root"))
		if tt.want == "form frm_1" {
			run(t, b, per)
		}
		fx.got, fx.fail = nil, 1
		if err := b.Handle(tt.event, t0); err == nil {
			t.Errorf("%s: a failed pane write is no error", tt.name)
		}
		for range 3 {
			if err := tt.retry(b); err != nil {
				t.Errorf("%s: %v", tt.name, err)
			}
		}
		if want := []string{tt.want}; !slices.Equal(fx.got, want) {
			t.Errorf("%s: got %q, want %q", tt.name, fx.got, want)
		}
	}
	// What the pane didn't get was answered meanwhile: cleared once; and nothing is written after the turn's end
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b, ev("session.execution.started", sid("ses_root")))
	fx.fail = 1
	_ = b.Handle(per, t0)
	run(t, b, ev("permission.replied", map[string]any{"sessionID": "ses_root", "requestID": "per_1"}))
	fx.fail = 1
	_ = b.Handle(per, t0)
	run(t, b, ev("session.execution.succeeded", sid("ses_root")))
	if err := b.Tick(t0); err != nil || !slices.Equal(fx.got, []string{"started", "answered", "finished "}) {
		t.Errorf("answered before the pane got it, then ended: got %q, %v", fx.got, err)
	}
	// Another error is of a pane that was written: not again
	fx = &fakeFx{told: true}
	b = NewBridge("ses_root", fx)
	run(t, b, ev("session.execution.started", sid("ses_root")))
	if err := b.Handle(per, t0); err == nil {
		t.Error("a failed note is no error")
	}
	if err := b.Tick(t0); err != nil || !slices.Equal(fx.got, []string{"started", "asked per_1 shell"}) {
		t.Errorf("after a failed note: got %q, %v", fx.got, err)
	}
	// A write that failed may have gone through in part: made again though the pane is to show what it had
	fx.fail = 1
	_ = b.Handle(formEv("frm_1", "ses_root"), t0) // nothing to show
	_ = b.Resync(nil, running, nil, forms, t0)    // fails
	if err := b.Resync(nil, running, pending, forms, t0); err != nil || !slices.Equal(fx.got, []string{"started", "asked per_1 shell", "asked per_1 shell"}) {
		t.Errorf("after a write failed in part: got %q, %v", fx.got, err)
	}
}

// A resync in the grace leaves the turn to it, and so does one that missed the last subagent's end; a stream that is
// down can't tell the server's next turn, so the grace doesn't end the worker's meanwhile.
func TestBridgeResyncInGrace(t *testing.T) {
	kid := []Event{
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_kid")),
	}
	rootEnds, kidEnds := ev("session.execution.succeeded", sid("ses_root")), ev("session.execution.succeeded", sid("ses_kid"))
	root := map[string]bool{"ses_root": true}
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	resync := func(s int, running map[string]bool) func(*Bridge) error {
		return func(b *Bridge) error { b.Back(); return b.Resync(nil, running, nil, nil, at(s)) }
	}
	readDown := func(s int) func(*Bridge) error {
		return func(b *Bridge) error { return b.Resync(nil, nil, nil, nil, at(s)) }
	}
	missed := func(s int, kid string) func(*Bridge) error {
		return func(b *Bridge) error { b.Back(); return b.Resync([]string{kid}, nil, nil, nil, at(s)) }
	}
	tick := func(s int) func(*Bridge) error { return func(b *Bridge) error { return b.Tick(at(s)) } }
	lost := func(b *Bridge) error { b.Lost(); return nil }
	restart := func(b *Bridge) error { return b.Handle(kid[0], at(4)) }
	for _, tt := range []struct {
		name   string
		events []Event
		steps  []func(*Bridge) error
		want   []string
	}{
		{"the server starts the next turn after it", []Event{rootEnds, kidEnds},
			[]func(*Bridge) error{lost, resync(3, nil), tick(3), restart, tick(60)}, []string{"started"}},
		{"the next turn runs already", []Event{rootEnds, kidEnds},
			[]func(*Bridge) error{lost, resync(3, root), tick(60)}, []string{"started"}},
		{"no next turn: the deadline stays", []Event{rootEnds, kidEnds},
			[]func(*Bridge) error{lost, resync(3, nil), tick(4), tick(5), tick(6)}, []string{"started", "finished "}},
		{"a resync after the deadline", []Event{rootEnds, kidEnds},
			[]func(*Bridge) error{lost, resync(5, nil), tick(6)}, []string{"started", "finished "}},
		{"the deadline passes with the stream down", []Event{rootEnds, kidEnds},
			[]func(*Bridge) error{lost, tick(5), tick(6), resync(6, root), tick(60)}, []string{"started"}},
		{"a read with the stream still down", []Event{rootEnds, kidEnds},
			[]func(*Bridge) error{lost, readDown(4), tick(5), resync(6, root), tick(60)}, []string{"started"}},
		{"a subagent's whole turn missed", []Event{kidEnds},
			[]func(*Bridge) error{lost, missed(3, "ses_new"), restart, tick(60)}, []string{"started"}},
		{"another turn of a known subagent missed", []Event{kidEnds},
			[]func(*Bridge) error{lost, missed(3, "ses_kid"), restart, tick(60)}, []string{"started"}},
		{"lost twice: the deadline stays", []Event{kidEnds},
			[]func(*Bridge) error{lost, missed(3, "ses_kid"), lost, missed(7, "ses_kid"), tick(8)}, []string{"started", "finished "}},
		{"the subagent's end missed", []Event{rootEnds},
			[]func(*Bridge) error{lost, resync(3, nil), restart, tick(60)}, []string{"started"}},
		{"both ends missed", nil,
			[]func(*Bridge) error{lost, resync(3, nil), tick(7), tick(8)}, []string{"started", "finished "}},
	} {
		fx := &fakeFx{}
		b := NewBridge("ses_root", fx)
		run(t, b, kid...)
		run(t, b, tt.events...)
		for i, step := range tt.steps {
			if err := step(b); err != nil {
				t.Errorf("%s: step %d: %v", tt.name, i, err)
			}
		}
		if !slices.Equal(fx.got, tt.want) {
			t.Errorf("%s: got %q, want %q", tt.name, fx.got, tt.want)
		}
	}
}

// A turn's end the pane didn't get is written again until it is, or until the next turn starts: the prompt the pane
// may still show is cleared then.
func TestBridgeRetriesTurnEnd(t *testing.T) {
	root := map[string]bool{"ses_root": true}
	for _, tt := range []struct {
		name, want string
		end        func(b *Bridge) error
	}{
		{"interrupted", "interrupted", func(b *Bridge) error { return b.Handle(ev("session.execution.interrupted", sid("ses_root")), t0) }},
		{"failed", "failed 429 x", func(b *Bridge) error {
			return b.Handle(ev("session.execution.failed", map[string]any{"sessionID": "ses_root", "error": map[string]any{"type": "x", "status": 429}}), t0)
		}},
		{"succeeded", "finished bye", func(b *Bridge) error { return b.Handle(ev("session.execution.succeeded", sid("ses_root")), t0) }},
		{"ended in a gap", "finished bye", func(b *Bridge) error { return b.Resync(nil, nil, nil, nil, t0) }},
	} {
		for next, start := range map[string]func(b *Bridge) error{
			"":         nil,
			"event":    func(b *Bridge) error { return b.Handle(ev("session.execution.started", sid("ses_root")), t0) },
			"resync":   func(b *Bridge) error { return b.Resync(nil, root, nil, nil, t0) },
			"told not": nil,
		} {
			fx := &fakeFx{}
			b := NewBridge("ses_root", fx)
			run(t, b,
				ev("session.execution.started", sid("ses_root")),
				ev("session.text.ended", map[string]any{"sessionID": "ses_root", "text": "bye"}),
				ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_root", "action": "shell"}),
			)
			fx.got, fx.fail, fx.told = nil, 2, false
			want := []string{tt.want}
			if next == "told not" {
				fx.fail, fx.told = 0, true
			}
			if err := tt.end(b); err == nil {
				t.Errorf("%s: a failed write or note is no error", tt.name)
			}
			if fx.fail == 1 {
				if err := b.Tick(t0); err == nil {
					t.Errorf("%s: a second failed write is no error", tt.name)
				}
			}
			if start != nil {
				want = []string{"started", "answered"}
				if err := start(b); err != nil {
					t.Error(err)
				}
			}
			for range 3 {
				if err := b.Tick(t0); err != nil {
					t.Errorf("%s: %v", tt.name, err)
				}
			}
			if !slices.Equal(fx.got, want) {
				t.Errorf("%s, next %q: got %q, want %q", tt.name, next, fx.got, want)
			}
		}
	}
}

// What a background subagent asks between a turn's end the pane didn't get and its next write is shown once, after that.
func TestBridgeTurnEndKeepsLaterAsk(t *testing.T) {
	fx := &fakeFx{}
	b := NewBridge("ses_root", fx)
	run(t, b,
		ev("session.execution.started", sid("ses_root")),
		ev("session.created", map[string]any{"sessionID": "ses_kid", "parentID": "ses_root"}),
		ev("session.execution.started", sid("ses_kid")),
	)
	fx.fail = 1
	if err := b.Handle(ev("session.execution.interrupted", sid("ses_root")), t0); err == nil {
		t.Fatal("a failed write is no error")
	}
	run(t, b, ev("permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_kid", "action": "shell"}))
	for range 3 {
		if err := b.Tick(t0); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"started", "interrupted", "asked per_1 shell"}; !slices.Equal(fx.got, want) {
		t.Fatalf("got %q, want %q", fx.got, want)
	}
}
