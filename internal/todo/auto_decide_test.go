package todo

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func setupAutoTodoEnv(t *testing.T, project string) (Store, time.Time) {
	t.Helper()
	stateDir := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	cfgPath := filepath.Join(cfgDir, "dev", "projects.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	toml := "[[project]]\nname = \"" + project + "\"\npath = \"/tmp/" + project + "\"\n[project.auto_mode]\nenabled = true\ntodo = true\nallow_actions = [\"work_order\"]\n"
	if err := os.WriteFile(cfgPath, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := BotStore(project, "/tmp/tmux-auto/default")
	if err != nil {
		t.Fatal(err)
	}
	return s, time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
}

func TestAutoDecideWritesJournalAndDecisionRecord(t *testing.T) {
	s, now := setupAutoTodoEnv(t, "alpha")

	id, err := s.WithJournalActor("boss:boss-alpha", "cli").Add(Item{
		Text:    "Merge green PR #42?",
		Options: []string{"Merge (Recommended)", "Wait"},
		Type:    "local_check", Action: "work_order",
	}, now)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	items, err := s.OpenAskItems(now)
	if err != nil {
		t.Fatalf("OpenAskItems: %v", err)
	}
	if len(items) != 1 || items[0].ID != id {
		t.Fatalf("OpenAskItems = %+v", items)
	}
	rev := ItemRev(items[0])
	askKey := ItemAskKey(items[0])
	if rev == 0 || askKey == "" {
		t.Fatalf("expected non-zero rev and askKey, got rev=%d key=%q", rev, askKey)
	}

	// Wrong rev must fail closed.
	if _, err := s.AutoDecide(AutoDecision{
		ItemID:    id,
		AskKey:    askKey,
		Rev:       rev + 1,
		Pick:      "Merge",
		Reason:    "CI green",
		DecidedBy: "bot-1",
	}, now.Add(time.Second)); !errors.Is(err, ErrStaleAsk) {
		t.Fatalf("wrong rev err = %v, want ErrStaleAsk", err)
	}

	// CheckItem refusal must leave item open.
	checkErr := errors.New("gate blocked")
	if _, err := s.AutoDecide(AutoDecision{
		ItemID:    id,
		AskKey:    askKey,
		Rev:       rev,
		Pick:      "Merge",
		Reason:    "CI green",
		DecidedBy: "bot-1",
		CheckItem: func(Item) error { return checkErr },
	}, now.Add(time.Second)); !errors.Is(err, checkErr) {
		t.Fatalf("CheckItem err = %v, want %v", err, checkErr)
	}

	res, err := s.AutoDecide(AutoDecision{
		ItemID:    id,
		AskKey:    askKey,
		Rev:       rev,
		Pick:      "Merge",
		Reason:    "All checks green",
		DecidedBy: "bot-1",
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("AutoDecide: %v", err)
	}
	if res.Seq == 0 {
		t.Fatalf("expected non-zero journal seq")
	}
	if res.Item.Answer != "Merge" || res.Item.Via != ViaAuto || res.Item.DoneBy != DecidedBot {
		t.Fatalf("unexpected item state: %+v", res.Item)
	}
	if res.Item.Decided == nil || res.Item.Decided.By != DecidedBot || res.Item.Decided.DecidedBy != "bot-1" || res.Item.Decided.Why != "All checks green" {
		t.Fatalf("unexpected Decided: %+v", res.Item.Decided)
	}

	// Verify raw events.jsonl row fields.
	evs, err := s.ReadJournalReadOnly(now.Add(3 * time.Second))
	if err != nil {
		t.Fatalf("ReadJournalReadOnly: %v", err)
	}
	var found bool
	for _, ev := range evs {
		if ev.Seq != res.Seq {
			continue
		}
		found = true
		if ev.Type != "settle" || ev.Actor != "bot" || ev.Via != ViaAuto {
			t.Fatalf("journal event = type:%q actor:%q via:%q, want settle/bot/auto", ev.Type, ev.Actor, ev.Via)
		}
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("unmarshal event data: %v", err)
		}
		if data["decided_by"] != "bot-1" || data["reason"] != "All checks green" || data["pick"] != "Merge" {
			t.Fatalf("event data = %+v", data)
		}
	}
	if !found {
		t.Fatalf("seq %d not found in journal events %+v", res.Seq, evs)
	}

	// Verify BuildDecisionRecords surfaces Via, Who, DecidedBy, Why, and is rateable/overrulable.
	recs, err := s.ReadDecisions(DecisionReadOptions{}, now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("ReadDecisions: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("len(recs) = %d, want 1", len(recs))
	}
	r := recs[0]
	if r.Via != ViaAuto || r.Who != "bot" || r.DecidedBy != "bot-1" || r.Why != "All checks green" || r.Pick != "Merge" {
		t.Fatalf("DecisionRecord = %+v", r)
	}
	if !r.Rateable() || !r.Overrulable {
		t.Fatalf("expected Auto Mode decision to be rateable and overrulable, got rateable=%v overrulable=%v", r.Rateable(), r.Overrulable)
	}
}

func TestAutoDecideEnforcesPickTypeAndRecommendedConstraints(t *testing.T) {
	s, now := setupAutoTodoEnv(t, "alpha")

	addAndRev := func(it Item) (int, string, uint64) {
		t.Helper()
		id, err := s.WithJournalActor("boss:boss-alpha", "cli").Add(it, now)
		if err != nil {
			t.Fatalf("Add(%q): %v", it.Text, err)
		}
		items, err := s.OpenAskItems(now)
		if err != nil {
			t.Fatal(err)
		}
		for _, open := range items {
			if open.ID == id {
				return id, ItemAskKey(open), ItemRev(open)
			}
		}
		t.Fatalf("item %d not in OpenAskItems", id)
		return 0, "", 0
	}

	// 1. Free-text pick (not matching any option) must be rejected.
	id, key, rev := addAndRev(Item{
		Text:    "Run checks?",
		Options: []string{"Run (Recommended)", "Skip"},
		Type:    "local_check", Action: "work_order",
	})
	if _, err := s.AutoDecide(AutoDecision{
		ItemID: id, AskKey: key, Rev: rev,
		Pick: "Do something completely arbitrary", Reason: "trying free text", DecidedBy: "bot-1",
	}, now.Add(time.Second)); !errors.As(err, new(Refused)) {
		t.Fatalf("unmatched free-text pick err = %v, want Refused", err)
	}

	// 2. Picking a non-recommended option must be rejected.
	if _, err := s.AutoDecide(AutoDecision{
		ItemID: id, AskKey: key, Rev: rev,
		Pick: "Skip", Reason: "non-recommended", DecidedBy: "bot-1",
	}, now.Add(time.Second)); !errors.As(err, new(Refused)) {
		t.Fatalf("non-recommended pick err = %v, want Refused", err)
	}

	// 3. Cards without an action the list lets Auto Mode settle must be rejected.
	for _, kind := range []string{"draft", "people", "taste", "local_check", ""} {
		rid, rkey, rrev := addAndRev(Item{
			Text:    "Restricted " + kind + "?",
			Options: []string{"Yes (Recommended)", "No"},
			Type:    kind,
		})
		if _, err := s.AutoDecide(AutoDecision{
			ItemID: rid, AskKey: rkey, Rev: rrev,
			Pick: "Yes", Reason: "should refuse", DecidedBy: "bot-1",
		}, now.Add(time.Second)); !errors.As(err, new(Refused)) {
			t.Fatalf("type %q err = %v, want Refused", kind, err)
		}
	}

	// 4. Cards with 0 or 2 recommended options or 1 unmarked option must be rejected.
	for _, tc := range []struct {
		name string
		opts []string
	}{
		{"no recommended", []string{"Yes", "No"}},
		{"two recommended", []string{"Yes (Recommended)", "No (Recommended)"}},
		{"single unmarked option", []string{"Only (Recommended)"}},
	} {
		oid, okey, orev := addAndRev(Item{
			Text:    "Options " + tc.name + "?",
			Options: tc.opts,
			Type:    "local_check", Action: "work_order",
		})
		if _, err := s.AutoDecide(AutoDecision{
			ItemID: oid, AskKey: okey, Rev: orev,
			Pick: "1", Reason: "should refuse", DecidedBy: "bot-1",
		}, now.Add(time.Second)); !errors.As(err, new(Refused)) {
			t.Fatalf("%s err = %v, want Refused", tc.name, err)
		}
	}
}

func TestTallyAutoAndImportDecidedBot(t *testing.T) {
	s, now := setupAutoTodoEnv(t, "alpha")
	id, err := s.WithJournalActor("boss:boss-alpha", "cli").Add(Item{
		Text:    "Run lint?",
		Options: []string{"Run (Recommended)", "Skip"},
		Type:    "local_check", Action: "work_order",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.OpenAskItems(now)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.AutoDecide(AutoDecision{
		ItemID: id, AskKey: ItemAskKey(items[0]), Rev: ItemRev(items[0]),
		Pick: "Run", Reason: "clean", DecidedBy: "bot-1",
	}, now.Add(time.Second))
	if err != nil {
		t.Fatalf("AutoDecide: %v", err)
	}
	if _, _, err := s.Overrule(id, "Run lint?", "Skip", "", now.Add(2*time.Second)); err != nil {
		t.Fatalf("Overrule: %v", err)
	}
	events, err := ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	_, total := Tally(events, nil, now.Add(-time.Hour).Unix())
	if total.AutoSettled != 1 || total.OverruledAuto != 1 {
		t.Fatalf("Tally total = %+v, want AutoSettled=1 OverruledAuto=1", total)
	}

	// buildImportedEvent preserves bot actor, auto via, and DecidedBy.
	ev, err := buildImportedEvent("boss-alpha", "alpha", res.Item, false)
	if err != nil {
		t.Fatalf("buildImportedEvent: %v", err)
	}
	if ev.Actor != "bot" || ev.Via != ViaAuto || ev.Type != "settle" {
		t.Fatalf("imported event = actor:%q via:%q type:%q, want bot/auto/settle", ev.Actor, ev.Via, ev.Type)
	}
	var data decisionData
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.DecidedBy != "bot-1" {
		t.Fatalf("imported data.DecidedBy = %q, want bot-1", data.DecidedBy)
	}
}

func TestAutoDecideRepeatAndReplacedCard(t *testing.T) {
	s, now := setupAutoTodoEnv(t, "alpha")
	add := func() Item {
		t.Helper()
		if _, err := s.WithJournalActor("boss:boss-alpha", "cli").Add(Item{
			Text: "Run lint?", Options: []string{"Run (Recommended)", "Skip"}, Type: "local_check", Action: "work_order",
		}, now); err != nil {
			t.Fatal(err)
		}
		items, err := s.OpenAskItems(now)
		if err != nil || len(items) != 1 {
			t.Fatalf("open asks = %+v, %v", items, err)
		}
		return items[0]
	}
	first := add()
	in := AutoDecision{ItemID: first.ID, AskKey: ItemAskKey(first), Rev: ItemRev(first), Pick: "Run", Reason: "clean", DecidedBy: "bot-1", RequestID: "r1"}
	noKey := in
	noKey.AskKey = ""
	if _, err := s.AutoDecide(noKey, now); err == nil {
		t.Fatal("a decision without the ask key must be refused")
	}
	res, err := s.AutoDecide(in, now)
	if err != nil || res.Repeat {
		t.Fatalf("first = %+v, %v", res, err)
	}
	again, err := s.AutoDecide(in, now.Add(time.Second))
	if err != nil || !again.Repeat || again.Seq != res.Seq {
		t.Fatalf("repeat = %+v, %v, want seq %d", again, err, res.Seq)
	}
	other := in
	other.RequestID = "r2"
	if _, err := s.AutoDecide(other, now.Add(time.Second)); !errors.Is(err, ErrStaleAsk) {
		t.Fatalf("another request = %v, want stale", err)
	}

	// The list emptied and its numbers restarted: the old card's key doesn't settle the new one.
	if err := s.Clear(now); err != nil {
		t.Fatal(err)
	}
	second := add()
	if second.ID != first.ID || ItemRev(second) != ItemRev(first) {
		t.Fatalf("setup: second = %+v", second)
	}
	in.RequestID = "r3"
	if _, err := s.AutoDecide(in, now.Add(2*time.Second)); !errors.Is(err, ErrStaleAsk) {
		t.Fatalf("replaced card = %v, want stale", err)
	}
}
