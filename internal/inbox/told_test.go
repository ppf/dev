package inbox

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/todo"
)

// A note on an item that only bumps a count isn't told again within RepeatGap; new words, another item, another list
// or a note past RepeatGap is.
func TestRepeat(t *testing.T) {
	b := Box{path: t.TempDir() + "/inbox.json"}
	at := time.Unix(1700000000, 0)
	gist := func(text string) string { return todo.Gist(text, nil) }
	tell := func(list string, id int, text string, news bool, when time.Time) (func() error, bool) {
		t.Helper()
		undo, repeat, err := b.Tell(WaitsOnYou, list, id, gist(text), news, when)
		if err != nil {
			t.Fatal(err)
		}
		return undo, repeat
	}
	tell("boss-vitay", 459, "Opróżnij kosz Sii (6 maili)", false, at)
	for _, c := range []struct {
		name, list string
		id         int
		text       string
		after      time.Duration
		repeat     bool
	}{
		{"a count bumped", "boss-vitay", 459, "Opróżnij kosz Sii (7 maili)", time.Minute, true},
		{"a count bumped just in the gap", "boss-vitay", 459, "Opróżnij kosz Sii (24 maile)", RepeatGap - time.Second, true},
		{"a count bumped past the gap", "boss-vitay", 459, "Opróżnij kosz Sii (24 maile)", RepeatGap, false},
		{"new words", "boss-vitay", 459, "Opróżnij kosz Sii (7 maili; ostatni: kopia)", time.Minute, false},
		{"another item", "boss-vitay", 460, "Opróżnij kosz Sii (7 maili)", time.Minute, false},
		{"another list", "boss-dev", 459, "Opróżnij kosz Sii (7 maili)", time.Minute, false},
	} {
		undo, got := tell(c.list, c.id, c.text, false, at.Add(c.after))
		if !got {
			// Taken back, so each case meets the first record alone
			if err := undo(); err != nil {
				t.Fatal(err)
			}
			tell("boss-vitay", 459, "Opróżnij kosz Sii (6 maili)", true, at)
		}
		if got != c.repeat {
			t.Errorf("❌ %s: repeat %v, want %v", c.name, got, c.repeat)
		}
	}
	// A note told anew starts its gap again; those past the gap go
	later := at.Add(RepeatGap)
	tell("boss-vitay", 460, "Other", false, later)
	s, err := b.locked()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Told) != 1 {
		t.Errorf("❌ told %v, want only #460's", s.Told)
	}
}

// Of two changes at once only one tells; a note that wasn't queued leaves the record as it was.
func TestTellOnce(t *testing.T) {
	b := Box{path: t.TempDir() + "/inbox.json"}
	at := time.Unix(1700000000, 0)
	var told atomic.Int32
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, repeat, err := b.Tell(WaitsOnYou, "boss-x", 1, "same", false, at)
			if err != nil {
				t.Error(err)
			}
			if !repeat {
				told.Add(1)
			}
		})
	}
	wg.Wait()
	if n := told.Load(); n != 1 {
		t.Errorf("%d of two parallel calls tell, want 1", n)
	}
	undo, _, err := b.Tell(WaitsOnYou, "boss-x", 1, "new words", false, at)
	if err != nil {
		t.Fatal(err)
	}
	if err := undo(); err != nil {
		t.Fatal(err)
	}
	// "same" first: a repeat records nothing
	for _, c := range []struct {
		gist   string
		repeat bool
	}{{"same", true}, {"new words", false}} {
		if _, repeat, err := b.Tell(WaitsOnYou, "boss-x", 1, c.gist, false, at); err != nil || repeat != c.repeat {
			t.Errorf("after the undo, %q repeats %v, %v; want %v", c.gist, repeat, err, c.repeat)
		}
	}
}

// An undo leaves a record told anew since.
func TestTellUndoLeavesNewer(t *testing.T) {
	b := Box{path: t.TempDir() + "/inbox.json"}
	at := time.Unix(1700000000, 0)
	tell := func(gist string, news bool) (func() error, bool) {
		t.Helper()
		undo, repeat, err := b.Tell(WaitsOnYou, "boss-x", 1, gist, news, at)
		if err != nil {
			t.Fatal(err)
		}
		return undo, repeat
	}
	undo, _ := tell("first", false)
	tell("second", true)
	if err := undo(); err != nil {
		t.Fatal(err)
	}
	if _, repeat := tell("second", false); !repeat {
		t.Error("the undo took the newer record")
	}
}
