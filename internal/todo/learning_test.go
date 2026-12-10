package todo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/rules"
)

func sampleCustomKindDoc(kindName, projects string) string {
	return "---\n" +
		"kind: " + kindName + "\n" +
		"projects: " + projects + "\n" +
		"---\n" +
		"# " + kindName + "\n" +
		"Niestandardowy rodzaj pytań.\n\n" +
		"## Co obejmuje\nPowtarzalne decyzje tego rodzaju.\n\n" +
		"## Czego nie obejmuje\nKroków nieodwracalnych i spraw z listy zawsze u Ciebie.\n\n" +
		"## Z jakich decyzji powstał\nPięć kolejnych decyzji użytkownika.\n"
}

func writeAndApproveKind(t *testing.T, rs *rules.Store, rulesDir, kindName, projects string, approve bool) string {
	t.Helper()
	dir := filepath.Join(rulesDir, rules.KindsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	doc := sampleCustomKindDoc(kindName, projects)
	if err := os.WriteFile(filepath.Join(dir, kindName+".md"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	sha := rules.SHA256Hex([]byte(doc))
	if approve {
		if _, err := rs.ApproveKind(kindName, sha, "test-cli"); err != nil {
			t.Fatal(err)
		}
	}
	return sha
}

func TestStreakEvidenceMixedAnswersAndAgreeRatings(t *testing.T) {
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	opts := []DecisionOption{
		{Label: "Retry CI", Recommended: true},
		{Label: "Debug first"},
	}

	makeAnswer := func(seq uint64, offset time.Duration, pick string) DecisionRecord {
		return DecisionRecord{
			Project: "alpha", Seq: seq, At: base.Add(offset),
			Kind: "answer", Who: "user", Type: "local_check",
			Question: fmt.Sprintf("Retry #%d?", seq), Options: opts, Pick: pick,
		}
	}
	makeDecision := func(seq uint64, offset time.Duration, pick string, rating *DecisionRating, ov *DecisionOverrule) DecisionRecord {
		return DecisionRecord{
			Project: "alpha", Seq: seq, At: base.Add(offset),
			Kind: "decision", Who: "manager", Type: "local_check",
			Question: fmt.Sprintf("Retry #%d?", seq), Options: opts, Pick: pick,
			Rating: rating, Overrule: ov,
		}
	}

	// Build a timeline with:
	// 1: user answer (recommended)
	// 2: decision rated agree
	// 3: decision rated disagree -> RESETS!
	// 4: user answer (recommended) -> 1
	// 5: decision unrated -> SKIPPED (stays 1)
	// 6: decision rated agree -> 2
	// 7: user answer (recommended) -> 3
	// 8: decision unrated -> SKIPPED (stays 3)
	// 9: decision rated agree -> 4
	// 10: user answer (recommended) -> 5 (MET: 3 user answers + 2 agree ratings)
	records := []DecisionRecord{
		// Deliberately pass newest-first (as BuildDecisionRecords returns) to verify chronological sorting.
		makeAnswer(10, 10*time.Minute, "Retry CI"),
		makeDecision(9, 9*time.Minute, "Retry CI", &DecisionRating{Verdict: "agree"}, nil),
		makeDecision(8, 8*time.Minute, "Retry CI", nil, nil),
		makeAnswer(7, 7*time.Minute, "Retry CI"),
		makeDecision(6, 6*time.Minute, "Retry CI", &DecisionRating{Verdict: "agree"}, nil),
		makeDecision(5, 5*time.Minute, "Retry CI", nil, nil),
		makeAnswer(4, 4*time.Minute, "Retry CI"),
		makeDecision(3, 3*time.Minute, "Retry CI", &DecisionRating{Verdict: "disagree", WhyNot: "real failure"}, nil),
		makeDecision(2, 2*time.Minute, "Retry CI", &DecisionRating{Verdict: "agree"}, nil),
		makeAnswer(1, 1*time.Minute, "Retry CI"),
	}

	rep := EvaluateStreak(records, StreakOptions{Project: "alpha", Type: "local_check"})
	if !rep.Met || rep.Total != 5 || rep.UserAnswers != 3 || rep.AgreeRatings != 2 || rep.SkippedUnrated != 2 {
		t.Fatalf("unexpected streak report: %+v", rep)
	}
	if got := rep.Breakdown(); got != "5/5 (3 user answers + 2 agree ratings)" {
		t.Errorf("Breakdown() = %q, want 5/5 (3 user answers + 2 agree ratings)", got)
	}
	if rep.LastReset == nil || rep.LastReset.Seq != 3 || rep.LastReset.Reason != "disagree" {
		t.Fatalf("LastReset = %+v, want seq=3 reason=disagree", rep.LastReset)
	}

	// Overrule at the end resets the entire streak to 0.
	withOverrule := append(records, makeDecision(11, 11*time.Minute, "Retry CI",
		&DecisionRating{Verdict: "disagree", Derived: true},
		&DecisionOverrule{Seq: 12, At: base.Add(12 * time.Minute), Pick: "Debug first"}))
	repOver := EvaluateStreak(withOverrule, StreakOptions{Project: "alpha", Type: "local_check"})
	if repOver.Met || repOver.Total != 0 || repOver.UserAnswers != 0 || repOver.AgreeRatings != 0 {
		t.Fatalf("overrule did not reset streak: %+v", repOver)
	}
	if repOver.LastReset == nil || repOver.LastReset.Reason != "overrule" {
		t.Fatalf("overrule LastReset = %+v", repOver.LastReset)
	}

	// Different pick (user chose non-recommended option) resets the streak to 0.
	withDiffPick := append(records, makeAnswer(11, 11*time.Minute, "Debug first"))
	repDiff := EvaluateStreak(withDiffPick, StreakOptions{Project: "alpha", Type: "local_check"})
	if repDiff.Met || repDiff.Total != 0 || repDiff.LastReset == nil || repDiff.LastReset.Reason != "different_pick" {
		t.Fatalf("different pick did not reset streak: %+v", repDiff)
	}

	// Unrated decisions alone never satisfy the streak.
	onlyUnrated := []DecisionRecord{
		makeDecision(1, 1*time.Minute, "Retry CI", nil, nil),
		makeDecision(2, 2*time.Minute, "Retry CI", nil, nil),
		makeDecision(3, 3*time.Minute, "Retry CI", nil, nil),
		makeDecision(4, 4*time.Minute, "Retry CI", nil, nil),
		makeDecision(5, 5*time.Minute, "Retry CI", nil, nil),
	}
	repUnrated := EvaluateStreak(onlyUnrated, StreakOptions{})
	if repUnrated.Met || repUnrated.Total != 0 || repUnrated.SkippedUnrated != 5 {
		t.Fatalf("unrated decisions should not count: %+v", repUnrated)
	}

	// VerifyEvidenceRefs resolves exact refs and rejects missing/duplicate refs.
	refs := []DecisionRef{
		{Project: "alpha", Seq: 4},
		{Project: "alpha", Seq: 6},
		{Project: "alpha", Seq: 7},
		{Project: "alpha", Seq: 9},
		{Project: "alpha", Seq: 10},
	}
	repRefs, err := VerifyEvidenceRefs(records, refs, StreakOptions{Project: "alpha", Type: "local_check"})
	if err != nil || !repRefs.Met || repRefs.UserAnswers != 3 || repRefs.AgreeRatings != 2 {
		t.Fatalf("VerifyEvidenceRefs = (%+v, %v), want met 3+2", repRefs, err)
	}
	if _, err := VerifyEvidenceRefs(records, append(refs, DecisionRef{Project: "alpha", Seq: 999}), StreakOptions{}); err == nil {
		t.Fatal("VerifyEvidenceRefs should fail on missing ref")
	}
	if _, err := VerifyEvidenceRefs(records, []DecisionRef{{Project: "alpha", Seq: 4}, {Project: "alpha", Seq: 4}}, StreakOptions{}); err == nil {
		t.Fatal("VerifyEvidenceRefs should fail on duplicate ref")
	}
}

func TestRulePauseImmediateOnDisagreeAndOverrule(t *testing.T) {
	noHandOn := func(Item) bool { return false }
	opts := []string{"Save draft | to drafts (Recommended)", "Ask user | escalate"}

	t.Run("disagree rating immediately pauses rule and blocks next settle", func(t *testing.T) {
		s, enable := botProjectFixture(t, "alpha")
		enable(false)
		rs, rulesDir := setupRulesStore(t)
		now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
		rs.Now = func() time.Time { return now }
		s = s.WithRulesStore(rs)
		own := s.WithJournalActor("boss:boss-alpha", "cli")

		writeAndApproveRule(t, rs, rulesDir, "alpha", "3.md", sampleDraftRuleText("draft"), true)

		id1, err := own.Add(Item{Text: "Draft 1?", Options: opts, Type: "draft"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SettleWithRule(id1, "Draft 1?", "Save draft", testReason("rule 3"), 3, noHandOn, now.Add(time.Minute)); err != nil {
			t.Fatalf("SettleWithRule #1: %v", err)
		}

		// Find settle seq in journal.
		recs, err := s.ReadDecisions(DecisionReadOptions{}, now.Add(2*time.Minute))
		if err != nil || len(recs) != 1 {
			t.Fatalf("ReadDecisions: recs=%+v err=%v", recs, err)
		}
		settleSeq := recs[0].Seq

		// User rates disagree -> rule #3 is immediately paused.
		now = now.Add(3 * time.Minute)
		if _, err := s.Rate(settleSeq, "disagree", "Too informal for this client", "", "cli", nil, now); err != nil {
			t.Fatalf("Rate disagree: %v", err)
		}
		found, err := rs.Find(3)
		if err != nil || len(found) != 1 || found[0].State != rules.StatePaused {
			t.Fatalf("rule #3 after disagree = (%+v, %v), want StatePaused", found, err)
		}
		if found[0].PausedReason != "Too informal for this client" || found[0].PausedDecision != fmt.Sprintf("alpha:%d", settleSeq) {
			t.Fatalf("paused metadata = %+v", found[0])
		}

		// Next settle with rule #3 MUST be refused.
		id2, err := own.Add(Item{Text: "Draft 2?", Options: opts, Type: "draft"}, now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SettleWithRule(id2, "Draft 2?", "Save draft", testReason("rule 3"), 3, noHandOn, now.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "paused") {
			t.Fatalf("SettleWithRule on paused rule: got %v, want paused refusal", err)
		}
	})

	t.Run("overrule immediately pauses rule and blocks next settle", func(t *testing.T) {
		s, enable := botProjectFixture(t, "alpha")
		enable(false)
		rs, rulesDir := setupRulesStore(t)
		now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
		rs.Now = func() time.Time { return now }
		s = s.WithRulesStore(rs)
		own := s.WithJournalActor("boss:boss-alpha", "cli")

		writeAndApproveRule(t, rs, rulesDir, "alpha", "4.md", sampleDraftRuleText("draft"), true)

		id1, err := own.Add(Item{Text: "Draft overrule?", Options: opts, Type: "draft"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SettleWithRule(id1, "Draft overrule?", "Save draft", testReason("rule 4"), 4, noHandOn, now.Add(time.Minute)); err != nil {
			t.Fatalf("SettleWithRule #1: %v", err)
		}

		now = now.Add(2 * time.Minute)
		if _, _, err := s.WithReason("Should ask me first").Overrule(id1, "Draft overrule?", "Ask user", "cli", now); err != nil {
			t.Fatalf("Overrule: %v", err)
		}
		found, err := rs.Find(4)
		if err != nil || len(found) != 1 || found[0].State != rules.StatePaused {
			t.Fatalf("rule #4 after overrule = (%+v, %v), want StatePaused", found, err)
		}
		if found[0].PausedReason != "Should ask me first" {
			t.Fatalf("rule #4 paused reason = %q, want overrule reason", found[0].PausedReason)
		}

		id2, err := own.Add(Item{Text: "Draft after overrule?", Options: opts, Type: "draft"}, now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SettleWithRule(id2, "Draft after overrule?", "Save draft", testReason("rule 4"), 4, noHandOn, now.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "paused") {
			t.Fatalf("SettleWithRule after overrule: got %v, want paused refusal", err)
		}
	})
}

func TestCustomKindGuardrailsAndDailyCapOf5(t *testing.T) {
	noHandOn := func(Item) bool { return false }
	opts := []string{"Retry | rerun workflow (Recommended)", "Investigate | open logs"}
	day1 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.Local)

	sAlpha, enableAlpha := botProjectFixture(t, "alpha")
	enableAlpha(false)
	sBeta, err := BotStore("beta", "")
	if err != nil {
		t.Fatal(err)
	}
	rs, rulesDir := setupRulesStore(t)
	rs.Now = func() time.Time { return day1 }

	sAlpha = sAlpha.WithRulesStore(rs)
	sBeta = sBeta.WithRulesStore(rs)
	ownAlpha := sAlpha.WithJournalActor("boss:boss-alpha", "cli")
	ownBeta := sBeta.WithJournalActor("boss:boss-beta", "cli")

	// Unapproved custom kind "ci_retry" (scoped to alpha) cannot be used on ask --type yet.
	writeAndApproveKind(t, rs, rulesDir, "ci_retry", "alpha", false)
	if _, err := ownAlpha.Add(Item{Text: "Retry CI?", Options: opts, Type: "ci_retry"}, day1); err == nil || !strings.Contains(err.Error(), "not active") {
		t.Fatalf("Add with unapproved custom kind: got %v, want not active error", err)
	}

	// Approve custom kind "ci_retry" for alpha only.
	writeAndApproveKind(t, rs, rulesDir, "ci_retry", "alpha", true)

	// Project scope guardrail: beta boss cannot use alpha-only custom kind.
	if _, err := ownBeta.Add(Item{Text: "Beta retry?", Options: opts, Type: "ci_retry"}, day1); err == nil || !strings.Contains(err.Error(), "not project") {
		t.Fatalf("beta Add with alpha-only custom kind: got %v, want project scope error", err)
	}

	// Manager-first guardrail: alpha boss cannot --decided or --obvious a custom kind.
	if _, err := ownAlpha.Decide(Item{Text: "Self decide?", Options: opts, Type: "ci_retry"}, testReason("easy"), day1); !errors.As(err, new(Refused)) {
		t.Fatalf("boss Decide on custom kind: got %v, want Refused", err)
	}
	if _, err := ownAlpha.Add(Item{Text: "Obvious retry?", Options: opts, Type: "ci_retry", Obvious: "timeout"}, day1); !errors.As(err, new(Refused)) {
		t.Fatalf("boss Add --obvious on custom kind: got %v, want Refused", err)
	}

	// Alpha boss submits plain open ask with custom kind.
	id0, err := ownAlpha.Add(Item{Text: "Retry #0?", Options: opts, Type: "ci_retry"}, day1)
	if err != nil {
		t.Fatalf("alpha Add custom kind: %v", err)
	}

	// Manager cannot settle custom kind without an approved active --rule.
	if _, err := sAlpha.Settle(id0, "Retry #0?", "Retry", testReason("looks fine"), noHandOn, day1.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "cannot be settled without an approved active rule") {
		t.Fatalf("Settle custom kind without --rule: got %v, want refusal", err)
	}

	// Single-option ask or ask with 0/2 recommended options is refused.
	singleID, err := ownAlpha.Add(Item{Text: "Only one?", Options: []string{"Retry | only option (Recommended)"}, Type: "ci_retry"}, day1)
	if err != nil {
		t.Fatal(err)
	}
	writeAndApproveRule(t, rs, rulesDir, "alpha", "10.md", sampleDraftRuleText("ci_retry"), true)
	if _, err := sAlpha.SettleWithRule(singleID, "Only one?", "Retry", testReason("rule 10"), 10, noHandOn, day1.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "one option") {
		t.Fatalf("SettleWithRule single option: got %v, want one-option refusal", err)
	}

	// Hard refusal of forbidden kinds on SettleWithRule.
	for _, forbidden := range []string{"people", "money", "access_secrets", "irreversible", "new_scope", "taste", "permission", "other"} {
		fid, err := ownAlpha.Add(Item{Text: "Forbidden " + forbidden + "?", Options: opts, Type: forbidden}, day1)
		if err != nil {
			t.Fatalf("Add %s: %v", forbidden, err)
		}
		if _, err := sAlpha.SettleWithRule(fid, "Forbidden "+forbidden+"?", "Retry", testReason("rule 10"), 10, noHandOn, day1.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "forbidden") {
			t.Fatalf("SettleWithRule on forbidden %s: got %v, want forbidden refusal", forbidden, err)
		}
	}

	// Daily cap of 5 decisions/day per custom kind: 5 succeed, 6th is refused!
	for i := 1; i <= MaxDailyCustomKindDecisions; i++ {
		q := fmt.Sprintf("Retry #%d?", i)
		id, err := ownAlpha.Add(Item{Text: q, Options: opts, Type: "ci_retry"}, day1.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatalf("Add #%d: %v", i, err)
		}
		if _, err := sAlpha.SettleWithRule(id, q, "Retry", testReason("rule 10"), 10, noHandOn, day1.Add(time.Duration(i)*time.Minute+10*time.Second)); err != nil {
			t.Fatalf("SettleWithRule #%d: %v", i, err)
		}
	}
	id6, err := ownAlpha.Add(Item{Text: "Retry #6?", Options: opts, Type: "ci_retry"}, day1.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sAlpha.SettleWithRule(id6, "Retry #6?", "Retry", testReason("rule 10"), 10, noHandOn, day1.Add(21*time.Minute)); err == nil || !strings.Contains(err.Error(), "daily limit of 5") {
		t.Fatalf("6th custom kind settle: got %v, want daily limit of 5 error", err)
	}

	// Next calendar day: allowed again!
	day2 := day1.Add(24 * time.Hour)
	if _, err := sAlpha.SettleWithRule(id6, "Retry #6?", "Retry", testReason("rule 10"), 10, noHandOn, day2); err != nil {
		t.Fatalf("SettleWithRule on day2: %v", err)
	}

	// DisableKind stops rule #10 immediately -> next settle refused.
	if _, stopped, err := rs.DisableKind("ci_retry", "cli"); err != nil || len(stopped) != 1 || stopped[0].Number != 10 {
		t.Fatalf("DisableKind = (stopped=%+v, err=%v)", stopped, err)
	}
	if _, err := sAlpha.SettleWithRule(id0, "Retry #0?", "Retry", testReason("rule 10"), 10, noHandOn, day2.Add(time.Minute)); err == nil {
		t.Fatal("SettleWithRule after DisableKind should be refused")
	}
}
