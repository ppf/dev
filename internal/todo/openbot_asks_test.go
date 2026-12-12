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
			_, err := s.Settle(1, "Go?", "Yes", testReason("cheap"), func(Item) bool { return false }, now)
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
	q := Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"}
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

func TestOpenBotBareAskTick(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	ask := func(it Item) Item {
		it.Text, it.Options, it.Type = "Go?", []string{"Yes", "No"}, "local_check"
		return it
	}
	for _, it := range []Item{ask(Item{}), ask(Item{Quiet: true}), ask(Item{On: "worker"})} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	unknown := errors.New("no pane")
	failing := s.WithJournalCaller(func() (string, error) { return "", unknown })
	if err := failing.NeedAskResult("").Done([]int{1}, now); !errors.Is(err, unknown) {
		t.Fatalf("unverified agent: %v", err)
	}
	for _, c := range []struct {
		actor string
		id    int
		bot   bool
	}{{"manager", 1, true}, {"manager", 2, false}, {"manager", 3, false}, {"boss:boss-trial", 1, false}} {
		err := as(s, c.actor).NeedAskResult("").Done([]int{c.id}, now)
		if !errors.As(err, new(Refused)) || errors.Is(err, ErrBotAsk) != c.bot {
			t.Fatalf("%s, ask %d: %v", c.actor, c.id, err)
		}
		if !c.bot && (!strings.Contains(err.Error(), "--result") || strings.Contains(err.Error(), "--via manager")) {
			t.Fatalf("%s, ask %d: %v, want --result and no relay", c.actor, c.id, err)
		}
	}
	if err := as(s, "manager").NeedAskResult("").WithResult("moot").Done([]int{2}, now); err != nil {
		t.Fatalf("the manager's result on a quiet ask: %v", err)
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
		if _, err := s.Add(Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"}, now); err != nil {
			t.Fatal(err)
		}
		_, err := s.Settle(1, "Go?", "Yes", testReason("cheap"), func(Item) bool { return false }, now)
		if on := name != "plain"; s.BotOn() != on || errors.Is(err, ErrBotAsk) != on || !on && err != nil {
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
		_, err := stores[name].Settle(1, "Go?", "Yes", testReason("cheap"), func(Item) bool { return false }, now)
		if errors.Is(err, ErrBotAsk) != want {
			t.Fatalf("%s once first is off: %v", name, err)
		}
	}
}

// dev clearing an ask's --for link as that item leaves the list is no edit: the manager's other writes pass and the
// revision the user saw stays.
func TestOpenBotUnlinkIsNoEdit(t *testing.T) {
	for _, askFirst := range []bool{false, true} {
		s, enable := botProjectFixture(t, "trial")
		enable(true)
		now := time.Now()
		ask := Item{Text: "Go?", Options: []string{"Yes", "No"}}
		items := []Item{{Text: "Work"}, ask}
		work, id := 1, 2
		if askFirst {
			items, work, id = []Item{ask, {Text: "Work"}}, 2, 1
		}
		for _, it := range items {
			if _, err := s.Add(it, now); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.ReplaceAsk(id, Item{For: work}, now); err != nil {
			t.Fatal(err)
		}
		if err := s.Done([]int{work}, now); err != nil {
			t.Fatal(err)
		}
		before, err := s.BotRead(0, 100, now)
		if err != nil {
			t.Fatal(err)
		}
		later := now.Add(2 * doneShown)
		if _, err := as(s, "manager").Add(Item{Text: "Plain"}, later); err != nil {
			t.Fatalf("ask first %t: the manager's plain item: %v", askFirst, err)
		}
		after, err := s.BotRead(0, 100, later)
		if err != nil || after.Tail != before.Tail {
			t.Fatalf("ask first %t: rows after the unlink: %+v, %v", askFirst, after.Events[before.Tail:], err)
		}
	}
}

func TestOpenBotUnlinkByHandIsAnEdit(t *testing.T) {
	work := Item{ID: 1, Text: "Work", Added: 5}
	ask := Item{ID: 2, Text: "Go?", Options: []string{"Yes", "No"}, For: 1}
	unlinked, ticked, reused := ask, work, work
	unlinked.For, ticked.Done, reused.Added = 0, 9, 9
	for name, tt := range map[string]struct {
		after []Item
		want  bool
	}{
		"still listed": {[]Item{work, unlinked}, true}, "ticked in the same write": {[]Item{ticked, unlinked}, true},
		"gone": {[]Item{unlinked}, false}, "its number reused": {[]Item{unlinked, reused}, false},
	} {
		if got := askEdited(ask, unlinked, []Item{work, ask}, tt.after); got != tt.want {
			t.Errorf("%s: edited %t, want %t", name, got, tt.want)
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
	managers := s
	managers.boss = ViaManager
	if err := as(managers, "manager").checkType(&file{}, typed, true, false); err != nil {
		t.Fatalf("the manager's type on its own list: %v", err)
	}
	q.Text = "New?"
	if _, err := own.Add(q, now); err == nil || !strings.Contains(err.Error(), "--type") {
		t.Fatalf("a boss's new ask with no type: %v", err)
	}
	if _, err := own.Decide(q, testReason("Easy"), now); err == nil || !strings.Contains(err.Error(), "--type") {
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
		if _, err := as(s, actor).Decide(typed, testReason("Easy"), now); !errors.As(err, new(Refused)) {
			t.Fatalf("%s decided with a type: %v", actor, err)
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
	if _, err := own.Decide(q, testReason("Easy"), now); err != nil {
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
		qDec := q
		qDec.Type = "work_order"
		if id, err = s.Decide(qDec, testReason("Easy"), now); err != nil {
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
