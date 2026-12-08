package todo

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
)

// botProjects writes a projects.toml whose projects have bot as given.
func botProjects(t *testing.T, projects map[string]bool) {
	t.Helper()
	path, err := config.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for name, on := range projects {
		fmt.Fprintf(&b, "[[project]]\nname = %q\npath = %q\nbot = %t\n", name, t.TempDir(), on)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func as(s Store, actor string) Store {
	return s.WithJournalCaller(func() (string, error) { return actor, nil })
}

// managerChanges is every way the manager can answer, decide or remove open ask 1, reading "Go?".
func managerChanges(s Store, now time.Time) map[string]func() error {
	m := as(s, "manager")
	return map[string]func() error{
		"relay":           func() error { _, err := s.AnswerPick(1, "Go?", "Yes", "Yes", ViaManager, 0, now); return err },
		"relay rewritten": func() error { _, err := s.AnswerPick(1, "Went?", "Yes", "Yes", ViaManager, 0, now); return err },
		"settle": func() error {
			_, err := s.Settle(1, "Go?", "Yes", "cheap", func(Item) bool { return false }, now)
			return err
		},
		"done":        func() error { return m.Done([]int{1}, now) },
		"clear":       func() error { return m.Clear(now) },
		"set":         func() error { return m.Set([]string{"Other work"}, now) },
		"replace ask": func() error { _, err := m.ReplaceAsk(1, Item{Details: "More"}, now); return err },
		"hand away":   func() error { return m.Replace(1, Item{On: "Alex"}, now) },
		"quiet":       func() error { return m.Replace(1, Item{Quiet: true}, now) },
	}
}

func TestOpenBotKeepsManagerOut(t *testing.T) {
	now := time.Now()
	q := Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}}
	for name := range managerChanges(Store{}, now) {
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(false)
			if _, err := s.Add(q, now); err != nil {
				t.Fatal(err)
			}
			// A dialog opened now is refused at its write
			enable(true)
			for range 2 {
				if err := managerChanges(s, now)[name](); !errors.Is(err, ErrBotAsk) || !errors.As(err, new(Refused)) {
					t.Fatalf("bot on: %v", err)
				}
			}
			f, err := s.read()
			if err != nil || len(f.Items) != 1 || f.Items[0].Done != 0 || f.Items[0].Earlier != nil || f.Items[0].Details != "" {
				t.Fatalf("the refused change reached the list: %+v, %v", f.Items, err)
			}
			// Another server's list of the project is no way around it
			if err := os.MkdirAll(botDir(s), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(botDir(s)+"/source", []byte("other.json"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := managerChanges(s, now)[name](); !errors.Is(err, ErrBotAsk) {
				t.Fatalf("bot on, other server's journal: %v", err)
			}
			enable(false)
			if err := managerChanges(s, now)[name](); errors.Is(err, ErrBotAsk) || err != nil && name != "relay rewritten" {
				t.Fatalf("bot off again: %v", err)
			}
		})
	}
}

func botDir(s Store) string { return strings.TrimSuffix(botLog(s), "/events.jsonl") }

func TestOpenBotLeavesOtherWritesToManager(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	q := Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}}
	m := as(s, "manager")
	for _, it := range []Item{q, {Text: "Plain work"}} {
		if _, err := m.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Done([]int{2}, now); err != nil {
		t.Fatalf("the manager's tick of plain work: %v", err)
	}
	if _, err := as(s, "boss:boss-other").ReplaceAsk(1, Item{Details: "More"}, now); err != nil {
		t.Fatalf("another boss: %v", err)
	}
	if _, err := s.WithJournalActor("user", "cli").AnswerPick(1, "Go?", "Yes", "", "", 0, now); err != nil {
		t.Fatalf("the user: %v", err)
	}
	unknown := errors.New("no pane")
	if _, err := s.Add(q, now); err != nil {
		t.Fatal(err)
	}
	if err := s.WithJournalCaller(func() (string, error) { return "", unknown }).Clear(now); !errors.Is(err, unknown) {
		t.Fatalf("unverified agent: %v", err)
	}
}

func TestOpenBotTwoProjectsKeepTheirOwnAsks(t *testing.T) {
	first, enable := botProjectFixture(t, "first")
	enable(true)
	botProjects(t, map[string]bool{"first": true, "second": true, "plain": false})
	now := time.Now()
	stores := map[string]Store{"first": first}
	for _, name := range []string{"second", "plain"} {
		s, err := BotStore(name, "/tmp/test-socket")
		if err != nil {
			t.Fatal(err)
		}
		stores[name] = s
	}
	keys := map[string]bool{}
	for name, s := range stores {
		if _, err := s.Add(Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}}, now); err != nil {
			t.Fatal(err)
		}
		_, err := s.Settle(1, "Go?", "Yes", "cheap", func(Item) bool { return false }, now)
		if on := name != "plain"; BotOn(s.boss) != on || errors.Is(err, ErrBotAsk) != on || !on && err != nil {
			t.Fatalf("%s: settle %v", name, err)
		}
		if name != "plain" {
			keys[readBotRows(t, s, now, "ask")[0].AskKey] = true
		}
	}
	if len(keys) != 2 {
		t.Fatalf("keys of two projects: %v", keys)
	}
	botProjects(t, map[string]bool{"first": false, "second": true})
	for name, want := range map[string]bool{"first": false, "second": true} {
		_, err := stores[name].Settle(1, "Go?", "Yes", "cheap", func(Item) bool { return false }, now)
		if errors.Is(err, ErrBotAsk) != want {
			t.Fatalf("%s once first is off: %v", name, err)
		}
	}
}

func TestOpenBotTypes(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Now()
	own := as(s, "boss:boss-trial")
	q := Item{Text: "Old?", Options: []string{"Yes (Recommended)", "No"}}
	if _, err := own.Add(q, now); err != nil {
		t.Fatalf("no type with bot off: %v", err)
	}
	typed := q
	typed.Text, typed.Type = "Typed while off?", "taste"
	if _, err := own.Add(typed, now); err != nil {
		t.Fatal(err)
	}
	enable(true)
	rows := readBotRows(t, s, now, "ask", "ask")
	for i, want := range []string{`"decision_type":null`, `"decision_type":"taste"`} {
		if !strings.Contains(string(rows[i].Data), want) {
			t.Fatalf("baseline row %d: %s", i+1, rows[i].Data)
		}
	}
	q.Text = "New?"
	if _, err := own.Add(q, now); err == nil || !strings.Contains(err.Error(), "--type") {
		t.Fatalf("a boss's new ask with no type: %v", err)
	}
	if _, err := own.Decide(q, "Easy", now); err == nil || !strings.Contains(err.Error(), "--type") {
		t.Fatalf("a boss's decision with no type: %v", err)
	}
	quiet := q
	quiet.Quiet = true
	if _, err := own.Add(quiet, now); err != nil {
		t.Fatalf("a test ask: %v", err)
	}
	if _, err := own.Add(Item{Text: "Plain work"}, now); err != nil {
		t.Fatal(err)
	}
	typed.Text = "Cross-list?"
	for _, actor := range []string{"manager", "boss:boss-other", "dev", "user"} {
		if _, err := as(s, actor).Add(typed, now); !errors.As(err, new(Refused)) {
			t.Fatalf("%s gave a type: %v", actor, err)
		}
		if _, err := as(s, actor).ReplaceAsk(1, Item{Type: "money"}, now); !errors.As(err, new(Refused)) {
			t.Fatalf("%s changed a type: %v", actor, err)
		}
	}
	if _, err := own.ReplaceAsk(1, Item{Type: "cash"}, now); err == nil {
		t.Fatal("unknown type accepted")
	}
	readBotRows(t, s, now, "ask", "ask")

	if _, err := own.ReplaceAsk(1, Item{Type: "money"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := own.ReplaceAsk(1, Item{Details: "More"}, now); err != nil {
		t.Fatal(err)
	}
	q.Type = "work_order"
	if _, err := own.Decide(q, "Easy", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithJournalActor("user", "cli").AnswerPick(1, "Old?", "Yes", "", "", 0, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithJournalActor("user", "cli").Reopen(1, "Old?", now); err != nil {
		t.Fatal(err)
	}
	rows = readBotRows(t, s, now, "ask", "ask", "ask_changed", "ask_changed", "settle", "answer", "ask_changed")
	if rows[2].Rev != 2 || rows[3].Rev != 3 {
		t.Fatalf("a changed type keeps its revision: %+v", rows)
	}
	for i, want := range map[int]string{2: "money", 3: "money", 4: "work_order", 6: "money"} {
		if !strings.Contains(string(rows[i].Data), `"decision_type":"`+want+`"`) {
			t.Fatalf("row %d: %s", i+1, rows[i].Data)
		}
	}
}

func TestOpenBotReasons(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	q := Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}}
	for i, reason := range []string{"", " Friday is\nthe deadline "} {
		q.Text = fmt.Sprintf("Go %d?", i)
		id, err := s.Add(q, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WithReason(reason).AnswerPick(id, q.Text, "Yes", "", ViaPage, 0, now); err != nil {
			t.Fatal(err)
		}
		q.Text = fmt.Sprintf("Decided %d?", i)
		if id, err = s.Decide(q, "Easy", now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.WithReason(reason).Overrule(id, q.Text, "No", "", now); err != nil {
			t.Fatal(err)
		}
	}
	rows := readBotRows(t, s, now, "ask", "answer", "settle", "overrule", "ask", "answer", "settle", "overrule")
	given := `"reason":"Friday is\nthe deadline"`
	for i, want := range map[int]string{1: `"reason":null`, 3: `"reason":null`, 5: given, 6: `"reason":"Easy"`, 7: given} {
		if !strings.Contains(string(rows[i].Data), want) {
			t.Errorf("row %d: %s, want %s", i+1, rows[i].Data, want)
		}
	}
}

func TestOpenBotManagerWriteCarriesAutomaticTick(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	if _, err := s.Add(Item{Text: "Go?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	old, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	for by, want := range map[string]bool{DoneByDev: false, DoneByUntil: false, DoneByPR: false, DecidedManager: true, "boss-trial": true} {
		it := old.Items[0]
		it.Done, it.DoneBy = now.Unix(), by
		if got := asksChanged(old, file{Items: []Item{it}}, s.boss); got != want {
			t.Errorf("ticked by %s, still listed: %t", by, got)
		}
		if got := asksChanged(old, file{dropped: []Item{it}}, s.boss); got != want {
			t.Errorf("ticked by %s, dropped: %t", by, got)
		}
	}
}
