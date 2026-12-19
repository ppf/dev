package inbox

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// sureRig is boss-app on a fake tmux, its coordinator in %1.
type sureRig struct {
	t       *testing.T
	c       *tmux.Client
	boss    Boss
	label   string // the coordinator's agent
	session int
	now     time.Time
	path    string // its pending file
}

func newSureRig(t *testing.T, label string) *sureRig {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	r := &sureRig{t: t, label: label, now: time.Unix(time.Now().Unix(), 0)}
	sock := filepath.Join(dir, "sock")
	r.c = tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		id := "$" + strconv.Itoa(r.session)
		switch {
		case args[0] == "display-message" && strings.Contains(joined, OptAgyInit):
			return "conv\t\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow(id, "100", "boss-app", "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_pane"):
			return "coordinator\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "session_id"):
			return tmux.FormatRow(sock, "boss-app", "1", id, "100"), nil
		case args[0] == "list-panes":
			return tmux.FormatRow("boss-app", "1", "%1", dir, "t", r.label, "idle", r.label, "", "", "", id, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_clear_id"):
			return "\t\n", nil
		}
		return "", nil
	})
	r.restart()
	r.path = r.boss.pendingPath()
	return r
}

// restart is the boss closed and started again: a new session, a new inbox.
func (r *sureRig) restart() {
	r.t.Helper()
	r.session++
	b, ok, err := Here(r.c, "%1")
	if !ok || err != nil {
		r.t.Fatal(ok, err)
	}
	r.boss = b
}

func (r *sureRig) keep(n Note) {
	r.t.Helper()
	n.Key = pendingKey(n.Key)
	if kept, unread, err := r.boss.keep(r.now, func(all []Note) []Note { return append(all, n) }, nil); !kept || unread != nil || err != nil {
		r.t.Fatal(kept, unread, err)
	}
}

func (r *sureRig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *sureRig) state() state {
	r.t.Helper()
	s, err := r.boss.Box.locked()
	r.must(err)
	return s
}

// kill is the process of the hook that holds a batch gone.
func (r *sureRig) kill() {
	r.t.Helper()
	r.must(r.boss.Box.update(func(s *state) error {
		if s.Held == nil {
			return errors.New("nothing held")
		}
		s.Held.PID = 1 << 30
		return nil
	}))
}

func (r *sureRig) hook(event string) string {
	r.t.Helper()
	in := map[string]any{"hook_event_name": event, "prompt": "hello", "session_id": "s"}
	if r.label == "agy" {
		in = map[string]any{"hookEventName": event, "conversationId": "conv", "invocationNum": 0, "lastUserInput": "hello"}
	}
	data, err := json.Marshal(in)
	r.must(err)
	var out string
	if r.label == "agy" {
		out, _, err = AgyBossHook(r.c, "%1", data, nil)
	} else {
		out, _, err = BossHookFor(r.c, "%1", r.label, data, func(todo.Store) string { return "" })
	}
	r.must(err)
	return out
}

func count(out string, texts ...string) (n []int) {
	for _, t := range texts {
		n = append(n, strings.Count(out, t))
	}
	return n
}

var hookEvents = map[string][]string{
	agent.Claude: {"Stop", "UserPromptSubmit"},
	agent.Codex:  {"Stop", "UserPromptSubmit"},
	"agy":        {"Stop", "PreInvocation"},
}

// A batch a hook took and never printed comes again with the next hook, once, in its order, and not after it was printed.
func TestHookStopsBeforePrint(t *testing.T) {
	for label, events := range hookEvents {
		for _, event := range events {
			t.Run(label+" "+event, func(t *testing.T) {
				r := newSureRig(t, label)
				r.keep(Answer(1, "Ship?", "Yes"))
				r.keep(Msg{ID: "m7", From: Manager, Text: "look at it"}.note())
				if got := count(r.hook(event), "Ship?", "m7"); !slices.Equal(got, []int{1, 1}) {
					t.Fatalf("first: %v", got)
				}
				if pending, err := r.boss.Box.Pending(); !pending || err != nil {
					t.Error("a held batch holds no close", err)
				}
				r.kill()
				r.keep(Answer(2, "Tag?", "No"))
				out := r.hook(event)
				if got := count(out, "Ship?", "m7", "Tag?"); !slices.Equal(got, []int{1, 1, 1}) || strings.Index(out, "Ship?") > strings.Index(out, "Tag?") {
					t.Fatalf("again: %v in %s", got, out)
				}
				r.must(HookPrinted(r.c, "%1"))
				if out := r.hook(event); strings.Contains(out, "Ship?") {
					t.Errorf("after the print: %s", out)
				}
				if havePending(r.path) {
					t.Error("received notes still in their file")
				}
				r.restart()
				if out := r.hook(event); strings.Contains(out, "Ship?") {
					t.Errorf("a new session, after the print: %s", out)
				}
			})
		}
	}
}

// Another hook still about to print its batch keeps it; resting 5 minutes without a hook, it goes back.
func TestHeldBatch(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.keep(Answer(1, "Ship?", "Yes"))
	if !strings.Contains(r.hook("Stop"), "Ship?") {
		t.Fatal("not given")
	}
	r.must(r.boss.Box.update(func(s *state) error {
		s.Held.PID, s.Held.At = os.Getppid(), r.now.Unix()
		return nil
	}))
	r.keep(Answer(2, "Tag?", "No"))
	if out := r.hook("UserPromptSubmit"); strings.Contains(out, "Ship?") || strings.Contains(out, "Tag?") {
		t.Errorf("given while another hook holds a batch: %s", out)
	}
	for _, tt := range []struct {
		rest time.Time
		at   time.Duration
		back bool
	}{{time.Time{}, time.Hour, false}, {r.now, flightTimeout - time.Second, false}, {r.now, flightTimeout, true}} {
		if back, err := r.boss.Box.expireHeld(r.now.Add(tt.at), tt.rest); back != tt.back || err != nil {
			t.Errorf("%v, %v: back %v, %v", tt.rest, tt.at, back, err)
		}
	}
	if s := r.state(); s.Held != nil || len(s.Notes) != 2 || !strings.Contains(s.Notes[0].Text, "Ship?") {
		t.Errorf("after the rest: %+v", s)
	}
}

// onWay puts a batch on its way to the coordinator, and tells how it is received.
var onWay = map[string]struct {
	take func(Box, time.Time) (Batch, error)
	got  func(Box, Batch, time.Time) error
}{
	"waits": {func(Box, time.Time) (Batch, error) { return Batch{}, nil }, nil},
	"held":  {func(b Box, _ time.Time) (Batch, error) { return b.TakeAwake() }, func(b Box, bt Batch, _ time.Time) error { return b.got(bt.id) }},
	"pasted": {func(b Box, now time.Time) (Batch, error) { return b.TakeForPaste(now, true) },
		func(b Box, bt Batch, _ time.Time) error { return b.got(bt.id) }},
	"pasted, its prompt's hook first": {func(b Box, now time.Time) (Batch, error) { return b.TakeForPaste(now, true) },
		func(b Box, bt Batch, now time.Time) error {
			return errors.Join(b.Arrived(bt.String(), now), b.got(bt.id))
		}},
	"socket": {func(b Box, now time.Time) (Batch, error) {
		bt, _, err := b.TakeForSend(now, true)
		return bt, err
	}, func(b Box, bt Batch, now time.Time) error { return b.Arrived(bt.Message(), now) }},
	"codex": {func(b Box, now time.Time) (Batch, error) {
		q, _, err := b.TakeForCodex(now, true)
		return Batch{id: q.Text}, err
	}, func(b Box, bt Batch, now time.Time) error { return b.Arrived(bt.id, now) }},
	"codex, in its rollout": {func(b Box, now time.Time) (Batch, error) {
		_, _, err := b.TakeForCodex(now, true)
		return Batch{}, err
	}, func(b Box, _ Batch, now time.Time) error {
		_, err := b.ExpireCodex(now.Add(flightTimeout), now, func(string) (bool, error) { return true, nil })
		return err
	}},
}

// A boss closed before it got its notes gets them in its next session, once and in order, wherever they were; what it got
// doesn't come again.
func TestNextSession(t *testing.T) {
	quiet := Msg{ID: "m8", From: Manager, Text: "for you", FYI: true}.note()
	for _, name := range slices.Sorted(maps.Keys(onWay)) {
		w := onWay[name]
		for _, received := range []bool{false, true} {
			if received && w.got == nil {
				continue
			}
			for _, unreadable := range []bool{false, true} {
				t.Run(name+" received "+strconv.FormatBool(received)+" unreadable "+strconv.FormatBool(unreadable), func(t *testing.T) {
					r := newSureRig(t, agent.Claude)
					r.keep(Answer(1, "Ship?", "Yes"))
					r.keep(quiet)
					bt, err := w.take(r.boss.Box, r.now)
					r.must(err)
					if received {
						r.must(w.got(r.boss.Box, bt, r.now))
						if s := r.state(); s.Held != nil || s.InFlight != nil || len(s.Notes) != 0 {
							t.Fatalf("received, the inbox holds %+v", s)
						}
					}
					if unreadable {
						r.must(os.WriteFile(r.boss.Box.path, []byte("{"), 0o600))
					}
					r.restart()
					err = r.boss.pull(r.now)
					if unreadable != (err != nil) {
						t.Errorf("pull: %v", err)
					}
					r.must(r.boss.pull(r.now))
					var got []string
					for _, n := range r.state().Notes {
						got = append(got, n.Text)
					}
					want := []string{Answer(1, "Ship?", "Yes").Text, quiet.Text}
					if received && !unreadable {
						want = nil
					}
					if !slices.Equal(got, want) {
						t.Errorf("next session has %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// Stopped between any two writes of a pull, the next one gives each note once.
func TestPullStopped(t *testing.T) {
	for _, stop := range []string{"file written, inbox not", "inbox written before the file"} {
		r := newSureRig(t, agent.Claude)
		r.keep(Answer(1, "Ship?", "Yes"))
		before, err := os.ReadFile(r.path)
		r.must(err)
		r.restart()
		r.must(r.boss.pull(r.now))
		if stop == "file written, inbox not" {
			r.must(os.Remove(r.boss.Box.path))
		} else {
			r.must(os.WriteFile(r.path, before, 0o600))
		}
		r.must(r.boss.pull(r.now))
		if s := r.state(); len(s.Notes) != 1 {
			t.Errorf("%s: %+v", stop, s.Notes)
		}
	}
}

// A paste dev stopped in goes back after a rest, on a Codex too; one in flight keeps the next.
func TestPasteStopped(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.keep(Answer(1, "Ship?", "Yes"))
	bt, err := r.boss.Box.TakeForPaste(r.now, true)
	if err != nil || len(bt.Notes) != 1 {
		t.Fatal(bt, err)
	}
	if pasting, err := r.boss.Box.pasting(); !pasting || err != nil {
		t.Fatal("not in flight as a paste", err)
	}
	r.keep(Answer(2, "Tag?", "No"))
	if next, err := r.boss.Box.TakeForPaste(r.now.Add(pasteGap), true); len(next.Notes) != 0 || err != nil {
		t.Errorf("a second paste meanwhile: %+v, %v", next, err)
	}
	if expired, err := r.boss.Box.Expire(r.now.Add(flightTimeout), r.now); !expired || err != nil {
		t.Fatal(expired, err)
	}
	if s := r.state(); len(s.Notes) != 2 || !strings.Contains(s.Notes[0].Text, "Ship?") {
		t.Errorf("after the rest: %+v", s.Notes)
	}
	// Its prompt failed, though the coordinator showed it: not given again
	if bt, err = r.boss.Box.TakeForPaste(r.now.Add(flightTimeout), true); err != nil {
		t.Fatal(err)
	}
	r.must(errors.Join(r.boss.Box.Arrived(bt.String(), r.now), r.boss.Box.Restore(bt)))
	if s := r.state(); len(s.Notes) != 0 {
		t.Errorf("shown, then restored: %+v", s.Notes)
	}
}

// An answer the user took back before the boss got it doesn't come, in this session or the next; another item's does.
func TestTakenBack(t *testing.T) {
	gone := tmux.NewFake(func([]string) (string, error) { return "", errors.New("no session") })
	for _, name := range slices.Sorted(maps.Keys(onWay)) {
		w := onWay[name]
		for _, how := range []string{"reopened", "overruled"} {
			for _, again := range []string{"same session", "next session"} {
				t.Run(name+" "+how+" "+again, func(t *testing.T) {
					r := newSureRig(t, agent.Claude)
					r.keep(AnswerSettled(1, "Ship?", "Yes"))
					r.keep(Answer(2, "Tag?", "No"))
					_, err := w.take(r.boss.Box, r.now)
					r.must(err)
					if how == "reopened" {
						r.must(WithdrawPending(r.boss.socket, r.boss.Name, 1, "Ship?"))
					} else if queued, _ := r.boss.SendOverruled(gone, control.RealClock, AnswerOverruled(1, "Ship?", "Wait", "Yes", todo.DecidedManager), 1, "Ship?"); !queued {
						t.Fatal("overrule not queued")
					}
					if again == "next session" {
						r.restart()
						r.must(r.boss.pull(r.now))
					} else {
						later := r.now.Add(flightTimeout + time.Minute) // Held.At is the real clock's
						none := func(string) (bool, error) { return false, nil }
						_, err1 := r.boss.Box.expireHeld(later, r.now)
						_, err2 := r.boss.Box.ExpireCodex(later, r.now, none)
						if s := r.state(); s.InFlight != nil && s.InFlight.Text == "" {
							_, err2 = r.boss.Box.Expire(later, r.now)
						}
						r.must(errors.Join(err1, err2))
					}
					s := r.state()
					notes := s.Notes
					if s.InFlight != nil {
						if strings.Contains(s.InFlight.Text, "Ship?") {
							t.Errorf("queued to Codex again: %s", s.InFlight.Text)
						}
						notes = slices.Concat(s.InFlight.Notes, notes)
					}
					text := Batch{Notes: notes}.lines()
					want := []int{0, 1, 0}
					if how == "overruled" {
						want[2] = 1
					}
					if got := count(text, "settled by", "Tag?", "overruled by"); !slices.Equal(got, want) {
						t.Errorf("settled, other, overruled %v, want %v in %s", got, want, text)
					}
				})
			}
		}
	}
}

// oldState and oldNote are v0.123.0's of the fields a pending note needs: what it writes back drops the others.
type oldNote struct {
	Worker string `json:"worker"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Key    string `json:"key"`
	At     int64  `json:"at,omitempty"`
	Quiet  bool   `json:"quiet,omitempty"`
}

type oldState struct {
	Notes    []oldNote         `json:"notes"`
	Last     map[string]string `json:"last"`
	InFlight *struct {
		Notes []oldNote `json:"notes"`
		At    int64     `json:"at"`
		ID    string    `json:"id,omitempty"`
		Text  string    `json:"text,omitempty"`
		Sends int       `json:"sends,omitempty"`
	} `json:"in_flight,omitempty"`
	Seq     int      `json:"seq,omitempty"`
	Drained []string `json:"drained,omitempty"`
}

// oldDrain is v0.123.0's Watch round on the inbox and the pending file: every key it doesn't know queued, the file gone.
func (r *sureRig) oldDrain() {
	r.t.Helper()
	var s oldState
	var pending []oldNote
	read := func(path string, v any) {
		data, err := os.ReadFile(path)
		r.must(err)
		r.must(json.Unmarshal(data, v))
	}
	read(r.boss.Box.path, &s)
	if havePending(r.path) {
		read(r.path, &pending)
		var drained []string
		for _, n := range pending {
			is := func(q oldNote) bool { return q.Key == n.Key }
			drained = append(drained, n.Key)
			if !slices.Contains(s.Drained, n.Key) && !slices.ContainsFunc(s.Notes, is) && (s.InFlight == nil || !slices.ContainsFunc(s.InFlight.Notes, is)) {
				s.Notes = append(s.Notes, n)
			}
		}
		s.Drained = drained
		r.must(os.Remove(r.path))
	}
	r.must(writeJSON(r.boss.Box.path, s))
}

// An older dev's previews beside this one: no note twice, none lost while the boss runs. They drop the pending file and a
// held batch, so one a stopped hook held, or a killed boss hadn't read, is lost as before.
func TestBesideOlderDev(t *testing.T) {
	for _, name := range slices.Sorted(maps.Keys(onWay)) {
		w := onWay[name]
		t.Run(name, func(t *testing.T) {
			r := newSureRig(t, agent.Claude)
			r.keep(Answer(1, "Ship?", "Yes"))
			r.oldDrain()
			bt, err := w.take(r.boss.Box, r.now)
			r.must(err)
			r.oldDrain()
			if w.got == nil {
				if s := r.state(); len(s.Notes) != 1 {
					t.Errorf("waiting: %+v", s.Notes)
				}
				return
			}
			r.must(w.got(r.boss.Box, bt, r.now))
			r.oldDrain()
			r.must(r.boss.pull(r.now))
			if s := r.state(); len(s.Notes) != 0 || s.InFlight != nil {
				t.Errorf("received: %+v, %+v", s.Notes, s.InFlight)
			}
		})
	}
	t.Run("the older one delivers", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		r.keep(Answer(1, "Ship?", "Yes"))
		r.must(r.boss.Box.update(func(s *state) error {
			s.Notes = nil // its Take
			return nil
		}))
		r.must(r.boss.pull(r.now))
		if s := r.state(); len(s.Notes) != 0 || havePending(r.path) {
			t.Errorf("given twice: %+v", s.Notes)
		}
	})
	t.Run("the older one queues for a closed boss", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		r.keep(Answer(1, "Ship?", "Yes"))
		var all []oldNote
		data, err := os.ReadFile(r.path)
		r.must(errors.Join(err, json.Unmarshal(data, &all)))
		r.must(writeJSON(r.path, append(all, oldNote{Kind: Answered, Text: `#2 "Tag?": No`, Key: pendingKey("answer 2")})))
		r.restart()
		r.must(r.boss.pull(r.now))
		if s := r.state(); len(s.Notes) != 2 {
			t.Errorf("next session: %+v", s.Notes)
		}
	})
	t.Run("killed unread after its round", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		r.keep(Answer(1, "Ship?", "Yes"))
		r.oldDrain()
		r.restart()
		r.must(r.boss.pull(r.now))
		if s := r.state(); len(s.Notes) != 0 {
			t.Errorf("the known window is closed: say so in the docs: %+v", s.Notes)
		}
	})
	t.Run("stopped before its print", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		r.keep(Answer(1, "Ship?", "Yes"))
		_ = r.hook("Stop")
		r.kill()
		r.oldDrain()
		if out := r.hook("Stop"); strings.Contains(out, "Ship?") {
			t.Errorf("the known window is closed: say so in the docs: %s", out)
		}
	})
}

// A dead hook's batch goes back before a delivery takes what came since: the order holds.
func TestUnholdOrder(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.keep(Answer(1, "Ship?", "Yes"))
	_ = r.hook("Stop")
	r.kill()
	r.keep(Answer(2, "Tag?", "No"))
	if back, err := r.boss.Box.unhold(); !back || err != nil {
		t.Fatal(back, err)
	}
	if bt, _, err := r.boss.Box.TakeForSend(r.now, true); err != nil || len(bt.Notes) != 2 || !strings.Contains(bt.Notes[0].Text, "Ship?") {
		t.Errorf("sent %+v, %v", bt.Notes, err)
	}
}

// A full inbox drops no message: its next session gets all.
func TestFullInboxKeepsMessages(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	for i := range maxNotes + 3 {
		r.keep(Msg{ID: "m" + strconv.Itoa(i), From: Manager, Text: "x", FYI: i%2 == 0}.note())
	}
	// A worker's note still gets in and wakes the boss
	if _, err := r.boss.Box.Add(Note{Worker: "w", Kind: Failed, Text: "it broke", Key: "1"}, r.now); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Dropped != 0 || !slices.ContainsFunc(s.Notes, func(n Note) bool { return n.Kind == Failed }) {
		t.Errorf("a worker's note dropped for the messages: %d", s.Dropped)
	}
	r.restart()
	r.must(r.boss.pull(r.now))
	if s := r.state(); len(s.Notes) != maxNotes+3 || s.Dropped != 0 || !strings.HasPrefix(s.Notes[0].Key, "m0\x00") {
		t.Errorf("%d notes, %d dropped", len(s.Notes), s.Dropped)
	}
}

// What the inbox can't take is kept, and said to be: every kept kind without a delivery ID reports Queued=true.
// A pending file that can't be read takes nothing.
func TestPlaceBrokenInbox(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.must(os.MkdirAll(filepath.Dir(r.boss.Box.path), 0o700))
	r.must(os.WriteFile(r.boss.Box.path, []byte("{"), 0o600))
	want := "not in boss-app's inbox yet, kept for its next session"
	for _, tc := range []struct {
		name string
		note Note
	}{
		{"answer", Answer(1, "Ship?", "Yes")},
		{"triage", Note{Kind: Triage, Key: "t1", Text: "triage"}},
		{"workdone", Note{Kind: WorkDone, Key: "w1", Text: "done"}},
		{"message", Msg{ID: "m1", From: Manager, Text: "x"}.note()},
	} {
		f, err := r.boss.Place(r.c, control.RealClock, tc.note)
		if !f.Queued || err == nil || !strings.Contains(err.Error(), keptForNext) || f.Despite("boss-app") != want {
			t.Errorf("%s: %+v, %v, %q", tc.name, f, err, f.Despite("boss-app"))
		}
	}
	// A note with a delivery ID is not kept when the inbox is unreadable so its sender retries.
	f, err := r.boss.Place(r.c, control.RealClock, Note{Kind: Channel, Key: "ch1", DeliveryID: "d1", Text: "mail"})
	if f.Queued || err == nil {
		t.Errorf("with delivery ID: %+v, %v", f, err)
	}
	r.restart()
	r.must(r.boss.pull(r.now))
	if s := r.state(); len(s.Notes) != 4 {
		t.Errorf("next session: %+v", s.Notes)
	}
	r.must(os.WriteFile(r.path, []byte("{"), 0o600))
	if f, err := r.boss.Place(r.c, control.RealClock, Msg{ID: "m2", From: Manager, Text: "x"}.note()); f.Queued || err == nil {
		t.Errorf("unreadable pending file: %+v, %v", f, err)
	}
}

// Finding #1: boss-app on /tmp/deploy-tmp/sock and boss-app-tmp_deploy on /tmp/sock share the same legacy filename,
// but must never share a new pending file or steal each other's notes from a legacy file.
func TestCrossServerPendingNoCollision(t *testing.T) {
	const (
		sock1, name1 = "/tmp/deploy-tmp/sock", "boss-app"
		sock2, name2 = "/tmp/sock", "boss-app-tmp_deploy"
	)
	now := time.Unix(1700000000, 0)

	t.Run("unambiguous new pending paths isolate colliding pairs", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateDir)
		box1, err := Open(sock1, "$1-100")
		if err != nil {
			t.Fatal(err)
		}
		box2, err := Open(sock2, "$1-200")
		if err != nil {
			t.Fatal(err)
		}
		b1 := Boss{Name: name1, Box: box1, socket: sock1}
		b2 := Boss{Name: name2, Box: box2, socket: sock2}
		inboxDir := filepath.Dir(box1.path)
		if legacyPendingIn(inboxDir, sock1, name1) != legacyPendingIn(inboxDir, sock2, name2) {
			t.Fatal("test setup error: expected legacy paths to collide")
		}
		if b1.pendingPath() == b2.pendingPath() {
			t.Fatalf("new pending paths collided: %s", b1.pendingPath())
		}

		// Corrupt boss1's inbox so the message stays in pending; boss2 must never pull it.
		if err := os.MkdirAll(inboxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(box1.path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		msg := Msg{ID: "m1", From: Manager, To: name1, Text: "for server 1 only"}.note()
		msg.Key = pendingKey(msg.Key)
		if kept, _, err := b1.keep(now, func(all []Note) []Note { return append(all, msg) }, nil); !kept || err == nil {
			t.Fatalf("b1.keep on corrupt inbox = kept:%v err:%v, want kept=true err!=nil", kept, err)
		}

		if err := b2.pull(now); err != nil {
			t.Fatalf("b2.pull: %v", err)
		}
		if s2, err := b2.Box.locked(); err != nil || len(s2.Notes) != 0 {
			t.Fatalf("boss2 stole boss1's pending message: notes=%+v err=%v", s2.Notes, err)
		}

		// Repair boss1's inbox: boss1 pulls its own message cleanly.
		if err := os.Remove(box1.path); err != nil {
			t.Fatal(err)
		}
		if err := b1.pull(now); err != nil {
			t.Fatalf("b1.pull: %v", err)
		}
		if s1, err := b1.Box.locked(); err != nil || len(s1.Notes) != 1 || !strings.Contains(s1.Notes[0].Text, "for server 1 only") {
			t.Fatalf("boss1 notes = %+v (%v), want m1", s1.Notes, err)
		}
	})

	t.Run("legacy file with Box field validates server ownership", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateDir)
		box1, err := Open(sock1, "$1-100")
		if err != nil {
			t.Fatal(err)
		}
		box2, err := Open(sock2, "$1-200")
		if err != nil {
			t.Fatal(err)
		}
		b1 := Boss{Name: name1, Box: box1, socket: sock1}
		b2 := Boss{Name: name2, Box: box2, socket: sock2}
		inboxDir := filepath.Dir(box1.path)
		if err := os.MkdirAll(inboxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		legacy := legacyPendingIn(inboxDir, sock1, name1)
		n := Msg{ID: "m2", From: Manager, To: name1, Text: "legacy server 1"}.note()
		n.Key = pendingKey(n.Key)
		n.Box = filepath.Base(box1.path)
		if err := writeJSON(legacy, []Note{n}); err != nil {
			t.Fatal(err)
		}

		// Boss 2 must not adopt or steal Boss 1's legacy note.
		if err := b2.pull(now); err != nil {
			t.Fatalf("b2.pull: %v", err)
		}
		if s2, err := b2.Box.locked(); err != nil || len(s2.Notes) != 0 {
			t.Fatalf("boss2 stole legacy note with boss1 Box: %+v (%v)", s2.Notes, err)
		}
		if !havePending(legacy) {
			t.Fatal("boss2 removed legacy file belonging to boss1")
		}

		// Boss 1 adopts and pulls its own legacy note.
		if err := b1.pull(now); err != nil {
			t.Fatalf("b1.pull: %v", err)
		}
		if s1, err := b1.Box.locked(); err != nil || len(s1.Notes) != 1 || !strings.Contains(s1.Notes[0].Text, "legacy server 1") {
			t.Fatalf("boss1 legacy pull = %+v (%v), want m2", s1.Notes, err)
		}
		if havePending(legacy) {
			t.Fatal("legacy file not cleaned after owner adopted all its notes")
		}
	})

	t.Run("legacy v0.123.0 closed-boss answer validates ownership via todo list and fails closed on ambiguity", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateDir)
		box1, err := Open(sock1, "$1-100")
		if err != nil {
			t.Fatal(err)
		}
		box2, err := Open(sock2, "$1-200")
		if err != nil {
			t.Fatal(err)
		}
		b1 := Boss{Name: name1, Box: box1, socket: sock1}
		b2 := Boss{Name: name2, Box: box2, socket: sock2}
		inboxDir := filepath.Dir(box1.path)
		if err := os.MkdirAll(inboxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Seed boss1's inbox and todo list so multi-server state is present in the shared state dir.
		if err := writeJSON(box1.path, state{}); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(box2.path, state{}); err != nil {
			t.Fatal(err)
		}
		todoDir := filepath.Join(stateDir, "dev", "todo")
		if err := os.MkdirAll(todoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		todo1Path := filepath.Join(todoDir, config.ServerKey(sock1)+"-"+todo.SessionKey(name1)+".json")
		if err := writeJSON(todo1Path, map[string]any{
			"items": []todo.Item{{ID: 1, Text: "Ship?", Answer: "Yes", Done: now.Unix()}},
		}); err != nil {
			t.Fatal(err)
		}
		legacy := legacyPendingIn(inboxDir, sock1, name1)
		n := Answer(1, "Ship?", "Yes")
		n.Key = pendingKey(n.Key)
		if err := writeJSON(legacy, []Note{n}); err != nil {
			t.Fatal(err)
		}

		// Boss 2 has no matching todo item and another split owns state -> must NOT steal.
		if err := b2.pull(now); err != nil {
			t.Fatalf("b2.pull: %v", err)
		}
		if s2, err := b2.Box.locked(); err != nil || len(s2.Notes) != 0 {
			t.Fatalf("boss2 stole v0.123.0 legacy answer: %+v (%v)", s2.Notes, err)
		}

		// Boss 1 matches its todo item -> adopts and receives the answer.
		if err := b1.pull(now); err != nil {
			t.Fatalf("b1.pull: %v", err)
		}
		if s1, err := b1.Box.locked(); err != nil || len(s1.Notes) != 1 || !strings.Contains(s1.Notes[0].Text, "Ship?") {
			t.Fatalf("boss1 legacy v0.123.0 answer = %+v (%v), want Ship?", s1.Notes, err)
		}
	})

	t.Run("legacy answer distinguishes colliding bosses with same question and different answers", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateDir)
		box1, err := Open(sock1, "$1-100")
		if err != nil {
			t.Fatal(err)
		}
		box2, err := Open(sock2, "$1-200")
		if err != nil {
			t.Fatal(err)
		}
		b1 := Boss{Name: name1, Box: box1, socket: sock1}
		b2 := Boss{Name: name2, Box: box2, socket: sock2}
		inboxDir := filepath.Dir(box1.path)
		if err := os.MkdirAll(inboxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		todoDir := filepath.Join(stateDir, "dev", "todo")
		if err := os.MkdirAll(todoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Both colliding bosses have item #1 "Ship?" with different recorded answers.
		todo1Path := filepath.Join(todoDir, config.ServerKey(sock1)+"-"+todo.SessionKey(name1)+".json")
		todo2Path := filepath.Join(todoDir, config.ServerKey(sock2)+"-"+todo.SessionKey(name2)+".json")
		if err := writeJSON(todo1Path, map[string]any{
			"items": []todo.Item{{ID: 1, Text: "Ship?", Answer: "Yes", Done: now.Unix()}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(todo2Path, map[string]any{
			"items": []todo.Item{{ID: 1, Text: "Ship?", Answer: "No", Done: now.Unix()}},
		}); err != nil {
			t.Fatal(err)
		}
		legacy := legacyPendingIn(inboxDir, sock1, name1)
		n := Answer(1, "Ship?", "Yes")
		n.Key = pendingKey(n.Key)
		if err := writeJSON(legacy, []Note{n}); err != nil {
			t.Fatal(err)
		}

		// Boss 2 pulls first: recorded answer is "No", not "Yes" -> must NOT adopt Boss 1's answer.
		if err := b2.pull(now); err != nil {
			t.Fatalf("b2.pull: %v", err)
		}
		if s2, err := b2.Box.locked(); err != nil || len(s2.Notes) != 0 {
			t.Fatalf("boss2 adopted boss1's answer despite mismatched recorded answer: %+v (%v)", s2.Notes, err)
		}
		if !havePending(legacy) {
			t.Fatal("boss2 removed legacy file belonging to boss1")
		}

		// Boss 1 pulls: uniquely matches recorded answer "Yes" -> adopts and receives it.
		if err := b1.pull(now); err != nil {
			t.Fatalf("b1.pull: %v", err)
		}
		if s1, err := b1.Box.locked(); err != nil || len(s1.Notes) != 1 || !strings.Contains(s1.Notes[0].Text, ": Yes") {
			t.Fatalf("boss1 notes = %+v (%v), want Ship?: Yes", s1.Notes, err)
		}
		if havePending(legacy) {
			t.Fatal("legacy file still present after unique owner adopted its note")
		}
	})

	t.Run("legacy answer refuses ambiguous adoption when colliding bosses share identical recorded answer", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateDir)
		box1, err := Open(sock1, "$1-100")
		if err != nil {
			t.Fatal(err)
		}
		box2, err := Open(sock2, "$1-200")
		if err != nil {
			t.Fatal(err)
		}
		b1 := Boss{Name: name1, Box: box1, socket: sock1}
		b2 := Boss{Name: name2, Box: box2, socket: sock2}
		inboxDir := filepath.Dir(box1.path)
		if err := os.MkdirAll(inboxDir, 0o700); err != nil {
			t.Fatal(err)
		}
		todoDir := filepath.Join(stateDir, "dev", "todo")
		if err := os.MkdirAll(todoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Both colliding bosses have identical #1 "Ship?" -> "Yes": ownership of an untagged note is ambiguous.
		for _, pair := range [][2]string{{sock1, name1}, {sock2, name2}} {
			p := filepath.Join(todoDir, config.ServerKey(pair[0])+"-"+todo.SessionKey(pair[1])+".json")
			if err := writeJSON(p, map[string]any{
				"items": []todo.Item{{ID: 1, Text: "Ship?", Answer: "Yes", Done: now.Unix()}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		legacy := legacyPendingIn(inboxDir, sock1, name1)
		n := Answer(1, "Ship?", "Yes")
		n.Key = pendingKey(n.Key)
		if err := writeJSON(legacy, []Note{n}); err != nil {
			t.Fatal(err)
		}

		// Neither boss may adopt an ambiguous untagged legacy note.
		if err := b2.pull(now); err != nil {
			t.Fatalf("b2.pull: %v", err)
		}
		if s2, err := b2.Box.locked(); err != nil || len(s2.Notes) != 0 {
			t.Fatalf("boss2 adopted ambiguous legacy answer: %+v (%v)", s2.Notes, err)
		}
		if err := b1.pull(now); err != nil {
			t.Fatalf("b1.pull: %v", err)
		}
		if s1, err := b1.Box.locked(); err != nil || len(s1.Notes) != 0 {
			t.Fatalf("boss1 adopted ambiguous legacy answer: %+v (%v)", s1.Notes, err)
		}
		if !havePending(legacy) {
			t.Fatal("ambiguous legacy file should remain untouched")
		}
	})
}

// Finding #2: A sender that queued to session A and paused before flushing must not deliver A's inbox to
// replacement session B; B's own pull delivers its single copy.
func TestPausedFlushDoesNotDeliverOldBoxToReplacement(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	sock := filepath.Join(dir, "sock")
	now := time.Unix(1700000000, 0)

	curID, curCreated, curPane := "$1", "100", "%1"
	pastedTo := []string{}
	c := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow(curID, curCreated, "boss-app", "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_clear_id"):
			return "\t\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
			return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
			return tmux.FormatRow("", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
			return tmux.FormatRow("idle", "1", "claude", "", "", "", "1700000000", "", "0"), nil
		case args[0] == "list-panes":
			return tmux.FormatRow("boss-app", "1", curPane, dir, "t", agent.Claude, "idle", agent.Claude, "", "", "", curID, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		case args[0] == "capture-pane":
			return "❯ \n", nil
		case args[0] == "send-keys" || args[0] == "paste-buffer":
			pastedTo = append(pastedTo, strings.Join(args, " "))
			return "", nil
		}
		return "", nil
	})

	// 1. Sender resolves session A ($1-100) and queues an answer into pending + A's box, then pauses before flush.
	bossA, ok, err := Here(c, "%1")
	if !ok || err != nil {
		t.Fatalf("Here(A): ok=%v err=%v", ok, err)
	}
	n := Answer(1, "Ship?", "Yes")
	n.Key = pendingKey(n.Key)
	if kept, unread, err := bossA.keep(now, func(all []Note) []Note { return append(all, n) }, nil); !kept || unread != nil || err != nil {
		t.Fatalf("bossA.keep: kept=%v unread=%v err=%v", kept, unread, err)
	}

	// 2. Close session A and start replacement session B ($2-200, pane %2) with the same name.
	curID, curCreated, curPane = "$2", "200", "%2"
	bossB, ok, err := Here(c, "%2")
	if !ok || err != nil {
		t.Fatalf("Here(B): ok=%v err=%v", ok, err)
	}
	if err := bossB.pull(now); err != nil {
		t.Fatalf("bossB.pull: %v", err)
	}

	// 3. Paused sender resumes flush on bossA: must NOT flush A's box to B's pane %2.
	if _, err := bossA.flush(c, control.RealClock); err != nil {
		t.Fatalf("bossA.flush after restart: %v", err)
	}
	if len(pastedTo) != 0 {
		t.Fatalf("paused sender flushed session A's box to replacement session B: %v", pastedTo)
	}
	// Session A's box must not have taken the note into flight.
	if sA, err := bossA.Box.locked(); err != nil || sA.InFlight != nil || len(sA.Notes) != 1 {
		t.Fatalf("session A state after skipped flush = notes:%d inflight:%v err:%v", len(sA.Notes), sA.InFlight, err)
	}

	// 4. Session B delivers its own single copy cleanly.
	btB, err := takePrinted(bossB.Box)
	if err != nil || len(btB.Notes) != 1 || !strings.Contains(btB.Notes[0].Text, "Ship?") {
		t.Fatalf("session B notes = %+v (%v), want 1 copy", btB.Notes, err)
	}
	if err := bossB.pull(now); err != nil {
		t.Fatalf("bossB.pull after print: %v", err)
	}
	if havePending(bossB.pendingPath()) {
		t.Fatal("pending file still present after B delivered its copy")
	}
}

// Finding #2 (round-2): A paused sender holding stale session A must not regress pending records
// back to A after session B already received or claimed an answer, causing session C to replay it.
func TestStaleSenderDoesNotReplayReceivedAnswerOnNextRestart(t *testing.T) {
	t.Run("paused Place on stale session A after B received answer", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
		sock := filepath.Join(dir, "sock")
		now := time.Unix(1700000000, 0)

		curID, curCreated, curPane := "$1", "100", "%1"
		c := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				return tmux.FormatRow(curID, curCreated, "boss-app", "1", "", sock), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_clear_id"):
				return "\t\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
				return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
				return tmux.FormatRow("", ""), nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
				return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
			case args[0] == "list-panes":
				return tmux.FormatRow("boss-app", "1", curPane, dir, "t", agent.Claude, "working", agent.Claude, "", "", "", curID, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			return "", nil
		})

		// 1. Two senders resolve session A ($1-100). Sender 1 queues Answer 1 into pending + A's box.
		bossA1, ok, err := Here(c, "%1")
		if !ok || err != nil {
			t.Fatalf("Here(A1): ok=%v err=%v", ok, err)
		}
		bossA2, ok, err := Here(c, "%1")
		if !ok || err != nil {
			t.Fatalf("Here(A2): ok=%v err=%v", ok, err)
		}
		if f, err := bossA1.Place(c, control.RealClock, Answer(1, "Ship?", "Yes")); err != nil || !f.Queued {
			t.Fatalf("bossA1.Place: f=%+v err=%v", f, err)
		}

		// 2. Session A exits; Session B ($2-200) starts, pulls Answer 1, and receives it (pending still points to B).
		curID, curCreated, curPane = "$2", "200", "%2"
		bossB, ok, err := Here(c, "%2")
		if !ok || err != nil {
			t.Fatalf("Here(B): ok=%v err=%v", ok, err)
		}
		if err := bossB.pull(now); err != nil {
			t.Fatalf("bossB.pull: %v", err)
		}
		if btB, err := takePrinted(bossB.Box); err != nil || len(btB.Notes) != 1 || !strings.Contains(btB.Notes[0].Text, "Ship?") {
			t.Fatalf("session B receipt = %+v (%v), want Ship?", btB.Notes, err)
		}

		// 3. Stale Sender 2 (holding bossA2 for session A) resumes and enqueues Answer 2.
		f2, err := bossA2.Place(c, control.RealClock, Answer(2, "Tag?", "No"))
		if err != nil || !f2.Queued || f2.Waits != keptForNext {
			t.Fatalf("stale bossA2.Place = (%+v, %v), want Queued=true Waits=%q", f2, err, keptForNext)
		}
		// Session A's dead box must not receive Answer 2.
		if sA, err := bossA2.Box.locked(); err != nil || len(sA.Notes) != 1 || strings.Contains(sA.Notes[0].Text, "Tag?") {
			t.Fatalf("stale bossA2 wrote into dead session A box: %+v (%v)", sA.Notes, err)
		}

		// 4. Session B exits; Session C ($3-300) starts and pulls: must get ONLY Answer 2, never replay Answer 1.
		curID, curCreated, curPane = "$3", "300", "%3"
		bossC, ok, err := Here(c, "%3")
		if !ok || err != nil {
			t.Fatalf("Here(C): ok=%v err=%v", ok, err)
		}
		if err := bossC.pull(now); err != nil {
			t.Fatalf("bossC.pull: %v", err)
		}
		sC, err := bossC.Box.locked()
		if err != nil {
			t.Fatal(err)
		}
		if len(sC.Notes) != 1 || !strings.Contains(sC.Notes[0].Text, "Tag?") || strings.Contains(sC.Notes[0].Text, "Ship?") {
			t.Fatalf("session C notes = %+v, want ONLY Tag? (no replay of Ship?)", sC.Notes)
		}
	})

	t.Run("direct stale keep on session A while B holds answer never regresses pending to A", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		bossA := r.boss
		r.keep(Answer(1, "Ship?", "Yes"))

		// Session B starts and pulls Answer 1 (still waiting in B's box, not received yet).
		r.restart()
		bossB := r.boss
		r.must(bossB.pull(r.now))

		// Direct stale keep on bossA (no tmux check): must NOT regress Answer 1's Box back to A.
		n2 := Answer(2, "Tag?", "No")
		n2.Key = pendingKey(n2.Key)
		if kept, unread, err := bossA.keep(r.now, func(all []Note) []Note { return append(all, n2) }, nil); !kept || unread != nil || err != nil {
			t.Fatalf("stale bossA.keep: kept=%v unread=%v err=%v", kept, unread, err)
		}

		// Session B now receives Answer 1 and exits.
		if btB, err := takePrinted(bossB.Box); err != nil || len(btB.Notes) != 1 || !strings.Contains(btB.Notes[0].Text, "Ship?") {
			t.Fatalf("session B receipt = %+v (%v), want Ship?", btB.Notes, err)
		}

		// Session C starts and pulls: must get ONLY Answer 2, never replay Answer 1.
		r.restart()
		bossC := r.boss
		r.must(bossC.pull(r.now))
		sC, err := bossC.Box.locked()
		if err != nil {
			t.Fatal(err)
		}
		if len(sC.Notes) != 1 || !strings.Contains(sC.Notes[0].Text, "Tag?") || strings.Contains(sC.Notes[0].Text, "Ship?") {
			t.Fatalf("session C notes = %+v, want ONLY Tag? (no replay of Ship?)", sC.Notes)
		}
	})
}

// Finding #3 (inbox layer): PlaceIf and AddPendingNoteIf refuse superseded answers under the pending lock,
// and WithdrawPendingBox always serializes against them on the same pending lock.
func TestCheckedQueueRefusesSupersededAnswer(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	superseded := func() (bool, error) { return false, nil }

	// Running boss: PlaceIf must refuse and write nothing to pending or inbox.
	f, err := r.boss.PlaceIf(r.c, control.RealClock, Answer(1, "Ship?", "Yes"), superseded)
	if !errors.Is(err, ErrSuperseded) || f.Queued {
		t.Fatalf("PlaceIf(superseded) = (%+v, %v), want Queued=false ErrSuperseded", f, err)
	}
	if havePending(r.path) {
		t.Fatal("PlaceIf wrote pending file despite superseded check")
	}
	if s := r.state(); len(s.Notes) != 0 {
		t.Fatalf("PlaceIf wrote inbox despite superseded check: %+v", s.Notes)
	}

	// Closed boss: AddPendingNoteIf must refuse and write nothing to pending.
	if err := AddPendingNoteIf(r.boss.socket, r.boss.Name, Answer(2, "Tag?", "No"), superseded); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("AddPendingNoteIf(superseded) = %v, want ErrSuperseded", err)
	}
	if havePending(r.path) {
		t.Fatal("AddPendingNoteIf wrote pending file despite superseded check")
	}

	// Overrule: SendOverruledIf must refuse and write nothing when superseded.
	queued, err := r.boss.SendOverruledIf(r.c, control.RealClock, AnswerOverruled(1, "Ship?", "Wait", "Yes", todo.DecidedManager), 1, "Ship?", superseded)
	if !errors.Is(err, ErrSuperseded) || queued {
		t.Fatalf("SendOverruledIf(superseded) = (%v, %v), want false, ErrSuperseded", queued, err)
	}
	if havePending(r.path) || len(r.state().Notes) != 0 {
		t.Fatal("SendOverruledIf wrote note despite superseded check")
	}
}

// Finding #4: After v0.123.0 deletes the pending file while an ordinary board answer is still waiting in a running
// boss's inbox, WithdrawAnswer removes it from Notes, Held, and InFlight without touching other answers.
func TestReopenWithdrawsBoardAnswerAfterLegacyDrain(t *testing.T) {
	for _, where := range []string{"waiting", "held", "in_flight"} {
		t.Run(where, func(t *testing.T) {
			r := newSureRig(t, agent.Claude)
			r.keep(AnswerPage(1, "Ship?", "Yes"))
			r.keep(AnswerPage(2, "Tag?", "No"))

			// Simulate v0.123.0 previews round deleting the pending file while answers sit in the boss's inbox.
			r.oldDrain()
			if havePending(r.path) {
				t.Fatal("expected oldDrain to delete pending file")
			}

			switch where {
			case "held":
				if bt, err := r.boss.Box.Take(); err != nil || len(bt.Notes) != 2 {
					t.Fatalf("Take: %+v, %v", bt.Notes, err)
				}
			case "in_flight":
				if bt, _, err := r.boss.Box.TakeForSend(r.now, true); err != nil || len(bt.Notes) != 2 {
					t.Fatalf("TakeForSend: %+v, %v", bt.Notes, err)
				}
			}

			// WithdrawPendingBox sees no pending file; inbox fallback WithdrawAnswer must drop #1 "Ship?" only.
			_, withdrawn, err := WithdrawPendingBox(r.boss.socket, r.boss.Name, 1, "Ship?")
			if err != nil || withdrawn {
				t.Fatalf("WithdrawPendingBox after legacy drain = withdrawn:%v err:%v, want false, nil", withdrawn, err)
			}
			if err := r.boss.Box.WithdrawAnswer(1, "Ship?"); err != nil {
				t.Fatalf("WithdrawAnswer: %v", err)
			}

			switch where {
			case "waiting":
				out := r.hook("Stop")
				if strings.Contains(out, "Ship?") {
					t.Fatalf("reopened board answer still printed by hook:\n%s", out)
				}
				if !strings.Contains(out, "Tag?") {
					t.Fatalf("unrelated answer #2 missing from hook:\n%s", out)
				}
			case "held":
				r.kill()
				out := r.hook("Stop")
				if strings.Contains(out, "Ship?") {
					t.Fatalf("reopened board answer survived in Held:\n%s", out)
				}
				if !strings.Contains(out, "Tag?") {
					t.Fatalf("unrelated answer #2 missing after unhold:\n%s", out)
				}
			case "in_flight":
				if expired, err := r.boss.Box.Expire(r.now.Add(flightTimeout), r.now); !expired || err != nil {
					t.Fatalf("Expire: %v, %v", expired, err)
				}
				s := r.state()
				text := Batch{Notes: s.Notes}.lines()
				if strings.Contains(text, "Ship?") {
					t.Fatalf("reopened board answer returned after Expire:\n%s", text)
				}
				if !strings.Contains(text, "Tag?") {
					t.Fatalf("unrelated answer #2 missing after Expire:\n%s", text)
				}
			}
		})
	}
}

// Finding #5: While a live hook holds batch A, later batch B must not overtake A via socket, Codex queue,
// paste, or another hook (even for non-pending notes) until A is printed or restored.
func TestHeldBatchBlocksTransportTakes(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.keep(Answer(1, "Answer A?", "Yes"))

	// Hook takes A and remains alive before printing.
	btA, err := r.boss.Box.Take()
	if err != nil || len(btA.Notes) != 1 || btA.id == "" {
		t.Fatalf("hook Take(A) = %+v, %v", btA, err)
	}
	r.must(r.boss.Box.update(func(s *state) error {
		s.Held.PID = os.Getppid()
		return nil
	}))

	// Answer B and a non-pending worker note arrive while A is held.
	r.keep(Answer(2, "Answer B?", "No"))
	if _, err := r.boss.Box.Add(Note{Worker: "w1", Kind: Failed, Text: "build broke", Key: "w1-fail"}, r.now); err != nil {
		t.Fatal(err)
	}

	// All transport take paths MUST wait while A is held.
	if bt, paste, err := r.boss.Box.TakeForSend(r.now, true); err != nil || paste || len(bt.Notes) != 0 {
		t.Fatalf("TakeForSend overtook held batch A: bt=%+v paste=%v err=%v", bt, paste, err)
	}
	if q, paste, err := r.boss.Box.TakeForCodex(r.now, true); err != nil || paste || q.Text != "" {
		t.Fatalf("TakeForCodex overtook held batch A: q=%+v paste=%v err=%v", q, paste, err)
	}
	if bt, err := r.boss.Box.TakeForPaste(r.now, true); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("TakeForPaste overtook held batch A: bt=%+v err=%v", bt, err)
	}
	if bt, err := r.boss.Box.Take(); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("hook Take overtook held batch A: bt=%+v err=%v", bt, err)
	}
	if bt, err := r.boss.Box.TakeAwake(); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("hook TakeAwake overtook held batch A: bt=%+v err=%v", bt, err)
	}

	// Also verify a box holding ONLY a non-pending worker note in Notes still waits while A is held.
	r2 := newSureRig(t, agent.Claude)
	r2.keep(Answer(1, "Answer A?", "Yes"))
	if _, err := r2.boss.Box.Take(); err != nil {
		t.Fatal(err)
	}
	r2.must(r2.boss.Box.update(func(s *state) error {
		s.Held.PID = os.Getppid()
		return nil
	}))
	if _, err := r2.boss.Box.Add(Note{Worker: "w1", Kind: Failed, Text: "only worker note", Key: "w1-only"}, r2.now); err != nil {
		t.Fatal(err)
	}
	if bt, err := r2.boss.Box.Take(); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("hook Take of non-pending note overtook held batch A: bt=%+v err=%v", bt, err)
	}

	// Once A is printed (got), transport takes immediately release B.
	r.must(r.boss.Box.got(btA.id))
	btB, paste, err := r.boss.Box.TakeForSend(r.now, true)
	if err != nil || paste || len(btB.Notes) != 2 || !strings.Contains(btB.Notes[0].Text, "Answer B?") {
		t.Fatalf("TakeForSend after A printed = (%+v, paste=%v, err=%v), want B then worker note", btB, paste, err)
	}

	// And when A is restored (hook died), A goes back ahead of what arrived since.
	r2.kill()
	if back, err := r2.boss.Box.unhold(); !back || err != nil {
		t.Fatalf("unhold: %v, %v", back, err)
	}
	btAB, _, err := r2.boss.Box.TakeForSend(r2.now, true)
	if err != nil || len(btAB.Notes) != 2 || !strings.Contains(btAB.Notes[0].Text, "Answer A?") {
		t.Fatalf("TakeForSend after A restored = %+v (%v), want A before worker note", btAB.Notes, err)
	}
}

func TestCollidingBossesPreserveLiteralApprovalShapedAnswer(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	sock1, name1 := "/tmp/deploy-tmp/sock", "boss-app"
	sock2, name2 := "/tmp/sock", "boss-app-tmp_deploy"

	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	box1, err := Open(sock1, "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	box2, err := Open(sock2, "$1-200")
	if err != nil {
		t.Fatal(err)
	}
	b1 := Boss{Name: name1, Box: box1, socket: sock1}
	b2 := Boss{Name: name2, Box: box2, socket: sock2}
	inboxDir := filepath.Dir(box1.path)
	if err := os.MkdirAll(inboxDir, 0o700); err != nil {
		t.Fatal(err)
	}
	devStateDir := filepath.Join(stateDir, "dev")
	todoDir := filepath.Join(devStateDir, "todo")
	if err := os.MkdirAll(todoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if legacyPendingIn(inboxDir, sock1, name1) != legacyPendingIn(inboxDir, sock2, name2) {
		t.Fatal("test setup error: expected legacy paths to collide")
	}

	todo1Path := filepath.Join(todoDir, config.ServerKey(sock1)+"-"+todo.SessionKey(name1)+".json")
	todo2Path := filepath.Join(todoDir, config.ServerKey(sock2)+"-"+todo.SessionKey(name2)+".json")
	if err := writeJSON(todo1Path, map[string]any{
		"items": []todo.Item{{ID: 1, Text: "Ship?", Answer: "Yes [approval:a target:b sha:c]", Done: now.Unix()}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(todo2Path, map[string]any{
		"items": []todo.Item{{ID: 1, Text: "Ship?", Answer: "Yes", Done: now.Unix()}},
	}); err != nil {
		t.Fatal(err)
	}

	legacy := legacyPendingIn(inboxDir, sock1, name1)
	n := Answer(1, "Ship?", "Yes [approval:a target:b sha:c]")
	n.Key = pendingKey(n.Key)
	if err := writeJSON(legacy, []Note{n}); err != nil {
		t.Fatal(err)
	}

	// Live validation must keep Boss 1's current legacy answer rather than marking it withdrawn.
	if pendingAnswerWithdrawn(devStateDir, sock1, name1, n, now) {
		t.Fatal("pendingAnswerWithdrawn marked Boss 1's current literal approval-shaped answer withdrawn")
	}

	// Boss 2 (recorded answer "Yes") must NOT adopt Boss 1's legacy note.
	if err := b2.pull(now); err != nil {
		t.Fatalf("b2.pull: %v", err)
	}
	if s2, err := b2.Box.locked(); err != nil || len(s2.Notes) != 0 {
		t.Fatalf("boss2 stole boss1's literal approval-shaped answer: %+v (%v)", s2.Notes, err)
	}
	if !havePending(legacy) {
		t.Fatal("boss2 removed legacy file belonging to boss1")
	}

	// Boss 1 uniquely matches its literal answer and adopts it.
	if err := b1.pull(now); err != nil {
		t.Fatalf("b1.pull: %v", err)
	}
	if s1, err := b1.Box.locked(); err != nil || len(s1.Notes) != 1 || s1.Notes[0].Text != n.Text {
		t.Fatalf("boss1 notes = %+v (%v), want %q", s1.Notes, err, n.Text)
	}
	if havePending(legacy) {
		t.Fatal("legacy file still present after unique owner adopted its note")
	}

	// Actual hand-on card with matching approval metadata still matches its approval suffix,
	// while a plain item with the same Answer ("Hand it on") does not.
	handOn := todo.Item{
		ID:     2,
		Text:   "Hand on?",
		Done:   now.Unix(),
		Answer: "Hand it on",
		HandOn: &todo.HandOnSpec{ApprovalID: "appr1", TargetBoss: "boss-dev", BriefSHA256: "0123456789abcdef"},
	}
	handOnNote := `#2 "Hand on?": Hand it on [approval:appr1 target:boss-dev sha:0123456789ab]`
	if !noteMatchesItem(handOnNote, handOn) {
		t.Fatal("noteMatchesItem rejected hand-on note with matching approval metadata")
	}
	plain := todo.Item{ID: 2, Text: "Hand on?", Done: now.Unix(), Answer: "Hand it on"}
	if noteMatchesItem(handOnNote, plain) {
		t.Fatal("noteMatchesItem matched hand-on approval note against plain item without matching HandOn metadata")
	}
}

func TestWithdrawAnswerItemDropsOpenBotWhilePreservingTaggedReplacement(t *testing.T) {
	r := newSureRig(t, agent.Claude)

	// Queue an untagged AnswerBot note (e.g. from DeliverRelays) and a newer revision-tagged replacement.
	origBot := AnswerBot(1, "Ship?", "Yes", "yes ship it")
	if _, err := r.boss.Box.Add(origBot, r.now); err != nil {
		t.Fatal(err)
	}
	repl := Answer(1, "Ship?", "No")
	repl.Key = "answer 1 repl"
	repl.AnswerRev = AnswerRev(todo.Item{ID: 1, Text: "Ship?", Added: 200, Done: 210, Answer: "No"})
	if _, err := r.boss.Box.Add(repl, r.now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	origItem := todo.Item{ID: 1, Text: "Ship?", Added: 100, Done: 110, Answer: "Yes"}
	if err := r.boss.Box.WithdrawAnswerItem(origItem); err != nil {
		t.Fatalf("WithdrawAnswerItem: %v", err)
	}

	s := r.state()
	if len(s.Notes) != 1 {
		t.Fatalf("Notes after WithdrawAnswerItem = %+v, want 1 replacement note", s.Notes)
	}
	if s.Notes[0].AnswerRev != repl.AnswerRev || !strings.Contains(s.Notes[0].Text, ": No") {
		t.Fatalf("remaining note = %+v, want tagged replacement %+v", s.Notes[0], repl)
	}
}

// A channel note is kept as a message is: a broken inbox keeps it for the boss's next session, which gets it once.
func TestPlaceChannelNoteIsKept(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.must(os.MkdirAll(filepath.Dir(r.boss.Box.path), 0o700))
	r.must(os.WriteFile(r.boss.Box.path, []byte("{"), 0o600))
	n := Note{Kind: Channel, Key: "channel /s/1.json", Text: "vitay/orlen-mail: 1 new message(s), IDs in /s/1.json"}
	if f, err := r.boss.Place(r.c, control.RealClock, n); !f.Queued || err == nil {
		t.Fatalf("channel note: %+v, %v; want kept despite the broken inbox", f, err)
	}
	r.restart()
	r.must(r.boss.pull(r.now))
	s := r.state()
	if len(s.Notes) != 1 || s.Notes[0].Kind != Channel {
		t.Fatalf("next session: %+v", s.Notes)
	}
	got := Batch{Notes: s.Notes}.String()
	if !strings.Contains(got, "- channel vitay/orlen-mail: 1 new message(s)") || !strings.Contains(got, channelHint) {
		t.Errorf("batch: %q", got)
	}
}

// A channel batch is taken once whatever the tries (a crash after the inbox took it, a restart), stays pending until
// its boss got it, and isn't reported kept when the inbox can't be read: its sender tries the same batch again.
func TestChannelDeliveryOnce(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	id := "channel vitay/orlen-mail 1-ab"
	n := Note{Kind: Channel, Key: "channel /s/1-ab.json", DeliveryID: id, Text: "vitay/orlen-mail: 1 new message(s), IDs in /s/1-ab.json"}
	sends := 0
	deliver := func() (Fate, bool, error) {
		return DeliverOnce(r.boss.socket, r.boss.Name, r.boss.Box.Session(), id, func() (Fate, error) {
			sends++
			return r.boss.PlaceIf(r.c, control.RealClock, n, nil)
		})
	}
	// The fake tmux has no screen to flush the note to: queued all the same
	if f, already, err := deliver(); !f.Queued || already {
		t.Fatalf("first: %+v %v %v", f, already, err)
	}
	if f, already, err := deliver(); !f.Queued || !already || err != nil || sends != 1 {
		t.Fatalf("retry: %+v %v %v, %d sends", f, already, err, sends)
	}
	if waits, err := HasPendingDelivery(r.boss.socket, r.boss.Name, id); !waits || err != nil {
		t.Fatalf("before the boss got it: pending %v, %v", waits, err)
	}
	if took, err := Taken(r.boss.socket, r.boss.Name, id); !took || err != nil {
		t.Fatalf("taken: %v, %v", took, err)
	}
	if took, err := Taken(r.boss.socket, r.boss.Name, "channel vitay/orlen-mail never"); took || err != nil {
		t.Fatalf("never sent: taken %v, %v", took, err)
	}
	if out := r.hook("Stop"); strings.Count(out, "1 new message(s)") != 1 {
		t.Fatalf("given: %s", out)
	}
	r.must(HookPrinted(r.c, "%1"))
	_ = r.hook("Stop")
	if waits, err := HasPendingDelivery(r.boss.socket, r.boss.Name, id); waits || err != nil {
		t.Fatalf("after the boss got it: pending %v, %v", waits, err)
	}
	r.restart()
	if _, already, err := deliver(); !already || err != nil || sends != 1 || len(r.state().Notes) != 0 {
		t.Fatalf("next session: already %v, %v, %d sends, notes %+v", already, err, sends, r.state().Notes)
	}

	r.must(os.WriteFile(r.boss.Box.path, []byte("{"), 0o600))
	n.DeliveryID = "channel vitay/orlen-mail 2-cd"
	if f, err := r.boss.PlaceIf(r.c, control.RealClock, n, nil); f.Queued || err == nil {
		t.Fatalf("broken inbox: %+v, %v; want not queued", f, err)
	}
}

// A reservation an interrupted DeliverOnce left is settled by Taken: taken when its target's inbox has the note
// (then recorded delivered), not taken and removed when it hasn't.
func TestTakenSettlesReservation(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	in, out := "channel vitay/orlen-mail in", "channel vitay/orlen-mail out"
	if _, err := r.boss.Box.Add(Note{Kind: Channel, Key: "channel /s/in.json", DeliveryID: in, Text: "in"}, r.now); err != nil {
		t.Fatal(err)
	}
	p, err := deliveriesPath(r.boss.socket, r.boss.Name)
	r.must(err)
	target := r.boss.Box.Session()
	r.must(writeJSON(p, []deliveryRecord{{ID: in, State: deliveryPending, TargetSession: target}, {ID: out, State: deliveryPending, TargetSession: target}}))
	if took, err := Taken(r.boss.socket, r.boss.Name, in); !took || err != nil {
		t.Fatalf("in its inbox: taken %v, %v", took, err)
	}
	if took, err := Taken(r.boss.socket, r.boss.Name, out); took || err != nil {
		t.Fatalf("not in its inbox: taken %v, %v", took, err)
	}
	all, err := readDeliveries(p)
	r.must(err)
	if want := []deliveryRecord{{ID: in, State: deliveryDelivered, TargetSession: target}}; !slices.Equal(all, want) {
		t.Fatalf("ledger = %+v, want %+v", all, want)
	}
}

// A channel withdrawn by the time its note is queued: DeliverOnce's PlaceIf check refuses it, nothing kept, no record.
func TestChannelNoteRefusedAtEnqueue(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	id := "channel vitay/orlen-mail 1-ab"
	n := Note{Kind: Channel, Key: "channel /s/1-ab.json", DeliveryID: id, Text: "vitay/orlen-mail: 1 new message(s)"}
	f, _, err := DeliverOnce(r.boss.socket, r.boss.Name, r.boss.Box.Session(), id, func() (Fate, error) {
		return r.boss.PlaceIf(r.c, control.RealClock, n, func() (bool, error) { return false, nil })
	})
	if f.Queued || !errors.Is(err, ErrSuperseded) || len(r.state().Notes) != 0 {
		t.Fatalf("withdrawn: %+v, %v, notes %+v", f, err, r.state().Notes)
	}
	if took, err := Taken(r.boss.socket, r.boss.Name, id); took || err != nil {
		t.Fatalf("withdrawn: taken %v, %v", took, err)
	}
}

// A live triage note is kept until its boss got it: a full inbox drops no triage note, a retry under its delivery ID
// sends nothing twice, and a session closed before it read the note hands it to the next one.
func TestTriageNoteKeptThroughOverflowAndRestart(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	id := "triage:tb1:req-1"
	n := Note{Kind: Triage, Key: id, DeliveryID: id, Text: "Czyściciel handed you uncertain cards: batch tb1 (1 cards)"}
	sends := 0
	deliver := func() (Fate, bool, error) {
		return DeliverOnce(r.boss.socket, r.boss.Name, r.boss.Box.Session(), id, func() (Fate, error) {
			sends++
			return r.boss.Place(r.c, control.RealClock, n)
		})
	}
	if f, _, err := deliver(); !f.Queued {
		t.Fatalf("first: %+v %v", f, err)
	}
	for i := range maxNotes + 5 {
		if _, err := r.boss.Box.Add(Note{Kind: Finished, Worker: "w" + strconv.Itoa(i), Key: "k" + strconv.Itoa(i), Text: "done"}, r.now); err != nil {
			t.Fatal(err)
		}
	}
	triageIn := func() int {
		return len(slices.DeleteFunc(r.state().Notes, func(x Note) bool { return x.Kind != Triage }))
	}
	if got := triageIn(); got != 1 {
		t.Fatalf("after overflow: %d triage notes, want 1", got)
	}
	if f, already, err := deliver(); !f.Queued || !already || err != nil || sends != 1 {
		t.Fatalf("retry: %+v %v %v, %d sends", f, already, err, sends)
	}
	r.restart()
	r.must(r.boss.pull(r.now))
	if got := triageIn(); got != 1 {
		t.Fatalf("next session: %d triage notes, want 1: %+v", got, r.state().Notes)
	}
}

func TestHeldTokenAndBackAndCheckExpiry(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.keep(Answer(1, "Ship?", "Yes"))
	if !strings.Contains(r.hook("Stop"), "Ship?") {
		t.Fatal("not held by hook")
	}
	s := r.state()
	if s.Held == nil || s.Held.Token != procToken {
		t.Fatalf("Held = %+v, want Token=%q", s.Held, procToken)
	}
	// Simulate PID reuse: another process wrote s.Held with our PID and a different token.
	r.must(r.boss.Box.update(func(st *state) error {
		st.Held.Token = "other-process-token"
		return nil
	}))
	r.must(HookPrinted(r.c, "%1"))
	if st := r.state(); st.Held == nil {
		t.Fatal("HookPrinted cleared Held owned by another token")
	}
	// Restore our token: HookPrinted clears it under one lock.
	r.must(r.boss.Box.update(func(st *state) error {
		st.Held.Token = procToken
		return nil
	}))
	r.must(HookPrinted(r.c, "%1"))
	if st := r.state(); st.Held != nil {
		t.Fatalf("HookPrinted did not clear own Held: %+v", st.Held)
	}

	// Simulate crashed hook whose PID was reused by a live unrelated process (ppid):
	// before flightTimeout it stays held; at flightTimeout backAndCheck must expire it.
	r.keep(Answer(2, "Tag?", "No"))
	if !strings.Contains(r.hook("Stop"), "Tag?") {
		t.Fatal("second note not held")
	}
	r.must(r.boss.Box.update(func(st *state) error {
		st.Held.PID = os.Getppid()
		st.Held.Token = "reused-pid-token"
		st.Held.At = r.now.Add(-flightTimeout + time.Second).Unix()
		return nil
	}))
	if err := r.boss.backAndCheck(r.c, r.now); err != nil {
		t.Fatalf("backAndCheck before timeout: %v", err)
	}
	if st := r.state(); st.Held == nil {
		t.Fatal("backAndCheck expired Held before flightTimeout")
	}
	r.must(r.boss.Box.update(func(st *state) error {
		st.Held.At = r.now.Add(-flightTimeout).Unix()
		return nil
	}))
	if err := r.boss.backAndCheck(r.c, r.now); err != nil {
		t.Fatalf("backAndCheck: %v", err)
	}
	if st := r.state(); st.Held != nil || len(st.Notes) != 1 || !strings.Contains(st.Notes[0].Text, "Tag?") {
		t.Fatalf("after backAndCheck expiry: Held=%+v Notes=%+v", st.Held, st.Notes)
	}
}

func TestPlaceIfWaitsWhenHeldOrInFlight(t *testing.T) {
	for _, stage := range []string{"held", "inflight"} {
		t.Run(stage, func(t *testing.T) {
			r := newSureRig(t, agent.Claude)
			clk := control.Clock{Now: func() time.Time { return r.now }, Sleep: func(time.Duration) {}}
			moved := false
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "display-message" {
					format := args[len(args)-1]
					switch {
					case strings.Contains(format, "@dev_resume_at"):
						return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
					case strings.Contains(format, "@agent_socket"):
						return tmux.FormatRow("", ""), nil
					case strings.Contains(format, "@agent_state"):
						if !moved {
							moved = true
							r.must(r.boss.Box.update(func(s *state) error {
								if len(s.Notes) == 0 {
									return nil
								}
								fl := &flight{Notes: slices.Clone(s.Notes), At: r.now.Unix(), ID: "f1"}
								s.Notes = nil
								if stage == "held" {
									fl.PID = os.Getppid()
									fl.Token = "other-token"
									s.Held = fl
								} else {
									s.InFlight = fl
								}
								return nil
							}))
						}
						return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
					}
				}
				return r.c.Run(args...)
			})
			f, err := r.boss.PlaceIf(c, clk, Answer(1, "Ship?", "Yes"), nil)
			if err != nil {
				t.Fatalf("PlaceIf: %v", err)
			}
			if !moved {
				t.Fatalf("%s: flush never moved note out of s.Notes", stage)
			}
			st := r.state()
			if len(st.Notes) != 0 || (stage == "held" && st.Held == nil) || (stage == "inflight" && st.InFlight == nil) {
				t.Fatalf("%s: unexpected state Notes=%d Held=%v InFlight=%v", stage, len(st.Notes), st.Held, st.InFlight)
			}
			if !f.Queued || f.Waits != "in its inbox, not read yet" {
				t.Fatalf("%s: Fate = %+v, want Queued=true Waits=%q", stage, f, "in its inbox, not read yet")
			}
		})
	}
}

// A routine's task taken back is gone from the inbox of a session that pulled it meanwhile too, under the same lock.
func TestDropPendingDeliveryReachesTheInbox(t *testing.T) {
	id := "routine morning 2026-12-18"
	pend := func(r *sureRig) {
		r.t.Helper()
		r.must(AddPendingNote(r.boss.socket, r.boss.Name, Note{Kind: Routine, Key: id, DeliveryID: id, Text: "the approved task"}))
		// A manual start between the tick's look at the closed target and its taking the task back
		r.restart()
		r.must(r.boss.pull(r.now))
		if len(r.state().Notes) != 1 {
			r.t.Fatalf("the new session's inbox: %+v", r.state().Notes)
		}
	}
	take := func(r *sureRig, open string) (bool, error) {
		return DropPendingDelivery(r.boss.socket, r.boss.Name, id, open)
	}
	r := newSureRig(t, agent.Claude)
	pend(r)
	// An inbox that can't be changed keeps the note pending: the next try takes both
	box, err := os.ReadFile(r.boss.Box.path)
	r.must(err)
	r.must(os.WriteFile(r.boss.Box.path, []byte("{"), 0o600))
	gone, err := take(r, r.boss.Box.Base())
	if waits, _ := HasPendingDelivery(r.boss.socket, r.boss.Name, id); gone || err == nil || !waits {
		t.Fatalf("a damaged inbox: gone %v, %v, pending %v", gone, err, waits)
	}
	r.must(os.WriteFile(r.boss.Box.path, box, 0o600))
	if gone, err := take(r, ""); !gone || err != nil {
		t.Fatal(gone, err)
	}
	if out := r.hook("Stop"); len(r.state().Notes) != 0 || strings.Contains(out, "the approved task") {
		t.Fatalf("taken back, and still given: %s", out)
	}

	// Nobody can print what a dead hook holds: unread again
	r = newSureRig(t, agent.Claude)
	pend(r)
	r.hook("Stop")
	r.kill()
	if gone, err := take(r, r.boss.Box.Base()); !gone || err != nil || r.state().Held != nil || len(r.state().Notes) != 0 {
		t.Fatalf("held by a dead hook: gone %v, %v, %+v", gone, err, r.state())
	}
}

// A task on its way to the coordinator stays, pending too: lost on the way it comes again, and its run stays followed.
func TestDropPendingDeliveryLeavesWhatIsOnItsWay(t *testing.T) {
	id := "routine morning 2026-12-18"
	for _, name := range []string{"held", "pasted", "socket", "codex"} {
		for _, open := range []bool{true, false} {
			t.Run(name+" open "+strconv.FormatBool(open), func(t *testing.T) {
				r := newSureRig(t, agent.Claude)
				r.must(AddPendingNote(r.boss.socket, r.boss.Name, Note{Kind: Routine, Key: id, DeliveryID: id, Text: "the approved task"}))
				r.must(r.boss.pull(r.now))
				bt, err := onWay[name].take(r.boss.Box, r.now)
				r.must(err)
				box := ""
				if open {
					box = r.boss.Box.Base()
				}
				gone, err := DropPendingDelivery(r.boss.socket, r.boss.Name, id, box)
				r.must(err)
				waits, err := HasPendingDelivery(r.boss.socket, r.boss.Name, id)
				r.must(err)
				// What was sent into a closed session gets nowhere; a hook still alive prints
				if left := open || name == "held"; gone || waits != left {
					t.Fatalf("gone %v, pending %v", gone, waits)
				} else if !left {
					return
				}
				if name == "held" {
					r.kill()
					r.must(r.boss.pull(r.now))
					if out := r.hook("Stop"); !strings.Contains(out, "the approved task") {
						t.Fatalf("lost with its hook: %s", out)
					}
					return
				}
				r.must(onWay[name].got(r.boss.Box, bt, r.now))
				if gone, err := DropPendingDelivery(r.boss.socket, r.boss.Name, id, box); gone || err != nil {
					t.Fatal("received, and reported gone", err)
				}
				if waits, err := HasPendingDelivery(r.boss.socket, r.boss.Name, id); waits || err != nil {
					t.Fatalf("received, still pending: %v, %v", waits, err)
				}
			})
		}
	}
}
