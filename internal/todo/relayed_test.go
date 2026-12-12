package todo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

func relayPick(t *testing.T, s Store, question string, at time.Time) Item {
	t.Helper()
	id, err := s.Add(Item{Text: question, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, at)
	if err != nil {
		t.Fatal(err)
	}
	it, err := s.WithJournalDecider("claude", "claude-opus-5-5").AnswerPick(id, question, "Merge", "Merge", ViaManager, 0, at.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func readRecords(t *testing.T, s Store, opts DecisionReadOptions, now time.Time) []DecisionRecord {
	t.Helper()
	recs, err := s.ReadDecisions(opts, now)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func TestRelayedAnswerIsRatedLikeADecision(t *testing.T) {
	s, _ := botProjectFixture(t, "alpha")
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	relayPick(t, s, "Merge #1?", now)

	unrated := readRecords(t, s, DecisionReadOptions{Unrated: true}, now.Add(time.Minute))
	if len(unrated) != 1 {
		t.Fatalf("unrated = %+v, want the relayed answer", unrated)
	}
	r := unrated[0]
	if r.Kind != "answer" || r.Who != "manager" || r.OnBehalfOf != "user" || r.Agent != "claude" || r.Model != "claude-opus-5-5" ||
		r.Quote != "Merge" || !strings.Contains(r.Why, "passed on the user's pick") || r.Overrulable {
		t.Fatalf("relayed record = %+v", r)
	}
	if _, err := s.Rate(r.Seq, "disagree", "too early", "wait", "web", nil, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("Rate a relayed answer: %v", err)
	}
	if left := readRecords(t, s, DecisionReadOptions{Unrated: true}, now.Add(3*time.Minute)); len(left) != 0 {
		t.Fatalf("still unrated after its rating: %+v", left)
	}
	rated := readRecords(t, s, DecisionReadOptions{}, now.Add(3*time.Minute))
	if len(rated) != 1 || rated[0].Rating == nil || rated[0].Rating.Verdict != "disagree" || rated[0].Rating.Pick != "Wait" {
		t.Fatalf("rated = %+v", rated)
	}
	// Rules learn from the user's own answers and settled decisions only
	if rep := EvaluateStreak(rated, StreakOptions{}); rep.Total != 0 || rep.LastReset != nil {
		t.Fatalf("a relayed answer moved the streak: %+v", rep)
	}
}

func TestRelayedAnswerTakenBackLeavesTheInbox(t *testing.T) {
	s, _ := botProjectFixture(t, "alpha")
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	it := relayPick(t, s, "Merge #1?", now)
	opened, err := s.ReopenAnswer(it, now.Add(time.Minute), func(Item) {})
	if err != nil {
		t.Fatal(err)
	}
	if opened.Relayer != nil {
		t.Errorf("reopened item keeps its relayer: %+v", opened.Relayer)
	}
	if recs := readRecords(t, s, DecisionReadOptions{Unrated: true}, now.Add(2*time.Minute)); len(recs) != 0 {
		t.Fatalf("taken back answer still to rate: %+v", recs)
	}
	if recs := readRecords(t, s, DecisionReadOptions{IncludeAnswers: true}, now.Add(2*time.Minute)); len(recs) != 1 || !recs[0].TakenBack || recs[0].Rateable() {
		t.Fatalf("its history = %+v, want the one row, taken back", recs)
	}
	if recs := readRecords(t, s, DecisionReadOptions{IncludeAnswers: true, Unrated: true}, now.Add(2*time.Minute)); len(recs) != 0 {
		t.Fatalf("taken back answer still to rate among all answers: %+v", recs)
	}
}

// A journal written later from the list (baseline) names who decided as the live one did.
func TestBaselineRowsKeepProvenance(t *testing.T) {
	s, _ := botProjectFixture(t, "alpha")
	now := time.Now().Add(-time.Hour).Truncate(time.Second)
	relayPick(t, s, "Merge #1?", now)
	id, err := s.Add(Item{Text: "Re-run CI?", Options: []string{"Re-run (Recommended)", "Debug"}, Type: "local_check"}, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithJournalDecider("codex", "gpt-6.2-sol").Settle(id, "Re-run CI?", "Re-run", testReason("cheap"), noHandOn, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	live := readRecords(t, s, DecisionReadOptions{}, now.Add(3*time.Minute))

	// The list as an older dev left it: no journal, no journal keys
	if err := os.RemoveAll(filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", "alpha")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	var list map[string]any
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	delete(list, "openbot")
	for _, it := range list["items"].([]any) {
		delete(it.(map[string]any), "openbot")
	}
	if data, err = json.Marshal(list); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// A write by someone else catches the journal up
	if _, err := s.WithJournalDecider("agy", "other").Add(Item{Text: "Next?", Options: []string{"A", "B"}, Type: "other"}, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	base := readRecords(t, s, DecisionReadOptions{}, now.Add(5*time.Minute))
	if len(live) != 2 || len(base) != 2 {
		t.Fatalf("live %d, baseline %d records, want 2 and 2", len(live), len(base))
	}
	// The reader fills in on_behalf_of, so check the raw rows
	for _, ev := range readJournalEvents(t, filepath.Dir(filepath.Dir(s.path)), "alpha") {
		if ev.Type == "settle" && !strings.Contains(string(ev.Data), `"on_behalf_of":"user"`) {
			t.Errorf("settle row without on_behalf_of: %s", ev.Data)
		}
	}
	for i, b := range base {
		l := live[i]
		if !b.Baseline || b.Agent == "" || b.Agent != l.Agent || b.Model != l.Model || b.OnBehalfOf != "user" || l.OnBehalfOf != "user" || b.Why != l.Why {
			t.Errorf("baseline %+v\nlive %+v", b, l)
		}
	}
}

func TestListJournalProjectsNamesHiddenJournals(t *testing.T) {
	s, _ := botProjectFixture(t, "alpha")
	relayPick(t, s, "Merge #1?", time.Now())
	got, hidden, err := ListJournalProjects("/tmp/test-socket")
	if err != nil || !slices.Equal(got, []string{"alpha"}) || len(hidden) != 0 {
		t.Fatalf("own server: %v %v %v", got, hidden, err)
	}
	got, hidden, err = ListJournalProjects("/tmp/new-socket")
	if err != nil || len(got) != 0 || len(hidden) != 1 || hidden[0].Project != "alpha" || !strings.Contains(hidden[0].String(), config.ServerKey("/tmp/test-socket")) {
		t.Fatalf("another server: %v %v %v", got, hidden, err)
	}
}

func TestListJournalProjectsNamesUnreadableSource(t *testing.T) {
	s, _ := botProjectFixture(t, "alpha")
	relayPick(t, s, "Merge #1?", time.Now())
	dir := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", "alpha")
	if err := os.Mkdir(filepath.Join(filepath.Dir(dir), "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "source")
	check := func(name, why string) {
		t.Helper()
		got, hidden, err := ListJournalProjects("/tmp/test-socket")
		if err != nil || len(got) != 0 || len(hidden) != 1 || hidden[0].Project != "alpha" || !strings.Contains(hidden[0].Why, why) {
			t.Fatalf("%s: %v %v %v", name, got, hidden, err)
		}
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	check("missing source", "no source file")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	check("unreadable source", "source")
}

// An import gives each row its own ask key, so only superseded tells that its answer was taken back.
func TestImportedRowsKeepProvenance(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	answer := Item{Text: "Merge?", Options: []string{"Merge", "Wait"}, Added: now.Unix(), Done: now.Unix() + 5, Answer: "Merge",
		Via: ViaManager, Relayer: &Relayer{Agent: "claude", Model: "opus"}}
	settled := Item{Text: "Re-run?", Options: []string{"Re-run", "Debug"}, Added: now.Unix(), Done: now.Unix() + 5, Answer: "Re-run",
		Decided: &Decided{By: DecidedManager, Pick: "Re-run", At: now.Unix() + 5, Agent: "codex", Model: "gpt-6.2-sol"}}
	for _, tc := range []struct {
		it           Item
		superseded   bool
		agent, model string
		unrated      int
	}{{answer, false, "claude", "opus", 1}, {answer, true, "claude", "opus", 0}, {settled, false, "codex", "gpt-6.2-sol", 1}} {
		ev, err := buildImportedEvent("boss-alpha", "alpha", tc.it, tc.superseded)
		if err != nil {
			t.Fatal(err)
		}
		ev.Seq = 1
		if !strings.Contains(string(ev.Data), `"on_behalf_of":"user"`) {
			t.Errorf("%s row without on_behalf_of: %s", ev.Type, ev.Data)
		}
		recs := BuildDecisionRecords([]openbot.Event{ev}, DecisionReadOptions{IncludeAnswers: true}, time.Now())
		if len(recs) != 1 || recs[0].Agent != tc.agent || recs[0].Model != tc.model {
			t.Errorf("imported record = %+v", recs)
		}
		if got := BuildDecisionRecords([]openbot.Event{ev}, DecisionReadOptions{Unrated: true}, time.Now()); len(got) != tc.unrated {
			t.Errorf("%s superseded=%v: %d unrated, want %d", ev.Type, tc.superseded, len(got), tc.unrated)
		}
	}
}

func TestOldRelayedRowsStayReadable(t *testing.T) {
	row := openbot.Event{Seq: 1, At: time.Now(), Type: "answer", Project: "alpha", Actor: "manager", Via: "manager", AskKey: "k", Rev: 1,
		Data: json.RawMessage(`{"pick":"Merge","reason":null,"on_behalf_of":"user","snapshot":{"question":"Merge?"},"baseline":true}`)}
	recs := BuildDecisionRecords([]openbot.Event{row}, DecisionReadOptions{Unrated: true}, time.Now())
	if len(recs) != 1 || recs[0].Agent != "" || recs[0].Question != "Merge?" {
		t.Fatalf("old row = %+v", recs)
	}
}
