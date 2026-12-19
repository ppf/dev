package todo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParsePriority(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"high", PriorityHigh, true},
		{"HIGH", PriorityHigh, true},
		{" normal ", PriorityNormal, true},
		{"Low", PriorityLow, true},
		{"", "", false},
		{"urgent", "", false},
	} {
		got, err := ParsePriority(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("ParsePriority(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("ParsePriority(%q) = (%q, nil), want error", tc.in, got)
		}
	}
}

func TestParseStartAndDue(t *testing.T) {
	warsaw := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 10, 9, 30, 0, 0, warsaw)

	st, err := ParseStart("2026-12-15", now)
	if err != nil || st.Format(UntilLayout) != "2026-12-15 00:00" || FormatStart(st.Unix(), warsaw) != "2026-12-15" {
		t.Fatalf("ParseStart date-only = %v, %v, fmt=%q", st, err, FormatStart(st.Unix(), warsaw))
	}
	st2, err := ParseStart("2026-12-15 08:15", now)
	if err != nil || FormatStart(st2.Unix(), warsaw) != "2026-12-15 08:15" {
		t.Fatalf("ParseStart datetime = %v, %v", st2, err)
	}
	st3, err := ParseStart("14:00", now)
	if err != nil || FormatStart(st3.Unix(), warsaw) != "2026-12-10 14:00" {
		t.Fatalf("ParseStart time-only = %v, %v", st3, err)
	}
	if _, err := ParseStart("not-a-date", now); err == nil {
		t.Error("ParseStart invalid: want error")
	}

	du, err := ParseDue("2026-12-15", now)
	if err != nil || du.Format(UntilLayout) != "2026-12-16 00:00" || FormatDue(du.Unix(), warsaw) != "2026-12-15" {
		t.Fatalf("ParseDue date-only = %v, %v, fmt=%q", du, err, FormatDue(du.Unix(), warsaw))
	}
	du2, err := ParseDue("2026-12-15 17:30", now)
	if err != nil || FormatDue(du2.Unix(), warsaw) != "2026-12-15 17:30" {
		t.Fatalf("ParseDue datetime = %v, %v", du2, err)
	}
	du3, err := ParseDue("18:00", now)
	if err != nil || FormatDue(du3.Unix(), warsaw) != "2026-12-10 18:00" {
		t.Fatalf("ParseDue time-only = %v, %v", du3, err)
	}
	if _, err := ParseDue("bad", now); err == nil {
		t.Error("ParseDue invalid: want error")
	}
}

func newScheduleStore(t *testing.T, boss string) Store {
	t.Helper()
	return Store{path: filepath.Join(t.TempDir(), boss+".json"), boss: boss, name: boss}
}

func TestDueNeverAutoTicksForBossOrWorker(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := newScheduleStore(t, "boss-dev")
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	due := now.Add(time.Hour).Unix()

	bossID, err := s.Add(Item{Text: "Boss deadline", On: Boss, Priority: PriorityHigh, Due: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	workerID, err := s.Add(Item{Text: "Worker deadline", On: "w1", Session: &Session{ID: "w1", Name: "w1"}, Due: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	untilID, err := s.Add(Item{Text: "Ephemeral reminder", On: Boss, Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Past the deadline: Due items stay open as Overdue; Until item on boss still auto-ticks.
	later := now.Add(2 * time.Hour)
	l := read(t, s, later)
	var gotBoss, gotWorker *Shown
	for i := range l.Items {
		switch l.Items[i].ID {
		case bossID:
			gotBoss = &l.Items[i]
		case workerID:
			gotWorker = &l.Items[i]
		case untilID:
			t.Errorf("ephemeral --until item on boss should have been auto-ticked and dropped after doneShown")
		}
	}
	if gotBoss == nil || gotBoss.Done || !gotBoss.Overdue || gotBoss.Due != due {
		t.Fatalf("boss Due item = %+v, want open+overdue", gotBoss)
	}
	if gotWorker == nil || gotWorker.Done || !gotWorker.Overdue || gotWorker.Due != due {
		t.Fatalf("worker Due item = %+v, want open+overdue", gotWorker)
	}

	// Single overdue nudge is emitted for Due items, then suppressed on second call.
	nudges, err := s.Nudges(later, func() ([]Session, error) { return []Session{{ID: "w1", Name: "w1"}}, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nudges) != 2 {
		t.Fatalf("nudges = %+v, want 2 overdue nudges", nudges)
	}
	for _, n := range nudges {
		if !strings.Contains(n.Why, "overdue since") {
			t.Errorf("nudge why = %q, want overdue since", n.Why)
		}
	}
	again, err := s.Nudges(later.Add(time.Minute), func() ([]Session, error) { return []Session{{ID: "w1", Name: "w1"}}, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Errorf("second Nudges = %+v, want none", again)
	}

	// Updating Due resets the overdue nudge for the new deadline.
	newDue := later.Add(time.Hour).Unix()
	if err := s.Replace(bossID, Item{Due: newDue}, later.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	afterNewDue, err := s.Nudges(later.Add(2*time.Hour), func() ([]Session, error) { return []Session{{ID: "w1", Name: "w1"}}, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterNewDue) != 1 || afterNewDue[0].ID != bossID {
		t.Errorf("nudges after new Due = %+v, want 1 for bossID", afterNewDue)
	}
}

func TestFutureStartDefersFromStartListAndStale(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := newScheduleStore(t, "boss-dev")
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	start := now.Add(5 * 24 * time.Hour).Unix()

	activeID, err := s.Add(Item{Text: "Active now", Details: "d"}, now)
	if err != nil {
		t.Fatal(err)
	}
	futureID, err := s.Add(Item{Text: "Scheduled later", On: "w1", Session: &Session{ID: "w1", Name: "w1"}, Priority: PriorityHigh, StartAt: start}, now)
	if err != nil {
		t.Fatal(err)
	}

	// 3 days later (> 48h unchanged threshold), still before StartAt:
	// future item is NOT stale and NOT proposed in startReminder, only counted.
	day3 := now.Add(3 * 24 * time.Hour)
	l := read(t, s, day3)
	for _, it := range l.Items {
		if it.ID == futureID && it.Check != nil {
			t.Errorf("future StartAt item got Check = %+v, want nil", it.Check)
		}
		if it.ID == activeID && (it.Check == nil || it.Check.Kind != "unchanged") {
			t.Errorf("active item Check = %+v, want unchanged", it.Check)
		}
	}
	rem := l.startReminder(false, "3d ago", nil, day3)
	if strings.Contains(rem, "Scheduled later") {
		t.Errorf("startReminder should defer future StartAt item:\n%s", rem)
	}
	if !strings.Contains(rem, "+1 scheduled for later: dev todo") {
		t.Errorf("startReminder missing scheduled count:\n%s", rem)
	}

	// StartRemind + Remind while still future: no false "new or changed" for deferred item.
	if _, err := s.StartRemind(l, false, "3d ago", nil, "conv1", day3); err != nil {
		t.Fatal(err)
	}
	inc, err := s.Remind(l, nil, "conv1", day3.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(inc, "Scheduled later") || !strings.Contains(inc, "1 scheduled for later") {
		t.Errorf("incremental Remind with future item =\n%s", inc)
	}

	// Right after StartAt arrives (day 5 + 1h): enters startReminder, and NOT stale yet (age counted from StartAt).
	day5 := now.Add(5*24*time.Hour + time.Hour)
	l5 := read(t, s, day5)
	for _, it := range l5.Items {
		if it.ID == futureID && it.Check != nil {
			t.Errorf("item 1h after StartAt should not be stale, got Check = %+v", it.Check)
		}
	}
	rem5 := l5.startReminder(false, "5d ago", nil, day5)
	if !strings.Contains(rem5, "Scheduled later") {
		t.Errorf("startReminder after StartAt should include item:\n%s", rem5)
	}
	if strings.Contains(rem5, "scheduled for later") {
		t.Errorf("startReminder after StartAt should have no deferred count:\n%s", rem5)
	}

	// 49h after StartAt: now stale.
	day7 := now.Add(7*24*time.Hour + time.Hour)
	l7 := read(t, s, day7)
	for _, it := range l7.Items {
		if it.ID == futureID && (it.Check == nil || it.Check.Kind != "unchanged") {
			t.Errorf("item 49h after StartAt Check = %+v, want unchanged", it.Check)
		}
	}
}

func TestStartReminderUrgencySorting(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	l := List{Items: []Shown{
		{ID: 1, Text: "low-plain", Priority: PriorityLow, Details: "d"},
		{ID: 2, Text: "normal-plain", Details: "d"},
		{ID: 3, Text: "normal-due-far", Due: now.Add(72 * time.Hour).Unix(), Details: "d"},
		{ID: 4, Text: "normal-due-near", Due: now.Add(12 * time.Hour).Unix(), Details: "d"},
		{ID: 5, Text: "high-plain", Priority: PriorityHigh, Details: "d"},
		{ID: 6, Text: "high-due-near", Priority: PriorityHigh, Due: now.Add(24 * time.Hour).Unix(), Details: "d"},
		{ID: 7, Text: "overdue-later", Due: now.Add(-1 * time.Hour).Unix(), Overdue: true, Details: "d"},
		{ID: 8, Text: "overdue-earlier", Due: now.Add(-5 * time.Hour).Unix(), Overdue: true, Details: "d"},
		{ID: 9, Text: "future-high", Priority: PriorityHigh, StartAt: now.Add(48 * time.Hour).Unix(), Details: "d"},
	}}
	got := l.startReminder(false, "now", nil, now)
	wantOrder := []string{
		"8. overdue-earlier",
		"7. overdue-later",
		"6. high-due-near",
		"5. high-plain",
		"4. normal-due-near",
		"3. normal-due-far",
		"2. normal-plain",
		"1. low-plain",
	}
	prev := -1
	for _, w := range wantOrder {
		idx := strings.Index(got, w)
		if idx < 0 {
			t.Fatalf("missing %q in:\n%s", w, got)
		}
		if idx <= prev {
			t.Fatalf("out of order: %q at %d after %d in:\n%s", w, idx, prev, got)
		}
		prev = idx
	}
	if strings.Contains(got, "future-high") {
		t.Errorf("future-high should be deferred:\n%s", got)
	}
	if !strings.Contains(got, "+1 scheduled for later: dev todo") {
		t.Errorf("missing scheduled count:\n%s", got)
	}
}

func TestScheduleLifecycleAndBackwardCompat(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := newScheduleStore(t, "boss-dev")
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	// 1. Legacy JSON without priority/start_at/due loads cleanly.
	legacy := `{"items":[{"id":1,"text":"Legacy item","added":1796896800,"created":1796896800}],"updated":1796896800,"next":2,"boss":"boss-dev"}`
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	l := read(t, s, now)
	if len(l.Items) != 1 || l.Items[0].Priority != "" || l.Items[0].StartAt != 0 || l.Items[0].Due != 0 {
		t.Fatalf("legacy item = %+v", l.Items)
	}

	// 2. Normal priority is omitted in JSON.
	normalID, err := s.Add(Item{Text: "Normal item", Priority: PriorityNormal, Details: "d"}, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"priority"`) || strings.Contains(string(raw), `"start_at"`) || strings.Contains(string(raw), `"due"`) {
		t.Errorf("default schedule fields should be omitted in JSON: %s", raw)
	}

	// 3. AddBot preserves Priority, StartAt, Due and Origin while keeping On: Boss.
	start := now.Add(24 * time.Hour).Unix()
	due := now.Add(72 * time.Hour).Unix()
	origin := &Origin{Kind: "bot", Name: "Planista"}
	addedBot, err := s.AddBot(Item{
		Text:     "Bot scheduled item",
		On:       "someone-else", // must be overridden to Boss
		Details:  "from planista",
		Origin:   origin,
		Priority: PriorityHigh,
		StartAt:  start,
		Due:      due,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddBot(Item{
		Text:    "Invalid range",
		Details: "bad",
		Origin:  origin,
		StartAt: due,
		Due:     start,
	}, now); err == nil {
		t.Error("AddBot with StartAt > Due: want error")
	}

	l = read(t, s, now)
	botID := addedBot.ID
	var botShown Shown
	for _, it := range l.Items {
		if it.ID == botID {
			botShown = it
		}
	}
	if botShown.On != Boss || botShown.Priority != PriorityHigh || botShown.StartAt != start || botShown.Due != due || !reflect.DeepEqual(botShown.Origin, origin) {
		t.Fatalf("botShown = %+v", botShown)
	}

	// 4. Replace preserves unspecified fields, updates them, and clears with ClearDate / PriorityNormal.
	if err := s.Replace(botID, Item{Text: "Bot scheduled renamed"}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	l = read(t, s, now.Add(time.Minute))
	for _, it := range l.Items {
		if it.ID == botID {
			if it.Priority != PriorityHigh || it.StartAt != start || it.Due != due || !reflect.DeepEqual(it.Origin, origin) {
				t.Fatalf("Replace should preserve schedule & origin: %+v", it)
			}
		}
	}
	if err := s.Replace(botID, Item{Priority: PriorityNormal, StartAt: ClearDate, Due: ClearDate}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	l = read(t, s, now.Add(2*time.Minute))
	for _, it := range l.Items {
		if it.ID == botID {
			if it.Priority != "" || it.StartAt != 0 || it.Due != 0 {
				t.Fatalf("Replace clear failed: %+v", it)
			}
		}
	}

	// 5. Done -> Finished -> Finished.Shown() -> Reopen preserves Priority, StartAt, Due, Origin.
	if err := s.Replace(normalID, Item{Priority: PriorityLow, StartAt: start, Due: due}, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{normalID}, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	afterDrop := now.Add(4*time.Minute + doneShown + time.Second)
	l = read(t, s, afterDrop)
	if len(l.Finished) != 1 || l.Finished[0].Priority != PriorityLow || l.Finished[0].StartAt != start || l.Finished[0].Due != due {
		t.Fatalf("Finished = %+v", l.Finished)
	}
	if sh := l.Finished[0].Shown(); sh.Priority != PriorityLow || sh.StartAt != start || sh.Due != due {
		t.Fatalf("Finished.Shown() = %+v", sh)
	}
	reopened, err := s.Reopen(normalID, "Normal item", afterDrop)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Priority != PriorityLow || reopened.StartAt != start || reopened.Due != due {
		t.Fatalf("Reopen = %+v", reopened)
	}

	// 6. TakeOver preserves Priority, StartAt, Due.
	dst := newScheduleStore(t, "boss-dst")
	if _, err := dst.TakeOver(s, afterDrop.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	dl := read(t, dst, afterDrop.Add(time.Minute))
	var found bool
	for _, it := range dl.Items {
		if it.Text == "Normal item" {
			found = true
			if it.Priority != PriorityLow || it.StartAt != start || it.Due != due {
				t.Fatalf("TakeOver item = %+v", it)
			}
		}
	}
	if !found {
		t.Fatalf("TakeOver did not move Normal item: %+v", dl.Items)
	}
	// Sanity-check JSON marshaling of Shown omits empty fields.
	b, err := json.Marshal(Shown{ID: 1, Text: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "priority") || strings.Contains(string(b), "start_at") || strings.Contains(string(b), "due") {
		t.Errorf("Shown JSON should omit empty schedule fields: %s", b)
	}
}

func TestStartAfterUntilAndDualOverdueLine(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := newScheduleStore(t, "boss-dev")
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.Local)
	until := now.Add(24 * time.Hour).Unix()
	laterStart := now.Add(48 * time.Hour).Unix()

	if _, err := s.Add(Item{Text: "Bad order", StartAt: laterStart, Until: until}, now); err == nil {
		t.Error("Add with StartAt > Until: want error, got nil")
	}
	id, err := s.Add(Item{Text: "Has until", Until: until}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(id, Item{StartAt: laterStart}, now.Add(time.Minute)); err == nil {
		t.Error("Replace with StartAt > existing Until: want error, got nil")
	}
	if err := s.SetSchedule(id, "Has until", "", laterStart, 0, now.Add(time.Minute)); err == nil {
		t.Error("SetSchedule with StartAt > existing Until: want error, got nil")
	}

	from := now.Unix()
	if err := s.SetScheduleFrom(id, "Has until", PriorityHigh, 0, 0, &from, now); err == nil {
		t.Error("a priority alone, set from a start date gone since: want error, got nil")
	}
	if err := s.SetScheduleFrom(id, "Has until", "", ClearDate, 0, &from, now); err != nil {
		t.Errorf("clearing a start date gone already: %v", err)
	}

	// Shown.line: past Due + past Until renders both overdue; past Due + future Until keeps future "(until ...)"
	pastDue := now.Add(-3 * time.Hour).Unix()
	pastUntil := now.Add(-time.Hour).Unix()
	futureUntil := now.Add(2 * time.Hour).Unix()
	bothPast := Shown{ID: 1, Text: "Both past", Due: pastDue, Until: pastUntil, Overdue: true}
	lineBoth := bothPast.line(now)
	if !strings.Contains(lineBoth, "⚠ overdue (due ") || !strings.Contains(lineBoth, "⚠ overdue (until ") {
		t.Errorf("both past line = %q, want both due and until overdue", lineBoth)
	}
	duePastOnly := Shown{ID: 2, Text: "Due past", Due: pastDue, Until: futureUntil, Overdue: true}
	lineDueOnly := duePastOnly.line(now)
	if !strings.Contains(lineDueOnly, "⚠ overdue (due ") || !strings.Contains(lineDueOnly, " (until ") {
		t.Errorf("due past + future until line = %q, want overdue due and future until", lineDueOnly)
	}
}
