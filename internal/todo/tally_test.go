package todo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var tallyOptions = []string{"Rebuild | local only (Recommended)", "Skip | keep it"}

// Each way an ask ends is one column: answered by the user, settled by the boss, by the manager (marked, unmarked),
// overruled of each of the three kinds; an ask still open counts as open. A test item, a refusal and a trial write
// nothing; events older than the window are left out of it.
func TestTally(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	ask := func(text string, obvious string, at time.Time) int {
		t.Helper()
		id, err := s.Add(Item{Text: text, Options: tallyOptions, Obvious: obvious}, at)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// A week and a day back: out of a 7 day window, in a 9 day one
	old := now.Add(-8 * 24 * time.Hour)
	_, err := s.Answer(ask("Old?", "", old), "Old?", "1", 0, old)
	must(err)

	_, err = s.Answer(ask("Answered?", "", now), "Answered?", "1", 0, now)
	must(err)
	_, err = s.Decide(Item{Text: "Boss settled?", Options: tallyOptions, Type: "work_order"}, testReason("easy"), now)
	must(err)
	_, err = s.Settle(ask("Marked?", "known", now), "Marked?", "1", testReason("known"), noHandOn, now)
	must(err)
	_, err = s.Settle(ask("Unmarked?", "", now), "Unmarked?", "1", testReason("cheap"), noHandOn, now)
	must(err)

	// Overruled, one of each kind
	id, err := s.Decide(Item{Text: "Boss overruled?", Options: tallyOptions, Type: "work_order"}, testReason("easy"), now)
	must(err)
	_, _, err = s.Overrule(id, "Boss overruled?", "2", "", now)
	must(err)
	id = ask("Marked overruled?", "known", now)
	_, err = s.Settle(id, "Marked overruled?", "1", testReason("known"), noHandOn, now)
	must(err)
	_, _, err = s.Overrule(id, "Marked overruled?", "2", "", now)
	must(err)
	id = ask("Unmarked overruled?", "", now)
	_, err = s.Settle(id, "Unmarked overruled?", "1", testReason("cheap"), noHandOn, now)
	must(err)
	_, _, err = s.Overrule(id, "Unmarked overruled?", "2", "", now)
	must(err)

	// Nothing: a refusal, a test item, a trial store
	if _, err := s.Settle(ask("Refused?", "", now), "Refused?", "1", DecisionReason{}, noHandOn, now); err == nil {
		t.Fatal("settle without reason passed")
	}
	quiet, err := s.Add(Item{Text: "Test?", Options: tallyOptions, Quiet: true}, now)
	must(err)
	_, err = s.Answer(quiet, "Test?", "1", 0, now)
	must(err)
	trial := s.Trial()
	_, err = trial.Answer(ask("Tried?", "", now), "Tried?", "1", 0, now)
	must(err)
	ask("Still open?", "", now)

	events, err := ReadEvents()
	must(err)
	l, err := s.Read(now)
	must(err)
	open := map[string]int{s.name: l.OpenAsks(s.boss)}
	want := Count{Answered: 1, BossSettled: 2, ManagerMarked: 2, ManagerUnmarked: 2, OverruledBoss: 1, OverruledMarked: 1, OverruledUnmark: 1, Open: 3}
	for _, tt := range []struct {
		name  string
		since time.Time
		want  Count
	}{
		{"7 days", now.Add(-7 * 24 * time.Hour), want},
		{"9 days", now.Add(-9 * 24 * time.Hour), func() Count { c := want; c.Answered++; return c }()},
		{"after all", now.Add(time.Second), Count{Open: 3}},
	} {
		rows, total := Tally(events, open, tt.since.Unix())
		if len(rows) != 1 || rows[0].Boss != s.name || !reflect.DeepEqual(rows[0].Count, tt.want) || !reflect.DeepEqual(total, tt.want) {
			t.Errorf("%s: rows %+v, total %+v, want %+v", tt.name, rows, total, tt.want)
		}
	}
}

// Open counts the user's open asks of the list, not a ticked one, a plain item, a worker's or a test ask.
func TestOpenAsks(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	for _, it := range []Item{
		{Text: "Ask?", Options: tallyOptions},
		{Text: "Worker's?", Options: tallyOptions, On: "someone"},
		{Text: "Test?", Options: tallyOptions, Quiet: true},
		{Text: "Plain"},
	} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	id, err := s.Add(Item{Text: "Answered?", Options: tallyOptions}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Answer(id, "Answered?", "1", 0, now); err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(now)
	if err != nil {
		t.Fatal(err)
	}
	if n := l.OpenAsks(s.boss); n != 1 {
		t.Errorf("open asks = %d, want 1", n)
	}
}

// A log line that isn't JSON is an error naming it, never skipped; no log is no events.
func TestReadEventsBad(t *testing.T) {
	store(t)
	if events, err := ReadEvents(); err != nil || events != nil {
		t.Fatalf("no log: %v, %v", events, err)
	}
	path, err := tallyPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\"at\":1}\nnope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEvents(); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("err = %v, want line 2", err)
	}
}

// Appending after a truncated final line preserves the torn bytes on their own line,
// starts the next record on a new line, and keeps ReadEvents/readEvents reporting the exact bad line.
func TestAppendEventsAfterTruncatedFinalLine(t *testing.T) {
	setup := func(t *testing.T, initial string) string {
		t.Helper()
		store(t)
		path, err := tallyPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	e1 := Event{At: 100, Boss: "boss-a", ID: 1, Hash: "aaaaaa", Kind: TallyAnswered}
	e3 := Event{At: 300, Boss: "boss-a", ID: 3, Hash: "cccccc", Kind: TallyAnswered}
	line1Bytes, err := json.Marshal(e1)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("truncated second line preserved and reported", func(t *testing.T) {
		torn := `{"at":200,"boss":"boss-a"`
		path := setup(t, string(line1Bytes)+"\n"+torn)
		if err := appendEvents([]Event{e3}); err != nil {
			t.Fatalf("appendEvents: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(raw), "\n") {
			t.Fatalf("file does not end with newline: %q", raw)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("got %d lines (%q), want 3", len(lines), lines)
		}
		if lines[0] != string(line1Bytes) {
			t.Errorf("line 1 = %q, want %q", lines[0], string(line1Bytes))
		}
		if lines[1] != torn {
			t.Errorf("line 2 = %q, want preserved torn line %q", lines[1], torn)
		}
		var got Event
		if err := json.Unmarshal([]byte(lines[2]), &got); err != nil {
			t.Fatalf("line 3 invalid JSON %q: %v", lines[2], err)
		}
		if !reflect.DeepEqual(got, e3) {
			t.Errorf("line 3 = %+v, want %+v", got, e3)
		}
		if _, err := ReadEvents(); err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("ReadEvents err = %v, want line 2", err)
		}
		if _, _, err := readEvents(func(list string) bool { return list == "boss-a" }); err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("readEvents(allowed) err = %v, want line 2", err)
		}
	})

	t.Run("truncated first line preserved and reported", func(t *testing.T) {
		torn := `{"at":100`
		path := setup(t, torn)
		if err := appendEvents([]Event{e3}); err != nil {
			t.Fatalf("appendEvents: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != 2 || lines[0] != torn {
			t.Fatalf("lines = %q, want [%q, <e3>]", lines, torn)
		}
		var got Event
		if err := json.Unmarshal([]byte(lines[1]), &got); err != nil || !reflect.DeepEqual(got, e3) {
			t.Errorf("line 2 = %q (%v), want %+v", lines[1], err, e3)
		}
		if _, err := ReadEvents(); err == nil || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("ReadEvents err = %v, want line 1", err)
		}
	})

	t.Run("valid final line without newline stays readable", func(t *testing.T) {
		setup(t, string(line1Bytes))
		if err := appendEvents([]Event{e3}); err != nil {
			t.Fatalf("appendEvents: %v", err)
		}
		got, err := ReadEvents()
		if err != nil {
			t.Fatalf("ReadEvents: %v", err)
		}
		want := []Event{e1, e3}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("events = %+v, want %+v", got, want)
		}
	})

	t.Run("empty file gets no leading newline", func(t *testing.T) {
		setup(t, "")
		if err := appendEvents([]Event{e1}); err != nil {
			t.Fatalf("appendEvents: %v", err)
		}
		got, err := ReadEvents()
		if err != nil {
			t.Fatalf("ReadEvents: %v", err)
		}
		if !reflect.DeepEqual(got, []Event{e1}) {
			t.Errorf("events = %+v, want [%+v]", got, e1)
		}
	})

	t.Run("empty batch is a no-op", func(t *testing.T) {
		torn := `{"at":100`
		path := setup(t, torn)
		if err := appendEvents(nil); err != nil {
			t.Fatalf("appendEvents(nil): %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != torn {
			t.Errorf("file changed to %q, want %q", raw, torn)
		}
	})

	t.Run("multi-event batch after truncated line", func(t *testing.T) {
		torn := `{"at":100,"boss":"boss-a"`
		path := setup(t, torn)
		e2 := Event{At: 200, Boss: "boss-a", ID: 2, Hash: "bbbbbb", Kind: TallyAnswered}
		if err := appendEvents([]Event{e2, e3}); err != nil {
			t.Fatalf("appendEvents: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != 3 || lines[0] != torn {
			t.Fatalf("lines = %q, want [%q, <e2>, <e3>]", lines, torn)
		}
		for i, want := range []Event{e2, e3} {
			var got Event
			if err := json.Unmarshal([]byte(lines[i+1]), &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("line %d = %q (%v), want %+v", i+2, lines[i+1], err, want)
			}
		}
		if _, err := ReadEvents(); err == nil || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("ReadEvents err = %v, want line 1", err)
		}
	})

	t.Run("scanner error reports exact line", func(t *testing.T) {
		setup(t, string(line1Bytes)+"\n"+strings.Repeat("x", 70*1024)+"\n")
		if _, err := ReadEvents(); err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("ReadEvents err = %v, want line 2", err)
		}
	})

	t.Run("concurrent appends after truncated line add one separator", func(t *testing.T) {
		torn := `{"at":100,"boss":"boss-a"`
		path := setup(t, torn)
		const n = 8
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := range n {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				errs <- appendEvents([]Event{{At: int64(200 + id), Boss: "boss-a", ID: id + 1, Hash: "hhhhhh", Kind: TallyAnswered}})
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("appendEvents: %v", err)
			}
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != n+1 {
			t.Fatalf("got %d lines, want %d (%q)", len(lines), n+1, lines)
		}
		if lines[0] != torn {
			t.Errorf("line 1 = %q, want %q", lines[0], torn)
		}
		seen := map[int]bool{}
		for i, line := range lines[1:] {
			var e Event
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatalf("line %d invalid JSON %q: %v", i+2, line, err)
			}
			seen[e.ID] = true
		}
		if len(seen) != n {
			t.Errorf("unique IDs = %d, want %d", len(seen), n)
		}
		if _, err := ReadEvents(); err == nil || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("ReadEvents err = %v, want line 1", err)
		}
	})
}

// An overrule refused, or a write the log can't take, leaves the log and the list as they were.
func TestTallyRefusalsWriteNothing(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	id, err := s.Add(Item{Text: "Plain?", Options: tallyOptions}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Overrule(id, "Plain?", "2", "", now); err == nil {
		t.Fatal("overrule of an ask not decided passed")
	}
	if events, err := ReadEvents(); err != nil || len(events) != 0 {
		t.Fatalf("events after a refused overrule: %v, %v", events, err)
	}
	// A directory where the log goes: the answer is refused, the ask stays open
	path, err := tallyPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Answer(id, "Plain?", "1", 0, now); err == nil || !strings.Contains(err.Error(), "tally not written") {
		t.Fatalf("answer with an unwritable log: %v", err)
	}
	l, err := s.Read(now)
	if err != nil || len(l.Items) != 1 || l.Items[0].Done {
		t.Errorf("list after the refused answer: %+v, %v", l.Items, err)
	}
}

// A decision stored before the unmarked flag existed was a marked one.
func TestDecidedKind(t *testing.T) {
	for _, tt := range []struct {
		d    Decided
		want string
	}{
		{Decided{By: DecidedBoss}, TallyBoss},
		{Decided{By: DecidedManager}, TallyManagerMarked},
		{Decided{By: DecidedManager, Unmarked: true}, TallyManagerUnmarked},
	} {
		if got := tt.d.kind(); got != tt.want {
			t.Errorf("%+v: %s, want %s", tt.d, got, tt.want)
		}
	}
}

// A filtered read's since is its first allowed event's time, 0 with none: another list's events give no time away.
func TestReadEventsSinceOnlyAllowed(t *testing.T) {
	store(t)
	if err := appendEvents([]Event{
		{At: 100, Boss: "boss-other", ID: 1, Hash: "aaaaaa", Kind: TallyBotAdded},
		{At: 200, Boss: "boss-own", ID: 1, Hash: "bbbbbb", Kind: TallyBotAdded},
	}); err != nil {
		t.Fatal(err)
	}
	for list, want := range map[string]int64{"boss-own": 200, "boss-none": 0} {
		if _, since, err := readEvents(func(l string) bool { return l == list }); err != nil || since != want {
			t.Errorf("%s: since = %d, %v; want %d", list, since, err, want)
		}
	}
	if _, since, err := readEvents(nil); err != nil || since != 100 {
		t.Errorf("all: since = %d, %v; want 100", since, err)
	}
}
