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
	if _, err := own.Decide(Item{Text: "Order?", Options: opts}, testReason("easy"), now); err == nil || !strings.Contains(err.Error(), "--type") {
		t.Fatalf("boss Decide without --type: got %v, want missing --type", err)
	}
	// Technical --decided with --type succeeds.
	for _, tech := range []string{"local_check", "work_order", "other"} {
		if _, err := own.Decide(Item{Text: "Tech " + tech + "?", Options: opts, Type: tech}, testReason("easy"), now); err != nil {
			t.Fatalf("boss Decide with --type %s: %v", tech, err)
		}
	}
	// Communication and preferences types are always refused on --decided.
	for _, restricted := range []string{"draft", "people", "taste"} {
		if _, err := own.Decide(Item{Text: "Restricted " + restricted + "?", Options: opts, Type: restricted}, testReason("easy"), now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "--decided cannot be used") {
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
	obvID, err := own.Add(Item{Text: "Obvious ask?", Options: opts, Type: "local_check", Obvious: "known"}, now)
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
		if _, err := s.Settle(tc.id, tc.text, "Save draft", testReason("looks safe"), noHandOn, now); err == nil || !strings.Contains(err.Error(), "cannot be settled without an approved active rule") {
			t.Fatalf("Settle(%s) without rule: got %v, want refusal", tc.kind, err)
		}
	}

	rule3Reason := DecisionReason{Knew: "draft checked against context", Why: "fits approved draft rule", Basis: "rule:3", Unless: "sender or facts differ"}

	// Missing rule #3 -> refused.
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", rule3Reason, 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("SettleWithRule missing rule: got %v", err)
	}

	// Waiting (unapproved) rule #3 -> refused.
	ruleText := sampleDraftRuleText("draft")
	sha := writeAndApproveRule(t, rs, rulesDir, "_all", "3.md", ruleText, false)
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", rule3Reason, 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "waiting, not active") {
		t.Fatalf("SettleWithRule waiting rule: got %v", err)
	}

	// Wrong scope (beta rule on alpha project) -> refused even when active.
	writeAndApproveRule(t, rs, rulesDir, "beta", "4.md", ruleText, true)
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", testReason("rule 4"), 4, noHandOn, now); err == nil || !strings.Contains(err.Error(), `applies to "beta", not project "alpha"`) {
		t.Fatalf("SettleWithRule wrong scope: got %v", err)
	}

	// Wrong type (work_order rule on draft ask) -> refused even when active.
	writeAndApproveRule(t, rs, rulesDir, "_all", "1.md", sampleDraftRuleText("work_order"), true)
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", testReason("rule 1"), 1, noHandOn, now); err == nil || !strings.Contains(err.Error(), `is for type "work_order", not "draft"`) {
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
	if _, err := s.SettleWithRule(oneOptID, "Only one option?", "Save draft", rule3Reason, 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "has one option") {
		t.Fatalf("SettleWithRule 1 option: got %v", err)
	}

	// Untyped ask with --rule 3 -> refused.
	untypedID, err := own.Add(Item{Text: "No type?", Options: opts}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(untypedID, "No type?", "Save draft", rule3Reason, 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "has no --type") {
		t.Fatalf("SettleWithRule untyped: got %v", err)
	}

	// Mismatched rule: basis -> refused.
	wrongBasis := rule3Reason
	wrongBasis.Basis = "rule:9"
	if _, err := s.SettleWithRule(draftID, "Reply to Bob?", "Save draft", wrongBasis, 3, noHandOn, now); err == nil || !strings.Contains(err.Error(), "must match --rule 3") {
		t.Fatalf("SettleWithRule mismatched basis rule: got %v", err)
	}

	// Active rule #3 settles the draft ask and records {id, sha256} on Decided and in R2 journal.
	settled, err := s.WithJournalDecider("claude", "opus").SettleWithRule(draftID, "Reply to Bob?", "Save draft", rule3Reason, 3, noHandOn, now.Add(time.Minute))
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
	if _, err := s.SettleWithRule(draft2ID, "Reply to Carol?", "Save draft", rule3Reason, 3, noHandOn, now.Add(4*time.Minute)); err == nil || !strings.Contains(err.Error(), "changed, not active") {
		t.Fatalf("SettleWithRule changed rule: got %v", err)
	}

	// Restoring and withdrawing rule #3 -> refused immediately.
	if err := os.WriteFile(filepath.Join(rulesDir, "_all", "3.md"), []byte(ruleText), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Withdraw("_all", 3, sha, "test-cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(draft2ID, "Reply to Carol?", "Save draft", rule3Reason, 3, noHandOn, now.Add(5*time.Minute)); err == nil || !strings.Contains(err.Error(), "withdrawn, not active") {
		t.Fatalf("SettleWithRule withdrawn rule: got %v", err)
	}

	// Corrupt approvals.jsonl -> fails closed.
	if err := os.WriteFile(rs.ApprovalsPath, []byte("{corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleWithRule(draft2ID, "Reply to Carol?", "Save draft", rule3Reason, 3, noHandOn, now.Add(6*time.Minute)); err == nil || !errors.Is(err, rules.ErrApprovals) {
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
		if _, err := s1.SettleWithRule(id, q, "Save draft", testReason("rule 3"), 3, noHandOn, day1.Add(time.Duration(i)*time.Minute+10*time.Second)); err != nil {
			t.Fatalf("alpha settle #%d: %v", i+1, err)
		}
	}
	for i := 0; i < 2; i++ {
		q := "Beta draft " + string(rune('A'+i)) + "?"
		id, err := own2.Add(Item{Text: q, Options: opts, Type: "draft"}, day1.Add(time.Duration(10+i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s2.SettleWithRule(id, q, "Save draft", testReason("rule 3"), 3, noHandOn, day1.Add(time.Duration(10+i)*time.Minute+10*time.Second)); err != nil {
			t.Fatalf("beta settle #%d: %v", i+1, err)
		}
	}

	// 6th draft on the same local day is refused across projects.
	id6, err := own1.Add(Item{Text: "Sixth draft?", Options: opts, Type: "draft"}, day1.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.SettleWithRule(id6, "Sixth draft?", "Save draft", testReason("rule 3"), 3, noHandOn, day1.Add(21*time.Minute)); err == nil || !strings.Contains(err.Error(), "daily limit of 5") {
		t.Fatalf("6th draft same day: got %v, want daily limit of 5", err)
	}

	// Next calendar day: allowed again!
	day2 := day1.Add(24 * time.Hour)
	if _, err := s1.SettleWithRule(id6, "Sixth draft?", "Save draft", testReason("rule 3"), 3, noHandOn, day2); err != nil {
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
	if _, err := s1.SettleWithRule(id7, "Corrupt check?", "Save draft", testReason("rule 3"), 3, noHandOn, day2.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "cannot verify daily draft rule limit") {
		t.Fatalf("corrupt journal check: got %v, want fail-closed error", err)
	}
}

func TestSettleWithRuleFailsClosedWhenJournalSkipped(t *testing.T) {
	noHandOn := func(Item) bool { return false }
	opts := []string{"Save draft | put in drafts (Recommended)", "Ask user | escalate"}
	now := time.Date(2026, 12, 9, 11, 0, 0, 0, time.Local)

	t.Run("project alias refuses rule settle and keeps item open", func(t *testing.T) {
		s, enable := botProjectFixture(t, "alpha")
		enable(false)
		// Configure a case-colliding alias ("alpha" and "Alpha") in projects.toml.
		cfgDir := os.Getenv("XDG_CONFIG_HOME")
		cfgPath := filepath.Join(cfgDir, "dev", "projects.toml")
		if err := os.WriteFile(cfgPath, []byte(
			"[[project]]\nname = 'alpha'\npath = '/tmp/alpha'\n"+
				"[[project]]\nname = 'Alpha'\npath = '/tmp/Alpha'\n",
		), 0o600); err != nil {
			t.Fatal(err)
		}

		rs, rulesDir := setupRulesStore(t)
		s = s.WithRulesStore(rs)
		writeAndApproveRule(t, rs, rulesDir, "_all", "3.md", sampleDraftRuleText("draft"), true)

		own := s.WithJournalActor("boss:boss-alpha", "cli")
		id, err := own.Add(Item{Text: "Alias draft?", Options: opts, Type: "draft"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SettleWithRule(id, "Alias draft?", "Save draft", testReason("rule 3"), 3, noHandOn, now.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "shares journal directory") {
			t.Fatalf("SettleWithRule with project alias: got %v, want shares journal directory refusal", err)
		}
		l, err := s.Read(now.Add(2 * time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Items) != 1 || l.Items[0].Done {
			t.Fatalf("item must remain open after refused rule settle: %+v", l.Items)
		}
	})

	t.Run("other tmux server ErrSource refuses rule settle and keeps item open", func(t *testing.T) {
		s1, enable := botProjectFixture(t, "alpha")
		enable(false)
		rs, rulesDir := setupRulesStore(t)
		writeAndApproveRule(t, rs, rulesDir, "_all", "3.md", sampleDraftRuleText("draft"), true)

		// Server 1 binds openbot/alpha/source by writing an item.
		if _, err := s1.WithJournalActor("boss:boss-alpha", "cli").Add(Item{Text: "Server 1 ask?", Options: opts, Type: "draft"}, now); err != nil {
			t.Fatal(err)
		}

		// Server 2's list for the same project hits openbot.ErrSource.
		s2, err := BotStore("alpha", "/tmp/other-socket")
		if err != nil {
			t.Fatal(err)
		}
		s2 = s2.WithRulesStore(rs)
		id2, err := s2.WithJournalActor("boss:boss-alpha", "cli").Add(Item{Text: "Server 2 draft?", Options: opts, Type: "draft"}, now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s2.SettleWithRule(id2, "Server 2 draft?", "Save draft", testReason("rule 3"), 3, noHandOn, now.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "decision journal unavailable") {
			t.Fatalf("SettleWithRule with ErrSource: got %v, want decision journal unavailable refusal", err)
		}
		l, err := s2.Read(now.Add(3 * time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Items) != 1 || l.Items[0].Done {
			t.Fatalf("item must remain open after ErrSource refusal: %+v", l.Items)
		}
	})

	t.Run("read-only events.jsonl refuses rule settle before committing list", func(t *testing.T) {
		s, enable := botProjectFixture(t, "alpha")
		enable(false)
		rs, rulesDir := setupRulesStore(t)
		s = s.WithRulesStore(rs)
		writeAndApproveRule(t, rs, rulesDir, "_all", "3.md", sampleDraftRuleText("draft"), true)

		own := s.WithJournalActor("boss:boss-alpha", "cli")
		id, err := own.Add(Item{Text: "Read-only draft?", Options: opts, Type: "draft"}, now)
		if err != nil {
			t.Fatal(err)
		}
		eventsPath := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", "alpha", "events.jsonl")
		if err := os.Chmod(eventsPath, 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(eventsPath, 0o600) })

		if _, err := s.SettleWithRule(id, "Read-only draft?", "Save draft", testReason("rule 3"), 3, noHandOn, now.Add(time.Minute)); err == nil || (!strings.Contains(err.Error(), "not writable") && !strings.Contains(err.Error(), "permission denied")) {
			t.Fatalf("SettleWithRule with read-only journal: got %v, want write/permission refusal", err)
		}
		l, err := s.Read(now.Add(2 * time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Items) != 1 || l.Items[0].Done {
			t.Fatalf("item must remain open after read-only journal refusal: %+v", l.Items)
		}
	})
}

func TestObviousAndManagerSettleRequireTechnicalTypeOnBossLists(t *testing.T) {
	s, enable := botProjectFixture(t, "alpha")
	enable(false)
	own := s.WithJournalActor("boss:boss-alpha", "cli")
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	opts := []string{"Run (Recommended)", "Skip"}
	noHandOn := func(Item) bool { return false }

	// Boss --obvious without --type is refused on bot=false projects.
	if _, err := own.Add(Item{Text: "Untyped obvious?", Options: opts, Obvious: "easy"}, now); err == nil || !strings.Contains(err.Error(), "--obvious needs --type") {
		t.Fatalf("Add --obvious without --type: got %v, want --obvious needs --type", err)
	}
	// ReplaceAsk adding --obvious to an untyped ask is refused.
	untypedID, err := own.Add(Item{Text: "Untyped ask?", Options: opts}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := own.ReplaceAsk(untypedID, Item{Obvious: "easy"}, now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "--obvious needs --type") {
		t.Fatalf("ReplaceAsk --obvious on untyped ask: got %v, want --obvious needs --type", err)
	}
	// Manager Settle without --rule on an untyped boss ask is refused (closes --why bypass).
	if _, err := s.Settle(untypedID, "Untyped ask?", "Run", testReason("cheap"), noHandOn, now.Add(2*time.Second)); err == nil || !strings.Contains(err.Error(), "has no --type") {
		t.Fatalf("Settle untyped ask with --why: got %v, want has no --type refusal", err)
	}
	// Even a legacy untyped ask with Obvious already set cannot be settled without a technical --type.
	legacyID, err := s.Add(Item{Text: "Legacy obvious?", Options: opts, Obvious: "old"}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settle(legacyID, "Legacy obvious?", "Run", testReason("old"), noHandOn, now.Add(4*time.Second)); err == nil || !strings.Contains(err.Error(), "has no --type") {
		t.Fatalf("Settle legacy untyped obvious ask: got %v, want has no --type refusal", err)
	}

	// With a technical --type, both --obvious and manager Settle succeed.
	typedID, err := own.Add(Item{Text: "Typed obvious?", Options: opts, Type: "local_check", Obvious: "known flake"}, now.Add(5*time.Second))
	if err != nil {
		t.Fatalf("Add --obvious with technical type: %v", err)
	}
	if _, err := s.Settle(typedID, "Typed obvious?", "Run", testReason("known flake"), noHandOn, now.Add(6*time.Second)); err != nil {
		t.Fatalf("Settle typed obvious ask: %v", err)
	}
}
