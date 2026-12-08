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

// What the inbox can't take is kept, and said to be: an answer's sender is told to tell the boss. A pending file that
// can't be read takes nothing.
func TestPlaceBrokenInbox(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.must(os.MkdirAll(filepath.Dir(r.boss.Box.path), 0o700))
	r.must(os.WriteFile(r.boss.Box.path, []byte("{"), 0o600))
	f, err := r.boss.Place(r.c, control.RealClock, Answer(1, "Ship?", "Yes"))
	if f.Queued || err == nil || !strings.Contains(err.Error(), keptForNext) {
		t.Errorf("answer: %+v, %v", f, err)
	}
	f, err = r.boss.Place(r.c, control.RealClock, Msg{ID: "m1", From: Manager, Text: "x"}.note())
	if want := "not in boss-app's inbox yet, kept for its next session"; !f.Queued || err == nil || f.Despite("boss-app") != want {
		t.Errorf("message: %+v, %v, %q", f, err, f.Despite("boss-app"))
	}
	r.restart()
	r.must(r.boss.pull(r.now))
	if s := r.state(); len(s.Notes) != 2 {
		t.Errorf("next session: %+v", s.Notes)
	}
	r.must(os.WriteFile(r.path, []byte("{"), 0o600))
	if f, err := r.boss.Place(r.c, control.RealClock, Msg{ID: "m2", From: Manager, Text: "x"}.note()); f.Queued || err == nil {
		t.Errorf("unreadable pending file: %+v, %v", f, err)
	}
}
