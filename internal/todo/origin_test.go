package todo

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/sidebar"
)

func TestOriginLifecycleAndTally(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	origin := &Origin{Kind: "bot", Name: "Planista"}

	// 1. AddBot creates a parked boss-owned To Do item with Origin and records bot-added in tally.jsonl.
	added, err := s.AddBot(Item{
		Text:    "Review nightly logs",
		Details: "Check error spikes since yesterday",
		Link:    "https://example.com/logs",
		Context: []string{"service: api"},
		Origin:  origin,
		// Forbidden fields must be ignored by AddBot.
		On:      "someone",
		Quiet:   true,
		Until:   now.Add(time.Hour).Unix(),
		DoneOn:  "merged",
		Options: []string{"A", "B"},
	}, now)
	if err != nil {
		t.Fatalf("AddBot: %v", err)
	}
	id := added.ID
	if id != 1 || added.UID == "" {
		t.Fatalf("AddBot id = %d, want 1", id)
	}

	// Verify open item placement and fields.
	l, err := s.Read(now)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	l.SetStatus(Owner{Name: s.boss})
	if len(l.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(l.Items))
	}
	got := l.Items[0]
	if got.On != Boss || got.Column != sidebar.ColumnTodo || !got.Parked {
		t.Errorf("placement: On=%q Column=%q Parked=%t, want Boss/todo/true", got.On, got.Column, got.Parked)
	}
	if got.Quiet || got.Until != 0 || got.DoneOn != "" || len(got.Options) != 0 {
		t.Errorf("AddBot did not strip forbidden fields: %+v", got)
	}
	if got.UID != added.UID || !reflect.DeepEqual(got.Origin, origin) {
		t.Fatalf("open Origin = %+v, want %+v", got.Origin, origin)
	}
	if tag := got.Origin.Tag(); tag != "[bot: Planista]" {
		t.Errorf("Origin.Tag() = %q, want [bot: Planista]", tag)
	}
	if line := got.line(now); !strings.Contains(line, "[bot: Planista]") {
		t.Errorf("Shown.line = %q, want [bot: Planista]", line)
	}

	// 2. Deduplication rejects an open item with the same normalized title.
	if _, err := s.AddBot(Item{
		Text:    "  REVIEW   nightly\tlogs ",
		Details: "Duplicate",
		Origin:  origin,
	}, now.Add(time.Second)); err == nil {
		t.Fatal("expected DuplicateError for duplicate normalized title")
	} else {
		var dup DuplicateError
		if !errors.As(err, &dup) || dup.ExistingID != id {
			t.Fatalf("expected DuplicateError{ExistingID: %d}, got %T: %v", id, err, err)
		}
	}

	// 3. Replace (--replaces) must preserve old.Origin even when Origin is nil or replaced with another value.
	now = now.Add(2 * time.Second)
	if err := s.Replace(id, Item{
		Text:    "Review nightly logs (updated)",
		On:      Me,
		Details: "Updated details",
		Origin:  &Origin{Kind: "bot", Name: "Spoofed"},
	}, now); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	l, err = s.Read(now)
	if err != nil {
		t.Fatalf("Read after Replace: %v", err)
	}
	if len(l.Items) != 1 || !reflect.DeepEqual(l.Items[0].Origin, origin) {
		t.Fatalf("after Replace Origin = %+v, want %+v", l.Items[0].Origin, origin)
	}

	// Also verify Replace with Origin: nil preserves old.Origin.
	now = now.Add(time.Second)
	if err := s.Replace(id, Item{Text: "Review nightly logs (v2)"}, now); err != nil {
		t.Fatalf("Replace with nil Origin: %v", err)
	}
	l, err = s.Read(now)
	if err != nil {
		t.Fatalf("Read after second Replace: %v", err)
	}
	if !reflect.DeepEqual(l.Items[0].Origin, origin) {
		t.Fatalf("after nil Replace Origin = %+v, want %+v", l.Items[0].Origin, origin)
	}

	// 4. Done preserves Origin in ticked Items (within doneShown) and in Finished + Finished.Shown() (after doneShown).
	doneAt := now.Add(time.Second)
	if err := s.Done([]int{id}, doneAt); err != nil {
		t.Fatalf("Done: %v", err)
	}
	l, err = s.Read(doneAt)
	if err != nil {
		t.Fatalf("Read immediately after Done: %v", err)
	}
	if len(l.Items) != 1 || !l.Items[0].Done || !reflect.DeepEqual(l.Items[0].Origin, origin) {
		t.Fatalf("ticked Item Origin = %+v, want %+v", l.Items[0].Origin, origin)
	}

	// After doneShown, item moves to Finished.
	afterPrune := doneAt.Add(doneShown + time.Second)
	l, err = s.Read(afterPrune)
	if err != nil {
		t.Fatalf("Read after doneShown: %v", err)
	}
	if len(l.Items) != 0 || len(l.Finished) != 1 {
		t.Fatalf("expected 0 open and 1 finished, got %d open, %d finished", len(l.Items), len(l.Finished))
	}
	if !reflect.DeepEqual(l.Finished[0].Origin, origin) {
		t.Fatalf("Finished.Origin = %+v, want %+v", l.Finished[0].Origin, origin)
	}
	if sh := l.Finished[0].Shown(); sh.UID != added.UID || !reflect.DeepEqual(sh.Origin, origin) {
		t.Fatalf("Finished.Shown().Origin = %+v, want %+v", sh.Origin, origin)
	}

	// Dedup allows re-adding the same title once the earlier item is done.
	added2, err := s.AddBot(Item{
		Text:    "Review nightly logs (v2)",
		Details: "Follow-up run",
		Origin:  origin,
	}, afterPrune)
	if err != nil {
		t.Fatalf("AddBot after earlier item done: %v", err)
	}
	if added2.ID == 0 || added2.UID == added.UID {
		t.Fatal("expected non-zero id2")
	}

	// 5. Reopen from Finished preserves Origin.
	reopenAt := afterPrune.Add(time.Second)
	reopened, err := s.Reopen(id, "Review nightly logs (v2)", reopenAt)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	if reopened.UID != added.UID || !reflect.DeepEqual(reopened.Origin, origin) {
		t.Fatalf("Reopened Item Origin = %+v, want %+v", reopened.Origin, origin)
	}
	l, err = s.Read(reopenAt)
	if err != nil {
		t.Fatalf("Read after Reopen: %v", err)
	}
	foundReopened := false
	for _, it := range l.Items {
		if it.ID == reopened.ID {
			foundReopened = true
			if !reflect.DeepEqual(it.Origin, origin) {
				t.Errorf("Read reopened item Origin = %+v, want %+v", it.Origin, origin)
			}
		}
	}
	if !foundReopened {
		t.Fatalf("reopened item #%d not found in open list", reopened.ID)
	}

	// 6. Verify tally.jsonl events: two bot-added and one bot-done, all carrying Origin.
	events, err := ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	var addedEvents, doneEvents []Event
	for _, e := range events {
		switch e.Kind {
		case TallyBotAdded:
			addedEvents = append(addedEvents, e)
		case TallyBotDone:
			doneEvents = append(doneEvents, e)
		}
	}
	if len(addedEvents) != 2 {
		t.Fatalf("bot-added events = %d, want 2: %+v", len(addedEvents), events)
	}
	if len(doneEvents) != 1 {
		t.Fatalf("bot-done events = %d, want 1: %+v", len(doneEvents), events)
	}
	for _, e := range append(addedEvents, doneEvents...) {
		if !reflect.DeepEqual(e.Origin, origin) {
			t.Errorf("tally event %+v: Origin = %+v, want %+v", e, e.Origin, origin)
		}
	}

	// Tally() ask-settlement aggregation must not create empty zero rows from bot-added/bot-done events.
	rows, total := Tally(events, nil, 0)
	if len(rows) != 0 || total != (Count{}) {
		t.Errorf("Tally with only bot events: rows=%+v total=%+v, want empty", rows, total)
	}
}

func TestOriginNotForgedOnNonBotItem(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)

	id, err := s.Add(Item{Text: "Plain task", Details: "Human task"}, now)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := s.Replace(id, Item{Text: "Plain task v2", Origin: &Origin{Kind: "bot", Name: "Planista"}}, now.Add(time.Second)); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	l, err := s.Read(now.Add(time.Second))
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if l.Items[0].Origin != nil {
		t.Fatalf("Replace forged Origin on non-bot item: %+v", l.Items[0].Origin)
	}
	if err := s.Done([]int{id}, now.Add(2*time.Second)); err != nil {
		t.Fatalf("Done: %v", err)
	}
	events, err := ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("non-bot item should emit no tally events, got %+v", events)
	}
}

func TestBotDoneRecordedAfterQuietReplace(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	origin := &Origin{Kind: "bot", Name: "Planista"}

	added, err := s.AddBot(Item{
		Text:    "Check deploy logs",
		Details: "Verify latest rollout",
		Origin:  origin,
	}, now)
	if err != nil {
		t.Fatalf("AddBot: %v", err)
	}
	id := added.ID
	if err := s.Replace(id, Item{
		Text:  "Check deploy logs (quiet)",
		Quiet: true,
	}, now.Add(time.Second)); err != nil {
		t.Fatalf("Replace --quiet: %v", err)
	}
	if err := s.Done([]int{id}, now.Add(2*time.Second)); err != nil {
		t.Fatalf("Done: %v", err)
	}

	events, err := ReadEvents()
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	var adds, done int
	for _, e := range events {
		switch e.Kind {
		case TallyBotAdded:
			adds++
		case TallyBotDone:
			done++
		}
		if !reflect.DeepEqual(e.Origin, origin) {
			t.Errorf("event %+v: Origin = %+v, want %+v", e, e.Origin, origin)
		}
	}
	if adds != 1 || done != 1 {
		t.Fatalf("tally events: bot-added=%d bot-done=%d, want 1 and 1; events=%+v", adds, done, events)
	}
}

func TestOriginBadge(t *testing.T) {
	for _, c := range []struct {
		o    *Origin
		want string
	}{{nil, ""}, {&Origin{Kind: "bot"}, ""}, {&Origin{Kind: "bot", Name: "Planista"}, "bot · Planista"}, {&Origin{Name: "Planista"}, "bot · Planista"}} {
		if got := c.o.Badge(); got != c.want {
			t.Errorf("%+v: Badge() = %q, want %q", c.o, got, c.want)
		}
	}
}
