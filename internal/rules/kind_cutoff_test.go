package rules

import (
	"errors"
	"os"
	"testing"
	"time"
)

// activeKindRule leaves custom kind ci_retry and its rule #10 (alpha) approved and returns their sha256s.
func activeKindRule(t *testing.T, store *Store, now *time.Time) (kindSHA, ruleSHA string) {
	t.Helper()
	ruleText := validRuleText("ci_retry", "Auto-retry CI", "Powtarza CI po timeout.")
	prop, err := store.ProposeKind(KindProposal{
		Kind:       "ci_retry",
		KindText:   validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI."),
		RuleScope:  "alpha",
		RuleNumber: 10,
		RuleText:   ruleText,
		Evidence: &EvidenceSummary{
			Total:       5,
			UserAnswers: 5,
			Refs:        []string{"alpha:1", "alpha:2", "alpha:3", "alpha:4", "alpha:5"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if _, err := store.Approve("alpha", 10, prop.RuleSHA256, "cli"); err != nil {
		t.Fatal(err)
	}
	return prop.KindSHA256, prop.RuleSHA256
}

// halfDisable disables ci_retry while the rule approvals log can't be written, so only the kind's own record lands.
func halfDisable(t *testing.T, store *Store, now *time.Time) {
	t.Helper()
	if err := os.Chmod(store.ApprovalsPath, 0o400); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	_, _, err := store.DisableKind("ci_retry", "cli")
	if cerr := os.Chmod(store.ApprovalsPath, 0o600); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil {
		t.Fatal("DisableKind with an unwritable rule approvals log succeeded")
	}
	k, _, err := store.FindKind("ci_retry")
	if err != nil || k.State != StateDisabled {
		t.Fatalf("kind after the failed disable = %s, %v, want disabled", k.State, err)
	}
}

func ruleTen(t *testing.T, store *Store) Rule {
	t.Helper()
	found, err := store.Find(10)
	if err != nil || len(found) != 1 {
		t.Fatalf("Find(10) = %+v, %v", found, err)
	}
	return found[0]
}

func TestHalfFailedDisableNeverRevivesRule(t *testing.T) {
	store, now := newClockStore(t)
	kindSHA, ruleSHA := activeKindRule(t, store, now)
	halfDisable(t, store, now)

	*now = now.Add(time.Minute)
	if _, err := store.ApproveKind("ci_retry", kindSHA, "cli"); err != nil {
		t.Fatal(err)
	}
	r := ruleTen(t, store)
	if r.State != StatePaused || r.Usable() || r.PausedAt == nil || r.PausedVia != "disable-kind" {
		t.Fatalf("rule after re-approving only its kind: state %s, paused %v via %q, want paused by disable-kind", r.State, r.PausedAt, r.PausedVia)
	}

	// A fresh approval of the same bytes is the way back.
	*now = now.Add(time.Minute)
	if _, err := store.Approve("alpha", 10, ruleSHA, "cli"); err != nil {
		t.Fatalf("re-approve the stopped rule: %v", err)
	}
	if r := ruleTen(t, store); !r.Usable() {
		t.Fatalf("rule after its own re-approval is %s, want active", r.State)
	}
	if _, err := store.Approve("alpha", 10, ruleSHA, "cli"); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("second approval = %v, want ErrAlreadyApproved", err)
	}
}

func TestRetriedDisableCompletesRulePauses(t *testing.T) {
	store, now := newClockStore(t)
	activeKindRule(t, store, now)
	halfDisable(t, store, now)
	before, err := os.ReadFile(store.KindApprovalsPath())
	if err != nil {
		t.Fatal(err)
	}

	*now = now.Add(time.Minute)
	krec, stopped, err := store.DisableKind("ci_retry", "cli")
	if err != nil {
		t.Fatalf("retried disable: %v", err)
	}
	if krec.Action != KindActionDisable || len(stopped) != 1 || stopped[0].Number != 10 {
		t.Fatalf("retried disable = %+v, stopped %+v, want rule #10 stopped", krec, stopped)
	}
	after, err := os.ReadFile(store.KindApprovalsPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("the retry wrote a second kind disable record")
	}
	var records []Record
	if err := store.withWriteLock(func(dirFD int, base string) error {
		var rerr error
		records, rerr = readApprovalsAt(dirFD, base, store.ApprovalsPath)
		return rerr
	}); err != nil {
		t.Fatal(err)
	}
	if last := records[len(records)-1]; last.Action != ActionPause || last.Number != 10 {
		t.Fatalf("last rule record = %+v, want rule #10's pause", last)
	}

	// Nothing left to complete.
	if _, _, err := store.DisableKind("ci_retry", "cli"); !errors.Is(err, ErrKindNotApproved) {
		t.Fatalf("third disable = %v, want ErrKindNotApproved", err)
	}
}

func TestDisableStopsRuleApprovedOnFasterClock(t *testing.T) {
	store, now := newClockStore(t)
	kindSHA, ruleSHA := activeKindRule(t, store, now)
	approvedAt := *now

	// The clock stepped back an hour between the rule's approval and the disable.
	*now = approvedAt.Add(-time.Hour)
	halfDisable(t, store, now)
	if _, err := store.ApproveKind("ci_retry", kindSHA, "cli"); err != nil {
		t.Fatal(err)
	}
	if r := ruleTen(t, store); r.Usable() {
		t.Fatal("rule approved before the disable is active again")
	}
	// An approval that would not outrank the disable is refused, not recorded without effect.
	if _, err := store.Approve("alpha", 10, ruleSHA, "cli"); err == nil {
		t.Fatal("approval dated before the disable was accepted")
	}
	*now = approvedAt.Add(time.Minute)
	if _, err := store.Approve("alpha", 10, ruleSHA, "cli"); err != nil {
		t.Fatal(err)
	}
	if r := ruleTen(t, store); !r.Usable() {
		t.Fatalf("rule is %s, want active", r.State)
	}
}

func TestApproveProposalRefusedWhileClockIsBehindKindDisable(t *testing.T) {
	store, now := newClockStore(t)
	kindSHA, _ := activeKindRule(t, store, now)
	approvedAt := *now
	prop, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       10,
		Direction:    DirectionNarrow,
		DecisionRef:  "alpha:1",
		ProposedText: validRuleText("ci_retry", "Auto-retry CI", "Powtarza CI po timeout, raz."),
	})
	if err != nil {
		t.Fatal(err)
	}
	*now = approvedAt.Add(-time.Hour)
	halfDisable(t, store, now)
	if _, err := store.ApproveKind("ci_retry", kindSHA, "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApproveProposal("alpha", 10, prop.ProposedSHA256, "cli"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("revision approval dated before the disable = %v, want ErrInvalid", err)
	}
	if r := ruleTen(t, store); r.Usable() || r.Proposal == nil {
		t.Fatalf("rule after the refusal: state %s, proposal %v, want stopped with its proposal kept", r.State, r.Proposal)
	}
	*now = approvedAt.Add(time.Minute)
	if _, err := store.ApproveProposal("alpha", 10, prop.ProposedSHA256, "cli"); err != nil {
		t.Fatal(err)
	}
	if r := ruleTen(t, store); !r.Usable() {
		t.Fatalf("rule is %s, want active", r.State)
	}
}
