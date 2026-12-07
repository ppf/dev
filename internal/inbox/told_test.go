package inbox

import (
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/todo"
)

// tell is Tell of a note that item id of list waits on the user.
func tell(t *testing.T, b Box, list string, id int, text string, news bool, at time.Time) (repeat bool) {
	t.Helper()
	repeat, err := b.Tell(Note{Worker: list, Kind: WaitsOnYou, Text: text, Key: text + at.String()}, id, todo.Gist(text, nil), news, at)
	if err != nil {
		t.Error(err)
	}
	return repeat
}

// A note on an item that only bumps a count isn't told again within RepeatGap; new words, another item, another list
// or a note past RepeatGap is.
func TestRepeat(t *testing.T) {
	at := time.Unix(1700000000, 0)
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
		b := testBox(t)
		tell(t, b, "boss-vitay", 459, "Opróżnij kosz Sii (6 maili)", false, at)
		if got := tell(t, b, c.list, c.id, c.text, false, at.Add(c.after)); got != c.repeat {
			t.Errorf("❌ %s: repeat %v, want %v", c.name, got, c.repeat)
		}
		want := 2
		if c.repeat {
			want = 1
		}
		if bt, err := b.Take(); err != nil || len(bt.Notes) != want {
			t.Errorf("❌ %s: %d notes queued, %v; want %d", c.name, len(bt.Notes), err, want)
		}
	}
	// A note told anew starts its gap again; those past the gap go
	b := testBox(t)
	tell(t, b, "boss-vitay", 459, "Opróżnij", false, at)
	tell(t, b, "boss-vitay", 460, "Other", false, at.Add(RepeatGap))
	s, err := b.locked()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Told) != 1 {
		t.Errorf("❌ told %v, want only #460's", s.Told)
	}
}

// Of two changes at once only one tells, its note queued in the write that records it, so a dev killed after it lost none.
func TestTellOnce(t *testing.T) {
	b := testBox(t)
	at := time.Unix(1700000000, 0)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { tell(t, b, "boss-x", 1, "same", false, at) })
	}
	wg.Wait()
	s, err := b.locked()
	if err != nil || len(s.Notes) != 1 || len(s.Told) != 1 {
		t.Errorf("%d notes, %d records, %v; want one of each", len(s.Notes), len(s.Told), err)
	}
	if tell(t, b, "boss-x", 1, "same", true, at.Add(time.Second)) {
		t.Error("news taken for a repeat")
	}
}
