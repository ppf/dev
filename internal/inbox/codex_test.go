package inbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
)

// A batch queued to Codex carries its id and stays in flight until a prompt shows it; the same batch arriving again
// is a repeat, a newer one isn't.
func TestCodexFlight(t *testing.T) {
	b := testBox(t)
	now := time.Unix(1000, 0)
	due := now.Add(collectWindow)
	_, _ = b.Add(note("a", "1"), now)
	text, paste, err := takeText(b, due)
	if err != nil || paste || !strings.HasPrefix(text, "[dev boss inbox] batch b1, 1 worker update(s):\n- a finished: 1") ||
		!strings.Contains(text, "if you acted on b1 already, it is done") {
		t.Fatalf("TakeForCodex = %q, %v, %v", text, paste, err)
	}
	_, _ = b.Add(note("b", "2"), now)
	if again, _, _ := takeText(b, due); again != "" {
		t.Errorf("second take while b1 is in flight: %q, want none", again)
	}
	if _, repeat, _ := b.Repeated(text); repeat {
		t.Error("b1 in flight counts as a repeat")
	}
	if err := b.Arrived("what was "+text, due); err != nil {
		t.Fatal(err)
	}
	if _, repeat, _ := b.Repeated(text); repeat {
		t.Error("a prompt quoting b1 counts as its arrival")
	}
	if err := b.Arrived(text, due); err != nil {
		t.Fatal(err)
	}
	if id, repeat, err := b.Repeated(text); id != "b1" || !repeat || err != nil {
		t.Errorf("b1 again after it arrived: %q, %v, %v; want a repeat", id, repeat, err)
	}
	next, _, _ := takeText(b, due)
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
	_, _ = b.Add(note("a", "1"), rest.Add(-collectWindow))
	text, _, _ := takeText(b, rest)
	var asked []string
	shown := func(mark string) (bool, error) { asked = append(asked, mark); return true, nil }
	if lost, err := b.ExpireCodex(due.Add(-time.Second), rest, shown); lost || err != nil || asked != nil {
		t.Errorf("before the timeout: %v, %v, rollout read %q", lost, err, asked)
	}
	if lost, err := b.ExpireCodex(due, rest, shown); lost || err != nil || !slices.Equal(asked, []string{codexMark("b1")}) {
		t.Errorf("in the rollout: %v, %v, rollout read %q", lost, err, asked)
	}
	if again, _, _ := takeText(b, due); again != "" {
		t.Errorf("a batch the rollout shows queued again: %q", again)
	}
	if _, repeat, _ := b.Repeated(text); !repeat {
		t.Error("a batch the rollout shows isn't seen: its second delivery would run")
	}

	b = testBox(t)
	_, _ = b.Add(note("a", "1"), rest.Add(-collectWindow))
	text, _, _ = takeText(b, rest)
	at := rest
	for send := 2; send <= maxSends; send++ {
		at = at.Add(flightTimeout)
		if lost, err := b.ExpireCodex(at, rest, notShown); lost || err != nil {
			t.Fatalf("send %d: lost %v, %v", send, lost, err)
		}
		if again, _, _ := takeText(b, at); again != text {
			t.Fatalf("send %d: %q, want the same batch again", send, again)
		}
	}
	at = at.Add(flightTimeout)
	if lost, err := b.ExpireCodex(at, rest, notShown); !lost || err != nil {
		t.Fatalf("after %d sends: lost %v, %v; want lost", maxSends, lost, err)
	}
	if _, paste, _ := takeText(b, at); !paste {
		t.Error("a lost batch isn't left to the paste")
	}
	if bt, _ := b.TakeForPaste(at, false); len(bt.Notes) != 1 {
		t.Errorf("paste takes %d notes, want the lost batch's 1", len(bt.Notes))
	}
	if _, repeat, _ := b.Repeated(text); !repeat {
		t.Error("a late copy of a batch given up on isn't blocked: its notes, pasted too, would run twice")
	}
}

// The rollout check finds a batch's mark, not the rules' example id, and a rollout gone counts as not shown.
func TestInRollout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeRollout := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := tmux.NewFake(func(args []string) (string, error) { return path + "\n", nil })
	shown := (Boss{}).inRollout(c, "%1")
	// b1 queued (a user response_item), b2 a user_message event; b3 only quoted in a reply, a prompt and a tool's output
	writeRollout(`{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"Each inbox batch carries an id (\"[dev boss inbox] batch b<n>, ...\")"}]}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"[dev boss inbox] batch b1, 1 worker update(s):"}]}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"user_message","message":"[dev boss inbox] batch b2, 1 worker update(s):"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"[dev boss inbox] batch b3, done"}]}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"why did [dev boss inbox] batch b3, fail?"}]}}` + "\n" +
		`{"type":"response_item","payload":{"type":"function_call_output","output":"[dev boss inbox] batch b3, 1"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"user_message","message":"[dev boss inbox] batch b4,` + "\n")
	for mark, want := range map[string]bool{codexMark("b1"): true, codexMark("b2"): true, codexMark("b3"): false, codexMark("b4"): false,
		codexMark("b7"): false, codexMark("b10"): false} {
		if got, err := shown(mark); got != want || err != nil {
			t.Errorf("%q: %v, %v; want %v", mark, got, err, want)
		}
	}
	_ = os.Remove(path)
	if got, err := shown(codexMark("b1")); got || err != nil {
		t.Errorf("rollout gone: %v, %v; want not shown", got, err)
	}
	none := (Boss{}).inRollout(tmux.NewFake(func([]string) (string, error) { return "\n", nil }), "%1")
	if got, err := none(codexMark("b1")); got || err != nil {
		t.Errorf("no rollout recorded: %v, %v; want not shown", got, err)
	}
}

func TestManagerRollout(t *testing.T) {
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	home, err := managerhome.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "sessions", "fixture.jsonl")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"type":"event_msg","payload":{"type":"user_message","message":"[dev boss inbox] batch b1, test"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, recorded := range []string{"", t.TempDir(), home} {
		c := tmux.NewFake(func([]string) (string, error) { return path + "\t" + recorded + "\n", nil })
		got, err := (Boss{Name: Manager}).inRollout(c, "%1")(codexMark("b1"))
		if got != (recorded == home) || (err == nil) != got {
			t.Errorf("%q: %v %v", recorded, got, err)
		}
	}
	for _, missing := range []string{"", path + ".gone"} {
		c := tmux.NewFake(func([]string) (string, error) { return missing + "\t" + home + "\n", nil })
		if seen, err := (Boss{Name: Manager}).inRollout(c, "%1")(codexMark("b1")); seen || err != nil {
			t.Errorf("absent %q: %v %v", missing, seen, err)
		}
	}
}

// sendCodex queues into the pane's thread; with no thread yet it leaves the notes to the paste, and a failed queue
// puts its batch back.
func TestSendCodex(t *testing.T) {
	var queued [][2]string
	marks := 0
	fail := false
	orig := codexQueue
	t.Cleanup(func() { codexQueue = orig })
	codexQueue = func(bin, home, thread, text string) error {
		if fail {
			return errors.New("no rollout found for thread")
		}
		if bin != "/opt/codex" || home != "/h/codex" {
			t.Errorf("queued with %q under %q, want the codex and CODEX_HOME its hooks found", bin, home)
		}
		// A close by dev itself must see the batch before the boss's hook counts it
		if marks <= len(queued) {
			t.Errorf("batch %d queued with the pane marked %d time(s)", len(queued)+1, marks)
		}
		queued = append(queued, [2]string{thread, text})
		return nil
	}
	thread := "t-1"
	c := tmux.NewFake(func(args []string) (string, error) {
		if slices.Contains(args, control.OptSent) {
			marks++
		}
		return thread + "\t/opt/codex\t/h/codex\n", nil
	})
	a := control.Agent{Pane: "%1", Label: "Codex"}
	now := time.Unix(1000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}

	box := testBox(t)
	b := Boss{Name: "boss-p", Box: box}
	_, _ = box.Add(note("a", "1"), now.Add(-collectWindow))
	thread = ""
	if done, err := send(c, clk, b, a, false); done || err != nil || queued != nil {
		t.Errorf("no thread: done %v, %v, queued %q", done, err, queued)
	}
	thread = "t-1"
	fail = true
	if done, err := send(c, clk, b, a, false); done || err == nil {
		t.Errorf("failed queue: done %v, %v", done, err)
	}
	if pending, err := box.Pending(); err != nil || !pending {
		t.Error("failed queue lost its batch")
	}
	if _, repeat, _ := box.Repeated(codexMark("b1")); !repeat {
		t.Error("b1, whose queue failed, may still arrive late: not blocked")
	}
	fail = false
	if done, err := send(c, clk, b, a, false); !done || err != nil || len(queued) != 1 || queued[0][0] != "t-1" || !strings.HasPrefix(queued[0][1], codexMark("b2")) {
		t.Errorf("queued: done %v, %v, %q", done, err, queued)
	}
}

// A Codex coordinator's hooks record its thread, rollout and codex, the thread and rollout unset when its session ends;
// other panes are left alone.
func TestCodexHook(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(bin))
	t.Setenv("CODEX_HOME", "/h/codex")
	input := []byte(`{"session_id":"019a-1","transcript_path":"/r/rollout-019a-1.jsonl","hook_event_name":"UserPromptSubmit"}`)
	for _, tt := range []struct {
		role, state string
		want        string
	}{
		{"coordinator", agent.Working, "set-option -p -t %1 @dev_codex_thread 019a-1 ; set-option -p -t %1 @dev_codex_transcript /r/rollout-019a-1.jsonl ; set-option -p -t %1 @dev_codex_bin " + bin + " ; set-option -p -t %1 @dev_codex_home /h/codex"},
		{"coordinator", agent.Clear, "set-option -pu -t %1 @dev_codex_thread ; set-option -pu -t %1 @dev_codex_transcript ; set-option -pu -t %1 @dev_codex_saved"},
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

// A resting Codex coordinator gets batching and quiet kinds like a Claude one: quiet notes alone are never queued, a
// plain note waits collectWindow, an urgent one goes at once; a resend of the batch in flight isn't held.
func TestSendCodexDue(t *testing.T) {
	var queued []string
	orig := codexQueue
	t.Cleanup(func() { codexQueue = orig })
	codexQueue = func(_, _, _, text string) error { queued = append(queued, text); return nil }
	thread := "t-1"
	c := tmux.NewFake(func(args []string) (string, error) { return thread + "\t/opt/codex\t\n", nil })
	a := control.Agent{Pane: "%1", Label: "Codex"}
	now := time.Unix(1000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	box := testBox(t)
	b := Boss{Name: "boss-p", Box: box}

	_, _ = box.Add(Note{Worker: "a", Kind: Context, Text: "85% used", Key: "1"}, now)
	_, _ = box.Add(Note{Worker: "x", Kind: Message, Text: "fyi", Key: "m1", Quiet: true}, now)
	if done, err := send(c, clk, b, a, false); !done || err != nil || queued != nil {
		t.Errorf("quiet notes alone: done %v, %v, queued %q", done, err, queued)
	}
	_, _ = box.Add(note("b", "done"), now)
	now = now.Add(collectWindow - time.Second)
	if done, err := send(c, clk, b, a, true); !done || err != nil || queued != nil {
		t.Errorf("inside the window: done %v, %v, queued %q", done, err, queued)
	}
	_, _ = box.Add(Note{Worker: "c", Kind: Failed, Text: "build broke", Key: "f1"}, now)
	if done, err := send(c, clk, b, a, true); !done || err != nil || len(queued) != 1 ||
		!strings.Contains(queued[0], "build broke") || !strings.Contains(queued[0], "85% used") {
		t.Fatalf("urgent note: done %v, %v, queued %q; want one batch with all that waits", done, err, queued)
	}
	rest := now
	now = now.Add(flightTimeout)
	if _, err := box.ExpireCodex(now, rest, func(string) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	// deliver gates on Due before it sends: a resend counts though no note waits
	if due, err := box.Due(now, true); !due || err != nil {
		t.Errorf("resend not due: %v, %v", due, err)
	}
	if done, err := send(c, clk, b, a, true); !done || err != nil || len(queued) != 2 || queued[1] != queued[0] {
		t.Errorf("resend, nothing new due: done %v, %v, queued %d", done, err, len(queued))
	}
	// Its session ended: a batch due again has nowhere to go but the paste
	now = now.Add(flightTimeout)
	if _, err := box.ExpireCodex(now, rest, func(string) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	thread = ""
	if done, err := send(c, clk, b, a, true); done || err != nil {
		t.Errorf("no thread: done %v, %v", done, err)
	}
	if bt, _ := box.TakeForPaste(now, true); !slices.ContainsFunc(bt.Notes, func(n Note) bool { return n.Text == "build broke" }) {
		t.Errorf("resend with no thread not back for the paste: %+v", bt.Notes)
	}
}

// takeText is TakeForCodex's text, for a busy coordinator.
func takeText(b Box, now time.Time) (string, bool, error) {
	q, paste, err := b.TakeForCodex(now, false)
	return q.Text, paste, err
}

// A failed queue rolls back only its own attempt: a batch put in flight meanwhile, once the first copy arrived, stays.
func TestSendCodexFailKeepsNext(t *testing.T) {
	now := time.Unix(1000, 0)
	box := testBox(t)
	b := Boss{Name: "boss-p", Box: box}
	orig := codexQueue
	t.Cleanup(func() { codexQueue = orig })
	codexQueue = func(_, _, _, text string) error {
		// Meanwhile an earlier copy arrived and another delivery queued the next batch
		if err := box.Arrived(text, now); err != nil {
			t.Fatal(err)
		}
		_, _ = box.Add(note("b", "2"), now.Add(-collectWindow))
		if next, _, _ := takeText(box, now); !strings.HasPrefix(next, codexMark("b2")) {
			t.Fatalf("next batch %q, want b2", next)
		}
		return errors.New("queue timed out")
	}
	c := tmux.NewFake(func(args []string) (string, error) { return "t-1\t/opt/codex\t\n", nil })
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	_, _ = box.Add(note("a", "1"), now.Add(-collectWindow))
	if done, err := send(c, clk, b, control.Agent{Pane: "%1", Label: "Codex"}, false); done || err == nil {
		t.Fatalf("failed queue: done %v, %v", done, err)
	}
	s, err := box.locked()
	if err != nil || s.InFlight == nil || s.InFlight.ID != "b2" || len(s.Notes) != 0 {
		t.Errorf("after b1's failed queue: in flight %+v, notes %+v, %v; want b2 still in flight", s.InFlight, s.Notes, err)
	}
}

// A batch got long before, 100 others since, is still blocked as a repeat.
func TestSeenKept(t *testing.T) {
	b := testBox(t)
	if err := b.update(func(s *state) error {
		for i := range 101 {
			s.seen("b" + strconv.Itoa(i))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, repeat, err := b.Repeated(codexMark("b0")); err != nil || !repeat {
		t.Errorf("b0 after 100 others: repeat %v, %v", repeat, err)
	}
}

// Before a batch is queued again its notes on an item ticked since go, its text rebuilt under its id; none left, so does it.
func TestResendWithdrawsTicked(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tt := range []struct {
		name  string
		notes []Note
		want  string
	}{
		{"one left", []Note{UserDoing("boss-a", 1, "old", "", false, false), note("w", "1")}, "1 worker update(s):\n- w finished: 1\n"},
		{"only a quiet one left", []Note{UserDoing("boss-a", 1, "old", "", false, false), {Worker: "x", Kind: Message, Text: "fyi", Key: "m1", Quiet: true}}, ""},
		{"none left", []Note{UserDoing("boss-a", 1, "old", "", false, false)}, ""},
	} {
		b := testBox(t)
		for _, n := range tt.notes {
			_, _ = b.Add(n, now)
		}
		first, _, err := takeText(b, now)
		if err != nil || !strings.Contains(first, "the user is on #1") {
			t.Fatalf("%s: first %q, %v", tt.name, first, err)
		}
		gone := func(string, int) (bool, bool, error) { return false, false, nil }
		if err := b.WithdrawTicked(gone); err != nil {
			t.Fatal(err)
		}
		due := now.Add(flightTimeout)
		if _, err := b.ExpireCodex(due, now, func(string) (bool, error) { return false, nil }); err != nil {
			t.Fatal(err)
		}
		if again, err := b.resending(); err != nil || !again {
			t.Fatalf("%s: resending %v, %v: withdrawn while it may still arrive", tt.name, again, err)
		}
		if err := b.WithdrawTicked(gone); err != nil {
			t.Fatal(err)
		}
		again, _, err := takeText(b, due)
		if want := tt.want; err != nil || want == "" && again != "" || want != "" && !strings.HasPrefix(again, codexMark("b1")+" "+want) {
			t.Errorf("%s: queued again %q, %v; want %q", tt.name, again, err, want)
		}
		if _, repeat, err := b.Repeated(codexMark("b1")); err != nil || repeat != (tt.want == "") {
			t.Errorf("%s: a late first copy blocked %v, %v", tt.name, repeat, err)
		}
		if bt, err := b.Take(); err != nil || tt.want == "" && len(bt.Notes) != len(tt.notes)-1 {
			t.Errorf("%s: waiting for its next turn %+v, %v", tt.name, bt.Notes, err)
		}
	}
}

// While a Codex batch bN is in flight, Stop (TakeAwake) and TakeForPaste do not inject a second delivery;
// bN's UserPromptSubmit clears the flight and delivers any waiting notes in the same turn, and a repeat is blocked.
func TestCodexStopDedupWithInFlightBatch(t *testing.T) {
	c := bossTmux(t, "1")
	b, ok, err := Self(c, "%1")
	if !ok || err != nil {
		t.Fatalf("Self = %v, %v", ok, err)
	}
	now := time.Now()
	if _, err := b.Box.Add(Note{Worker: "w1", Kind: Failed, Text: "build broke", Key: "f1"}, now); err != nil {
		t.Fatal(err)
	}
	q, paste, err := b.Box.TakeForCodex(now, false)
	if err != nil || paste || !strings.HasPrefix(q.Text, codexMark("b1")) {
		t.Fatalf("TakeForCodex = %+v, paste=%v, err=%v", q, paste, err)
	}
	if _, err := b.Box.Add(note("w2", "PR merged"), now); err != nil {
		t.Fatal(err)
	}
	if out, busy, err := BossHookFor(c, "%1", agent.Codex, []byte(`{"hook_event_name":"Stop"}`), noHint); err != nil || busy || out != "" {
		t.Fatalf("Stop while b1 in flight = (%q, busy=%v, err=%v), want empty/idle", out, busy, err)
	}
	if bt, err := b.Box.TakeForPaste(now.Add(collectWindow+pasteGap), false); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("TakeForPaste while b1 in flight = %+v, %v; want empty", bt, err)
	}
	ups := `{"hook_event_name":"UserPromptSubmit","prompt":` + strconv.Quote(q.Text) + `}`
	out, busy, err := BossHookFor(c, "%1", agent.Codex, []byte(ups), noHint)
	if err != nil || busy || !strings.Contains(out, "w2 finished: PR merged") {
		t.Fatalf("UserPromptSubmit for b1 = (%q, busy=%v, err=%v), want w2 attached", out, busy, err)
	}
	if block, err := RepeatBlock(c, "%1", []byte(ups)); err != nil || !strings.Contains(block, `"decision":"block"`) {
		t.Fatalf("RepeatBlock(b1) = %q, %v; want block", block, err)
	}

	if _, err := b.Box.Add(note("w3", "tests green"), now); err != nil {
		t.Fatal(err)
	}
	if out, busy, err := BossHookFor(c, "%1", agent.Codex, []byte(`{"hook_event_name":"Stop"}`), noHint); err != nil || !busy || !strings.Contains(out, "w3 finished: tests green") {
		t.Fatalf("Stop with no flight = (%q, busy=%v, err=%v), want w3 delivered", out, busy, err)
	}
	if q2, paste, err := b.Box.TakeForCodex(now.Add(collectWindow), false); err != nil || paste || q2.Text != "" {
		t.Fatalf("TakeForCodex after Stop = %+v, paste=%v, err=%v; want empty", q2, paste, err)
	}
	if bt, err := b.Box.TakeForPaste(now.Add(collectWindow+pasteGap), false); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("TakeForPaste after Stop = %+v, %v; want empty", bt, err)
	}

	// Non-Codex (Claude socket) InFlight has empty Text and does not suppress TakeAwake.
	if _, err := b.Box.Add(Note{Worker: "w4", Kind: Failed, Text: "sock err", Key: "f4"}, now); err != nil {
		t.Fatal(err)
	}
	if bt, paste, err := b.Box.TakeForSend(now, false); err != nil || paste || len(bt.Notes) != 1 {
		t.Fatalf("TakeForSend = %+v, paste=%v, err=%v", bt.Notes, paste, err)
	}
	if _, err := b.Box.Add(note("w5", "next"), now); err != nil {
		t.Fatal(err)
	}
	if bt, err := b.Box.TakeAwake(); err != nil || len(bt.Notes) != 1 || bt.Notes[0].Worker != "w5" {
		t.Fatalf("TakeAwake with Claude socket flight = %+v, %v; want w5", bt.Notes, err)
	}
}

// If a Codex batch b1 is in flight and its acknowledgment never arrives, a new distinct urgent note
// (Failed, Asks, approval-gated order) in s.Notes still delivers immediately via Stop or paste while
// keeping b1 in flight and deduped (never re-delivering b1).
func TestCodexInFlightAllowsDistinctUrgentNotes(t *testing.T) {
	c := bossTmux(t, "1")
	b, ok, err := Self(c, "%1")
	if !ok || err != nil {
		t.Fatalf("Self = %v, %v", ok, err)
	}
	now := time.Now()
	if _, err := b.Box.Add(Note{Worker: "w1", Kind: Failed, Text: "initial failure", Key: "f1"}, now); err != nil {
		t.Fatal(err)
	}
	q, paste, err := b.Box.TakeForCodex(now, false)
	if err != nil || paste || !strings.HasPrefix(q.Text, codexMark("b1")) {
		t.Fatalf("TakeForCodex = %+v, paste=%v, err=%v", q, paste, err)
	}

	// Non-urgent note still waits while b1 is unacknowledged.
	if _, err := b.Box.Add(note("w2", "PR merged"), now); err != nil {
		t.Fatal(err)
	}
	if out, busy, err := BossHookFor(c, "%1", agent.Codex, []byte(`{"hook_event_name":"Stop"}`), noHint); err != nil || busy || out != "" {
		t.Fatalf("Stop with only non-urgent note = (%q, busy=%v, err=%v), want empty/idle", out, busy, err)
	}

	// New distinct Failed note arrives while b1 is still unacknowledged: Stop delivers it immediately without duplicating b1.
	if _, err := b.Box.Add(Note{Worker: "w3", Kind: Failed, Text: "deploy broke", Key: "f3"}, now); err != nil {
		t.Fatal(err)
	}
	out, busy, err := BossHookFor(c, "%1", agent.Codex, []byte(`{"hook_event_name":"Stop"}`), noHint)
	if err != nil || !busy || !strings.Contains(out, "w3 failed: deploy broke") || strings.Contains(out, "initial failure") {
		t.Fatalf("Stop with urgent Failed while b1 unacked = (%q, busy=%v, err=%v), want w3 without b1", out, busy, err)
	}

	// New distinct Asks note arrives while b1 is still unacknowledged: TakeForPaste delivers it immediately without duplicating b1.
	if _, err := b.Box.Add(Note{Worker: "w4", Kind: Asks, Text: "ship now?", Key: "a4"}, now); err != nil {
		t.Fatal(err)
	}
	bt, err := b.Box.TakeForPaste(now.Add(pasteGap), false)
	if err != nil || len(bt.Notes) != 1 || bt.Notes[0].Key != "a4" {
		t.Fatalf("TakeForPaste with urgent Asks while b1 unacked = %+v, %v; want [a4]", bt.Notes, err)
	}

	// New distinct approval-gated order arrives while b1 is still unacknowledged: TakeAwake delivers it immediately.
	if _, err := b.Box.Add(Note{Worker: Manager, Kind: Message, Text: "approved deploy", Key: "m5", ApprovalID: "appr-5"}, now); err != nil {
		t.Fatal(err)
	}
	bt, err = b.Box.TakeAwake()
	if err != nil || len(bt.Notes) != 1 || bt.Notes[0].ApprovalID != "appr-5" {
		t.Fatalf("TakeAwake with approval-gated order while b1 unacked = %+v, %v; want [appr-5]", bt.Notes, err)
	}

	// b1 remained in flight untouched throughout, never duplicated or dropped.
	st, err := b.Box.locked()
	if err != nil || st.InFlight == nil || st.InFlight.ID != "b1" || len(st.InFlight.Notes) != 1 || st.InFlight.Notes[0].Key != "f1" {
		t.Fatalf("InFlight after urgent bypasses = %+v, %v; want b1 intact", st.InFlight, err)
	}
}

// Regression test for the real deliver -> send -> sendCodex -> TakeForPaste path:
// while an unacknowledged Codex batch b1 is in flight, non-urgent notes wait, whereas a newly arrived
// urgent note causes sendCodex to yield (done=false) so deliver reaches TakeForPaste and pastes it
// immediately without re-queuing or dropping b1.
func TestDeliverCodexInFlightUrgentNote(t *testing.T) {
	r := newSureRig(t, agent.Codex)
	var queued []string
	orig := codexQueue
	t.Cleanup(func() { codexQueue = orig })
	codexQueue = func(_, _, _, text string) error {
		queued = append(queued, text)
		return nil
	}

	now := r.now
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
	var loadedBuf string
	var pasted []string
	c := tmux.NewFake(func(args []string) (string, error) {
		if len(args) == 0 {
			return "", nil
		}
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			if strings.Contains(joined, "=manager:") {
				return "", errors.New("can't find session: manager")
			}
			return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
			return tmux.FormatRow("", "0", "", "", "", "", "", "", "", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, OptCodexThread):
			return "th-1\t/opt/codex\t\n", nil
		case args[0] == "display-message" && strings.Contains(joined, OptCodexTranscript):
			return "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
			return tmux.FormatRow("codex", "idle", "codex", "1", "", strconv.FormatInt(now.Unix(), 10), "conv-1", ""), nil
		case args[0] == "list-panes":
			return tmux.FormatRow(r.boss.Name, "1", "%2", "/tmp", "t", "codex", "idle", "codex", "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		case args[0] == "capture-pane":
			return "› \x1b[2mAsk Codex to do anything\x1b[0m\n", nil
		case args[0] == "load-buffer":
			data, err := os.ReadFile(args[len(args)-1])
			if err != nil {
				return "", err
			}
			loadedBuf = string(data)
			return "", nil
		case args[0] == "paste-buffer":
			pasted = append(pasted, loadedBuf)
			return "", nil
		case args[0] == "send-keys" || args[0] == "delete-buffer":
			return "", nil
		}
		return "", nil
	})

	// Initial urgent note goes out via codexQueue as b1 and remains unacknowledged in flight.
	if _, err := r.boss.Box.Add(Note{Worker: "w1", Kind: Failed, Text: "initial failure", Key: "f1"}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := deliver(c, clk, r.boss); err != nil {
		t.Fatalf("first deliver: %v", err)
	}
	if len(queued) != 1 || !strings.HasPrefix(queued[0], codexMark("b1")) || len(pasted) != 0 {
		t.Fatalf("after first deliver: queued=%d pasted=%d, want 1 queued b1 and 0 pasted", len(queued), len(pasted))
	}

	// Non-urgent note past collectWindow still waits while b1 is unacknowledged (sendCodex returns done=true).
	if _, err := r.boss.Box.Add(note("w2", "PR merged"), now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(collectWindow + pasteGap)
	if _, _, err := deliver(c, clk, r.boss); err != nil {
		t.Fatalf("deliver with non-urgent while b1 in flight: %v", err)
	}
	if len(queued) != 1 || len(pasted) != 0 {
		t.Fatalf("non-urgent while b1 in flight: queued=%d pasted=%d, want still 1 queued and 0 pasted", len(queued), len(pasted))
	}

	// Newly arrived urgent note bypasses sendCodex's done=true and delivers immediately via TakeForPaste.
	if _, err := r.boss.Box.Add(Note{Worker: "w3", Kind: Failed, Text: "deploy broke", Key: "f3"}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := deliver(c, clk, r.boss); err != nil {
		t.Fatalf("deliver with urgent while b1 in flight: %v", err)
	}
	if len(queued) != 1 {
		t.Fatalf("queued count = %d, want 1 (b1 must not be re-queued)", len(queued))
	}
	if len(pasted) != 1 || !strings.Contains(pasted[0], "w3 failed: deploy broke") || strings.Contains(pasted[0], "initial failure") {
		t.Fatalf("pasted = %q, want 1 paste containing w3 without b1", pasted)
	}

	// b1 remains intact in flight and Notes is drained.
	st, err := r.boss.Box.locked()
	if err != nil || st.InFlight == nil || st.InFlight.ID != "b1" || len(st.InFlight.Notes) != 1 || st.InFlight.Notes[0].Key != "f1" || len(st.Notes) != 0 {
		t.Fatalf("state after urgent deliver = InFlight:%+v Notes:%+v err:%v; want b1 intact and empty Notes", st.InFlight, st.Notes, err)
	}
}
