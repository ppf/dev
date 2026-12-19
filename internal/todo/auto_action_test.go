package todo

import (
	"errors"
	"testing"
	"time"
)

func TestAskNamesItsAutoAction(t *testing.T) {
	s, now := setupAutoTodoEnv(t, "alpha")
	boss := s.WithJournalActor("boss:boss-alpha", "cli")
	ask := Item{Text: "Run lint?", Options: []string{"Run (Recommended)", "Skip"}, Type: "local_check", Action: "work_order"}
	if _, err := s.WithJournalActor("manager", "cli").Add(ask, now); !errors.As(err, new(Refused)) {
		t.Fatalf("the manager named a boss's action: %v", err)
	}
	id, err := boss.Add(ask, now)
	if err != nil {
		t.Fatal(err)
	}
	action := func() string {
		t.Helper()
		it, ok, err := s.OpenItem(id, now)
		if err != nil || !ok {
			t.Fatalf("open item: %v, %v", ok, err)
		}
		return it.Action
	}
	replace := func(by Store, it Item) {
		t.Helper()
		now = now.Add(time.Second)
		if _, err := by.ReplaceAsk(id, it, now); err != nil {
			t.Fatalf("replace with %+v: %v", it, err)
		}
	}
	for _, tc := range []struct {
		name string
		by   Store
		with Item
		want string
	}{
		{"details only", boss, Item{Details: "More."}, "work_order"},
		{"a new question", boss, Item{Text: "Run lint now?"}, ""},
		{"named again", boss, Item{Action: "diagram_update"}, "diagram_update"},
		{"new options", boss, Item{Options: []string{"Run (Recommended)", "Later"}}, ""},
		{"named with the options", boss, Item{Options: []string{"Run (Recommended)", "Skip"}, Action: "work_order"}, "work_order"},
		{"removed", boss, Item{Action: NoAction}, ""},
		{"named once more", boss, Item{Action: "work_order"}, "work_order"},
		{"a type only the user decides", boss, Item{Type: "money"}, ""},
	} {
		if replace(tc.by, tc.with); action() != tc.want {
			t.Errorf("%s: action = %q, want %q", tc.name, action(), tc.want)
		}
	}
	for _, with := range []Item{{Action: "work_order"}, {Type: "local_check", Action: "todo_answer"}, {Type: "draft", Action: "work_order"}} {
		if _, err := boss.ReplaceAsk(id, with, now.Add(time.Hour)); err == nil {
			t.Errorf("replace with %+v passed", with) // the first on the type money it has now
		}
	}
	for _, it := range []Item{
		{Text: "No type?", Options: ask.Options, Action: "work_order"},
		{Text: "A to do item", Details: "x", On: Boss, Action: "work_order"},
		{Text: "Hand on?", Options: ask.Options, Type: "work_order", Action: "work_order", HandOn: &HandOnSpec{TargetBoss: "boss-beta", Brief: "x"}},
	} {
		if _, err := boss.Add(it, now); err == nil {
			t.Errorf("%q took an action", it.Text)
		}
	}
}

func TestReopenedCardWaitsForTheUser(t *testing.T) {
	s, now := setupAutoTodoEnv(t, "alpha")
	id, err := s.WithJournalActor("boss:boss-alpha", "cli").Add(Item{Text: "Run lint?", Options: []string{"Run (Recommended)", "Skip"}, Type: "local_check", Action: "work_order"}, now)
	if err != nil {
		t.Fatal(err)
	}
	open, err := s.OpenAskItems(now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AutoDecide(AutoDecision{ItemID: id, AskKey: ItemAskKey(open[0]), Rev: ItemRev(open[0]), Pick: "Run", Reason: "clean", DecidedBy: "bot-1"}, now); err != nil {
		t.Fatal(err)
	}
	it, err := s.Reopen(id, "Run lint?", now.Add(time.Second))
	if err != nil || it.Action != "" {
		t.Fatalf("reopened = %q, %v, want no action", it.Action, err)
	}
}
