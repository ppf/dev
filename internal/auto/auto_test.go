package auto

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/todo"
)

func testProject(name string, actions []string, emails []string, maxConsec int) config.Project {
	return config.Project{
		Name: name,
		Path: "/tmp/" + name,
		AutoMode: &config.AutoModeConfig{
			Enabled:        true,
			Todo:           true,
			AllowActions:   actions,
			SelfEmails:     emails,
			MaxConsecutive: maxConsec,
		},
	}
}

func testItem(id int, rev uint64) todo.Item {
	return todo.Item{
		ID:      id,
		Text:    "Run unit test suite?",
		Options: []string{"Run (Recommended)", "Wait"},
		Context: []string{"CI checks green"},
		Details: "All tests pass.",
		Type:    "local_check",
		Action:  ActionWorkOrder,
		Added:   int64(rev),
	}
}

func testMergePRItem(id int, rev uint64) todo.Item {
	return todo.Item{
		ID:      id,
		Text:    "Merge PR #10?",
		Options: []string{"Merge (Recommended)", "Wait"},
		Context: []string{"CI checks green"},
		Details: "All checks green.",
		Type:    "local_check",
		Link:    "https://github.com/example/alpha/pull/10",
		Action:  ActionMergeGreenPR,
		Added:   int64(rev),
	}
}

func testMailItem(id int, rev uint64, to string) todo.Item {
	return todo.Item{
		ID:      id,
		Text:    "Send summary email to " + to + "?",
		Options: []string{"Send (Recommended)", "Skip"},
		Type:    "local_check",
		Action:  ActionMailSelfOnly,
		Added:   int64(rev),
	}
}

func TestStateEnableExpireDisableFailClosed(t *testing.T) {
	dir := t.TempDir()
	st := OpenDir(dir)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	// Missing file -> fail-closed.
	status, err := st.Status(now)
	if err != nil {
		t.Fatalf("Status missing: %v", err)
	}
	if status.Enabled || status.Active {
		t.Fatalf("missing state must be inactive: %+v", status)
	}

	// Enable for 30m.
	if _, err := st.Enable(30*time.Minute, "bot-a", "terminal", now); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	status, err = st.Status(now.Add(10 * time.Minute))
	if err != nil {
		t.Fatalf("Status active: %v", err)
	}
	if !status.Enabled || !status.Active || status.BotID != "bot-a" || status.EnabledBy != "terminal" {
		t.Fatalf("unexpected active status: %+v", status)
	}

	// At exact until -> fail-closed (expired).
	status, err = st.Status(now.Add(30 * time.Minute))
	if err != nil {
		t.Fatalf("Status at until: %v", err)
	}
	if status.Active {
		t.Fatalf("state at exact until must be inactive: %+v", status)
	}

	// Disable resets enabled and consecutive.
	if _, err := st.Disable("terminal", now.Add(5*time.Minute)); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	status, err = st.Status(now.Add(5 * time.Minute))
	if err != nil {
		t.Fatalf("Status after disable: %v", err)
	}
	if status.Enabled || status.Active || status.Consecutive != 0 {
		t.Fatalf("unexpected disabled status: %+v", status)
	}

	// Corrupt JSON -> fail-closed error.
	if err := os.WriteFile(st.StatePath(), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Status(now); err == nil {
		t.Fatalf("corrupt state file must return error")
	}
}

func TestGateChecksAllConditions(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder, ActionMailSelfOnly}, []string{"me@example.com"}, 5)

	t.Run("disabled and expired", func(t *testing.T) {
		st := State{Enabled: false}
		if err := CheckPendingGate(st, proj, testItem(1, 1), now); gateCode(err) != GateDisabled {
			t.Fatalf("got %v, want %s", err, GateDisabled)
		}
		st = State{Enabled: true, Until: now}
		if err := CheckPendingGate(st, proj, testItem(1, 1), now); gateCode(err) != GateExpired {
			t.Fatalf("got %v, want %s", err, GateExpired)
		}
	})

	t.Run("bot_id mismatch", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour), BotID: "bot-a"}
		if err := CheckCaller(st, "bot-b"); gateCode(err) != GateBotMismatch {
			t.Fatalf("got %v, want %s", err, GateBotMismatch)
		}
	})

	t.Run("project flags off", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour)}
		pOff := config.Project{Name: "alpha"}
		if err := CheckPendingGate(st, pOff, testItem(1, 1), now); gateCode(err) != GateProjectDisabled {
			t.Fatalf("got %v, want %s", err, GateProjectDisabled)
		}
		pNoTodo := config.Project{Name: "alpha", AutoMode: &config.AutoModeConfig{Enabled: true, Todo: false, AllowActions: []string{ActionWorkOrder}}}
		if err := CheckPendingGate(st, pNoTodo, testItem(1, 1), now); gateCode(err) != GateTodoDisabled {
			t.Fatalf("got %v, want %s", err, GateTodoDisabled)
		}
	})

	t.Run("hand_on and clear_offer", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour)}
		it := testItem(1, 1)
		it.HandOn = &todo.HandOnSpec{TargetBoss: "boss-alpha", Brief: "do it", BriefSHA256: "abc", Revision: 1}
		if err := CheckPendingGate(st, proj, it, now); gateCode(err) != GateHandOn {
			t.Fatalf("HandOn got %v, want %s", err, GateHandOn)
		}
		it2 := testItem(2, 1)
		it2.ClearOffer = true
		if err := CheckPendingGate(st, proj, it2, now); gateCode(err) != GateClearOffer {
			t.Fatalf("ClearOffer got %v, want %s", err, GateClearOffer)
		}
	})

	t.Run("invisible chars in every card field", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour)}
		bad := "clean\u202ehidden"
		mutations := []struct {
			name string
			mod  func(*todo.Item)
		}{
			{"text", func(it *todo.Item) { it.Text = bad }},
			{"option", func(it *todo.Item) { it.Options = []string{bad, "No"} }},
			{"context", func(it *todo.Item) { it.Context = []string{bad} }},
			{"details", func(it *todo.Item) { it.Details = bad }},
			{"link", func(it *todo.Item) { it.Link = "https://example.com/" + bad }},
			{"obvious", func(it *todo.Item) { it.Obvious = bad }},
			{"type", func(it *todo.Item) { it.Type = bad }},
			{"origin", func(it *todo.Item) { it.Origin = &todo.Origin{Kind: "bot", Name: bad} }},
			{"was", func(it *todo.Item) { it.Was = []string{bad} }},
			{"earlier", func(it *todo.Item) { it.Earlier = &todo.Earlier{Question: bad, Pick: "Yes"} }},
		}
		for _, m := range mutations {
			it := testItem(1, 1)
			m.mod(&it)
			if err := CheckPendingGate(st, proj, it, now); gateCode(err) != GateInvisibleChars {
				t.Errorf("%s: got %v, want %s", m.name, err, GateInvisibleChars)
			}
		}
	})

	t.Run("max_consecutive and allow_actions", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour), Consecutive: 5}
		if err := CheckPendingGate(st, proj, testItem(1, 1), now); gateCode(err) != GateMaxConsecutive {
			t.Fatalf("got %v, want %s", err, GateMaxConsecutive)
		}
		st.Consecutive = 0
		req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Merge", Reason: "ok", BotID: "bot-1", Action: "delete_prod", RequestID: "r1"}
		if err := CheckDecisionGate(st, proj, req, now); gateCode(err) != GateActionNotAllowed {
			t.Fatalf("got %v, want %s", err, GateActionNotAllowed)
		}
	})

	t.Run("mail_self_only exact match and empty cc/bcc", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour)}
		// Exact match passes.
		okReq := DecideRequest{
			ItemID: 1, Rev: 1, Pick: "Send", Reason: "self note", BotID: "bot-1",
			Action: ActionMailSelfOnly, RequestID: "m1",
			Mail: MailTarget{To: "me@example.com"},
		}
		if err := CheckDecisionGate(st, proj, okReq, now); err != nil {
			t.Fatalf("exact self email should pass: %v", err)
		}
		// Case difference must fail hard exact match.
		badCase := okReq
		badCase.Mail.To = "ME@example.com"
		if err := CheckDecisionGate(st, proj, badCase, now); gateCode(err) != GateMailRecipientNotSelf {
			t.Fatalf("case mismatch got %v, want %s", err, GateMailRecipientNotSelf)
		}
		// Non-self recipient must fail.
		badOther := okReq
		badOther.Mail.To = "other@example.com"
		if err := CheckDecisionGate(st, proj, badOther, now); gateCode(err) != GateMailRecipientNotSelf {
			t.Fatalf("other recipient got %v, want %s", err, GateMailRecipientNotSelf)
		}
		// Non-empty CC must fail.
		badCC := okReq
		badCC.Mail.CC = []string{"me@example.com"}
		if err := CheckDecisionGate(st, proj, badCC, now); gateCode(err) != GateMailCCBCCNotEmpty {
			t.Fatalf("CC got %v, want %s", err, GateMailCCBCCNotEmpty)
		}
		// Non-empty BCC must fail.
		badBCC := okReq
		badBCC.Mail.BCC = []string{"me@example.com"}
		if err := CheckDecisionGate(st, proj, badBCC, now); gateCode(err) != GateMailCCBCCNotEmpty {
			t.Fatalf("BCC got %v, want %s", err, GateMailCCBCCNotEmpty)
		}
		// Mail flags with non-mail action must fail.
		badMailOnTodo := DecideRequest{
			ItemID: 1, Rev: 1, Pick: "Run", Reason: "ok", BotID: "bot-1",
			Action: ActionWorkOrder, RequestID: "m2",
			Mail: MailTarget{To: "me@example.com"},
		}
		if err := CheckDecisionGate(st, proj, badMailOnTodo, now); gateCode(err) != GateActionNotAllowed {
			t.Fatalf("mail-to on work_order got %v, want %s", err, GateActionNotAllowed)
		}
	})

	t.Run("card type and recommendation constraints", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour)}
		for _, kind := range []string{"draft", "people", "taste", "custom_kind", ""} {
			it := testItem(1, 1)
			it.Type = kind
			if err := CheckPendingGate(st, proj, it, now); gateCode(err) != GateRestrictedType {
				t.Errorf("type %q got %v, want %s", kind, err, GateRestrictedType)
			}
		}
		noRec := testItem(1, 1)
		noRec.Options = []string{"Run", "Wait"}
		if err := CheckPendingGate(st, proj, noRec, now); gateCode(err) != GateNoRecommended {
			t.Fatalf("no recommended got %v, want %s", err, GateNoRecommended)
		}
		twoRec := testItem(1, 1)
		twoRec.Options = []string{"Run (Recommended)", "Wait (Recommended)"}
		if err := CheckPendingGate(st, proj, twoRec, now); gateCode(err) != GateNoRecommended {
			t.Fatalf("two recommended got %v, want %s", err, GateNoRecommended)
		}
		singleOpt := testItem(1, 1)
		singleOpt.Options = []string{"Run (Recommended)"}
		if err := CheckPendingGate(st, proj, singleOpt, now); gateCode(err) != GateNoRecommended {
			t.Fatalf("single unmarked option got %v, want %s", err, GateNoRecommended)
		}
	})

	t.Run("card action binding and mail_self_only card enforcement", func(t *testing.T) {
		st := State{Enabled: true, Until: now.Add(time.Hour)}
		prCard := testMergePRItem(1, 1)
		// proj only allows work_order + mail_self_only -> PR merge card blocked in pending & decide.
		if err := CheckPendingGate(st, proj, prCard, now); gateCode(err) != GateActionNotAllowed {
			t.Fatalf("PR card without merge_green_pr got %v, want %s", err, GateActionNotAllowed)
		}
		prProj := testProject("alpha", []string{ActionMergeGreenPR}, nil, 5)
		if err := CheckPendingGate(st, prProj, prCard, now); err != nil {
			t.Fatalf("PR card with merge_green_pr should pass: %v", err)
		}
		// Non-PR card blocked when only merge_green_pr is allowed.
		if err := CheckPendingGate(st, prProj, testItem(2, 1), now); gateCode(err) != GateActionNotAllowed {
			t.Fatalf("non-PR card on merge-only project got %v, want %s", err, GateActionNotAllowed)
		}
		// Bot declaring work_order on PR card is rejected by CheckCardDecision.
		bothProj := testProject("alpha", []string{ActionWorkOrder, ActionMergeGreenPR, ActionMailSelfOnly}, []string{"me@example.com"}, 5)
		if err := CheckCardDecision(bothProj, prCard, DecideRequest{Action: ActionWorkOrder}, now); gateCode(err) != GateActionNotAllowed {
			t.Fatalf("work_order on PR card got %v, want %s", err, GateActionNotAllowed)
		}
		// Mail card with self email passes pending and matching decide; non-self or CC fails.
		selfMail := testMailItem(3, 1, "me@example.com")
		if err := CheckPendingGate(st, bothProj, selfMail, now); err != nil {
			t.Fatalf("self mail card should pass pending: %v", err)
		}
		if err := CheckCardDecision(bothProj, selfMail, DecideRequest{Action: ActionWorkOrder}, now); gateCode(err) != GateActionNotAllowed {
			t.Fatalf("work_order on mail card got %v, want %s", err, GateActionNotAllowed)
		}
		if err := CheckCardDecision(bothProj, selfMail, DecideRequest{Action: ActionMailSelfOnly, Mail: MailTarget{To: "me@example.com"}}, now); err != nil {
			t.Fatalf("mail_self_only on self mail card should pass: %v", err)
		}
		otherMail := testMailItem(4, 1, "client@other.com")
		if err := CheckPendingGate(st, bothProj, otherMail, now); gateCode(err) != GateMailRecipientNotSelf {
			t.Fatalf("non-self mail card got %v, want %s", err, GateMailRecipientNotSelf)
		}
		if err := CheckCardDecision(bothProj, otherMail, DecideRequest{Action: ActionMailSelfOnly, Mail: MailTarget{To: "me@example.com"}}, now); gateCode(err) != GateMailRecipientNotSelf {
			t.Fatalf("spoofed mail-to on non-self card got %v, want %s", err, GateMailRecipientNotSelf)
		}
		ccMail := testMailItem(5, 1, "me@example.com")
		ccMail.Details = "CC: boss@other.com"
		if err := CheckPendingGate(st, bothProj, ccMail, now); gateCode(err) != GateMailCCBCCNotEmpty {
			t.Fatalf("card with CC got %v, want %s", err, GateMailCCBCCNotEmpty)
		}
		// Mail action on non-mail card rejected.
		if err := CheckCardDecision(bothProj, testItem(6, 1), DecideRequest{Action: ActionMailSelfOnly, Mail: MailTarget{To: "me@example.com"}}, now); gateCode(err) != GateActionNotAllowed {
			t.Fatalf("mail_self_only on non-mail card got %v, want %s", err, GateActionNotAllowed)
		}
	})
}

func TestEscalationPersistsUntilRevChangeOrUserIntervention(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)

	if _, err := st.Enable(time.Hour, "", "terminal", now); err != nil {
		t.Fatal(err)
	}

	it1 := testItem(1, 1)
	if err := st.Escalate(proj, EscalateRequest{ItemID: 1, AskKey: "k", Rev: 1, BotID: "bot-1", Reason: "ambiguous"}, now); err != nil {
		t.Fatalf("Escalate: %v", err)
	}

	// Same rev is filtered out from pending.
	kept, err := st.FilterPending(proj, "bot-1", []todo.Item{it1}, now)
	if err != nil {
		t.Fatalf("FilterPending same rev: %v", err)
	}
	if len(kept) != 0 {
		t.Fatalf("escalated card returned in pending: %+v", kept)
	}

	// New rev returns in pending.
	it1Rev2 := testItem(1, 2)
	kept, err = st.FilterPending(proj, "bot-1", []todo.Item{it1Rev2}, now)
	if err != nil {
		t.Fatalf("FilterPending new rev: %v", err)
	}
	if len(kept) != 1 {
		t.Fatalf("new rev should be returned, got %d", len(kept))
	}

	// User intervention clears escalation even for rev 1.
	if err := st.RecordUserIntervention("alpha", 1, now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordUserIntervention: %v", err)
	}
	kept, err = st.FilterPending(proj, "bot-1", []todo.Item{it1}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("FilterPending after user intervention: %v", err)
	}
	if len(kept) != 1 {
		t.Fatalf("after user intervention card should be eligible, got %d", len(kept))
	}
}

func TestDecideIdempotencyConsecutiveFuseAndReset(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 2)

	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	commits := 0
	commit := func(id int, rev uint64) func(string, func(todo.Item) error) (todo.AutoDecisionResult, error) {
		return func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
			it := testItem(id, rev)
			if err := check(it); err != nil {
				return todo.AutoDecisionResult{}, err
			}
			commits++
			return todo.AutoDecisionResult{Item: it, Seq: uint64(commits), Rev: rev}, nil
		}
	}

	// 1st decision succeeds.
	req1 := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Merge", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "req-1"}
	res1, err := st.Decide(proj, req1, commit(1, 1), now)
	if err != nil || res1.Idempotent || res1.Receipt.DecisionSeq != 1 {
		t.Fatalf("1st Decide = %+v, err=%v", res1, err)
	}

	// Same request-id + same input -> idempotent replay, no extra commit or consecutive increment.
	res1Again, err := st.Decide(proj, req1, commit(1, 1), now.Add(time.Second))
	if err != nil || !res1Again.Idempotent || res1Again.Receipt.DecisionSeq != 1 || commits != 1 {
		t.Fatalf("idempotent Decide = %+v, commits=%d, err=%v", res1Again, commits, err)
	}

	// Same request-id + different input -> ErrRequestIDConflict.
	reqConflict := req1
	reqConflict.Pick = "Wait"
	if _, err := st.Decide(proj, reqConflict, commit(1, 1), now.Add(2*time.Second)); !errors.Is(err, ErrRequestIDConflict) {
		t.Fatalf("conflict err = %v, want ErrRequestIDConflict", err)
	}

	// Invisible char in bot reason -> blocked before commit.
	reqBadReason := DecideRequest{ItemID: 2, AskKey: "k", Rev: 1, Pick: "Merge", Reason: "ok\u200b", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "req-bad"}
	if _, err := st.Decide(proj, reqBadReason, commit(2, 1), now.Add(3*time.Second)); gateCode(err) != GateInvisibleChars {
		t.Fatalf("invisible reason err = %v, want %s", err, GateInvisibleChars)
	}

	// 2nd decision hits cap (max_consecutive = 2).
	req2 := DecideRequest{ItemID: 2, AskKey: "k", Rev: 1, Pick: "Merge", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "req-2"}
	if _, err := st.Decide(proj, req2, commit(2, 1), now.Add(4*time.Second)); err != nil {
		t.Fatalf("2nd Decide: %v", err)
	}

	// 3rd decision is blocked by max_consecutive.
	req3 := DecideRequest{ItemID: 3, AskKey: "k", Rev: 1, Pick: "Merge", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "req-3"}
	if _, err := st.Decide(proj, req3, commit(3, 1), now.Add(5*time.Second)); gateCode(err) != GateMaxConsecutive {
		t.Fatalf("3rd Decide err = %v, want %s", err, GateMaxConsecutive)
	}

	// Manual user intervention resets counter, so 3rd decision now succeeds.
	if err := st.RecordUserIntervention("alpha", 99, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Decide(proj, req3, commit(3, 1), now.Add(7*time.Second)); err != nil {
		t.Fatalf("3rd Decide after reset: %v", err)
	}
}

func TestConsecutiveFuseAtomicUnderRace(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)

	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	var succeeded atomic.Int32
	var wg sync.WaitGroup
	for i := 1; i <= 12; i++ {
		wg.Go(func() {
			req := DecideRequest{
				ItemID:    i,
				AskKey:    "k",
				Rev:       1,
				Pick:      "Merge",
				Reason:    "green",
				BotID:     "bot-1",
				Action:    ActionWorkOrder,
				RequestID: fmt.Sprintf("race-req-%d", i),
			}
			_, err := st.Decide(proj, req, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
				it := testItem(i, 1)
				if err := check(it); err != nil {
					return todo.AutoDecisionResult{}, err
				}
				return todo.AutoDecisionResult{Item: it, Seq: uint64(i), Rev: 1}, nil
			}, now)
			if err == nil {
				succeeded.Add(1)
			}
		})
	}
	wg.Wait()

	if got := succeeded.Load(); got != 5 {
		t.Fatalf("concurrent decisions succeeded = %d, want exact cap 5", got)
	}
	status, err := st.Status(now)
	if err != nil {
		t.Fatal(err)
	}
	if status.Consecutive != 5 {
		t.Fatalf("status.Consecutive = %d, want 5", status.Consecutive)
	}
}

func TestAuditLogNoRestrictedContentAndFiltering(t *testing.T) {
	dir := t.TempDir()
	st := OpenDir(dir)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	// Project without auto_mode enabled (restricted): card text must never appear in audit log.
	restrictedProj := config.Project{Name: "secret-proj", Path: "/tmp/secret-proj"}
	secretCard := todo.Item{ID: 7, Text: "TOP_SECRET_CARD_CONTENT_XYZ", Options: []string{"Yes", "No"}, Added: 1}
	_, _ = st.FilterPending(restrictedProj, "bot-1", []todo.Item{secretCard}, now)

	// Allowed project: one decided, one stopped (ClearOffer).
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)
	clearCard := testItem(2, 1)
	clearCard.ClearOffer = true
	clearCard.Text = "CLEAR_OFFER_TEXT_SHOULD_NOT_LEAK"
	_, _ = st.FilterPending(proj, "bot-1", []todo.Item{clearCard}, now)

	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Merge", Reason: "CI green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "audit-1"}
	if _, err := st.Decide(proj, req, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		it := testItem(1, 1)
		return todo.AutoDecisionResult{Item: it, Seq: 10, Rev: 1}, check(it)
	}, now); err != nil {
		t.Fatalf("Decide: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "auto-mode-audit.jsonl"))
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	if strings.Contains(string(raw), "TOP_SECRET_CARD_CONTENT_XYZ") || strings.Contains(string(raw), "CLEAR_OFFER_TEXT_SHOULD_NOT_LEAK") {
		t.Fatalf("audit log leaked card content: %s", string(raw))
	}

	decided, totalDecided, err := st.ReadAudit("decided", 50)
	if err != nil || totalDecided != 1 || len(decided) != 1 || decided[0].Outcome != AuditOutcomeDecided {
		t.Fatalf("ReadAudit(decided) = %+v (total=%d), err=%v", decided, totalDecided, err)
	}
	stopped, totalStopped, err := st.ReadAudit("stopped", 50)
	if err != nil || totalStopped != 2 || len(stopped) != 2 {
		t.Fatalf("ReadAudit(stopped) = %+v (total=%d), err=%v", stopped, totalStopped, err)
	}

	// Polling again on the exact same stopped cards must not append duplicates or bump Stamp().
	stampBefore := st.Stamp()
	_, _ = st.FilterPending(restrictedProj, "bot-1", []todo.Item{secretCard}, now.Add(time.Minute))
	_, _ = st.FilterPending(proj, "bot-1", []todo.Item{clearCard}, now.Add(time.Minute))
	if stampAfter := st.Stamp(); stampAfter != stampBefore {
		t.Fatalf("Stamp changed on duplicate stopped poll: %q -> %q", stampBefore, stampAfter)
	}
	_, totalStoppedAfter, err := st.ReadAudit("stopped", 50)
	if err != nil || totalStoppedAfter != 2 {
		t.Fatalf("duplicate poll grew stopped audit: total=%d, want 2", totalStoppedAfter)
	}
	// A new rev of the stopped card IS logged once more.
	clearCardRev2 := clearCard
	clearCardRev2.Added = 2
	_, _ = st.FilterPending(proj, "bot-1", []todo.Item{clearCardRev2}, now.Add(2*time.Minute))
	_, totalStoppedRev2, err := st.ReadAudit("stopped", 50)
	if err != nil || totalStoppedRev2 != 3 {
		t.Fatalf("new rev stopped audit total=%d, want 3", totalStoppedRev2)
	}
}

func TestBotPinRequiredAndEnableKeepBotPreservesPin(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)

	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}
	// Empty BotID must NOT silently inherit st.BotID in Decide or Escalate.
	if err := st.Escalate(proj, EscalateRequest{ItemID: 1, AskKey: "k", Rev: 1, Reason: "ambiguous"}, now); gateCode(err) != GateBotMismatch {
		t.Fatalf("Escalate empty bot err = %v, want %s", err, GateBotMismatch)
	}
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Run", Reason: "green", Action: ActionWorkOrder, RequestID: "pin-1"}
	if _, err := st.Decide(proj, req, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		t.Fatal("commit must not run when bot pin is missing")
		return todo.AutoDecisionResult{}, nil
	}, now); gateCode(err) != GateBotMismatch {
		t.Fatalf("Decide empty bot err = %v, want %s", err, GateBotMismatch)
	}

	// Disable and re-enable via EnableKeepBot with empty botID preserves "bot-1".
	if _, err := st.Disable("terminal", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	cur, err := st.EnableKeepBot(time.Hour, "", "ui:iPhone", now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if cur.BotID != "bot-1" {
		t.Fatalf("EnableKeepBot wiped bot_id: got %q, want bot-1", cur.BotID)
	}
}

func TestDecideReportsAuditWriteError(t *testing.T) {
	dir := t.TempDir()
	st := OpenDir(dir)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)

	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}
	// Replace audit file path with a directory so audit open/write fails.
	if err := os.Mkdir(st.AuditPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	committed := false
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Run", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "aud-fail-1"}
	if _, err := st.Decide(proj, req, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		committed = true
		it := testItem(1, 1)
		return todo.AutoDecisionResult{Item: it, Seq: 1, Rev: 1}, check(it)
	}, now); err == nil {
		t.Fatal("Decide must fail when audit log cannot be written")
	}
	if committed {
		t.Fatal("Decide should fail before commit when audit log is unavailable")
	}
}

func gateCode(err error) string {
	var ge GateError
	if errors.As(err, &ge) {
		return ge.Code
	}
	return ""
}

func TestDecideRecoversAfterAFailureBehindTheCommit(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}
	outcomes := func() []string {
		t.Helper()
		entries, _, err := st.ReadAudit("decided", 0)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			out = append(out, e.Outcome)
		}
		return out
	}
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Run", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "crash-1"}
	it := testItem(1, 1)
	if _, err := st.Decide(proj, req, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		if err := check(it); err != nil {
			t.Fatal(err)
		}
		if got := outcomes(); !slices.Equal(got, []string{AuditOutcomeStarted}) {
			t.Fatalf("audit before the write = %v, want started", got)
		}
		return todo.AutoDecisionResult{}, errors.New("rename not synced")
	}, now); err == nil {
		t.Fatal("a failed commit must be reported")
	}
	if got := outcomes(); !slices.Equal(got, []string{AuditOutcomeUnconfirmed}) {
		t.Fatalf("audit after the failure = %v, want unconfirmed", got)
	}

	// The same request finds it committed, also once Auto Mode is off, and takes no second fuse slot.
	if _, err := st.Disable("terminal", now); err != nil {
		t.Fatal(err)
	}
	repeat := func(string, func(todo.Item) error) (todo.AutoDecisionResult, error) {
		return todo.AutoDecisionResult{Item: it, Seq: 7, AskKey: "k", Rev: 1, Repeat: true}, nil
	}
	res, err := st.Decide(proj, req, repeat, now)
	if err != nil || !res.Idempotent || res.Receipt.Open || res.Receipt.DecisionSeq != 7 {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	if got := outcomes(); !slices.Equal(got, []string{AuditOutcomeDecided, AuditOutcomeUnconfirmed}) {
		t.Fatalf("audit after the retry = %v", got)
	}
	if status, err := st.Status(now); err != nil || status.Consecutive != 0 {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

func TestDecideRetryOfAnOpenCardKeepsItsFuseSlot(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 1)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}
	commit := func(id int, fail error) func(string, func(todo.Item) error) (todo.AutoDecisionResult, error) {
		return func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
			it := testItem(id, 1)
			return todo.AutoDecisionResult{Item: it, Seq: 1, AskKey: "k", Rev: 1}, errors.Join(check(it), fail)
		}
	}
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Run", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "slot-1"}
	if _, err := st.Decide(proj, req, commit(1, errors.New("disk full")), now); err == nil {
		t.Fatal("want the write's error")
	}
	other := req
	other.ItemID, other.RequestID = 2, "slot-2"
	if _, err := st.Decide(proj, other, commit(2, nil), now); gateCode(err) != GateMaxConsecutive {
		t.Fatalf("another request = %v, want %s", err, GateMaxConsecutive)
	}
	if _, err := st.Decide(proj, req, commit(1, nil), now); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if status, err := st.Status(now); err != nil || status.Consecutive != 1 {
		t.Fatalf("status = %+v, %v, want one slot", status, err)
	}

	// After a reset the slot is gone: a retry takes a new one, never another decision's.
	req.ItemID, req.RequestID = 3, "slot-3"
	if err := st.RecordUserIntervention("alpha", 9, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Decide(proj, req, commit(3, errors.New("disk full")), now); err == nil {
		t.Fatal("want the write's error")
	}
	if err := st.RecordUserIntervention("alpha", 9, now); err != nil {
		t.Fatal(err)
	}
	other.RequestID = "slot-4"
	if _, err := st.Decide(proj, other, commit(2, nil), now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Decide(proj, req, commit(3, nil), now); gateCode(err) != GateMaxConsecutive {
		t.Fatalf("retry after a reset = %v, want %s", err, GateMaxConsecutive)
	}
}

func TestReadAuditShowsADecisionOnce(t *testing.T) {
	st := OpenDir(t.TempDir())
	for _, outcome := range []string{AuditOutcomeStarted, AuditOutcomeDecided, AuditOutcomeDecided} {
		if err := st.appendAuditLocked(AuditEntry{Outcome: outcome, RequestID: "r1"}); err != nil {
			t.Fatal(err)
		}
	}
	if entries, total, err := st.ReadAudit("all", 0); err != nil || total != 1 || entries[0].Outcome != AuditOutcomeDecided {
		t.Fatalf("audit = %+v, %d, %v", entries, total, err)
	}
}

func TestDecideRechecksExpiryUnderTheListLock(t *testing.T) {
	st := OpenDir(t.TempDir())
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)
	if _, err := st.Enable(2*time.Second, "bot-1", "terminal", time.Now()); err != nil {
		t.Fatal(err)
	}
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Run", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "late-1"}
	reached := false
	_, err := st.Decide(proj, req, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		reached = true
		time.Sleep(2100 * time.Millisecond)
		return todo.AutoDecisionResult{}, check(testItem(1, 1))
	}, time.Time{})
	if !reached || gateCode(err) != GateExpired {
		t.Fatalf("reached=%v err=%v, want %s", reached, err, GateExpired)
	}
}

func TestLimitsChangedSinceTurnedOnStopDecisions(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testProject("alpha", []string{ActionWorkOrder}, nil, 5)
	st := OpenDir(t.TempDir())
	st.loadProjects = func() ([]config.Project, error) { return []config.Project{proj}, nil }
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}
	it := testItem(1, 1)
	pending := func(p config.Project) int {
		t.Helper()
		items, err := st.FilterPending(p, "bot-1", []todo.Item{it}, now)
		if err != nil {
			t.Fatal(err)
		}
		return len(items)
	}
	if pending(proj) != 1 {
		t.Fatal("unchanged limits must pass")
	}
	for _, changed := range []config.Project{
		testProject("alpha", []string{ActionWorkOrder}, nil, 500),
		testProject("alpha", []string{ActionWorkOrder, ActionMergeGreenPR}, nil, 5),
		testProject("beta", []string{ActionWorkOrder}, nil, 5),
	} {
		if pending(changed) != 0 {
			t.Fatalf("pending passed with %+v", changed.AutoMode)
		}
		req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Run", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "lim-1"}
		loaded := st
		loaded.loadProjects = func() ([]config.Project, error) { return []config.Project{changed}, nil }
		if _, err := loaded.Decide(changed, req, func(string, func(todo.Item) error) (todo.AutoDecisionResult, error) {
			t.Fatal("must not reach the commit")
			return todo.AutoDecisionResult{}, nil
		}, now); gateCode(err) != GateLimitsChanged {
			t.Fatalf("Decide = %v, want %s", err, GateLimitsChanged)
		}
	}

	// Changed while the decision waits for the list's lock.
	cur := proj
	st.loadProjects = func() ([]config.Project, error) { return []config.Project{cur}, nil }
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "Run", Reason: "green", BotID: "bot-1", Action: ActionWorkOrder, RequestID: "lim-2"}
	if _, err := st.Decide(proj, req, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		cur = testProject("alpha", []string{ActionMergeGreenPR}, nil, 5)
		cur.AutoMode.Enabled = false
		return todo.AutoDecisionResult{}, check(it)
	}, now); gateCode(err) != GateProjectDisabled {
		t.Fatalf("Decide = %v, want %s", err, GateProjectDisabled)
	}
}
