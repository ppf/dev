package inbox

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// A batch queued to Codex carries its id and stays in flight until a prompt shows it; the same batch arriving again
// is a repeat, a newer one isn't.
func TestCodexFlight(t *testing.T) {
	b := testBox(t)
	now := time.Unix(1000, 0)
	_, _ = b.Add(note("a", "1"), now)
	text, paste, err := b.TakeForCodex(now)
	if err != nil || paste || !strings.HasPrefix(text, "[dev boss inbox] batch b1, 1 worker update(s):\n- a finished: 1") ||
		!strings.Contains(text, "if you acted on b1 already, it is done") {
		t.Fatalf("TakeForCodex = %q, %v, %v", text, paste, err)
	}
	_, _ = b.Add(note("b", "2"), now)
	if again, _, _ := b.TakeForCodex(now); again != "" {
		t.Errorf("second take while b1 is in flight: %q, want none", again)
	}
	if _, repeat, _ := b.Repeated(text); repeat {
		t.Error("b1 in flight counts as a repeat")
	}
	if err := b.Arrived(text, now); err != nil {
		t.Fatal(err)
	}
	if id, repeat, err := b.Repeated(text); id != "b1" || !repeat || err != nil {
		t.Errorf("b1 again after it arrived: %q, %v, %v; want a repeat", id, repeat, err)
	}
	next, _, _ := b.TakeForCodex(now)
	if !strings.HasPrefix(next, codexMark("b2")) {
		t.Errorf("next batch %q, want b2", next)
	}
	if _, repeat, _ := b.Repeated(next); repeat {
		t.Error("b2, never seen, counts as a repeat")
	}
	if _, repeat, _ := b.Repeated("[dev boss inbox] 1 worker update(s):"); repeat {
		t.Error("a pasted batch without an id counts as a repeat")
	}
}

// A queued batch unseen flightTimeout into a rest is checked against the rollout: there, it counts as got and is never
// queued again (a lost acknowledgement); not there, it is queued again as is, maxSends times in all, then pasted.
func TestExpireCodex(t *testing.T) {
	rest := time.Unix(1000, 0)
	due := rest.Add(flightTimeout)
	notShown := func(string) (bool, error) { return false, nil }

	b := testBox(t)
	_, _ = b.Add(note("a", "1"), rest)
	text, _, _ := b.TakeForCodex(rest)
	var asked []string
	shown := func(mark string) (bool, error) { asked = append(asked, mark); return true, nil }
	if lost, err := b.ExpireCodex(due.Add(-time.Second), rest, shown); lost || err != nil || asked != nil {
		t.Errorf("before the timeout: %v, %v, rollout read %q", lost, err, asked)
	}
	if lost, err := b.ExpireCodex(due, rest, shown); lost || err != nil || !slices.Equal(asked, []string{codexMark("b1")}) {
		t.Errorf("in the rollout: %v, %v, rollout read %q", lost, err, asked)
	}
	if again, _, _ := b.TakeForCodex(due); again != "" {
		t.Errorf("a batch the rollout shows queued again: %q", again)
	}
	if _, repeat, _ := b.Repeated(text); !repeat {
		t.Error("a batch the rollout shows isn't seen: its second delivery would run")
	}

	b = testBox(t)
	_, _ = b.Add(note("a", "1"), rest)
	text, _, _ = b.TakeForCodex(rest)
	at := rest
	for send := 2; send <= maxSends; send++ {
		at = at.Add(flightTimeout)
		if lost, err := b.ExpireCodex(at, rest, notShown); lost || err != nil {
			t.Fatalf("send %d: lost %v, %v", send, lost, err)
		}
		if again, _, _ := b.TakeForCodex(at); again != text {
			t.Fatalf("send %d: %q, want the same batch again", send, again)
		}
	}
	at = at.Add(flightTimeout)
	if lost, err := b.ExpireCodex(at, rest, notShown); !lost || err != nil {
		t.Fatalf("after %d sends: lost %v, %v; want lost", maxSends, lost, err)
	}
	if _, paste, _ := b.TakeForCodex(at); !paste {
		t.Error("a lost batch isn't left to the paste")
	}
	if bt, _ := b.TakeForPaste(at); len(bt.Notes) != 1 {
		t.Errorf("paste takes %d notes, want the lost batch's 1", len(bt.Notes))
	}
}

// sendCodex queues into the pane's thread; with no thread yet it leaves the notes to the paste, and a failed queue
// puts its batch back.
func TestSendCodex(t *testing.T) {
	var queued [][2]string
	fail := false
	orig := codexQueue
	t.Cleanup(func() { codexQueue = orig })
	codexQueue = func(thread, text string) error {
		if fail {
			return errors.New("no rollout found for thread")
		}
		queued = append(queued, [2]string{thread, text})
		return nil
	}
	thread := "t-1"
	c := tmux.NewFake(func(args []string) (string, error) { return thread + "\n", nil })
	a := control.Agent{Pane: "%1", Label: "Codex"}
	now := time.Unix(1000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}

	box := testBox(t)
	b := Boss{Name: "boss-p", Box: box}
	_, _ = box.Add(note("a", "1"), now)
	thread = ""
	if done, err := send(c, clk, b, a); done || err != nil || queued != nil {
		t.Errorf("no thread: done %v, %v, queued %q", done, err, queued)
	}
	thread = "t-1"
	fail = true
	if done, err := send(c, clk, b, a); done || err == nil {
		t.Errorf("failed queue: done %v, %v", done, err)
	}
	if pending, _ := box.Pending(); !pending {
		t.Error("failed queue lost its batch")
	}
	fail = false
	if done, err := send(c, clk, b, a); !done || err != nil || len(queued) != 1 || queued[0][0] != "t-1" || !strings.HasPrefix(queued[0][1], codexMark("b2")) {
		t.Errorf("queued: done %v, %v, %q", done, err, queued)
	}
}

// A Codex coordinator's hooks record its thread and rollout, unset when its session ends; other panes are left alone.
func TestCodexHook(t *testing.T) {
	input := []byte(`{"session_id":"019a-1","transcript_path":"/r/rollout-019a-1.jsonl","hook_event_name":"UserPromptSubmit"}`)
	for _, tt := range []struct {
		role, state string
		want        string
	}{
		{"coordinator", agent.Working, "set-option -p -t %1 @dev_codex_thread 019a-1 ; set-option -p -t %1 @dev_codex_transcript /r/rollout-019a-1.jsonl"},
		{"coordinator", agent.Clear, "set-option -pu -t %1 @dev_codex_thread ; set-option -pu -t %1 @dev_codex_transcript"},
		{"previews", agent.Working, ""},
		{"", agent.Working, ""},
	} {
		var set string
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" {
				return tt.role + "\n", nil
			}
			set = strings.Join(args, " ")
			return "", nil
		})
		boss, err := CodexHook(c, "%1", tt.state, input)
		if err != nil || boss != (tt.role == "coordinator") || set != tt.want {
			t.Errorf("%s %s: %v, %v, ran %q; want %q", tt.role, tt.state, boss, err, set, tt.want)
		}
	}
}
