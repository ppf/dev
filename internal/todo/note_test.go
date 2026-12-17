package todo

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestNotes(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if _, err := s.Add(Item{Text: "Merge #4"}, now); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddNote(Note{Kind: NoteDecided, Text: "CSV only", Why: "parser", Item: 1}, now)
	if err != nil || id != 1 {
		t.Fatalf("AddNote = %d, %v", id, err)
	}
	until := now.Add(time.Hour).Unix()
	if id, err = s.AddNote(Note{Kind: NoteSaid, Text: "no merges", Until: until}, now); err != nil || id != 2 {
		t.Fatalf("AddNote = %d, %v", id, err)
	}
	if l := read(t, s, now); l.Updated != now.Unix() {
		t.Errorf("a note moved the list's updated to %d", l.Updated)
	}
	got, err := s.Notes(now.Add(26 * time.Hour))
	if err != nil || len(got) != 1 || got[0].ID != 1 || got[0].ItemDone {
		t.Fatalf("after until = %+v, %v: want n1 only (n2 dropped itself)", got, err)
	}
	if err := s.Done([]int{1}, now); err != nil {
		t.Fatal(err)
	}
	text := func(at time.Time) string {
		n, err := s.Notes(at)
		if err != nil {
			t.Fatal(err)
		}
		return NotesText(n, at)
	}
	if got := text(now.Add(time.Minute)); !strings.Contains(got, "(item #1 done)") {
		t.Errorf("done item's note = %q, want it flagged", got)
	}
	want := "[dev todo] Your notes (1 of 12, oldest 3d):\n n1 " + time.Unix(1700000000, 0).Format(UntilLayout) + " decided: CSV only (why: parser) (item #1 done)\nCheck each still holds: drop what's over (dev todo note drop <n>)."
	if got := text(now.Add(72 * time.Hour)); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if err := s.DropNote(1, now); err != nil {
		t.Fatal(err)
	}
	if err := s.DropNote(1, now); err == nil {
		t.Error("dropping a dropped note: want an error")
	}
	if got := text(now.Add(2 * time.Hour)); got != "" {
		t.Errorf("no notes = %q, want empty", got)
	}
}

func TestNoteRefusals(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if MaxNote != 240 {
		t.Errorf("MaxNote = %d, want 240 as the rule texts say", MaxNote)
	}
	long := strings.Repeat("é", MaxNote+1)
	for name, n := range map[string]Note{
		"unknown kind":     {Kind: "idea", Text: "x"},
		"empty":            {Kind: NoteRisk},
		"long text":        {Kind: NoteRisk, Text: long},
		"long why":         {Kind: NoteDecided, Text: "x", Why: long},
		"said without end": {Kind: NoteSaid, Text: "x"},
		"item not on list": {Kind: NoteRisk, Text: "x", Item: 7},
	} {
		if _, err := s.AddNote(n, now); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := s.AddNote(Note{Kind: NoteRisk, Text: strings.Repeat("é", MaxNote)}, now); err != nil {
		t.Errorf("a text of %d characters: %v", MaxNote, err)
	}
	if _, err := s.AddNote(Note{Kind: NoteState, Text: strings.Repeat("é", MaxNote)}, now); err != nil {
		t.Fatal(err)
	}
	for i := 2; i < MaxNotes; i++ {
		if _, err := s.AddNote(Note{Kind: NoteRisk, Text: "r"}, now); err != nil {
			t.Fatal(err)
		}
	}
	// The state note has its own slot.
	_, dropped, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "one more"}, now)
	if err != nil || dropped != nil {
		t.Errorf("13th note: dropped %+v, %v; want no drop", dropped, err)
	}
	if notes, _ := s.Notes(now); len(notes) != MaxNotes+1 || notes[len(notes)-1].Text != "one more" {
		t.Errorf("%d notes after the 13th, want %d ending in it", len(notes), MaxNotes+1)
	}
}

// Set and Clear leave the notes, and a list moving between keys takes them along.
func TestNotesSurviveListChanges(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if _, err := s.AddNote(Note{Kind: NoteRisk, Text: "flaky"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Set([]string{"a"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Clear(now); err != nil {
		t.Fatal(err)
	}
	to, err := Desktop("local_next")
	if err != nil {
		t.Fatal(err)
	}
	if taken, err := to.take(s); err != nil || !taken {
		t.Fatalf("take = %v, %v", taken, err)
	}
	if n, err := to.Notes(now); err != nil || len(n) != 1 || n[0].Text != "flaky" {
		t.Errorf("notes after take = %+v, %v", n, err)
	}
}

// A note tied to an item stays done once the list restarts its numbers, however the item left.
func TestNoteItemNumberReuse(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, leave := range []func() error{
		func() error { return s.Done([]int{1}, now) },
		func() error { return s.Clear(now) },
		func() error { return s.Set([]string{"other"}, now) },
	} {
		if err := s.Set([]string{"Merge"}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddNote(Note{Kind: NoteRisk, Text: "r", Item: 1}, now); err != nil {
			t.Fatal(err)
		}
		if err := leave(); err != nil {
			t.Fatal(err)
		}
		later := now.Add(time.Minute)
		if err := s.Clear(later); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(Item{Text: "unrelated"}, later); err != nil {
			t.Fatal(err)
		}
		n, err := s.Notes(later)
		if err != nil || len(n) == 0 || !n[len(n)-1].ItemDone {
			t.Errorf("notes after a new item 1 = %+v, %v: want the note still done", n, err)
		}
		if err := s.DropNote(n[len(n)-1].ID, later); err != nil {
			t.Fatal(err)
		}
	}
}

// An id isn't used again while the file lives, the highest dropped or all; an older file's notes count too.
func TestNoteIDNotReused(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	add := func() int {
		t.Helper()
		id, err := s.AddNote(Note{Kind: NoteRisk, Text: "r"}, now)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	add()
	add()
	if err := s.DropNote(2, now); err != nil {
		t.Fatal(err)
	}
	if id := add(); id != 3 {
		t.Errorf("id after dropping the highest = %d, want 3", id)
	}
	for _, id := range []int{1, 3} {
		if err := s.DropNote(id, now); err != nil {
			t.Fatal(err)
		}
	}
	if id := add(); id != 4 {
		t.Errorf("id after dropping all = %d, want 4", id)
	}
	// A file written before NextNote: ids go on after its highest
	if err := s.locked(func() error {
		return s.write(file{Notes: []Note{{ID: 9, Kind: NoteRisk, Text: "old"}}})
	}); err != nil {
		t.Fatal(err)
	}
	if id := add(); id != 10 {
		t.Errorf("id after an older file's highest = %d, want 10", id)
	}
}

// A boss with notes and no open items is closed and its name opened again: the notes are still there after every
// read and write a start makes, also when the list sat under the earlier key (session id and creation time).
func TestNotesSurviveBossRestart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	boss := func(id, created string) Store {
		t.Helper()
		s, err := ForPane(tmux.NewFake(func([]string) (string, error) {
			return tmux.FormatRow("/tmp/tmux-1/default", "boss-p", "1", id, created), nil
		}), "%1")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := boss("$1", "1700000000")
	if _, err := first.Add(Item{Text: "ship"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := first.AddNote(Note{Kind: NoteDecided, Text: "CSV only", Item: 1}, now); err != nil {
		t.Fatal(err)
	}
	if err := first.Done([]int{1}, now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Minute)
	again := boss("$2", "1700000100")
	if again.path != first.path || again.boss != first.boss {
		t.Fatalf("restarted boss's store %v, want %v", again, first)
	}
	// What a start does: read the list, take what ticked, look PRs up, and a changed list
	if _, err := again.Read(later); err != nil {
		t.Fatal(err)
	}
	if _, err := again.TakeTicked(later, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := again.Lookup(later, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func() error{
		func() error { return again.Clear(later) },
		func() error { return again.Set([]string{"next"}, later) },
		func() error { _, err := again.Add(Item{Text: "more"}, later); return err },
	} {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		n, err := again.Notes(later)
		if err != nil || len(n) != 1 || n[0].Text != "CSV only" || !n[0].ItemDone {
			t.Fatalf("notes = %+v, %v: want the done note kept", n, err)
		}
	}
	// A note-only list under the earlier key moves to the name's key
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old, err := open("/tmp/tmux-1/default-$7-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.AddNote(Note{Kind: NoteRisk, Text: "flaky"}, now); err != nil {
		t.Fatal(err)
	}
	if n, err := boss("$7", "1700000000").Notes(now); err != nil || len(n) != 1 || n[0].Text != "flaky" {
		t.Errorf("notes under the earlier key = %+v, %v: want them moved", n, err)
	}
}

// A note unchanged for 7 days is marked to re-check, each note by its own age.
func TestNotesTextStale(t *testing.T) {
	now := time.Unix(1700000000, 0)
	week := 7 * 24 * time.Hour
	note := func(age time.Duration) Note {
		return Note{ID: 1, Kind: NoteRisk, Text: "x", Added: now.Add(-age).Unix()}
	}
	if got := NotesText([]Note{note(week - time.Second)}, now); strings.Contains(got, "still true?") {
		t.Errorf("6d23h = %q, want no mark", got)
	}
	if got := NotesText([]Note{note(week)}, now); !strings.Contains(got, "x (7d, still true?)\n") {
		t.Errorf("7d = %q, want the mark", got)
	}
	done := note(8 * 24 * time.Hour)
	done.Item, done.ItemDone = 4, true
	got := NotesText([]Note{done, note(time.Hour)}, now)
	if strings.Count(got, "still true?") != 1 || !strings.Contains(got, "oldest 8d") || !strings.Contains(got, "(item #4 done) (8d, still true?)\n") {
		t.Errorf("mixed ages = %q, want only the 8d note marked, after its item flag", got)
	}
}

// At the cap the state can still be rewritten, and a counted note is refused when none can be dropped.
func TestNoteCapKeepsDecidedLiveSaidRisk(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	until := now.Add(time.Hour).Unix()
	if _, err := s.AddNote(Note{Kind: NoteSaid, Text: "standing rule", Until: until}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote(Note{Kind: NoteState, Text: "state"}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	for i := 2; i < MaxNotes; i++ {
		kind := NoteRisk
		if i%2 == 0 {
			kind = NoteDecided
		}
		if _, err := s.AddNote(Note{Kind: kind, Text: "r"}, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	_, d, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "new"}, now.Add(2*time.Minute))
	if err != nil || d != nil {
		t.Fatalf("dropped %+v, %v; want no drop", d, err)
	}
	for name, n := range map[string]Note{
		"risk":    {Kind: NoteRisk, Text: "refused"},
		"decided": {Kind: NoteDecided, Text: "refused"},
		"said":    {Kind: NoteSaid, Text: "refused", Until: until},
	} {
		_, d, err = s.AddNoteDropping(n, now.Add(3*time.Minute))
		if err == nil || d != nil || !strings.Contains(err.Error(), "12 notes") || !strings.Contains(err.Error(), "dev todo note drop <n>") {
			t.Errorf("%s: dropped %+v, %v; want a refusal naming 12 notes and the drop hint", name, d, err)
		}
	}
	if _, err := s.AddNote(Note{Kind: NoteState, Text: "updated"}, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	notes, err := s.Notes(now)
	if err != nil || len(notes) != MaxNotes+1 || notes[0].Text != "standing rule" || notes[len(notes)-1].Text != "updated" {
		t.Errorf("want the rule and updated state at the cap: %+v, %v", notes, err)
	}
}

func TestNoteCapDropsDoneSaid(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if err := s.Set([]string{"done", "live"}, now); err != nil {
		t.Fatal(err)
	}
	for i, n := range []Note{
		{Kind: NoteSaid, Text: "dated", Item: 1, Until: now.Add(time.Hour).Unix()},
		{Kind: NoteSaid, Text: "newer", Item: 1},
		{Kind: NoteSaid, Text: "oldest", Item: 1},
		{Kind: NoteSaid, Text: "live", Item: 2},
		{Kind: NoteState, Text: "state"},
	} {
		if _, err := s.AddNote(n, now.Add(time.Duration(5-i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 4; i < MaxNotes; i++ {
		kind := NoteRisk
		if i%2 == 0 {
			kind = NoteDecided
		}
		if _, err := s.AddNote(Note{Kind: kind, Text: "keep"}, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(2 * time.Minute)
	if err := s.Done([]int{1}, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"oldest", "newer"} {
		_, dropped, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "new"}, now)
		if err != nil || dropped == nil || dropped.Text != want {
			t.Fatalf("dropped %+v, %v; want %q", dropped, err, want)
		}
	}
	if _, _, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "refused"}, now); err == nil {
		t.Fatal("only protected notes remain")
	}
}

func TestNoteCapAfterReplacingList(t *testing.T) {
	for _, change := range []string{"set", "clear"} {
		t.Run(change, func(t *testing.T) {
			s := store(t)
			now := time.Unix(1700000000, 0)
			if err := s.Set([]string{"original"}, now); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AddNote(Note{Kind: NoteSaid, Text: "original rule", Item: 1}, now); err != nil {
				t.Fatal(err)
			}
			for i := 1; i < MaxNotes; i++ {
				if _, err := s.AddNote(Note{Kind: NoteRisk, Text: "keep"}, now); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			if change == "set" {
				err = s.Set([]string{"replacement"}, now.Add(time.Minute))
			} else {
				err = s.Clear(now.Add(time.Minute))
			}
			if err != nil {
				t.Fatal(err)
			}
			_, drop, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "new"}, now.Add(time.Minute))
			if err != nil || drop == nil || drop.Text != "original rule" {
				t.Fatalf("dropped %+v, %v; want original rule", drop, err)
			}
		})
	}
}

func TestNoteCapAfterReopen(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if err := s.Set([]string{"old"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote(Note{Kind: NoteSaid, Text: "old rule", Item: 1}, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := s.Set([]string{"target"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote(Note{Kind: NoteSaid, Text: "target rule", Item: 1}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{1}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := s.Set([]string{"reused"}, now); err != nil {
		t.Fatal(err)
	}
	reopened, err := s.Reopen(1, "target", now)
	if err != nil || reopened.ID != 2 {
		t.Fatalf("reopened %+v, %v", reopened, err)
	}
	for i := 2; i < MaxNotes; i++ {
		if _, err := s.AddNote(Note{Kind: NoteRisk, Text: "keep"}, now); err != nil {
			t.Fatal(err)
		}
	}
	_, dropped, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "new"}, now)
	if err != nil || dropped == nil || dropped.Text != "old rule" {
		t.Fatalf("dropped %+v, %v; want only the old rule", dropped, err)
	}
	if _, _, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "refused"}, now); err == nil {
		t.Fatal("reopened rule was evicted")
	}
	notes, err := s.Notes(now)
	if err != nil || notes[0].ItemDone || notes[0].Item != reopened.ID {
		t.Fatalf("reopened rule did not follow its item: %+v, %v", notes, err)
	}
}

// The start list gives each open item the time dev added it, from the clock: an item without one (an older list) none.
func TestStartListStampsAdded(t *testing.T) {
	added := time.Date(2026, 11, 26, 12, 34, 0, 0, time.Local)
	l := List{Items: []Shown{{ID: 1, Text: "a", Details: "d", Added: added.Unix()}, {ID: 2, Text: "b", Details: "d"}}}
	got := l.startReminder(false, "just now", nil, added.Add(time.Hour))
	if !strings.Contains(got, "\n1. a (added 2026-11-26 12:34)\n") || !strings.Contains(got, "\n2. b\n") {
		t.Errorf("start list = %q, want item 1 stamped 2026-11-26 12:34 and item 2 not", got)
	}
	if got := l.Reminder(nil, added); strings.Contains(got, "added") {
		t.Errorf("worker-note reminder = %q, want no stamp", got)
	}
}

// A note and an item get the clock's time when dev stores them, and a note lists it to the minute.
func TestStoreStampsFromClock(t *testing.T) {
	s := store(t)
	now := time.Date(2026, 11, 26, 9, 41, 0, 0, time.Local)
	if _, err := s.Add(Item{Text: "x", Details: "d"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote(Note{Kind: NoteSaid, Text: "no merges", Until: now.Add(time.Hour).Unix()}, now); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, now); l.Items[0].Added != now.Unix() {
		t.Errorf("item Added = %d, want %d", l.Items[0].Added, now.Unix())
	}
	n, err := s.Notes(now)
	if err != nil || len(n) != 1 || n[0].Added != now.Unix() || !strings.Contains(NotesText(n, now), " 2026-11-26 09:41 said: no merges") {
		t.Errorf("notes = %+v, %v, text %q: want it stamped 2026-11-26 09:41", n, err, NotesText(n, now))
	}
}

// A finished item taken over with another list keeps its number: reopened, it takes no note of this list's own item.
func TestReopenTakenOverLeavesNotes(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := store(t)
	b, err := Desktop("local_other")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(a.Set([]string{"a one", "a two"}, now), b.Set([]string{"b one", "b two"}, now)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddNote(Note{Kind: NoteSaid, Text: "about a one", Item: 1}, now); err != nil {
		t.Fatal(err)
	}
	// Its own finished item is no longer kept by the time of the reopen
	if err := errors.Join(a.Done([]int{1}, now.Add(time.Second)), b.Done([]int{1}, now.Add(KeptFor))); err != nil {
		t.Fatal(err)
	}
	now = now.Add(KeptFor + time.Minute)
	if _, err := a.TakeOver(b, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reopen(1, "b one", now); err != nil {
		t.Fatal(err)
	}
	if notes, err := a.Notes(now); err != nil || len(notes) != 1 || !notes[0].ItemDone {
		t.Errorf("notes %+v, %v, want a one's still done", notes, err)
	}
}

// So does one whose number an item ticked moments ago, still on the list, had at the same time.
func TestReopenTakenOverLeavesNotesOfJustTicked(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := store(t)
	b, err := Desktop("local_other")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(a.Set([]string{"a one", "a two"}, now), b.Set([]string{"b one", "b two"}, now), b.Done([]int{1}, now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddNote(Note{Kind: NoteSaid, Text: "about a one", Item: 1}, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, err := a.TakeOver(b, now); err != nil {
		t.Fatal(err)
	}
	if err := a.Done([]int{1}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reopen(1, "b one", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if notes, err := a.Notes(now); err != nil || len(notes) != 1 || !notes[0].ItemDone || notes[0].Item != 1 {
		t.Errorf("notes %+v, %v, want a one's still done", notes, err)
	}
}
