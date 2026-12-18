package pageask

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const threeParts = `{"questions":[
 {"question":"Which color?","header":"Color","multiSelect":false,"options":[{"label":"Green","description":"g"},{"label":"Blue","description":"b"}]},
 {"question":"Which extras?","header":"Extras","multiSelect":true,"options":[{"label":"Salt","description":"s"},{"label":"Pepper","description":"p"}]},
 {"question":"When?","header":"When","multiSelect":false,"options":[{"label":"Now","description":""},{"label":"Later","description":""}]}]}`

// broker runs one on a fresh directory, short as macOS caps a socket's path.
func broker(t *testing.T) (*Broker, *atomic.Bool, context.CancelFunc) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pageask")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	allowed := new(atomic.Bool)
	allowed.Store(true)
	ready := make(chan struct{})
	b := &Broker{Dir: dir, Allowed: func() (bool, error) { return allowed.Load(), nil }, Known: func(_, pane string) bool { return pane == "%1" }, OnRun: func() { close(ready) }}
	ctx, stop := context.WithCancel(context.Background())
	var running sync.WaitGroup
	t.Cleanup(func() { stop(); running.Wait() })
	running.Go(func() {
		if err := b.Run(ctx); err != nil {
			t.Error(err)
		}
	})
	<-ready
	return b, allowed, stop
}

type outcome struct {
	answered bool
	let      string
	out      string
}

// ask holds threeParts as call id and returns once the page has it.
func ask(t *testing.T, b *Broker, id string) (Held, <-chan outcome) {
	t.Helper()
	return askInput(t, b, id, threeParts, nil)
}

// askInput is ask with input; takeErr is what handing the answer to Claude ends in.
func askInput(t *testing.T, b *Broker, id, input string, takeErr error) (Held, <-chan outcome) {
	t.Helper()
	done, held := make(chan outcome, 1), make(chan struct{})
	go func() {
		var o outcome
		o.answered, o.let, _ = Hold(context.Background(), Waiting{Dir: b.Dir, Pane: "%1", ID: id, Input: json.RawMessage(input),
			OnHeld: func() { close(held) }, Take: func(out []byte) error { o.out = string(out); return takeErr }})
		done <- o
	}()
	select {
	case <-held:
	case o := <-done:
		t.Fatalf("not held: %+v", o)
	}
	return b.List()[0], done
}

var picks = []Pick{{Options: []int{1}}, {Options: []int{0, 1}, Text: "lemon"}, {Text: "on Monday"}}

func TestAnswerOnce(t *testing.T) {
	b, _, _ := broker(t)
	h, done := ask(t, b, "toolu_1")
	if got, err := b.Answer(h.ID, "other", picks); got != Changed || err != nil {
		t.Errorf("another content: %q %v", got, err)
	}
	if got, err := b.Answer(h.ID, h.Digest, picks[:2]); got != "" || err == nil {
		t.Errorf("a question left out: %q %v", got, err)
	}
	if got, err := b.Answer(h.ID, h.Digest, picks); got != Sent || err != nil {
		t.Fatalf("answer: %q %v", got, err)
	}
	o := <-done
	if !o.answered || !strings.Contains(o.out, `"answers":{"When?":"on Monday","Which color?":"Blue","Which extras?":"Salt, Pepper, lemon"}`) {
		t.Errorf("hook: %+v", o)
	}
	if got, _ := b.Answer(h.ID, h.Digest, picks); got != Taken {
		t.Errorf("second answer: %q", got)
	}
	if len(b.List()) != 0 {
		t.Error("still listed")
	}
}

func TestLetGo(t *testing.T) {
	b, allowed, stop := broker(t)
	h, done := ask(t, b, "toolu_1")
	if got, err := b.ToTerminal(h.ID, h.Digest); got != Terminal || err != nil {
		t.Errorf("to the terminal: %q", got)
	}
	if o := <-done; o.answered || o.let != LetTerminal || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
	if got, _ := b.Answer(h.ID, h.Digest, picks); got != Terminal {
		t.Errorf("too late: %q", got)
	}
	_, done = ask(t, b, "toolu_2")
	allowed.Store(false)
	b.Recheck()
	if o := <-done; o.let != LetNobody {
		t.Errorf("no device: %+v", o)
	}
	allowed.Store(true)
	_, done = ask(t, b, "toolu_3")
	if err := Switch(b.Dir, false); err != nil {
		t.Fatal(err)
	}
	b.Recheck()
	if o := <-done; o.let != LetOff {
		t.Errorf("switched off: %+v", o)
	}
	if err := Switch(b.Dir, true); err != nil {
		t.Fatal(err)
	}
	reloadGrace = 100 * time.Millisecond
	t.Cleanup(func() { reloadGrace = 8 * time.Second })
	_, done = ask(t, b, "toolu_4")
	stop()
	if o := <-done; o.answered || o.out != "" {
		t.Errorf("dev serve stopped: %+v", o)
	}
}

// A call the page couldn't show whole, or answer without doubt, isn't held.
func TestParseRefuses(t *testing.T) {
	q := func(fields string) string { return `{"questions":[{"question":"Q?","header":"H",` + fields + `}]}` }
	for name, tt := range map[string]struct{ id, input string }{
		"no id":                          {"", threeParts},
		"an unknown field in a question": {"t", q(`"danger":"x","options":[{"label":"A"}]`)},
		"an unknown field in an option":  {"t", q(`"options":[{"label":"A","danger":"x"}]`)},
		"a label twice":                  {"t", q(`"options":[{"label":"A"},{"label":"A"}]`)},
		"a question twice":               {"t", `{"questions":[{"question":"Q?"},{"question":"Q?"}]}`},
		"no questions":                   {"t", `{"questions":[]}`},
		"not an object":                  {"t", `[]`},
	} {
		if c, err := Parse(tt.id, json.RawMessage(tt.input)); err == nil {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

// A repeated key would let the page show another text than Claude's own window: the last one wins in silence.
func TestParseRefusesARepeatedKey(t *testing.T) {
	for name, tt := range map[string]struct{ input, want string }{
		"questions":                 {`{"questions":[{"question":"Q?"}],"questions":[{"question":"R?"}]}`, `"questions" is repeated`},
		"question":                  {`{"questions":[{"question":"Q?","question":"R?"}]}`, `"question" is repeated`},
		"question, the second one":  {`{"questions":[{"question":"Q?"},{"question":"R?","question":"S?"}]}`, `"question" is repeated`},
		"label":                     {`{"questions":[{"question":"Q?","options":[{"label":"A","label":"B"}]}]}`, `"label" is repeated`},
		"label, the second option":  {`{"questions":[{"question":"Q?","options":[{"label":"A"},{"label":"B","label":"C"}]}]}`, `"label" is repeated`},
		"questions in another case": {`{"questions":[{"question":"Q?"}],"Questions":[{"question":"R?"}]}`, `"Questions" is repeated`},
		"question in another case":  {`{"questions":[{"question":"Q?","Question":"R?"}]}`, `"Question" is repeated`},
		"label in another case":     {`{"questions":[{"question":"Q?","options":[{"label":"A","Label":"B"}]}]}`, `"Label" is repeated`},
		"question, a Unicode fold":  {`{"questions":[{"question":"Q?","que\u017ftion":"R?"}]}`, `"queſtion" is repeated`},
		"no repeat":                 {`{"questions":[{"question":"Q?","options":[{"label":"A"},{"label":"B"}]},{"question":"R?"}]}`, ""},
	} {
		got := ""
		if _, err := Parse("t", json.RawMessage(tt.input)); err != nil {
			got = err.Error()
		}
		if got != tt.want {
			t.Errorf("%s: error %q, want %q", name, got, tt.want)
		}
	}
}

// The digest is the call's id and its whole input, also what the page doesn't show.
func TestDigest(t *testing.T) {
	digest := func(id, input string) string {
		c, err := Parse(id, json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		return c.Digest
	}
	same := digest("t", threeParts)
	if digest("t", strings.ReplaceAll(threeParts, "\n ", "")) != same {
		t.Error("spaces between fields change it")
	}
	if digest("u", threeParts) == same || digest("t", strings.Replace(threeParts, "Later", "Later\u200b", 1)) == same || digest("t", strings.Replace(threeParts, `{"questions"`, `{"metadata":1,"questions"`, 1)) == same {
		t.Error("another id or input has the same digest")
	}
}

func TestAnswersAsTheDialogAllows(t *testing.T) {
	c, err := Parse("t", json.RawMessage(threeParts))
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]Pick{
		"two of a single choice":    {Options: []int{0, 1}},
		"a pick and words of it":    {Options: []int{0}, Text: "x"},
		"no such option":            {Options: []int{2}},
		"a negative one":            {Options: []int{-1}},
		"nothing, or only a space ": {Text: " "},
	} {
		if got, err := c.Answers([]Pick{p, picks[1], picks[2]}); err == nil {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got, err := c.Answers([]Pick{picks[0], {Options: []int{1, 1}}, picks[2]}); err == nil {
		t.Errorf("an option twice: %v", got)
	}
}

// Encoding a message escapes these on the way to the broker: the call stays the same one.
func TestHeldWithHTMLCharacters(t *testing.T) {
	b, _, _ := broker(t)
	input := `{"questions":[{"question":"a && b < c > d \u2028?","header":"H","multiSelect":false,"options":[{"label":"x&y","description":"<b>"},{"label":"n\u0026o","description":""}]}]}`
	h, done := askInput(t, b, "toolu_1", input, nil)
	if got, err := b.Answer(h.ID, h.Digest, []Pick{{Options: []int{0}}}); got != Sent || err != nil {
		t.Fatalf("answer: %q %v", got, err)
	}
	var out struct {
		Hook struct {
			Input struct {
				Answers map[string]string `json:"answers"`
			} `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	if o := <-done; json.Unmarshal([]byte(o.out), &out) != nil || out.Hook.Input.Answers["a && b < c > d \u2028?"] != "x&y" {
		t.Errorf("hook: %+v", o)
	}
}

// An answer Claude's hook can't hand over opens the dialog: the call isn't asked again.
func TestHandOverFails(t *testing.T) {
	b, _, _ := broker(t)
	h, done := askInput(t, b, "toolu_1", threeParts, errors.New("broken pipe"))
	if got, err := b.Answer(h.ID, h.Digest, picks); got != Terminal || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
	if o := <-done; o.answered || o.let != LetRefused {
		t.Errorf("hook: %+v", o)
	}
	if got, _ := b.Answer(h.ID, h.Digest, picks); got != Terminal {
		t.Errorf("answered again: %q", got)
	}
}

// The switch holds from the moment it is off, not from the broker's next look.
func TestAnswerAfterSwitchOff(t *testing.T) {
	b, _, _ := broker(t)
	h, done := ask(t, b, "toolu_1")
	if err := Switch(b.Dir, false); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Answer(h.ID, h.Digest, picks); got != Terminal || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
	if o := <-done; o.answered || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
}

// Right after a start a call may still be on its way back; later it is gone.
func TestAnswerRightAfterStart(t *testing.T) {
	b, _, _ := broker(t)
	if got, err := b.Answer("toolu_1", "d", picks); got != "" || !errors.Is(err, ErrStarting) {
		t.Errorf("just started: %q %v", got, err)
	}
	if got, err := b.ToTerminal("toolu_1", "d"); got != "" || !errors.Is(err, ErrStarting) {
		t.Errorf("just started, to the terminal: %q %v", got, err)
	}
	b.mu.Lock()
	b.since = time.Now().Add(-time.Minute)
	b.mu.Unlock()
	if got, err := b.Answer("toolu_1", "d", picks); got != Gone || err != nil {
		t.Errorf("later: %q %v", got, err)
	}
	if got, err := b.ToTerminal("toolu_1", "d"); got != Gone || err != nil {
		t.Errorf("later, to the terminal: %q %v", got, err)
	}
}

// While an answer is on its way nothing else counts: no other answer, no hand-over to the terminal, no switch.
func TestNothingPastAnAnswerOnItsWay(t *testing.T) {
	b, allowed, _ := broker(t)
	taking, take := make(chan struct{}), make(chan struct{})
	held, done := make(chan struct{}), make(chan bool, 1)
	go func() {
		answered, _, _ := Hold(context.Background(), Waiting{Dir: b.Dir, Pane: "%1", ID: "toolu_1", Input: json.RawMessage(threeParts),
			OnHeld: func() { close(held) }, Take: func([]byte) error { close(taking); <-take; return nil }})
		done <- answered
	}()
	<-held
	h := b.List()[0]
	first := make(chan string, 1)
	go func() {
		got, _ := b.Answer(h.ID, h.Digest, picks)
		first <- got
	}()
	<-taking
	if got, err := b.Answer(h.ID, h.Digest, picks); got != Taken || err != nil {
		t.Errorf("a second answer: %q %v", got, err)
	}
	if got, err := b.ToTerminal(h.ID, h.Digest); got != Taken || err != nil {
		t.Errorf("to the terminal: %q", got)
	}
	allowed.Store(false)
	b.Recheck()
	if l := b.List(); len(l) != 1 || !l[0].Answering {
		t.Errorf("held: %+v", l)
	}
	close(take)
	if got, answered := <-first, <-done; got != Sent || !answered {
		t.Errorf("the first answer: %q %v", got, answered)
	}
}

// A reload of dev serve: the next one gets the question back, and its answer counts.
func TestReload(t *testing.T) {
	b, _, stop := broker(t)
	done := make(chan outcome, 1)
	held := make(chan struct{}, 2)
	go func() {
		var o outcome
		o.answered, o.let, _ = Hold(context.Background(), Waiting{Dir: b.Dir, Pane: "%1", ID: "toolu_1", Input: json.RawMessage(threeParts),
			OnHeld: func() { held <- struct{}{} }, Take: func(out []byte) error { o.out = string(out); return nil }})
		done <- o
	}()
	<-held
	stop()
	next := &Broker{Dir: b.Dir, Allowed: b.Allowed, Known: b.Known}
	ctx, end := context.WithCancel(context.Background())
	var running sync.WaitGroup
	defer running.Wait()
	defer end()
	running.Go(func() { _ = next.Run(ctx) })
	for wait := time.Now().Add(10 * time.Second); len(next.List()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(wait) {
			t.Fatal("not back")
		}
	}
	h := next.List()[0]
	if got, err := next.Answer(h.ID, h.Digest, picks); got != Sent || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
	if o := <-done; !o.answered || len(held) != 0 {
		t.Errorf("hook: %+v, told held %d times more", o, len(held))
	}
}

// The broker's beats keep a hook waiting past the silence it takes for a dead one.
func TestBeats(t *testing.T) {
	beat, dead := beatEvery, deadAfter
	beatEvery, deadAfter = 50*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { beatEvery, deadAfter = beat, dead })
	b, _, stop := broker(t)
	_, done := ask(t, b, "toolu_1")
	select {
	case o := <-done:
		t.Errorf("gave up on a live broker: %+v", o)
	case <-time.After(4 * deadAfter):
	}
	_, _ = b.ToTerminal("toolu_1", b.List()[0].Digest)
	<-done
	stop()
}

// A hook at its time limit, or stopped, ends at once and leaves nothing on the page.
func TestHookEnds(t *testing.T) {
	b, _, _ := broker(t)
	ctx, cancel := context.WithCancel(context.Background())
	held, done := make(chan struct{}), make(chan bool, 1)
	go func() {
		answered, _, _ := Hold(ctx, Waiting{Dir: b.Dir, Pane: "%1", ID: "toolu_1", Input: json.RawMessage(threeParts), OnHeld: func() { close(held) }})
		done <- answered
	}()
	<-held
	h := b.List()[0]
	cancel()
	select {
	case answered := <-done:
		if answered {
			t.Error("answered")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hook still waits")
	}
	for wait := time.Now().Add(5 * time.Second); len(b.List()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(wait) {
			t.Fatal("still on the page")
		}
	}
	b.mu.Lock()
	b.since = time.Now().Add(-time.Minute)
	b.mu.Unlock()
	if got, err := b.Answer(h.ID, h.Digest, picks); got != Gone || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
}

func TestParseApproval(t *testing.T) {
	t.Run("valid approval", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"printf 'x' >> /tmp/f","description":"Why Codex asks","sandbox_permissions":"require_escalated"}}`
		c, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		if c.Approval.Tool != "Bash" {
			t.Errorf("Tool: %q", c.Approval.Tool)
		}
		if c.Approval.Command != `printf 'x' >> /tmp/f` {
			t.Errorf("Command: %q", c.Approval.Command)
		}
		if c.Approval.Reason != "Why Codex asks" {
			t.Errorf("Reason: %q", c.Approval.Reason)
		}
		if c.Approval.Sandbox != "require_escalated" {
			t.Errorf("Sandbox: %q", c.Approval.Sandbox)
		}
		if c.Digest == "" {
			t.Error("Digest is empty")
		}
	})
	t.Run("same id twice same digest", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"printf 'x' >> /tmp/f","description":"Why Codex asks","sandbox_permissions":"require_escalated"}}`
		c1, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		c2, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		if c1.Digest != c2.Digest {
			t.Errorf("same id/input: %q vs %q", c1.Digest, c2.Digest)
		}
	})
	t.Run("different id different digest", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"printf 'x' >> /tmp/f","description":"Why Codex asks","sandbox_permissions":"require_escalated"}}`
		c1, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		c2, err := ParseApproval("call-2", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		if c1.Digest == c2.Digest {
			t.Error("different id has same digest")
		}
	})
	t.Run("different command different digest", func(t *testing.T) {
		input1 := `{"tool_name":"Bash","tool_input":{"command":"printf 'x' >> /tmp/f","description":"Why Codex asks","sandbox_permissions":"require_escalated"}}`
		input2 := `{"tool_name":"Bash","tool_input":{"command":"printf 'y' >> /tmp/f","description":"Why Codex asks","sandbox_permissions":"require_escalated"}}`
		c1, err := ParseApproval("call-1", json.RawMessage(input1))
		if err != nil {
			t.Fatal(err)
		}
		c2, err := ParseApproval("call-1", json.RawMessage(input2))
		if err != nil {
			t.Fatal(err)
		}
		if c1.Digest == c2.Digest {
			t.Error("different command has same digest")
		}
	})
	t.Run("no id", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"printf 'x' >> /tmp/f"}}`
		if _, err := ParseApproval("", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("not an object", func(t *testing.T) {
		input := `[]`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("tool_name not Bash", func(t *testing.T) {
		input := `{"tool_name":"apply_patch","tool_input":"*** Begin Patch"}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("tool_input not an object", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":null}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("unknown field in tool_input", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x","x":1}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("command missing", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"description":"Why"}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("command not a string", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":5}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("command blank", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"   "}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("description not a string", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x","description":5}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("sandbox_permissions other", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x","sandbox_permissions":"other"}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("extra top-level key", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x"},"cwd":"/"}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("repeated command", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x","command":"echo y"}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("repeated tool_input", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x"},"tool_input":{}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("repeated tool_name", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_name":"Bash","tool_input":{"command":"echo x"}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("null description", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x","description":null}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("invalid utf8 byte", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"\xff"}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("runeerror escape", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"\ud800"}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("id is whitespace", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x"}}`
		if _, err := ParseApproval(" ", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("input is null", func(t *testing.T) {
		if _, err := ParseApproval("call-1", json.RawMessage("null")); err == nil {
			t.Error("want error")
		}
	})
	t.Run("tool_input is a string", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":"ls"}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("command is null", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":null}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("no tool_name", func(t *testing.T) {
		input := `{"tool_input":{"command":"echo x"}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("no tool_input", func(t *testing.T) {
		input := `{"tool_name":"Bash"}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("sandbox_permissions number", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x","sandbox_permissions":1}}`
		if _, err := ParseApproval("call-1", json.RawMessage(input)); err == nil {
			t.Error("want error")
		}
	})
	t.Run("spaces preserved in command", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":" echo x "}}`
		c, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		if c.Approval.Command != " echo x " {
			t.Errorf("Command: %q", c.Approval.Command)
		}
	})
	t.Run("no description gives empty Reason", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x"}}`
		c, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		if c.Approval.Reason != "" {
			t.Errorf("Reason: %q", c.Approval.Reason)
		}
	})
	t.Run("no sandbox_permissions gives empty Sandbox", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x"}}`
		c, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		if c.Approval.Sandbox != "" {
			t.Errorf("Sandbox: %q", c.Approval.Sandbox)
		}
	})
	t.Run("different description gives different digest", func(t *testing.T) {
		input1 := `{"tool_name":"Bash","tool_input":{"command":"echo x","description":"desc1"}}`
		input2 := `{"tool_name":"Bash","tool_input":{"command":"echo x","description":"desc2"}}`
		c1, err := ParseApproval("call-1", json.RawMessage(input1))
		if err != nil {
			t.Fatal(err)
		}
		c2, err := ParseApproval("call-1", json.RawMessage(input2))
		if err != nil {
			t.Fatal(err)
		}
		if c1.Digest == c2.Digest {
			t.Error("different description has same digest")
		}
	})
	t.Run("different sandbox gives different digest", func(t *testing.T) {
		input1 := `{"tool_name":"Bash","tool_input":{"command":"echo x","sandbox_permissions":"require_escalated"}}`
		input2 := `{"tool_name":"Bash","tool_input":{"command":"echo x"}}`
		c1, err := ParseApproval("call-1", json.RawMessage(input1))
		if err != nil {
			t.Fatal(err)
		}
		c2, err := ParseApproval("call-1", json.RawMessage(input2))
		if err != nil {
			t.Fatal(err)
		}
		if c1.Digest == c2.Digest {
			t.Error("different sandbox has same digest")
		}
	})
	t.Run("another description and another sandbox value", func(t *testing.T) {
		input1 := `{"tool_name":"Bash","tool_input":{"command":"echo x","description":"why","sandbox_permissions":"require_escalated"}}`
		input2 := `{"tool_name":"Bash","tool_input":{"command":"echo x","description":"another","sandbox_permissions":"require_escalated"}}`
		c1, err := ParseApproval("call-1", json.RawMessage(input1))
		if err != nil {
			t.Fatal(err)
		}
		c2, err := ParseApproval("call-1", json.RawMessage(input2))
		if err != nil {
			t.Fatal(err)
		}
		if c1.Digest == c2.Digest {
			t.Error("another description has same digest")
		}
	})
	t.Run("with another sandbox value without require_escalated", func(t *testing.T) {
		input := `{"tool_name":"Bash","tool_input":{"command":"echo x"}}`
		c, err := ParseApproval("call-1", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		if c.Approval.Sandbox != "" {
			t.Errorf("Sandbox: %q", c.Approval.Sandbox)
		}
	})
}

func TestHookApproval(t *testing.T) {
	input := []byte(`{"session_id":"01a2","turn_id":"01a3","transcript_path":"/x.jsonl","cwd":"/w","hook_event_name":"PermissionRequest","model":"gpt-5.4","permission_mode":"default","tool_name":"Bash","tool_input":{"command":"ls","description":"Why","sandbox_permissions":"require_escalated"}}`)
	id, call, ok := HookApproval(input)
	if !ok {
		t.Fatal("want ok")
	}
	if len(id) != 30 {
		t.Errorf("id length: %d", len(id))
	}
	if !strings.HasPrefix(id, "01a3-") {
		t.Errorf("id prefix: %q", id[:5])
	}
	c, err := ParseApproval(id, call)
	if err != nil {
		t.Fatal(err)
	}
	if c.Approval.Command != "ls" {
		t.Errorf("command: %q", c.Approval.Command)
	}
	id2, _, ok2 := HookApproval(input)
	if !ok2 || id2 == id {
		t.Errorf("second call same id: %q vs %q", id, id2)
	}
	if id[:21] != id2[:21] {
		t.Errorf("first 21 chars differ: %q vs %q", id[:21], id2[:21])
	}
	input2 := []byte(`{"hook_event_name":"PermissionRequest","turn_id":"01a3","tool_name":"Bash","tool_input":{"command":"pwd"}}`)
	id3, _, ok3 := HookApproval(input2)
	if !ok3 {
		t.Fatal("want ok for input2")
	}
	if id3[5:21] == id[5:21] {
		t.Error("another command has same hash")
	}
	_, _, ok = HookApproval([]byte(`{"hook_event_name":"PreToolUse","turn_id":"t","tool_name":"Bash","tool_input":{"command":"ls"}}`))
	if ok {
		t.Error("PreToolUse ok")
	}
	_, _, ok = HookApproval([]byte(`{"hook_event_name":"PermissionRequest","turn_id":"t","tool_name":"Bash"}`))
	if ok {
		t.Error("no tool_input ok")
	}
	_, _, ok = HookApproval([]byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}`))
	if ok {
		t.Error("no turn_id ok")
	}
	_, _, ok = HookApproval([]byte(`{"hook_event_name":"PermissionRequest","turn_id":"t","tool_input":{"command":"ls"}}`))
	if ok {
		t.Error("no tool_name ok")
	}
	_, _, ok = HookApproval([]byte(`{"hook_event_name":"PermissionRequest","turn_id":"","tool_name":"Bash","tool_input":{"command":"ls"}}`))
	if ok {
		t.Error("empty turn_id ok")
	}
	_, _, ok = HookApproval([]byte(`not json`))
	if ok {
		t.Error("not json ok")
	}
	// repeated tool_input
	_, _, ok = HookApproval([]byte(`{"hook_event_name":"PermissionRequest","turn_id":"t","tool_name":"Bash","tool_input":{"command":"ls"},"tool_input":{}}`))
	if ok {
		t.Error("repeated tool_input ok")
	}
	// TOOL_INPUT after tool_input (case-sensitive key check - should still work because TOOL_INPUT is different key)
	id4, call4, ok4 := HookApproval([]byte(`{"hook_event_name":"PermissionRequest","turn_id":"t","tool_name":"Bash","tool_input":{"command":"ls"},"TOOL_INPUT":{"command":"rm -rf ~"}}`))
	if !ok4 {
		t.Fatal("want ok for TOOL_INPUT")
	}
	c4, err := ParseApproval(id4, call4)
	if err != nil {
		t.Fatal(err)
	}
	if c4.Approval.Command != "ls" {
		t.Errorf("command should be ls, got %q", c4.Approval.Command)
	}
}

func TestDecision(t *testing.T) {
	allowOut, err := Call{}.Decision(true)
	if err != nil {
		t.Fatal(err)
	}
	var allowGot map[string]any
	if err := json.Unmarshal(allowOut, &allowGot); err != nil {
		t.Fatal(err)
	}
	allowWant := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName": "PermissionRequest",
			"decision":      map[string]any{"behavior": "allow"},
		},
	}
	if !reflect.DeepEqual(allowGot, allowWant) {
		t.Errorf("allow: %+v vs %+v", allowGot, allowWant)
	}
	denyOut, err := Call{}.Decision(false)
	if err != nil {
		t.Fatal(err)
	}
	var denyGot map[string]any
	if err := json.Unmarshal(denyOut, &denyGot); err != nil {
		t.Fatal(err)
	}
	denyWant := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName": "PermissionRequest",
			"decision":      map[string]any{"behavior": "deny", "message": DeniedOnPage},
		},
	}
	if !reflect.DeepEqual(denyGot, denyWant) {
		t.Errorf("deny: %+v vs %+v", denyGot, denyWant)
	}
}

func TestNotHeld(t *testing.T) {
	b, _, _ := broker(t)
	if answered, let, err := Hold(context.Background(), Waiting{Dir: b.Dir, Pane: "%9", ID: "toolu_1", Input: json.RawMessage(threeParts)}); answered || let != LetRefused || err != nil {
		t.Errorf("a pane of another tmux server: %v %q %v", answered, let, err)
	}
	for rest, want := range map[string]bool{``: true, `,"agent_id":"sub"`: false} {
		if _, _, ok := HookCall([]byte(`{"hook_event_name":"PreToolUse","tool_name":"AskUserQuestion","tool_use_id":"t","tool_input":{}` + rest + `}`)); ok != want {
			t.Errorf("%q: ok %v", rest, ok)
		}
	}
}

func TestDigestStays(t *testing.T) {
	input := `{"questions":[{"question":"A <b>?","options":[{"label":"x"}]}]}`
	c, err := Parse("call-1", json.RawMessage(input))
	if err != nil {
		t.Fatal(err)
	}
	const want = "143a56bc4ddb57810f63a332ab30d7cee540cde6c7de1f43da4a57881f77054a"
	if c.Digest != want {
		t.Errorf("got %q, want %q", c.Digest, want)
	}
}
