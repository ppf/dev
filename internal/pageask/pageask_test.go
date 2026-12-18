package pageask

import (
	"context"
	"encoding/json"
	"os"
	"strings"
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
	t.Cleanup(stop)
	go func() {
		if err := b.Run(ctx); err != nil {
			t.Error(err)
		}
	}()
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
	done, held := make(chan outcome, 1), make(chan struct{})
	go func() {
		var o outcome
		o.answered, o.let, _ = Hold(context.Background(), Waiting{Dir: b.Dir, Pane: "%1", ID: id, Input: json.RawMessage(threeParts),
			OnHeld: func() { close(held) }, Take: func(out []byte) error { o.out = string(out); return nil }})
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
	if got := b.ToTerminal(h.ID, h.Digest); got != Terminal {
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
