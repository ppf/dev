package inbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/triage"
)

// compactContext is the coordinator %1's SessionStart hook context after a compaction, its list "Ship v1" and one note.
func compactContext(t *testing.T, name string, inbox func(Box)) string {
	t.Helper()
	return sourceContext(t, name, "compact", inbox)
}

// sourceContext is compactContext for a SessionStart of source.
func sourceContext(t *testing.T, name, source string, inbox func(Box)) string {
	t.Helper()
	c := namedTmux(t, name, "1")
	s, err := todo.ForPane(c, "%1")
	if err == nil {
		err = s.Set([]string{"Ship v1"}, time.Now())
	}
	if err == nil {
		_, err = s.AddNote(todo.Note{Kind: todo.NoteDecided, Text: "CSV only", Why: "parser"}, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	b, ok, err := Coordinator(c, "%1")
	if !ok || err != nil {
		t.Fatalf("Coordinator = %v, %v", ok, err)
	}
	inbox(b.Box)
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"`+source+`","session_id":"c1"}`), noHint)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Out struct {
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("out %q: %v", out, err)
	}
	return got.Out.Context
}

// After a compaction the manager gets what it owes first (its pick not relayed: item and option; an item marked asked
// in it now), then its list and notes; a boss with nothing owed gets its list and notes alone.
func TestCompactOwed(t *testing.T) {
	now := time.Now()
	got := compactContext(t, Manager, func(b Box) {
		if err := b.Picked([]agent.Pick{{Question: "dev #3: Ship v1 today?", Answer: "Yes", Labels: []string{"Yes", "No"}}}, now); err != nil {
			t.Fatal(err)
		}
		if err := b.SetAsking([]Asking{{Boss: "boss-app", ID: 2, Text: "Which DB?", At: now.Unix()}}); err != nil {
			t.Fatal(err)
		}
	})
	owed := "[dev] Owed from before the compaction:\n" +
		`- The user picked "Yes" on "dev #3: Ship v1 today?", not relayed yet: relay it with dev todo answer --via manager.` + "\n" +
		`- boss-app #2 "Which DB?" is marked asked in manager now, with no pick since: its card is there: name it to the user if it is still open (dev todo show --print).` + "\n"
	list, notes := strings.Index(got, "Your open to do list"), strings.Index(got, "CSV only (why: parser)")
	if !strings.HasPrefix(got, owed) || list < 0 || notes < list || !strings.Contains(got, "1. Ship v1") {
		t.Errorf("manager = %q, want the owed lines, then the list, then the notes", got)
	}
	t.Log("manager:\n" + got)

	got = compactContext(t, "boss", func(Box) {})
	if strings.Contains(got, "Owed") || !strings.HasPrefix(got, "[dev todo] Your open to do list") || !strings.Contains(got, "CSV only (why: parser)") {
		t.Errorf("boss = %q, want its list and notes alone", got)
	}
	t.Log("boss:\n" + got)
}

// A pick is owed while unspent and answered: on an item, but "Leave it open"; on a hand-on question, "Hand it on" (to
// send) or a correction (to ask again), not "Drop it"; a pick of several, each question on its own.
func TestOwedLines(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	hand := "Hand on to boss-app: CSV export\nCSV export"
	labels := []string{HandItOn, DropIt}
	for _, tt := range []struct {
		name  string
		picks []agent.Pick
		spend bool
		typed string
		want  string
	}{
		{"item", []agent.Pick{{Question: "app #1: Ship?", Answer: "Yes", Labels: []string{"Yes", LeaveOpen}}}, false, "", `picked "Yes" on "app #1: Ship?", not relayed yet`},
		{"item typed", []agent.Pick{{Question: "app #1: Ship?", Answer: "Friday", Labels: []string{"Yes", LeaveOpen}}}, false, "", `picked "Friday" on "app #1: Ship?"`},
		{"item left open", []agent.Pick{{Question: "app #1: Ship?", Answer: LeaveOpen, Labels: []string{"Yes", LeaveOpen}}}, false, "", ""},
		{"item left open, recommended", []agent.Pick{{Question: "app #1: Ship?", Answer: LeaveOpen + " (Recommended)", Labels: []string{"Yes", LeaveOpen + " (Recommended)"}}}, false, "", `picked "Leave it open (Recommended)"`},
		{"item relayed", []agent.Pick{{Question: "app #1: Ship?", Answer: "Yes", Labels: []string{"Yes", LeaveOpen}}}, true, "", ""},
		{"own question", []agent.Pick{{Question: "Use ultracode?", Answer: "Yes", Labels: []string{"Yes", "No"}}}, false, "", ""},
		{"hand it on", []agent.Pick{{Question: hand, Answer: HandItOn, Labels: labels}}, false, "", `picked "Hand it on" on this hand-on question, not sent yet: send the brief it holds with --kind work: "Hand on to boss-app: CSV export\nCSV export"`},
		{"hand-on corrected", []agent.Pick{{Question: hand, Answer: "JSON too", Labels: labels}}, false, "", `corrected the hand-on question "Hand on to boss-app: CSV export" with "JSON too"`},
		{"dropped", []agent.Pick{{Question: hand, Answer: DropIt, Labels: labels}}, false, "", ""},
		{"several", []agent.Pick{{Question: "app #1: Ship?", Answer: "Yes"}, {Question: "web #4: Tag?", Answer: "No"}}, false, "", `on "app #1: Ship?"` + ", not relayed yet: relay it with dev todo answer --via manager.\n" + `- The user picked "No" on "web #4: Tag?"`},
		{"typed since", []agent.Pick{{Question: "app #1: Ship?", Answer: "Yes", Labels: []string{"Yes", LeaveOpen}}}, false, "no, wait", "- The user typed after that pick: \"no, wait\": if it withdraws or changes the pick, don't act on it: an item's card stays open, for a hand-on " + PutUpCard + "."},
		{"hand-on beside others", []agent.Pick{{Question: "app #1: Ship?", Answer: "Yes"}, {Question: hand, Answer: HandItOn, Labels: labels}}, false, "", "held a hand-on question beside others"},
	} {
		b := Box{path: t.TempDir() + "/inbox.json"}
		if err := b.Picked(tt.picks, now); err != nil {
			t.Fatal(err)
		}
		if tt.typed != "" {
			if err := b.Arrived(tt.typed, now); err != nil {
				t.Fatal(err)
			}
		}
		if tt.spend {
			p, err := b.LatestPick()
			if err != nil || b.ClaimPick(*p, -1) != nil {
				t.Fatal(err)
			}
		}
		got, err := owedLines(b, now)
		if err != nil || (tt.want == "" && got != "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

// An inbox it can't read still gives the manager its list, after a line saying what it owes is unknown.
func TestCompactOwedUnread(t *testing.T) {
	c := namedTmux(t, Manager, "1")
	s, err := todo.ForPane(c, "%1")
	if err == nil {
		err = s.Set([]string{"Ship v1"}, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	b, ok, err := Coordinator(c, "%1")
	if !ok || err != nil {
		t.Fatalf("Coordinator = %v, %v", ok, err)
	}
	if err := os.MkdirAll(filepath.Dir(b.Box.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.Box.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"compact","session_id":"c1"}`), noHint)
	if err == nil {
		t.Error("the inbox's error isn't reported")
	}
	if !strings.Contains(out, `[dev] dev couldn't tell what you still owe from before the compaction (`) || !strings.Contains(out, "1. Ship v1") {
		t.Errorf("out = %q, want the unknown owed line and the list", out)
	}
}

// An approval not sent yet is owed with its whole brief and what the user typed since; an approvals file that can't be
// read still leaves the pick's line.
func TestCompactOwedApproval(t *testing.T) {
	now := time.Now()
	c := namedTmux(t, Manager, "1")
	b, _, err := Coordinator(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	socket, err := Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenHandoffs(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.IssueApproval("boss-app", "CSV export\nAdmins only.", 5, 1, "", now); err != nil {
		t.Fatal(err)
	}
	if err := b.Box.Picked([]agent.Pick{{Question: "dev #3: Ship?", Answer: "Yes", Labels: []string{"Yes", "No"}}}, now); err != nil {
		t.Fatal(err)
	}
	if err := b.Box.Arrived("no, wait", now); err != nil {
		t.Fatal(err)
	}
	got, err := compactOwed(c, "%1", now)
	if err != nil || !strings.Contains(got, `handing "CSV export" on to boss-app (card #5)`) || !strings.Contains(got, `"CSV export\nAdmins only.". The user typed since: "no, wait".`) {
		t.Errorf("❌ owed = %q, %v", got, err)
	}
	if err := os.WriteFile(store.approvalsPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"compact","session_id":"c1"}`), noHint)
	if err == nil || !strings.Contains(out, "not relayed yet") || !strings.Contains(out, "hand-on cards answered but not in dev agent handoffs") {
		t.Errorf("❌ approvals unreadable: %q, %v; want the pick's line and the warning", out, err)
	}
}

// A bot's batch waiting for the manager's verdicts is re-listed after a compaction and at a start or /clear; once
// answered, or for a boss, it isn't.
func TestTriageBatchesOwed(t *testing.T) {
	var batch string
	send := func(answer bool) func(Box) {
		return func(b Box) {
			s, err := triage.Open(b.socket)
			if err != nil {
				t.Fatal(err)
			}
			card := triage.Card{Project: "dev", List: "boss-dev", ID: 4, Title: "Old", CreatedAt: "2026-11-28", WhyUncertain: "stale"}
			tb, _, err := s.Send("req-1", "Czyściciel", []triage.Card{card}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			batch = tb.ID
			if answer {
				if _, err := s.Answer(tb.ID, []triage.Verdict{{List: "boss-dev", ID: 4, Verdict: triage.Keep}}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	line := "- Czyściciel's batch tb1 of 1 uncertain cards waits for your verdict on each card: dev agent triage show tb1"
	got := compactContext(t, Manager, send(false))
	if !strings.HasPrefix(got, owedHead+"\n"+line) || batch != "tb1" {
		t.Errorf("compact = %q, want the batch owed first", got)
	}
	for _, source := range []string{"startup", "clear", "resume"} {
		if got := sourceContext(t, Manager, source, send(false)); !strings.Contains(got, triageHead+"\n"+line) {
			t.Errorf("%s = %q, want the batch listed", source, got)
		}
	}
	if got := sourceContext(t, Manager, "startup", send(true)); strings.Contains(got, "triage") {
		t.Errorf("answered batch listed: %q", got)
	}
	if got := sourceContext(t, "boss", "startup", send(false)); strings.Contains(got, "triage") {
		t.Errorf("a boss got the manager's batch: %q", got)
	}
}

// A triage batch's note reaches the manager once, whatever the tries: into its inbox while it runs, else queued for
// its next start and drained from there once.
func TestTriageNoteDeliveredOnce(t *testing.T) {
	c := namedTmux(t, Manager, "1")
	socket := "/tmp/tmux-1/default"
	note := func(id string) Note {
		return Note{Kind: Triage, Key: id, DeliveryID: id, Text: "Czyściciel handed you uncertain cards: batch tb1 (1 cards)"}
	}
	to, err := Recipient(c, Manager)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f, _, err := DeliverOnce(socket, Manager, to.Box.Session(), "triage:tb1:r1", func() (Fate, error) {
			return to.Place(c, control.Clock{Now: time.Now, Sleep: func(time.Duration) {}}, note("triage:tb1:r1"))
		})
		// The fake can't show the pane flush reads: only whether the note was queued counts
		if !f.Queued {
			t.Fatalf("live: %+v, %v", f, err)
		}
	}
	s, err := to.Box.locked()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, x := range notesAndFlight(s) {
		if x.Kind == Triage {
			n++
			if got := x.String(); !strings.HasPrefix(got, "triage batch Czyściciel handed you") {
				t.Errorf("note reads %q", got)
			}
		}
	}
	if n != 1 {
		t.Fatalf("live: %d triage notes in the manager's inbox, want 1", n)
	}

	// Closed: queued for its next start, once
	for range 2 {
		f, _, err := DeliverOnce(socket, Manager, "", "triage:tb2:r2", func() (Fate, error) {
			err := AddPendingNote(socket, Manager, note("triage:tb2:r2"))
			return Fate{Queued: err == nil}, err
		})
		if !f.Queued || err != nil {
			t.Fatalf("closed: %+v, %v", f, err)
		}
	}
	var drained []Note
	if err := DrainPending(socket, Manager, func(ns []Note) error { drained = append(drained, ns...); return nil }); err != nil {
		t.Fatal(err)
	}
	// The live note, not yet read by that session, is kept for the next start too: each once
	var ids []string
	for _, x := range drained {
		ids = append(ids, x.DeliveryID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"triage:tb1:r1", "triage:tb2:r2"}) {
		t.Fatalf("drained %+v, want each triage note once", drained)
	}
}

// With nothing on its list, a manager restarted while a batch waits still gets it.
func TestTriageOwedWithEmptyList(t *testing.T) {
	c := namedTmux(t, Manager, "1")
	s, err := triage.Open("/tmp/tmux-1/default")
	if err != nil {
		t.Fatal(err)
	}
	card := triage.Card{Project: "dev", List: "boss-dev", ID: 4, Title: "Old", CreatedAt: "2026-11-28", WhyUncertain: "stale"}
	if _, _, err := s.Send("req-1", "Czyściciel", []triage.Card{card}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"startup", "clear", "resume"} {
		out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"`+source+`","session_id":"c1"}`), noHint)
		if err != nil || !strings.Contains(out, "dev agent triage show tb1") {
			t.Errorf("%s: %q, %v; want the batch", source, out, err)
		}
	}
}

func notesAndFlight(s state) []Note {
	out := slices.Clone(s.Notes)
	if s.InFlight != nil {
		out = append(out, s.InFlight.Notes...)
	}
	if s.Held != nil {
		out = append(out, s.Held.Notes...)
	}
	return out
}
