package pageask

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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
	return brokerWith(t, nil)
}

// brokerWith is broker, with set changing it before it runs.
func brokerWith(t *testing.T, set func(*Broker)) (*Broker, *atomic.Bool, context.CancelFunc) {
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
	if set != nil {
		set(b)
	}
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

const (
	lsApproval = `{"tool_name":"Bash","tool_input":{"command":"ls -la > out && cat <out","description":"Why Codex asks","sandbox_permissions":"require_escalated"}}`
	// With the characters a message's encoding escapes: the digest names the folder as it is.
	approvalCwd = "/w/a & b <c>"
	allowOutput = `{"hookSpecificOutput":{"decision":{"behavior":"allow"},"hookEventName":"PermissionRequest"}}`
	denyOutput  = `{"hookSpecificOutput":{"decision":{"behavior":"deny","message":"Denied by the user on the manager page"},"hookEventName":"PermissionRequest"}}`
)

// approvals is broker with a device that has the answers right too; questions and answers stand for the two rights.
func approvals(t *testing.T) (b *Broker, questions, answers *atomic.Bool) {
	t.Helper()
	answers = new(atomic.Bool)
	answers.Store(true)
	b, questions, _ = brokerWith(t, func(b *Broker) { b.AllowedApprovals = func() (bool, error) { return answers.Load(), nil } })
	return b, questions, answers
}

// askApproval holds input as the approval id; nil when it isn't held, with why in the outcome. takeErr is what handing
// the answer to the agent ends in.
func askApproval(t *testing.T, b *Broker, id, input string, takeErr error) (*Held, <-chan outcome) {
	t.Helper()
	done, held := make(chan outcome, 1), make(chan struct{})
	go func() {
		var o outcome
		o.answered, o.let, _ = Hold(context.Background(), Waiting{Dir: b.Dir, Pane: "%1", ID: id, Input: json.RawMessage(input), Approval: true, Cwd: approvalCwd,
			OnHeld: func() { close(held) }, Take: func(out []byte) error { o.out = string(out); return takeErr }})
		done <- o
	}()
	select {
	case <-held:
	case o := <-done:
		done <- o
		return nil, done
	}
	for _, h := range b.List() {
		if h.ID == id {
			return &h, done
		}
	}
	t.Fatalf("%s: held, but not listed", id)
	return nil, nil
}

// mustApproval is askApproval for one that has to be held.
func mustApproval(t *testing.T, b *Broker, id string) (Held, <-chan outcome) {
	t.Helper()
	h, done := askApproval(t, b, id, lsApproval, nil)
	if h == nil {
		t.Fatalf("%s: not held: %+v", id, <-done)
	}
	return *h, done
}

func TestApprovalHeld(t *testing.T) {
	b, _, _ := approvals(t)
	h, done := mustApproval(t, b, "turn-1")
	want := Approval{Tool: "Bash", Command: "ls -la > out && cat <out", Reason: "Why Codex asks", Sandbox: "require_escalated", Cwd: approvalCwd}
	if h.Approval == nil || *h.Approval != want || len(h.Asks) != 0 || h.Digest == "" || h.Pane != "%1" || h.Pid != os.Getpid() {
		t.Errorf("held: %+v, approval %+v", h, h.Approval)
	}
	if l := b.List(); len(l) != 1 || l[0].ID != "turn-1" {
		t.Errorf("listed: %+v", l)
	}
	if got, err := b.ToTerminal(h.ID, h.Digest); got != Terminal || err != nil {
		t.Errorf("to the terminal: %q %v", got, err)
	}
	if o := <-done; o.answered || o.let != LetTerminal || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
}

func TestApprovalAllowAndDeny(t *testing.T) {
	b, _, _ := approvals(t)
	for id, tt := range map[string]struct {
		allow bool
		want  string
	}{"turn-allow": {true, allowOutput}, "turn-deny": {false, denyOutput}} {
		h, done := mustApproval(t, b, id)
		if got, err := b.AnswerApproval(h.ID, h.Digest, tt.allow); got != Sent || err != nil {
			t.Fatalf("%s: %q %v", id, got, err)
		}
		if o := <-done; !o.answered || o.let != "" || o.out != tt.want {
			t.Errorf("%s: hook: %+v", id, o)
		}
		if len(b.List()) != 0 {
			t.Errorf("%s: still listed", id)
		}
	}
}

// An approval is held for the answers right alone: the questions right neither holds one nor lets one go.
func TestApprovalRights(t *testing.T) {
	b, questions, answers := approvals(t)
	questions.Store(false)
	h, done := mustApproval(t, b, "turn-1")
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Sent || err != nil {
		t.Errorf("answers without questions: %q %v", got, err)
	}
	<-done
	questions.Store(true)
	answers.Store(false)
	if h, done := askApproval(t, b, "turn-2", lsApproval, nil); h != nil {
		t.Errorf("held for the questions right: %+v", h)
	} else if o := <-done; o.answered || o.let != LetNobody || o.out != "" {
		t.Errorf("questions without answers: %+v", o)
	}
	answers.Store(true)
	_, asked := ask(t, b, "toolu_1")
	h, done = mustApproval(t, b, "turn-3")
	questions.Store(false)
	b.Recheck()
	select {
	case o := <-asked:
		if o.let != LetNobody {
			t.Errorf("the question: %+v", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the question is still held")
	}
	if l := b.List(); len(l) != 1 || l[0].ID != h.ID {
		t.Errorf("the questions right went, the approval too: %+v", l)
	}
	if got, err := b.AnswerApproval(h.ID, h.Digest, false); got != Sent || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
	if o := <-done; o.out != denyOutput {
		t.Errorf("hook: %+v", o)
	}
}

// A broker nobody told who may approve holds no approval, whatever the questions right says.
func TestApprovalNotHeldWithoutItsCheck(t *testing.T) {
	b, _, _ := broker(t)
	if h, done := askApproval(t, b, "turn-1", lsApproval, nil); h != nil {
		t.Errorf("held: %+v", h)
	} else if o := <-done; o.answered || o.let != LetNobody || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
	if len(b.List()) != 0 {
		t.Error("listed")
	}
}

// The answers right taken away: the broker lets the approval go at its next look, and a later answer sends nothing.
func TestApprovalRightTakenAway(t *testing.T) {
	every := recheck
	recheck = 20 * time.Millisecond
	t.Cleanup(func() { recheck = every })
	b, _, answers := approvals(t)
	_, asked := ask(t, b, "toolu_1")
	h, done := mustApproval(t, b, "turn-1")
	answers.Store(false)
	select {
	case o := <-done:
		if o.answered || o.let != LetNobody || o.out != "" {
			t.Errorf("hook: %+v", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still held")
	}
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal || err != nil {
		t.Errorf("a later answer: %q %v", got, err)
	}
	if l := b.List(); len(l) != 1 || l[0].ID != "toolu_1" {
		t.Errorf("the answers right went, the question too: %+v", l)
	}
	_, _ = b.ToTerminal("toolu_1", b.List()[0].Digest)
	<-asked
}

// An answer after the right is gone sends nothing, even before the broker's next look; the same once the switch is off.
func TestApprovalAnswerAfterRightGone(t *testing.T) {
	b, _, answers := approvals(t)
	h, done := mustApproval(t, b, "turn-1")
	answers.Store(false)
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
	if o := <-done; o.answered || o.let != LetNobody || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
	answers.Store(true)
	h, done = mustApproval(t, b, "turn-2")
	if err := Switch(b.Dir, false); err != nil {
		t.Fatal(err)
	}
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal || err != nil {
		t.Errorf("switched off: %q %v", got, err)
	}
	if o := <-done; o.answered || o.let != LetOff || o.out != "" {
		t.Errorf("hook, switched off: %+v", o)
	}
}

func TestApprovalAnswerOnce(t *testing.T) {
	b, _, _ := approvals(t)
	h, done := mustApproval(t, b, "turn-1")
	if got, err := b.AnswerApproval(h.ID, "other", true); got != Changed || err != nil {
		t.Errorf("another content: %q %v", got, err)
	}
	for name, p := range map[string][]Pick{"no picks": nil, "picks": picks, "one pick": {{Options: []int{0}}}} {
		if got, err := b.Answer(h.ID, h.Digest, p); got != "" || !errors.Is(err, ErrKind) {
			t.Errorf("%s on an approval: %q %v", name, got, err)
		}
	}
	if l := b.List(); len(l) != 1 || l[0].Answering {
		t.Errorf("after picks: %+v", l)
	}
	if got, err := b.AnswerApproval(h.ID, h.Digest, false); got != Sent || err != nil {
		t.Fatalf("answer: %q %v", got, err)
	}
	if o := <-done; !o.answered || o.out != denyOutput {
		t.Errorf("hook: %+v", o)
	}
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Taken || err != nil {
		t.Errorf("a second answer: %q %v", got, err)
	}
}

// A decision the hook can't hand to Codex opens the dialog: the page doesn't take it for sent.
func TestApprovalHandOverFails(t *testing.T) {
	b, _, _ := approvals(t)
	h, done := askApproval(t, b, "turn-1", lsApproval, errors.New("broken pipe"))
	if h == nil {
		t.Fatalf("not held: %+v", <-done)
	}
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
	if o := <-done; o.answered || o.let != LetRefused {
		t.Errorf("hook: %+v", o)
	}
	if got, _ := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal {
		t.Errorf("answered again: %q", got)
	}
}

// A check of the answers right that fails holds nothing and sends nothing, whatever it says beside its error.
func TestApprovalRightCheckFails(t *testing.T) {
	var failing atomic.Bool
	b, _, _ := brokerWith(t, func(b *Broker) {
		b.AllowedApprovals = func() (bool, error) {
			if failing.Load() {
				return true, errors.New("the devices can't be read")
			}
			return true, nil
		}
	})
	h, done := mustApproval(t, b, "turn-1")
	failing.Store(true)
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal || err != nil {
		t.Errorf("answer: %q %v", got, err)
	}
	if o := <-done; o.answered || o.let != LetNobody || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
	if h, done := askApproval(t, b, "turn-2", lsApproval, nil); h != nil {
		t.Errorf("held: %+v", h)
	} else if o := <-done; o.answered || o.let != LetNobody || o.out != "" {
		t.Errorf("hook, asked while it fails: %+v", o)
	}
}

// noRecheck leaves the rights to the looks an answer takes, for the rest of the test.
func noRecheck(t *testing.T) {
	every := recheck
	recheck = time.Hour
	t.Cleanup(func() { recheck = every })
}

// allowing allows the approval h in the background, and gives what the answer came to.
func allowing(b *Broker, h Held) <-chan string {
	got := make(chan string, 1)
	go func() {
		g, _ := b.AnswerApproval(h.ID, h.Digest, true)
		got <- g
	}()
	return got
}

// looking is approvals whose check fails while failing is set, and nothing looks at the rights but an answer. arm gives
// a channel closed at the check's next look. questions, if any, is the check of the questions right.
func looking(t *testing.T, questions func() (bool, error)) (b *Broker, right, failing *atomic.Bool, arm func() <-chan struct{}) {
	t.Helper()
	noRecheck(t)
	right, failing = new(atomic.Bool), new(atomic.Bool)
	right.Store(true)
	var next atomic.Pointer[chan struct{}]
	b, _, _ = brokerWith(t, func(b *Broker) {
		if questions != nil {
			b.Allowed = questions
		}
		b.AllowedApprovals = func() (bool, error) {
			ok, err := right.Load(), error(nil)
			if failing.Load() {
				ok, err = true, errors.New("the devices can't be read")
			}
			if looked := next.Swap(nil); looked != nil {
				close(*looked)
			}
			return ok, err
		}
	})
	return b, right, failing, func() <-chan struct{} {
		looked := make(chan struct{})
		next.Store(&looked)
		return looked
	}
}

// allowLate allows the approval h while its connection's write lock is taken, and runs gone once the answer has looked
// at the rights, before it can write. It returns what the answer came to.
func allowLate(b *Broker, h Held, arm func() <-chan struct{}, gone func()) string {
	b.mu.Lock()
	c := b.held[h.ID].conn
	b.mu.Unlock()
	c.mu.Lock()
	looked := arm()
	got := allowing(b, h)
	<-looked
	gone()
	c.mu.Unlock()
	return <-got
}

// The answers right goes while the answer's look at the rights waits on the questions' check: no allow is written.
func TestApprovalRightGoesWhileRecheckWaits(t *testing.T) {
	var steer atomic.Bool
	waiting, resume := make(chan struct{}), make(chan struct{})
	b, right, _, arm := looking(t, func() (bool, error) {
		if steer.Load() {
			waiting <- struct{}{}
			<-resume
		}
		return true, nil
	})
	q, asked := ask(t, b, "toolu_1")
	h, done := mustApproval(t, b, "turn-1")
	looked := arm()
	steer.Store(true)
	got := allowing(b, h)
	<-waiting
	steer.Store(false)
	select {
	case <-looked:
		right.Store(false)
		resume <- struct{}{}
	default: // the questions came first: the right goes after the approvals' look, before the answer goes on
		b.mu.Lock()
		resume <- struct{}{}
		<-looked
		right.Store(false)
		b.mu.Unlock()
	}
	if g := <-got; g != Terminal {
		t.Errorf("answer: %q", g)
	}
	if o := <-done; o.answered || o.let != LetNobody || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
	if l := b.List(); len(l) != 1 || l[0].ID != q.ID {
		t.Errorf("held: %+v", l)
	}
	_, _ = b.ToTerminal(q.ID, q.Digest)
	<-asked
}

// The right, the switch or the check goes after the answer's look, before the allow can have the connection's write
// lock: nothing is written.
func TestApprovalGoneBeforeTheWrite(t *testing.T) {
	for _, tt := range []struct {
		name string
		gone func(b *Broker, right, failing *atomic.Bool) error
		let  string
	}{
		{"the right goes", func(_ *Broker, right, _ *atomic.Bool) error { right.Store(false); return nil }, LetNobody},
		{"the check fails", func(_ *Broker, _, failing *atomic.Bool) error { failing.Store(true); return nil }, LetNobody},
		{"the switch goes off", func(b *Broker, _, _ *atomic.Bool) error { return Switch(b.Dir, false) }, LetOff},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, right, failing, arm := looking(t, nil)
			h, done := mustApproval(t, b, "turn-1")
			got := allowLate(b, h, arm, func() {
				if err := tt.gone(b, right, failing); err != nil {
					t.Error(err)
				}
			})
			if got != Terminal {
				t.Errorf("answer: %q", got)
			}
			if o := <-done; o.answered || o.let != tt.let || o.out != "" {
				t.Errorf("hook: %+v", o)
			}
			if l := b.List(); len(l) != 0 {
				t.Errorf("still held: %+v", l)
			}
		})
	}
}

// An allow refused at the write has sent the call to the terminal: an answer after it sends nothing, the right back or not.
func TestApprovalSecondAnswerAfterRefusal(t *testing.T) {
	b, right, _, arm := looking(t, nil)
	h, done := mustApproval(t, b, "turn-1")
	if got := allowLate(b, h, arm, func() { right.Store(false) }); got != Terminal {
		t.Errorf("answer: %q", got)
	}
	for _, back := range []bool{false, true} {
		right.Store(back)
		if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal || err != nil {
			t.Errorf("a second answer, the right back %v: %q %v", back, got, err)
		}
	}
	if o := <-done; o.answered || o.let != LetNobody || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
}

// The hook ends while the allow's last look runs, and the right goes: the call ends once, as gone to the terminal.
func TestApprovalHookEndsBeforeTheWrite(t *testing.T) {
	noRecheck(t)
	var right, armed atomic.Bool
	var looks atomic.Int32
	right.Store(true)
	last, resume := make(chan struct{}), make(chan struct{})
	b, _, _ := brokerWith(t, func(b *Broker) {
		b.AllowedApprovals = func() (bool, error) {
			if armed.Load() && looks.Add(1) == 2 { // the first is the look an answer begins with
				close(last)
				<-resume
			}
			return right.Load(), nil
		}
	})
	ctx, end := context.WithCancel(context.Background())
	defer end()
	held, done := make(chan struct{}), make(chan outcome, 1)
	go func() {
		var o outcome
		o.answered, o.let, _ = Hold(ctx, Waiting{Dir: b.Dir, Pane: "%1", ID: "turn-1", Input: json.RawMessage(lsApproval), Approval: true, Cwd: approvalCwd,
			OnHeld: func() { close(held) }, Take: func(out []byte) error { o.out = string(out); return nil }})
		done <- o
	}()
	<-held
	h := b.List()[0]
	b.mu.Lock()
	c := b.held[h.ID].conn
	b.mu.Unlock()
	armed.Store(true)
	got := allowing(b, h)
	select {
	case <-last:
	case g := <-got:
		t.Fatalf("answered without a last look: %q", g)
	}
	end()
	<-c.closed // its serve has ended, and dropped the call
	right.Store(false)
	close(resume)
	if g := <-got; g != Terminal {
		t.Errorf("answer: %q", g)
	}
	if o := <-done; o.answered || o.out != "" {
		t.Errorf("hook: %+v", o)
	}
	right.Store(true)
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != Terminal || err != nil {
		t.Errorf("a second answer: %q %v", got, err)
	}
	if l := b.List(); len(l) != 0 {
		t.Errorf("still held: %+v", l)
	}
}

// Allow or deny is no answer to a question: nothing is sent, and its picks still count.
func TestApprovalAnswerOnAQuestion(t *testing.T) {
	b, _, _ := approvals(t)
	h, done := ask(t, b, "toolu_1")
	if got, err := b.AnswerApproval(h.ID, h.Digest, true); got != "" || !errors.Is(err, ErrKind) {
		t.Errorf("allow on a question: %q %v", got, err)
	}
	if l := b.List(); len(l) != 1 || l[0].Answering {
		t.Errorf("after allow: %+v", l)
	}
	if got, err := b.Answer(h.ID, h.Digest, picks); got != Sent || err != nil {
		t.Errorf("picks: %q %v", got, err)
	}
	if o := <-done; !o.answered || !strings.Contains(o.out, `"hookEventName":"PreToolUse"`) {
		t.Errorf("hook: %+v", o)
	}
}

// Of many answers at once one is sent, and the hook hands over that one.
func TestApprovalFirstAnswerWins(t *testing.T) {
	b, _, _ := approvals(t)
	h, done := mustApproval(t, b, "turn-1")
	const n = 8
	got := make([]string, n)
	var answering sync.WaitGroup
	for i := range n {
		answering.Go(func() { got[i], _ = b.AnswerApproval(h.ID, h.Digest, i%2 == 0) })
	}
	answering.Wait()
	want := ""
	for i, g := range got {
		switch {
		case g == Sent && want == "" && i%2 == 0:
			want = allowOutput
		case g == Sent && want == "":
			want = denyOutput
		case g != Taken:
			t.Errorf("answer %d: %q of %q", i, g, got)
		}
	}
	if o := <-done; want == "" || !o.answered || o.out != want {
		t.Errorf("hook: %+v, want %q of %q", o, want, got)
	}
}

// The same command asked again in the same turn is another call: an answer to the first never reaches the second.
func TestApprovalAskedAgain(t *testing.T) {
	b, _, _ := approvals(t)
	input := []byte(`{"hook_event_name":"PermissionRequest","turn_id":"01a3","cwd":"/w","tool_name":"Bash","tool_input":{"command":"ls"}}`)
	id1, call1, ok1 := HookApproval(input)
	id2, call2, ok2 := HookApproval(input)
	if !ok1 || !ok2 || id1 == id2 || string(call1) != string(call2) {
		t.Fatalf("ids %q %q, calls %s %s", id1, id2, call1, call2)
	}
	first, done1 := askApproval(t, b, id1, string(call1), nil)
	second, done2 := askApproval(t, b, id2, string(call2), nil)
	if first == nil || second == nil || first.Digest == second.Digest {
		t.Fatalf("held: %+v %+v", first, second)
	}
	if got, err := b.AnswerApproval(first.ID, second.Digest, true); got != Changed || err != nil {
		t.Errorf("the first id with the second's digest: %q %v", got, err)
	}
	if got, err := b.AnswerApproval(second.ID, first.Digest, true); got != Changed || err != nil {
		t.Errorf("the second id with the first's digest: %q %v", got, err)
	}
	if got, err := b.AnswerApproval(first.ID, first.Digest, true); got != Sent || err != nil {
		t.Fatalf("the first: %q %v", got, err)
	}
	if o := <-done1; o.out != allowOutput {
		t.Errorf("the first hook: %+v", o)
	}
	if got, err := b.AnswerApproval(first.ID, first.Digest, true); got != Taken || err != nil {
		t.Errorf("the first again: %q %v", got, err)
	}
	select {
	case o := <-done2:
		t.Fatalf("the second ended on the first's answer: %+v", o)
	case <-time.After(100 * time.Millisecond):
	}
	if l := b.List(); len(l) != 1 || l[0].ID != id2 || l[0].Answering {
		t.Errorf("the second: %+v", l)
	}
	if got, err := b.AnswerApproval(second.ID, second.Digest, false); got != Sent || err != nil {
		t.Errorf("the second: %q %v", got, err)
	}
	if o := <-done2; o.out != denyOutput {
		t.Errorf("the second hook: %+v", o)
	}
}

// A question's answer can never allow a command: the question methods refuse an approval.
func TestQuestionAnswerNeverAllows(t *testing.T) {
	c, err := ParseApproval("turn-1", json.RawMessage(lsApproval))
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string][]Pick{"no picks": nil, "none": {}, "picks": picks} {
		if got, err := c.Answers(p); err == nil {
			t.Errorf("Answers, %s: %v", name, got)
		}
	}
	if out, err := c.Output(map[string]string{}); err == nil {
		t.Errorf("Output: %s", out)
	}
}

// fakeBroker answers a hook's hold with say and returns what the hook sent first and then said of the answer.
func fakeBroker(t *testing.T, w Waiting, say func(Call) message) (hold, ack message, answered bool, let string) {
	t.Helper()
	call, err := parse(w.kind(), w.ID, w.Input, w.Cwd)
	if err != nil {
		t.Fatal(err)
	}
	here, there := net.Pipe()
	c := newConn(there)
	defer func() { _ = c.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		answered, let, _, _ = wait(context.Background(), newConn(here), call, w, time.Now())
	}()
	if hold, err = c.hear(); err != nil {
		t.Fatal(err)
	}
	if err := c.say(message{Held: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.say(say(call)); err != nil {
		t.Fatal(err)
	}
	if ack, err = c.hear(); err != nil {
		t.Fatal(err)
	}
	<-done
	return hold, ack, answered, let
}

// The hook takes only an answer of its call's kind, whatever a broker sends with the right digest.
func TestHookTakesItsKindOnly(t *testing.T) {
	yes := true
	for name, tt := range map[string]struct {
		approval bool
		say      func(Call) message
		took     bool
	}{
		"an approval, allow":          {true, func(c Call) message { return message{Digest: c.Digest, Allow: &yes} }, true},
		"an approval, picks":          {true, func(c Call) message { return message{Digest: c.Digest, Picks: picks} }, false},
		"an approval, nothing":        {true, func(c Call) message { return message{Digest: c.Digest} }, false},
		"an approval, wrong digest":   {true, func(Call) message { return message{Digest: "other", Allow: &yes} }, false},
		"a question, picks":           {false, func(c Call) message { return message{Digest: c.Digest, Picks: picks} }, true},
		"a question, allow":           {false, func(c Call) message { return message{Digest: c.Digest, Allow: &yes} }, false},
		"a question, picks and allow": {false, func(c Call) message { return message{Digest: c.Digest, Picks: picks, Allow: &yes} }, false},
	} {
		out := ""
		w := Waiting{Pane: "%1", ID: "toolu_1", Input: json.RawMessage(threeParts), Take: func(o []byte) error { out = string(o); return nil }}
		if tt.approval {
			w.ID, w.Input, w.Approval, w.Cwd = "turn-1", json.RawMessage(lsApproval), true, approvalCwd
		}
		hold, ack, answered, let := fakeBroker(t, w, tt.say)
		if ack.Took == nil || *ack.Took != tt.took || answered != tt.took || (out != "") != tt.took || (let == LetRefused) == tt.took {
			t.Errorf("%s: took %v, answered %v, let %q, out %q", name, ack.Took, answered, let, out)
		}
		if tt.approval && (hold.Kind != "approval" || hold.Cwd != approvalCwd) || !tt.approval && (hold.Kind != "" || hold.Cwd != "") {
			t.Errorf("%s: the hook sent kind %q, folder %q", name, hold.Kind, hold.Cwd)
		}
	}
}

// An approval names the folder its command runs in: without one it isn't held, and another folder is another digest.
func TestApprovalFolder(t *testing.T) {
	in := func(cwd string) (Call, error) { return parse("approval", "turn-1", json.RawMessage(lsApproval), cwd) }
	here, err := in("/w")
	if err != nil || here.Approval.Cwd != "/w" {
		t.Fatalf("%+v %v", here, err)
	}
	if again, _ := in("/w"); again.Digest != here.Digest {
		t.Error("the same folder, another digest")
	}
	if there, _ := in("/w/sub"); there.Digest == here.Digest {
		t.Error("another folder has the same digest")
	}
	if plain, _ := ParseApproval("turn-1", json.RawMessage(lsApproval)); plain.Digest == here.Digest {
		t.Error("the digest doesn't name the folder")
	}
	for name, cwd := range map[string]string{"none": "", "blank": " ", "relative": "w/sub", "here": ".", "not text": "/w\xff", "a replaced character": "/w\ufffd"} {
		if c, err := in(cwd); err == nil {
			t.Errorf("%s: %+v", name, c)
		}
	}
	for _, input := range []string{lsApproval, threeParts} {
		if c, err := parse("other", "turn-1", json.RawMessage(input), "/w"); err == nil {
			t.Errorf("a kind dev doesn't know: %+v", c)
		}
	}
	b, _, _ := approvals(t)
	answered, let, err := Hold(context.Background(), Waiting{Dir: b.Dir, Pane: "%1", ID: "turn-1", Input: json.RawMessage(lsApproval), Approval: true})
	if answered || let != LetRefused || err == nil {
		t.Errorf("no folder: %v %q %v", answered, let, err)
	}
}

// A hold the broker can't read as its kind says isn't held: a question as an approval, an approval as a question or
// without its folder, a kind from a later dev.
func TestBrokerRefusesAnotherKind(t *testing.T) {
	b, _, _ := approvals(t)
	for name, m := range map[string]message{
		"a question as an approval": {Kind: "approval", ID: "t", Input: json.RawMessage(threeParts), Cwd: "/w"},
		"an approval as a question": {ID: "t", Input: json.RawMessage(lsApproval)},
		"an approval, no folder":    {Kind: "approval", ID: "t", Input: json.RawMessage(lsApproval)},
		"a kind not known":          {Kind: "patch", ID: "t", Input: json.RawMessage(threeParts)},
	} {
		c, err := dial(context.Background(), b.Dir)
		if err != nil {
			t.Fatal(err)
		}
		m.Op, m.Pane = "hold", "%1"
		if err := c.say(m); err != nil {
			t.Fatal(err)
		}
		if got, err := c.hear(); err != nil || got.Let != LetRefused || got.Held {
			t.Errorf("%s: %+v %v", name, got, err)
		}
		_ = c.Close()
	}
	if len(b.List()) != 0 {
		t.Error("listed")
	}
}
