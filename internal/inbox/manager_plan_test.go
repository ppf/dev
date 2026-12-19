package inbox

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/todo"
)

func TestManagerDayPlanOnce(t *testing.T) {
	for _, kind := range []string{"claude", "agy"} {
		t.Run(kind, func(t *testing.T) {
			f := dayFixtureFor(t, kind)
			now := time.Now()
			date := now.Format(time.DateOnly)
			b := f.boss.Box
			store, err := todo.ForPane(f.client, f.pane)
			if err != nil {
				t.Fatal(err)
			}
			h, err := OpenHandoffs(b.socket)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.IssueApproval("boss-dev", "unrelated", 7, 1, "page", now); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(h.approvalsPath())
			if err != nil {
				t.Fatal(err)
			}
			id, err := store.Add(todo.Item{Text: "Rano " + date, On: todo.Boss, Details: "Plan: #7 09:00, #2 12:00. Question #3?"}, now.AddDate(0, 0, -1))
			if err != nil {
				t.Fatal(err)
			}
			p, err := b.claimManagerDay(f.pane, f.conversation, now)
			if err != nil {
				t.Fatal(err)
			}
			hook := func() string {
				var out string
				var err error
				if kind == "claude" {
					out, _, err = BossHook(f.client, f.pane, []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"fake","prompt":"`+p+`"}`), noHint)
				} else {
					out, _, err = AgyBossHook(f.client, f.pane, []byte(`{"hookEventName":"PreInvocation","conversationId":"fake","invocationNum":0,"lastUserInput":"`+p+`"}`), nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			if out := hook(); !strings.Contains(out, "Morning review") || !strings.Contains(out, "Plan: #7 09:00") {
				t.Fatal(out)
			}
			if out := hook(); strings.Contains(out, "Morning review") || !strings.Contains(out, "Do not repeat") {
				t.Fatal(out)
			}
			after, err := os.ReadFile(h.approvalsPath())
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("approval changed", err)
			}
			if err := store.WithResult("Reviewed questions and deadlines").Done([]int{id}, now); err != nil {
				t.Fatal(err)
			}
			d, err := readDay(b.dayPath(date), date)
			if err != nil || !d.Received || d.Summary == "" || d.Effect != "done" {
				t.Fatal(d, err)
			}
		})
	}
}

func TestManagerDayPlanAdmission(t *testing.T) {
	f := newDayFixture(t)
	now := time.Now()
	b := f.boss.Box
	p, err := b.claimManagerDay(f.pane, f.conversation, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.prepareMorning(f.client, p, now); !errors.Is(err, errDayOwner) {
		t.Fatal(err)
	}
	if err := f.accept(f.client, p); err != nil {
		t.Fatal(err)
	}
	if text, err := f.prepareMorning(f.client, p, now.AddDate(0, 0, 1)); err != nil || text != dayReplay {
		t.Fatal(text, err)
	}
	var count atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			text, err := f.prepareMorning(f.client, p, now)
			if err != nil {
				t.Error(err)
			}
			if text != dayReplay {
				if !strings.Contains(text, "Missing, closed or ambiguous") {
					t.Error(text)
				}
				count.Add(1)
			}
		})
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatal(count.Load())
	}
}

func TestManagerDayEvening(t *testing.T) {
	f := newDayFixture(t)
	s, err := todo.ForPane(f.client, f.pane)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	evening := time.Date(2026, 3, 28, 23, 30, 0, 0, loc)
	date := evening.AddDate(0, 0, 1).Format(time.DateOnly)
	for range todo.MaxNotes {
		if _, err := s.AddNote(todo.Note{Kind: todo.NoteRisk, Text: "Keep"}, evening); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Add(todo.Item{Text: "Meeting time?", Options: []string{"09:00", "10:00"}}, evening); err != nil {
		t.Fatal(err)
	}
	for i, details := range []string{"A before B", "B before A by 12:00. Meeting time? #1"} {
		list, err := s.Read(evening)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if _, err := s.Add(todo.Item{Text: "Rano " + date, On: todo.Boss, Details: details}, evening); err != nil {
				t.Fatal(err)
			}
		} else {
			item, ok := planItem(list, date)
			if !ok || item.Done || item.ID != 2 {
				t.Fatal("lost original plan")
			}
			if err := s.Replace(item.ID, todo.Item{Details: details}, evening); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.AddNote(todo.Note{Kind: todo.NoteState, Text: details}, evening); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddNote(todo.Note{Kind: todo.NoteState, Text: strings.Repeat("x", todo.MaxNote+1)}, evening); err == nil {
		t.Fatal("oversize state accepted")
	}
	morning := evening.Add(9 * time.Hour)
	list, err := s.Read(morning)
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := planItem(list, morning.Format(time.DateOnly))
	if !ok || plan.ID != 2 || plan.Details != "B before A by 12:00. Meeting time? #1" || len(list.Items) != 2 || list.Items[0].Done || len(list.Items[0].Options) != 2 {
		t.Fatal(list)
	}
	notes, err := s.Notes(morning)
	if err != nil || len(notes) != todo.MaxNotes+1 {
		t.Fatal(err, notes)
	}
	states := 0
	for _, n := range notes {
		if n.Kind == todo.NoteState && n.Text == plan.Details {
			states++
		}
	}
	if states != 1 {
		t.Fatal(notes)
	}
	if _, ok := planItem(list, "2026-03-30"); ok {
		t.Fatal("stale plan")
	}
	for _, other := range []todo.Shown{{Text: plan.Text, ID: 3, On: todo.Me}, plan} {
		list.Items = append(list.Items[:2], other)
		if _, ok := planItem(list, date); ok {
			t.Fatal("ambiguous plan")
		}
	}
}

func TestManagerDayBrokenHistory(t *testing.T) {
	f := newDayFixture(t)
	s, err := todo.ForPane(f.client, f.pane)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	b := f.boss.Box
	if _, err := s.Add(todo.Item{Text: "Rano " + now.Format(time.DateOnly), On: todo.Boss, Details: "Morning"}, now); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	path := filepath.Join(filepath.Dir(paths[0]), "done", filepath.Base(paths[0]))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := b.claimManagerDay(f.pane, f.conversation, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.accept(f.client, p); err != nil {
		t.Fatal(err)
	}
	if text, err := f.prepareMorning(f.client, p, now); err == nil || text != "" {
		t.Fatal("unreadable history admitted", text, err)
	}
}

func TestManagerDaySummary(t *testing.T) {
	now := time.Now()
	title := "Rano " + now.Format(time.DateOnly)
	manager := todo.List{Items: []todo.Shown{
		{ID: 1, On: todo.Boss, Text: title, Details: "09:00 meeting, boss-demo item #8 then boss-demo item #9"},
		{ID: 2, Text: "future", StartAt: now.Unix() + 3600}, {ID: 3, Text: "quiet", Quiet: true},
		{ID: 4, Text: "decision", Options: []string{"yes", "no"}},
	}}
	for id := 5; id <= 27; id++ {
		manager.Items = append(manager.Items, todo.Shown{ID: id, Text: "later"})
	}
	lists := []todo.BossList{{Boss: "boss-demo", List: todo.List{Items: []todo.Shown{
		{ID: 8, Text: "old", Done: true}, {ID: 9, Text: "deadline", Due: now.Add(time.Hour).Unix()},
		{ID: 10, Text: "not for display", Quiet: true},
	}}}}
	got := morningSummary(now, manager, lists)
	for _, want := range []string{"09:00 meeting", "boss-demo item #8 · done", "boss-demo item #9", now.Add(time.Hour).Format("15:04"), "unanswered", "decision", "more open items"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, bad := range []string{"future", "quiet", "not for display", "old"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
}

func TestManagerDayRecoverSaved(t *testing.T) {
	f := newDayFixture(t)
	now := time.Now()
	b := f.boss.Box
	p, err := b.claimManagerDay(f.pane, f.conversation, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.accept(f.client, p); err != nil {
		t.Fatal(err)
	}
	s, err := todo.ForPane(f.client, f.pane)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "before"}, now); err != nil {
		t.Fatal(err)
	}
	got, err := b.publishMorning(f.client, f.pane, now, "", "")
	if err != nil || !strings.Contains(got, "before") {
		t.Fatal(got, err)
	}
	if _, err := s.Add(todo.Item{Text: "after"}, now); err != nil {
		t.Fatal(err)
	}
	f.current = "fresh"
	again, err := b.publishMorning(f.client, f.pane, now, "", "")
	if err != nil || again != got || f.pastes != 0 || f.enters != 0 {
		t.Fatal("changed on recovery", again, err)
	}
}
