package rules

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validKindText(kindName, projects, name, extra string) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("kind: " + kindName + "\n")
	b.WriteString("projects: " + projects + "\n")
	b.WriteString("---\n")
	b.WriteString("# " + name + "\n")
	b.WriteString("Opis nowego rodzaju pytań.\n")
	for i, sec := range KindSections {
		b.WriteString("\n## " + sec + "\n")
		if i == 0 && extra != "" {
			b.WriteString(extra + "\n")
		} else {
			b.WriteString("Treść sekcji: " + sec + ".\n")
		}
	}
	return b.String()
}

func writeKindFile(t *testing.T, rulesDir, filename, content string) string {
	t.Helper()
	dir := filepath.Join(rulesDir, KindsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, filename)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newClockStore(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	store := newTestStore(t)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return now }
	return store, &now
}

func validRuleText(ruleType, name, extra string) string {
	var overrides map[string]string
	if extra != "" {
		overrides = map[string]string{Sections[0]: extra}
	}
	return makeValidRule(ruleType, PickRecommended, name, "Jedno zdanie o tym, co rozstrzyga reguła.", overrides)
}

func TestRulePauseAndReapproveLifecycle(t *testing.T) {
	store, now := newClockStore(t)
	v1 := validRuleText("work_order", "Kolejność prac", "Wersja pierwsza.")
	v2 := validRuleText("work_order", "Kolejność prac", "Wersja zawężona.")
	path := writeRuleFile(t, store.Dir, "alpha", "1.md", v1)
	sha1 := SHA256Hex([]byte(v1))

	if _, err := store.Approve("alpha", 1, sha1, "cli"); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	// Pause immediately makes rule StatePaused and not Usable.
	*now = now.Add(time.Minute)
	rec, paused, err := store.PauseByNumber(1, sha1, "rating", "Nie powtarzać przy flaky CI", "alpha:12")
	if err != nil || !paused {
		t.Fatalf("PauseByNumber = (%+v, %v, %v), want paused=true", rec, paused, err)
	}
	if rec.Action != ActionPause || rec.Reason != "Nie powtarzać przy flaky CI" || rec.DecisionRef != "alpha:12" {
		t.Fatalf("unexpected pause record: %+v", rec)
	}

	// Idempotent: pausing again when already paused is a no-op.
	if _, pausedAgain, err := store.PauseByNumber(1, sha1, "rating", "dup", "alpha:13"); err != nil || pausedAgain {
		t.Fatalf("second PauseByNumber = (%v, %v), want (false, nil)", pausedAgain, err)
	}

	list, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(list) != 1 || list[0].State != StatePaused || list[0].Usable() {
		t.Fatalf("after pause: got %+v, want StatePaused and Usable=false", list)
	}
	if list[0].PausedReason != "Nie powtarzać przy flaky CI" || list[0].PausedDecision != "alpha:12" {
		t.Fatalf("paused metadata lost: %+v", list[0])
	}

	// Editing the file on disk while paused transitions to StateChanged while preserving PausedReason.
	if err := os.WriteFile(path, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err = store.Load()
	if err != nil {
		t.Fatalf("Load after edit: %v", err)
	}
	if list[0].State != StateChanged || list[0].Usable() || list[0].PausedReason != "Nie powtarzać przy flaky CI" {
		t.Fatalf("after edit while paused: %+v", list[0])
	}

	// Re-approving v2 makes it active again and clears paused state.
	*now = now.Add(time.Minute)
	if _, err := store.Approve("alpha", 1, SHA256Hex([]byte(v2)), "cli"); err != nil {
		t.Fatalf("re-approve v2: %v", err)
	}
	list, err = store.Load()
	if err != nil {
		t.Fatalf("Load after re-approve: %v", err)
	}
	if list[0].State != StateActive || !list[0].Usable() || list[0].PausedAt != nil {
		t.Fatalf("after re-approve: %+v", list[0])
	}

	// Pause with stale sha1 does NOT pause newly approved v2.
	if _, pausedStale, err := store.PauseByNumber(1, sha1, "rating", "old v1", "alpha:10"); err != nil || pausedStale {
		t.Fatalf("stale sha pause = (%v, %v), want (false, nil)", pausedStale, err)
	}
}

func TestRevisionProposalNarrowAndBroadenGates(t *testing.T) {
	store, now := newClockStore(t)
	v1 := validRuleText("work_order", "Kolejność prac", "Działa dla wszystkich kroków.")
	vNarrow := validRuleText("work_order", "Kolejność prac", "Działa tylko dla kroków bez migracji.")
	vBroad := validRuleText("work_order", "Kolejność prac", "Działa dla kroków i lekkich migracji.")
	writeRuleFile(t, store.Dir, "alpha", "1.md", v1)
	sha1 := SHA256Hex([]byte(v1))

	if _, err := store.Approve("alpha", 1, sha1, "cli"); err != nil {
		t.Fatalf("Approve v1: %v", err)
	}

	// Narrowing without a disagree/overrule ref or pause MUST be refused.
	if _, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionNarrow,
		ProposedText: vNarrow,
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("narrow without disagree ref: got %v, want ErrInvalid", err)
	}

	// Broadening with < 5 cases MUST be refused.
	if _, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionBroaden,
		ProposedText: vBroad,
		Evidence:     &EvidenceSummary{Total: 4, UserAnswers: 2, AgreeRatings: 2},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("broaden with 4 cases: got %v, want ErrInvalid", err)
	}

	// Pause rule #1 from 1 disagree rating -> narrow proposal automatically inherits pause ref & reason.
	*now = now.Add(time.Minute)
	if _, err := store.Pause("alpha", 1, sha1, "rating", "Migracje wymagają mojej zgody", "alpha:21"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	prop, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionNarrow,
		ProposedText: vNarrow,
		ProposedBy:   "manager",
	})
	if err != nil {
		t.Fatalf("ProposeRevision narrow: %v", err)
	}
	if prop.DecisionRef != "alpha:21" || prop.WhyNot != "Migracje wymagają mojej zgody" {
		t.Fatalf("narrow proposal metadata = %+v", prop)
	}

	// Crucial guardrail: rule remains PAUSED (inactive!) until explicit user approval.
	list, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if list[0].State != StatePaused || list[0].Usable() {
		t.Fatalf("rule must stay paused while proposal is pending: %+v", list[0])
	}
	if list[0].Proposal == nil || list[0].Proposal.ProposedSHA256 != SHA256Hex([]byte(vNarrow)) {
		t.Fatalf("proposal not attached on Load: %+v", list[0].Proposal)
	}

	// Proposing identical text or swapping rule type is refused.
	if _, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionNarrow,
		ProposedText: v1,
		DecisionRef:  "alpha:21",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no-op proposal: got %v, want ErrInvalid", err)
	}
	if _, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionNarrow,
		ProposedText: validRuleText("draft", "Kolejność prac", "Inny typ."),
		DecisionRef:  "alpha:21",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("type-swap proposal: got %v, want ErrInvalid", err)
	}

	// ApproveProposal with wrong SHA fails with ErrChanged.
	if _, err := store.ApproveProposal("alpha", 1, sha1, "cli"); !errors.Is(err, ErrChanged) {
		t.Fatalf("ApproveProposal wrong sha: got %v, want ErrChanged", err)
	}

	// A rule file edited after the proposal was staged is not overwritten.
	vUser := validRuleText("work_order", "Kolejność prac", "Edycja użytkownika.")
	writeRuleFile(t, store.Dir, "alpha", "1.md", vUser)
	if _, err := store.ApproveProposal("alpha", 1, SHA256Hex([]byte(vNarrow)), "cli"); !errors.Is(err, ErrChanged) {
		t.Fatalf("ApproveProposal over edited rule: got %v, want ErrChanged", err)
	}
	if got, err := os.ReadFile(filepath.Join(store.Dir, "alpha", "1.md")); err != nil || string(got) != vUser {
		t.Fatalf("user edit overwritten: %q, %v", got, err)
	}
	// An unapproved edit on disk refuses a new proposal instead of being overwritten later.
	if _, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionNarrow,
		ProposedText: vNarrow,
		DecisionRef:  "alpha:21",
	}); !errors.Is(err, ErrChanged) {
		t.Fatalf("propose over unapproved edit: got %v, want ErrChanged", err)
	}
	writeRuleFile(t, store.Dir, "alpha", "1.md", v1)

	// ApproveProposal with exact SHA atomically updates file on disk, approves rule, and clears proposal.
	*now = now.Add(time.Minute)
	if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	list, err = store.Load()
	if err != nil {
		t.Fatalf("Load after ApproveProposal: %v", err)
	}
	if list[0].State != StateActive || !list[0].Usable() || list[0].Proposal != nil || list[0].Text != vNarrow {
		t.Fatalf("after ApproveProposal: %+v", list[0])
	}

	// Broadening with 5 mixed cases (3 user answers + 2 agree ratings) succeeds, keeps vNarrow active until approved.
	*now = now.Add(time.Minute)
	bProp, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionBroaden,
		ProposedText: vBroad,
		ProposedBy:   "manager",
		Evidence: &EvidenceSummary{
			Total:        5,
			UserAnswers:  3,
			AgreeRatings: 2,
			Refs:         []string{"alpha:1", "alpha:2", "alpha:3", "alpha:4", "alpha:5"},
		},
	})
	if err != nil {
		t.Fatalf("ProposeRevision broaden: %v", err)
	}
	list, err = store.Load()
	if err != nil {
		t.Fatalf("Load with broaden proposal: %v", err)
	}
	if list[0].Text != vNarrow || list[0].Proposal == nil || list[0].Proposal.Direction != DirectionBroaden {
		t.Fatalf("active rule text must stay vNarrow until broaden approved: %+v", list[0])
	}
	if err := store.DiscardProposal("alpha", 1); err != nil {
		t.Fatalf("DiscardProposal: %v", err)
	}
	list, err = store.Load()
	if err != nil {
		t.Fatalf("Load after discard: %v", err)
	}
	if list[0].Proposal != nil || bProp.ProposedSHA256 == "" {
		t.Fatalf("proposal should be cleared after DiscardProposal: %+v", list[0].Proposal)
	}
}

func TestCustomKindsLifecycleAndGuardrails(t *testing.T) {
	store, now := newClockStore(t)

	// Hard refusal of every always-user kind and generic "other"/"inne" plus built-in kinds.
	for _, forbidden := range []string{"people", "money", "access_secrets", "irreversible", "new_scope", "taste", "permission", "other", "inne"} {
		if err := ValidateKindName(forbidden); !errors.Is(err, ErrKindForbidden) {
			t.Errorf("ValidateKindName(%q) = %v, want ErrKindForbidden", forbidden, err)
		}
		if _, err := ParseKind([]byte(validKindText(forbidden, "alpha", "Bad", ""))); !errors.Is(err, ErrKindForbidden) {
			t.Errorf("ParseKind(%q) = %v, want ErrKindForbidden", forbidden, err)
		}
		if _, err := ParseWithTypes([]byte(validRuleText(forbidden, "Bad", "")), []string{forbidden}); err == nil {
			t.Errorf("ParseWithTypes(%q) succeeded, want hard refusal", forbidden)
		}
	}
	for _, builtin := range Types {
		if err := ValidateKindName(builtin); err == nil {
			t.Errorf("ValidateKindName(%q) succeeded, want error for built-in type", builtin)
		}
	}

	// Write a valid custom kind "ci_retry" scoped to project "alpha".
	k1v1 := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
	k1v2 := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI bez zmian kodu.")
	kPath := writeKindFile(t, store.Dir, "ci_retry.md", k1v1)
	kSHA1 := SHA256Hex([]byte(k1v1))

	// Write a rule using custom kind ci_retry in alpha, plus a built-in rule in alpha.
	rCustom := validRuleText("ci_retry", "Auto-retry CI", "Powtarza CI po timeout.")
	rBuiltin := validRuleText("work_order", "Kolejność", "Zwykła reguła.")
	writeRuleFile(t, store.Dir, "alpha", "5.md", rCustom)
	writeRuleFile(t, store.Dir, "alpha", "6.md", rBuiltin)

	// Brand-new custom kind CANNOT be approved without a staged 5-case proposal (zero journal cases).
	if _, err := store.ApproveKind("ci_retry", kSHA1, "cli"); !errors.Is(err, ErrNoKindProposal) {
		t.Fatalf("ApproveKind without proposal: got %v, want ErrNoKindProposal", err)
	}

	// ProposeKind refuses <5 cases.
	if _, err := store.ProposeKind(KindProposal{
		Kind:       "ci_retry",
		KindText:   k1v1,
		RuleScope:  "alpha",
		RuleNumber: 5,
		RuleText:   rCustom,
		Evidence: &EvidenceSummary{
			Total:       4,
			UserAnswers: 4,
			Refs:        []string{"alpha:1", "alpha:2", "alpha:3", "alpha:4"},
		},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ProposeKind with 4 cases: got %v, want ErrInvalid", err)
	}

	// Stage a valid 5-case proposal linking ci_retry to its first rule #5.
	kProp, err := store.ProposeKind(KindProposal{
		Kind:       "ci_retry",
		KindText:   k1v1,
		RuleScope:  "alpha",
		RuleNumber: 5,
		RuleText:   rCustom,
		ProposedBy: "manager",
		Evidence: &EvidenceSummary{
			Total:        5,
			UserAnswers:  3,
			AgreeRatings: 2,
			Refs:         []string{"alpha:1", "alpha:2", "alpha:3", "alpha:4", "alpha:5"},
		},
	})
	if err != nil {
		t.Fatalf("ProposeKind: %v", err)
	}
	if kProp.KindSHA256 != kSHA1 {
		t.Fatalf("kProp.KindSHA256 = %q, want %q", kProp.KindSHA256, kSHA1)
	}

	// Rule #5 cannot be approved while custom kind ci_retry is still waiting.
	if _, err := store.Approve("alpha", 5, SHA256Hex([]byte(rCustom)), "cli"); !errors.Is(err, ErrKindNotApproved) {
		t.Fatalf("Approve custom-kind rule before kind approved: got %v, want ErrKindNotApproved", err)
	}
	// Built-in rule #6 approves fine.
	if _, err := store.Approve("alpha", 6, SHA256Hex([]byte(rBuiltin)), "cli"); err != nil {
		t.Fatalf("Approve builtin rule #6: %v", err)
	}

	// Rule in beta using alpha-only custom kind is invalid!
	rWrongProj := validRuleText("ci_retry", "Wrong proj", "Poza zakresem.")
	wrongProjPath := writeRuleFile(t, store.Dir, "beta", "7.md", rWrongProj)
	rulesList, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var found7 *Rule
	for i := range rulesList {
		if rulesList[i].Number == 7 {
			found7 = &rulesList[i]
		}
	}
	if found7 == nil || found7.State != StateInvalid || !strings.Contains(found7.Reason, "outside custom kind") {
		t.Fatalf("rule #7 outside kind project scope: got %+v, want StateInvalid", found7)
	}
	_ = os.Remove(wrongProjPath)

	// Approve custom kind ci_retry -> state active, max 5/day; first rule #5 remains waiting until separately approved.
	if _, err := store.ApproveKind("ci_retry", kSHA1, "cli"); err != nil {
		t.Fatalf("ApproveKind: %v", err)
	}
	k, ok, err := store.FindKind("ci_retry")
	if err != nil || !ok || !k.Usable() || k.MaxPerDay != MaxDailyCustomKindDecisions || k.Proposal != nil {
		t.Fatalf("FindKind after approve = (%+v, %v, %v)", k, ok, err)
	}
	r5s, err := store.Find(5)
	if err != nil || len(r5s) != 1 || r5s[0].State != StateWaiting {
		t.Fatalf("rule #5 must remain waiting until separately approved: %+v, err=%v", r5s, err)
	}

	// Now rule #5 can be approved and becomes active.
	*now = now.Add(time.Minute)
	if _, err := store.Approve("alpha", 5, SHA256Hex([]byte(rCustom)), "cli"); err != nil {
		t.Fatalf("Approve rule #5 after kind approved: %v", err)
	}
	r5s, err = store.Find(5)
	if err != nil || len(r5s) != 1 || !r5s[0].Usable() {
		t.Fatalf("Find(5) after approve = (%+v, %v)", r5s, err)
	}

	// Editing the custom kind file transitions kind to StateChanged and makes rule #5 NOT usable.
	if err := os.WriteFile(kPath, []byte(k1v2), 0o600); err != nil {
		t.Fatal(err)
	}
	k, _, err = store.FindKind("ci_retry")
	if err != nil || k.State != StateChanged || k.Usable() {
		t.Fatalf("kind after edit: %+v, err=%v", k, err)
	}
	r5s, err = store.Find(5)
	if err != nil || r5s[0].Usable() {
		t.Fatalf("rule #5 must not be usable while its kind is changed: %+v", r5s)
	}
	// Re-approve v2 of kind -> active again.
	*now = now.Add(time.Minute)
	if _, err := store.ApproveKind("ci_retry", SHA256Hex([]byte(k1v2)), "cli"); err != nil {
		t.Fatalf("ApproveKind v2: %v", err)
	}

	// DisableKind stops ALL active rules of ci_retry (rule #5) while leaving rule #6 active.
	*now = now.Add(time.Minute)
	krec, stopped, err := store.DisableKind("ci_retry", "cli")
	if err != nil {
		t.Fatalf("DisableKind: %v", err)
	}
	if krec.Action != KindActionDisable {
		t.Fatalf("krec = %+v", krec)
	}
	if len(stopped) != 1 || stopped[0].Number != 5 {
		t.Fatalf("stopped rules = %+v, want [#5]", stopped)
	}
	k, _, err = store.FindKind("ci_retry")
	if err != nil || k.State != StateDisabled || k.Usable() {
		t.Fatalf("kind after disable = %+v, err=%v", k, err)
	}
	r5s, _ = store.Find(5)
	r6s, _ := store.Find(6)
	if r5s[0].State != StatePaused || r5s[0].Usable() {
		t.Fatalf("rule #5 should be paused after disable-kind: %+v", r5s[0])
	}
	if r6s[0].State != StateActive || !r6s[0].Usable() {
		t.Fatalf("rule #6 (builtin) should stay active: %+v", r6s[0])
	}

	// Re-enabling kind requires fresh approval; rule #5 stays paused until explicitly re-approved!
	*now = now.Add(time.Minute)
	if _, err := store.ApproveKind("ci_retry", SHA256Hex([]byte(k1v2)), "cli"); err != nil {
		t.Fatalf("re-approve kind: %v", err)
	}
	r5s, _ = store.Find(5)
	if r5s[0].State != StatePaused || r5s[0].Usable() {
		t.Fatalf("rule #5 must stay paused even after kind re-approved until rule is re-approved: %+v", r5s[0])
	}

	// Damaged kind-approvals.jsonl fails closed.
	if err := os.WriteFile(store.KindApprovalsPath(), []byte("{broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kinds, err := store.LoadKinds()
	if !errors.Is(err, ErrApprovals) {
		t.Fatalf("LoadKinds on corrupt log: err=%v, want ErrApprovals", err)
	}
	for _, kk := range kinds {
		if kk.Usable() {
			t.Fatalf("corrupt kind-approvals must fail closed: %+v", kk)
		}
	}
}

func TestDisableKindPausesRuleWithUnapprovedTypeEdit(t *testing.T) {
	store, now := newClockStore(t)

	kText := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
	rOrig := validRuleText("ci_retry", "Auto-retry CI", "Powtarza CI po timeout.")
	rEditedToBuiltin := validRuleText("local_check", "Auto-retry CI", "Powtarza CI po timeout.")

	prop, err := store.ProposeKind(KindProposal{
		Kind:       "ci_retry",
		KindText:   kText,
		RuleScope:  "alpha",
		RuleNumber: 10,
		RuleText:   rOrig,
		ProposedBy: "manager",
		Evidence: &EvidenceSummary{
			Total:       5,
			UserAnswers: 5,
			Refs:        []string{"alpha:1", "alpha:2", "alpha:3", "alpha:4", "alpha:5"},
		},
	})
	if err != nil {
		t.Fatalf("ProposeKind: %v", err)
	}
	if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err != nil {
		t.Fatalf("ApproveKind: %v", err)
	}
	*now = now.Add(time.Minute)
	if _, err := store.Approve("alpha", 10, SHA256Hex([]byte(rOrig)), "cli"); err != nil {
		t.Fatalf("Approve rule #10: %v", err)
	}

	// Unapproved edit on disk changes rule #10's type from custom kind "ci_retry" to built-in "local_check".
	rulePath := filepath.Join(store.Dir, "alpha", "10.md")
	if err := os.WriteFile(rulePath, []byte(rEditedToBuiltin), 0o600); err != nil {
		t.Fatal(err)
	}

	// DisableKind must inspect the approved snapshot, NOT the edited file on disk, and pause rule #10.
	*now = now.Add(time.Minute)
	_, stopped, err := store.DisableKind("ci_retry", "cli")
	if err != nil {
		t.Fatalf("DisableKind: %v", err)
	}
	if len(stopped) != 1 || stopped[0].Number != 10 {
		t.Fatalf("DisableKind stopped = %+v, want rule #10 paused despite unapproved disk edit", stopped)
	}

	// Restore the original approved bytes on disk and re-approve ONLY the custom kind.
	if err := os.WriteFile(rulePath, []byte(rOrig), 0o600); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err != nil {
		t.Fatalf("re-approve kind: %v", err)
	}

	// Rule #10 must remain paused and require fresh rule approval!
	r10s, err := store.Find(10)
	if err != nil || len(r10s) != 1 {
		t.Fatalf("Find(10) = (%+v, %v)", r10s, err)
	}
	if r10s[0].State != StatePaused || r10s[0].Usable() {
		t.Fatalf("rule #10 reactivated on old approval after disable-kind! got state=%s usable=%v", r10s[0].State, r10s[0].Usable())
	}
}
