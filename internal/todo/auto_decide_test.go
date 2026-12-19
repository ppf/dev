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
	toml := "[[project]]\nname = \"" + project + "\"\npath = \"/tmp/" + project + "\"\n[project.auto_mode]\nenabled = true\ntodo = true\nallow_actions = [\"todo_answer\"]\n"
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
		Type:    "local_check",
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
