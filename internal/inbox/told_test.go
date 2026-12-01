package inbox

import (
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
	if err := b.SetTold(WaitsOnYou, "boss-vitay", 459, gist("Opróżnij kosz Sii (6 maili)"), at); err != nil {
		t.Fatal(err)
	}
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
		got, err := b.Repeat(WaitsOnYou, c.list, c.id, gist(c.text), at.Add(c.after))
		if err != nil {
			t.Fatal(err)
		}
		if got != c.repeat {
			t.Errorf("❌ %s: repeat %v, want %v", c.name, got, c.repeat)
		}
	}
	// A note told anew starts its gap again; those past the gap go
	later := at.Add(RepeatGap)
	if err := b.SetTold(WaitsOnYou, "boss-vitay", 460, gist("Other"), later); err != nil {
		t.Fatal(err)
	}
	s, err := b.locked()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Told) != 1 {
		t.Errorf("❌ told %v, want only #460's", s.Told)
	}
}
