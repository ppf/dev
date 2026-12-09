package todo

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/rules"
)

func sampleDraftRuleText(ruleType string) string {
	return "---\n" +
		"type: " + ruleType + "\n" +
		"pick: recommended\n" +
		"---\n" +
		"# Drafty odpowiedzi do ludzi\n" +
		"Reguła rozstrzyga, czy gotowy draft może trafić do miejsca na drafty.\n\n" +
		"## Kiedy działa\nSpełnione wszystkie warunki.\n\n" +
		"## Kiedy nie działa\nTerminy, kwoty, wysyłka do ludzi.\n\n" +
		"## Co wybieramy i dlaczego\nOpcję zaleconą.\n\n" +
		"## Przykład, który pasuje\nProsta odpowiedź faktograficzna.\n\n" +
		"## Podobny, który nie pasuje\nOdpowiedź z terminem.\n\n" +
		"## Co zawsze trafia do Ciebie\nWysyłka, terminy, pieniądze.\n\n" +
		"## Z jakich decyzji powstała\nSłowa użytkownika.\n\n" +
		"## Co zmieniono i dlaczego\nPierwsza wersja.\n"
}

func setupRulesStore(t *testing.T) (*rules.Store, string) {
	t.Helper()
	root := t.TempDir()
	rulesDir := filepath.Join(root, "decisions")
	approvalsPath := filepath.Join(root, "rules", "approvals.jsonl")
	return rules.NewStore(rulesDir, approvalsPath), rulesDir
}

func writeAndApproveRule(t *testing.T, rs *rules.Store, rulesDir, scope, filename, content string, approve bool) string {
	t.Helper()
	dir := filepath.Join(rulesDir, scope)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filename)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sha := rules.SHA256Hex([]byte(content))
	if approve {
		num, err := rules.ParseNumber(filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rs.Approve(scope, num, sha, "test-cli"); err != nil {
			t.Fatal(err)
		}
	}
	return sha
}

func TestDraftTypeAndManagerOnlyRestrictions(t *testing.T) {
	if !slices.Contains(Types, "draft") {
		t.Fatalf("Types missing draft: %v", Types)
	}
	if err := CheckType("draft"); err != nil {
		t.Fatalf("CheckType(draft): %v", err)
	}
	for _, kind := range []string{"draft", "people", "taste"} {
		if !IsManagerOnlyType(kind) {
			t.Errorf("IsManagerOnlyType(%q) = false, want true", kind)
		}
	}
	for _, kind := range []string{"local_check", "work_order", "other", "money"} {
		if IsManagerOnlyType(kind) {
			t.Errorf("IsManagerOnlyType(%q) = true, want false", kind)
		}
	}

	s, enable := botProjectFixture(t, "alpha")
	enable(false)
	own := s.WithJournalActor("boss:boss-alpha", "cli")
	now := time.Now()
	opts := []string{"Save draft | to drafts (Recommended)", "Ask user | manual"}

	// Boss --decided without --type is refused even when bot = false.
	if _, err := own.Decide(Item{Text: "Order?", Options: opts}, "easy", now); err == nil || !strings.Contains(err.Error(), "--decided needs --type") {
		t.Fatalf("boss Decide without --type: got %v, want --decided needs --type", err)
	}
	// Technical --decided with --type succeeds.
	for _, tech := range []string{"local_check", "work_order", "other"} {
		if _, err := own.Decide(Item{Text: "Tech " + tech + "?", Options: opts, Type: tech}, "easy", now); err != nil {
			t.Fatalf("boss Decide with --type %s: %v", tech, err)
		}
	}
	// Communication and preferences types are always refused on --decided.
	for _, restricted := range []string{"draft", "people", "taste"} {
		if _, err := own.Decide(Item{Text: "Restricted " + restricted + "?", Options: opts, Type: restricted}, "easy", now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "--decided cannot be used") {
			t.Fatalf("boss Decide with --type %s: got %v, want Refused", restricted, err)
		}
		// --obvious is also refused on ManagerOnlyTypes.
		if _, err := own.Add(Item{Text: "Obvious " + restricted + "?", Options: opts, Type: restricted, Obvious: "looks fine"}, now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "--obvious cannot be used") {
			t.Fatalf("boss Add --obvious with --type %s: got %v, want Refused", restricted, err)
		}
	}

	// ReplaceAsk cannot sneak --obvious onto a draft ask or --type draft onto an obvious ask.
	draftID, err := own.Add(Item{Text: "Confirm draft?", Options: opts, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := own.ReplaceAsk(draftID, Item{Obvious: "trivial"}, now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "--obvious cannot be used") {
		t.Fatalf("ReplaceAsk adding --obvious to draft: got %v, want Refused", err)
	}
	obvID, err := own.Add(Item{Text: "Obvious ask?", Options: opts, Obvious: "known"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := own.ReplaceAsk(obvID, Item{Type: "draft"}, now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "--obvious cannot be used") {
		t.Fatalf("ReplaceAsk setting --type draft on obvious ask: got %v, want Refused", err)
	}
}

func TestSettleWithRuleFailSafeAndJournalRecord(t *testing.T) {
	s, enable := botProjectFixture(t, "alpha")
	enable(false)
	rs, rulesDir := setupRulesStore(t)
	s = s.WithRulesStore(rs)
	own := s.WithJournalActor("boss:boss-alpha", "cli")
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
	opts := []string{"Save draft | put in drafts (Recommended)", "Ask user | escalate"}
	noHandOn := func(Item) bool { return false }

	// Create asks of type draft, people, taste.
	draftID, err := own.Add(Item{Text: "Reply to Bob?", Options: opts, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	peopleID, err := own.Add(Item{Text: "CC Alice?", Options: opts, Type: "people"}, now)
	if err != nil {
		t.Fatal(err)
	}
	tasteID, err := own.Add(Item{Text: "Use short tone?", Options: opts, Type: "taste"}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Without --rule, settling draft, people, or taste MUST fail safe even with --why.
	for _, tc := range []struct {
		id   int
		text string
		kind string
	}{
		{draftID, "Reply to Bob?", "draft"},
		{peopleID, "CC Alice?", "people"},
		{tasteID, "Use short tone?", "taste"},
	} {
		if _, err := s.Settle(tc.id, tc.text, "Save draft", "looks safe", noHandOn, now); err == nil || !strings.Contains(err.Error(), "cannot be settled without an approved active rule") {
			t.Fatalf("Settle(%s) without rule: got %v, want refusal", tc.kind, err)
		}
	}

	// Missing rule #3 -> refused.
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", "", 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("SettleWithRule missing rule: got %v", err)
	}

	// Waiting (unapproved) rule #3 -> refused.
	ruleText := sampleDraftRuleText("draft")
	sha := writeAndApproveRule(t, rs, rulesDir, "_all", "3.md", ruleText, false)
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", "", 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "waiting, not active") {
		t.Fatalf("SettleWithRule waiting rule: got %v", err)
	}

	// Wrong scope (beta rule on alpha project) -> refused even when active.
	writeAndApproveRule(t, rs, rulesDir, "beta", "4.md", ruleText, true)
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", "", 4, noHandOn, now); err == nil || !strings.Contains(err.Error(), `applies to "beta", not project "alpha"`) {
		t.Fatalf("SettleWithRule wrong scope: got %v", err)
	}

	// Wrong type (work_order rule on draft ask) -> refused even when active.
	writeAndApproveRule(t, rs, rulesDir, "_all", "1.md", sampleDraftRuleText("work_order"), true)
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", "", 1, noHandOn, now); err == nil || !strings.Contains(err.Error(), `is for type "work_order", not "draft"`) {
		t.Fatalf("SettleWithRule wrong type: got %v", err)
	}

	// Single-option draft ask -> refused even with active rule.
	oneOptID, err := own.Add(Item{Text: "Only one option?", Options: []string{"Save draft (Recommended)"}, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Approve rule #3 now.
	if _, err := rs.Approve("_all", 3, sha, "test-cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(oneOptID, "Only one option?", "Save draft", "", 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "has one option") {
		t.Fatalf("SettleWithRule 1 option: got %v", err)
	}

	// Untyped ask with --rule 3 -> refused.
	untypedID, err := own.Add(Item{Text: "No type?", Options: opts}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(untypedID, "No type?", "Save draft", "", 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "has no --type") {
		t.Fatalf("SettleWithRule untyped: got %v", err)
	}

	// Active rule #3 settles the draft ask and records {id, sha256} on Decided and in R2 journal.
	settled, err := s.WithJournalDecider("claude", "opus").SettleWithRule(draftID, "Reply to Bob?", "Save draft", "", 3, noHandOn, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("SettleWithRule active rule #3: %v", err)
	}
	if settled.Decided == nil || settled.Decided.Rule == nil {
		t.Fatalf("expected Decided.Rule to be set: %+v", settled.Decided)
	}
	if settled.Decided.Rule.ID != 3 || settled.Decided.Rule.SHA256 != sha {
		t.Fatalf("Decided.Rule = %+v, want {ID:3 SHA256:%s}", settled.Decided.Rule, sha)
	}

	events, err := s.ReadJournal(now.Add(2 * time.Minute))
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	foundSettle := false
	for _, ev := range events {
		if ev.Type == "settle" && ev.Item == draftID {
			var dd decisionData
			if err := json.Unmarshal(ev.Data, &dd); err != nil {
				t.Fatalf("unmarshal settle data: %v", err)
			}
			if dd.Rule == nil || dd.Rule.ID != 3 || dd.Rule.SHA256 != sha {
				t.Fatalf("journal settle rule = %+v, want {ID:3 SHA256:%s}", dd.Rule, sha)
			}
			if dd.Snapshot.DecisionType == nil || *dd.Snapshot.DecisionType != "draft" {
				t.Fatalf("journal snapshot decision_type = %v, want draft", dd.Snapshot.DecisionType)
			}
			foundSettle = true
		}
	}
	if !foundSettle {
		t.Fatalf("no settle journal row found for draft item %d", draftID)
	}

	// Editing the rule file moves it to state "changed" -> refused immediately.
	draft2ID, err := own.Add(Item{Text: "Reply to Carol?", Options: opts, Type: "draft"}, now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "_all", "3.md"), []byte(ruleText+"\nExtra.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(draft2ID, "Reply to Carol?", "Save draft", "", 3, noHandOn, now.Add(4*time.Minute)); err == nil || !strings.Contains(err.Error(), "changed, not active") {
		t.Fatalf("SettleWithRule changed rule: got %v", err)
	}

	// Restoring and withdrawing rule #3 -> refused immediately.
	if err := os.WriteFile(filepath.Join(rulesDir, "_all", "3.md"), []byte(ruleText), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Withdraw("_all", 3, sha, "test-cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(draft2ID, "Reply to Carol?", "Save draft", "", 3, noHandOn, now.Add(5*time.Minute)); err == nil || !strings.Contains(err.Error(), "withdrawn, not active") {
		t.Fatalf("SettleWithRule withdrawn rule: got %v", err)
	}

	// Corrupt approvals.jsonl -> fails closed.
	if err := os.WriteFile(rs.ApprovalsPath, []byte("{corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(draft2ID, "Reply to Carol?", "Save draft", "", 3, noHandOn, now.Add(6*time.Minute)); err == nil || !errors.Is(err, rules.ErrApprovals) {
		t.Fatalf("SettleWithRule corrupt approvals: got %v, want ErrApprovals", err)
	}
}

func TestSettleWithRuleDailyDraftCap(t *testing.T) {
	s1, enable1 := botProjectFixture(t, "alpha")
	enable1(false)
	// Second project sharing the same XDG_STATE_HOME.
	s2 := Store{path: filepath.Join(filepath.Dir(s1.path), "default-boss-beta.json"), boss: "boss-beta"}

	rs, rulesDir := setupRulesStore(t)
	s1 = s1.WithRulesStore(rs)
	s2 = s2.WithRulesStore(rs)
	writeAndApproveRule(t, rs, rulesDir, "_all", "3.md", sampleDraftRuleText("draft"), true)

	own1 := s1.WithJournalActor("boss:boss-alpha", "cli")
	own2 := s2.WithJournalActor("boss:boss-beta", "cli")
	day1 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.Local)
	opts := []string{"Save draft | put in drafts (Recommended)", "Ask user | escalate"}
	noHandOn := func(Item) bool { return false }

	// Settle 3 on alpha and 2 on beta = 5 total today.
	for i := 0; i < 3; i++ {
		q := "Alpha draft " + string(rune('A'+i)) + "?"
		id, err := own1.Add(Item{Text: q, Options: opts, Type: "draft"}, day1.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s1.SettleWithRule(id, q, "Save draft", "", 3, noHandOn, day1.Add(time.Duration(i)*time.Minute+10*time.Second)); err != nil {
			t.Fatalf("alpha settle #%d: %v", i+1, err)
		}
	}
	for i := 0; i < 2; i++ {
		q := "Beta draft " + string(rune('A'+i)) + "?"
		id, err := own2.Add(Item{Text: q, Options: opts, Type: "draft"}, day1.Add(time.Duration(10+i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s2.SettleWithRule(id, q, "Save draft", "", 3, noHandOn, day1.Add(time.Duration(10+i)*time.Minute+10*time.Second)); err != nil {
			t.Fatalf("beta settle #%d: %v", i+1, err)
		}
	}

	// 6th draft on the same local day is refused across projects.
	id6, err := own1.Add(Item{Text: "Sixth draft?", Options: opts, Type: "draft"}, day1.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.SettleWithRule(id6, "Sixth draft?", "Save draft", "", 3, noHandOn, day1.Add(21*time.Minute)); err == nil || !strings.Contains(err.Error(), "daily limit of 5") {
		t.Fatalf("6th draft same day: got %v, want daily limit of 5", err)
	}

	// Next calendar day: allowed again!
	day2 := day1.Add(24 * time.Hour)
	if _, err := s1.SettleWithRule(id6, "Sixth draft?", "Save draft", "", 3, noHandOn, day2); err != nil {
		t.Fatalf("draft on next day: %v", err)
	}

	// Corrupt journal in another project -> fails closed when checking cap.
	id7, err := own1.Add(Item{Text: "Corrupt check?", Options: opts, Type: "draft"}, day2.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	betaEvents := filepath.Join(filepath.Dir(filepath.Dir(s1.path)), "openbot", "beta", "events.jsonl")
	if err := os.WriteFile(betaEvents, []byte("{broken json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.SettleWithRule(id7, "Corrupt check?", "Save draft", "", 3, noHandOn, day2.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "cannot verify daily draft rule limit") {
		t.Fatalf("corrupt journal check: got %v, want fail-closed error", err)
	}
}
