package ratingbatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

func isRefusedCode(err error, wantCode string) bool {
	var r Refused
	return errors.As(err, &r) && r.Code == wantCode
}

func (e *testEnv) addNoCardHandoff(line string, at time.Time) string {
	e.t.Helper()
	return e.addHandoff("boss-dev", inbox.TypedGo, line, line+" brief", "go ahead", at)
}

func (e *testEnv) proposeGreen(reqID string, refs ...string) ProposeOutput {
	e.t.Helper()
	items := make([]ProposeItemInput, len(refs))
	for i, r := range refs {
		items[i] = ProposeItemInput{Ref: r, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}
	}
	out, err := e.store.Propose(ProposeRequest{Project: "dev", By: testBot, RequestID: reqID, Items: items}, e.now.Add(2*time.Second))
	if err != nil {
		e.t.Fatalf("Propose(%s): %v", reqID, err)
	}
	return out
}

func (e *testEnv) applyGreen(prop ProposeOutput, reqID string, refs ...string) ApplyOutput {
	e.t.Helper()
	out, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: reqID,
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: refs, UserReply: "zielone ok", ConfirmReply: "tak"},
	}, e.now.Add(3*time.Second))
	if err != nil {
		e.t.Fatalf("Apply(%s): %v", reqID, err)
	}
	return out
}

// Finding 1: Only exact project "dev" passes; foreign actors, foreign source bindings, and case-mismatched owners refuse.
func TestF1_ExactDevOnlyAndForeignActorRefused(t *testing.T) {
	e := newTestEnv(t)
	for _, proj := range []string{"vitay", "client-x", "DEV", "alias", "manager", "Manager"} {
		if _, err := e.store.Pending(proj, e.now); !isRefusedCode(err, CodeForbiddenProject) {
			t.Fatalf("Pending(%q): got %v, want forbidden_project", proj, err)
		}
		if _, err := e.store.Propose(ProposeRequest{
			Project: proj, By: testBot, RequestID: "req-f1-" + proj,
			Items: []ProposeItemInput{{Ref: proj + ":1", Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}},
		}, e.now); !isRefusedCode(err, CodeForbiddenProject) {
			t.Fatalf("Propose(%q): got %v, want forbidden_project", proj, err)
		}
	}

	// Only refs on dev's live unrated list may be frozen; a missing decision never reads as unrated or undone.
	t.Run("foreign, rated or missing refs refused", func(t *testing.T) {
		e := newTestEnv(t)
		seq := e.addBossDecision("Rated already?", e.now)
		ref := fmt.Sprintf("dev:%d", seq)
		e.applyGreen(e.proposeGreen("req-f1-rated-p", ref), "req-f1-rated-a", ref)
		vitayH := e.addHandoff("boss-vitay", "typed go", "Foreign work", "brief", "go", e.now)
		for _, bad := range []string{vitayH, "vitay:1", ref, "dev:999"} {
			_, err := e.store.Propose(ProposeRequest{Project: "dev", By: testBot, RequestID: "req-f1-bad-" + strings.ReplaceAll(bad, ":", "-"),
				Items: []ProposeItemInput{{Ref: bad, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}}}, e.now.Add(time.Second))
			if err == nil {
				t.Errorf("Propose(%s) accepted", bad)
			}
		}
		if _, err := e.dev.BatchHistory("rb1", "", []uint64{999}, e.now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Errorf("BatchHistory of a missing decision: %v", err)
		}
	})

	// Foreign boss actor in dev journal refused.
	t.Run("foreign settle actor in dev journal", func(t *testing.T) {
		e := newTestEnv(t)
		seq := e.addBossDecision("Legit dev decision?", e.now)
		prop := e.proposeGreen("req-f1-actor-p", fmt.Sprintf("dev:%d", seq))
		e.applyGreen(prop, "req-f1-actor-a", fmt.Sprintf("dev:%d", seq))
		jPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "openbot", "dev", "events.jsonl")
		raw, err := os.ReadFile(jPath)
		if err != nil {
			t.Fatal(err)
		}
		// Remove list outbox so journal Recover accepts modified bytes, then swap actor to boss:boss-vitay.
		listPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", config.ServerKey(e.socket)+"-boss-dev.json")
		_ = os.Remove(listPath)
		mutated := strings.Replace(string(raw), `"boss:boss-dev"`, `"boss:boss-vitay"`, 1)
		if mutated == string(raw) {
			t.Fatal("actor boss:boss-dev not found in journal")
		}
		if err := os.WriteFile(jPath, []byte(mutated), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Pending("dev", e.now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "unexpected actor") {
			t.Fatalf("Pending with foreign actor: got %v, want unexpected actor error", err)
		}
		// Nothing of it goes to a bot on the user's undo, so the row does not block it.
		if out, err := e.store.Undo(prop.BatchID, "check by hand", e.now.Add(2*time.Second)); err != nil || out.UndoneCount != 1 || out.Status != StatusUndone {
			t.Fatalf("Undo with foreign settle actor: %+v, %v", out, err)
		}
	})

	t.Run("foreign source binding, missing source, and boss-DEV list owner refused", func(t *testing.T) {
		e := newTestEnv(t)
		seq := e.addBossDecision("Owned by dev?", e.now)
		stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		srcPath := filepath.Join(stateDir, "openbot", "dev", "source")
		origSrc, _ := os.ReadFile(srcPath)

		_ = os.WriteFile(srcPath, []byte(config.ServerKey(e.socket)+"-boss-vitay.json"), 0o600)
		if _, err := e.store.Pending("dev", e.now.Add(time.Second)); !errors.Is(err, openbot.ErrAlias) {
			t.Fatalf("foreign source: got %v, want ErrAlias", err)
		}
		_ = os.Remove(srcPath)
		if _, err := e.store.Pending("dev", e.now.Add(time.Second)); !errors.Is(err, openbot.ErrNoSource) {
			t.Fatalf("missing source: got %v, want ErrNoSource", err)
		}
		_ = os.WriteFile(srcPath, origSrc, 0o600)

		listPath := filepath.Join(stateDir, "todo", config.ServerKey(e.socket)+"-boss-dev.json")
		rawList, err := os.ReadFile(listPath)
		if err != nil {
			t.Fatal(err)
		}
		mutList := strings.Replace(string(rawList), `"boss":"boss-dev"`, `"boss":"boss-DEV"`, 1)
		if mutList == string(rawList) {
			mutList = strings.Replace(string(rawList), `"boss": "boss-dev"`, `"boss": "boss-DEV"`, 1)
		}
		_ = os.WriteFile(listPath, []byte(mutList), 0o600)
		if _, err := e.store.Pending("dev", e.now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "belongs to") {
			t.Fatalf("boss-DEV owner: got %v, want belongs to", err)
		}
		if _, err := e.dev.RateFromChatBatch(todo.ChatRatingInput{
			DecisionSeq: seq, Verdict: "agree", BatchID: "rb1", BatchHash: "sha256:x", Bot: testBot,
		}, e.now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "belongs to") {
			t.Fatalf("RateFromChatBatch boss-DEV: got %v", err)
		}
	})
}

// Findings 2, 4, 8: Append-only log tamper/truncation/pre-apply rollback, cross-server isolation & handoffs-only log deletion,
// and live-history reconciliation on replay and status.
func TestF2F4F8_AppendOnlyLogIntegrityRollbackCrossServerAndReplay(t *testing.T) {
	t.Run("tampered receipt, pre-apply rollback, and empty/corrupt log refused", func(t *testing.T) {
		e := newTestEnv(t)
		d1 := e.addBossDecision("D1?", e.now)
		d2 := e.addBossDecision("D2?", e.now.Add(time.Second))
		h1 := e.addNoCardHandoff("H1", e.now.Add(time.Second))
		r1, r2 := fmt.Sprintf("dev:%d", d1), fmt.Sprintf("dev:%d", d2)

		prop := e.proposeGreen("req-f2-p1", r1, h1)
		e.applyGreen(prop, "req-f2-a1", r1, h1)

		origLog, err := os.ReadFile(e.store.logPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := bytes.Split(bytes.TrimRight(origLog, "\n"), []byte{'\n'})
		if len(lines) != 3 {
			t.Fatalf("expected 3 log lines (propose, apply_begin, apply_done), got %d", len(lines))
		}

		// 1. Finding 4: edit apply_done applied count to 77 -> integrity refusal!
		tamperedReceipt := strings.Replace(string(origLog), `"applied":2`, `"applied":77`, 1)
		_ = os.WriteFile(e.store.logPath, []byte(tamperedReceipt), 0o600)
		if _, err := e.store.Status(prop.BatchID, testBot, true, nil, e.now.Add(4*time.Second)); !errors.As(err, new(Refused)) {
			t.Fatalf("tampered apply_done: got %v, want Refused", err)
		}

		// 2. Finding 2: truncate log back to line 1 (pre-apply rollback) -> refused because live history has rb1!
		_ = os.WriteFile(e.store.logPath, append(append([]byte{}, lines[0]...), '\n'), 0o600)
		if _, err := e.store.Propose(ProposeRequest{
			Project: "dev", By: testBot, RequestID: "req-f2-a1",
			Items: []ProposeItemInput{{Ref: r2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}},
		}, e.now.Add(4*time.Second)); err == nil || !strings.Contains(err.Error(), `status is "proposed"`) {
			t.Fatalf("pre-apply rollback Propose: got %v, want status is proposed error", err)
		}

		// 3. Empty, null, {}, truncated, missing log -> refused!
		for name, body := range map[string][]byte{
			"empty":     {},
			"null":      []byte("null\n"),
			"empty_obj": []byte("{}\n"),
			"truncated": origLog[:len(origLog)-5],
		} {
			_ = os.WriteFile(e.store.logPath, body, 0o600)
			if _, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(4*time.Second)); err == nil {
				t.Fatalf("Status(%s): want error", name)
			}
		}
		_ = os.Remove(e.store.logPath)
		if _, err := e.store.Propose(ProposeRequest{
			Project: "dev", By: testBot, RequestID: "req-f2-after-del",
			Items: []ProposeItemInput{{Ref: r2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}},
		}, e.now.Add(4*time.Second)); err == nil || !strings.Contains(err.Error(), "missing while") {
			t.Fatalf("Propose after deleting log.jsonl: got %v, want missing log error", err)
		}
	})

	t.Run("cross-server request_id uniqueness, server ownership, and handoffs-only log deletion", func(t *testing.T) {
		e := newTestEnv(t)
		hA := e.addNoCardHandoff("Server A handoff", e.now)
		hA2 := e.addNoCardHandoff("Server A handoff 2", e.now.Add(time.Second))

		sockB := e.socket + "-serverB"
		storeB, err := Open(sockB)
		if err != nil {
			t.Fatal(err)
		}
		hsB, err := inbox.OpenHandoffs(sockB)
		if err != nil {
			t.Fatal(err)
		}
		hBRec, err := hsB.AddRecord(inbox.Handoff{Kind: inbox.TypedGo, Boss: "boss-dev", Line: "B1", Brief: "B1", Go: "go", Why: "ok", Source: "page", Delivery: "message", At: e.now.Unix()})
		if err != nil {
			t.Fatal(err)
		}
		hB := inbox.NormalizeHandoffID(hBRec.ID)

		propA := e.proposeGreen("req-cross-1", hA)
		// Server B cannot reuse Server A's request_id or access Server A's batch.
		if _, err := storeB.Propose(ProposeRequest{
			Project: "dev", By: testBot, RequestID: "req-cross-1",
			Items: []ProposeItemInput{{Ref: hB, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "B."}},
		}, e.now.Add(3*time.Second)); !isRefusedCode(err, CodeRequestIDConflict) {
			t.Fatalf("cross-server propose reuse: got %v, want request_id_conflict", err)
		}
		if _, err := storeB.Status(propA.BatchID, testBot, true, nil, e.now.Add(3*time.Second)); !errors.As(err, new(Refused)) {
			t.Fatalf("cross-server Status: got %v, want Refused", err)
		}

		// Concurrent race on identical new request_id across Server A and Server B -> exactly 1 wins, 1 conflicts.
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errs[0] = e.store.Propose(ProposeRequest{
				Project: "dev", By: testBot, RequestID: "req-cross-race",
				Items: []ProposeItemInput{{Ref: hA2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "A."}},
			}, e.now.Add(4*time.Second))
		}()
		go func() {
			defer wg.Done()
			_, errs[1] = storeB.Propose(ProposeRequest{
				Project: "dev", By: testBot, RequestID: "req-cross-race",
				Items: []ProposeItemInput{{Ref: hB, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "B."}},
			}, e.now.Add(4*time.Second))
		}()
		wg.Wait()
		okN, confN := 0, 0
		for _, err := range errs {
			if err == nil {
				okN++
			} else if isRefusedCode(err, CodeRequestIDConflict) {
				confN++
			} else {
				t.Fatalf("unexpected concurrent error: %v", err)
			}
		}
		if okN != 1 || confN != 1 {
			t.Fatalf("concurrent cross-server race: ok=%d conf=%d errs=%v", okN, confN, errs)
		}

		// Handoffs-only apply on Server A, then delete log.jsonl -> Server B MUST NOT treat as fresh install!
		e.applyGreen(propA, "req-cross-apply-a", hA)
		_ = os.Remove(e.store.logPath)
		if _, err := storeB.Propose(ProposeRequest{
			Project: "dev", By: testBot, RequestID: "req-cross-after-del",
			Items: []ProposeItemInput{{Ref: hB, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "B."}},
		}, e.now.Add(5*time.Second)); err == nil || !strings.Contains(err.Error(), "missing while") {
			t.Fatalf("Server B after deleting log.jsonl on handoffs-only A: got %v, want missing log error", err)
		}
	})

	t.Run("Finding 8: replay and status refuse missing history while preserving personal upgrade", func(t *testing.T) {
		e := newTestEnv(t)
		d1 := e.addBossDecision("Replay D1?", e.now)
		h1 := e.addNoCardHandoff("Replay H1", e.now.Add(time.Second))
		r1 := fmt.Sprintf("dev:%d", d1)
		prop := e.proposeGreen("req-f8-p1", r1, h1)
		applyReq := ApplyRequest{
			BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-f8-a1",
			Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{r1, h1}, UserReply: "ok", ConfirmReply: "tak"},
		}
		if _, err := e.store.Apply(applyReq, e.now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}

		// Personal correction keeps original chat row in history -> replay STILL succeeds with Again=true, Committed=true.
		if _, err := e.dev.Rate(d1, "disagree", "user override", "--fmt", "cli", nil, e.now.Add(4*time.Second)); err != nil {
			t.Fatal(err)
		}
		again, err := e.store.Apply(applyReq, e.now.Add(5*time.Second))
		if err != nil || !again.Again || again.Committed == nil || !*again.Committed {
			t.Fatalf("replay after personal upgrade: out=%+v err=%v", again, err)
		}

		// Shorten handoffs file to remove H1 -> replay returns UncertainApply (Committed=nil, H1 unknown) and Status errors!
		hPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "handoffs", config.ServerKey(e.socket)+".json")
		unrelated, _ := json.Marshal([]inbox.Handoff{{ID: "H99", Kind: inbox.TypedGo, Boss: "boss-vitay", Line: "other", At: e.now.Unix()}})
		_ = os.WriteFile(hPath, unrelated, 0o600)

		var ua UncertainApply
		if _, err := e.store.Apply(applyReq, e.now.Add(6*time.Second)); !errors.As(err, &ua) || ua.Output.Committed != nil || ua.Output.Summary.Unknown != 1 {
			t.Fatalf("replay with missing handoff history: got err=%v out=%+v, want UncertainApply(Unknown=1)", err, ua.Output)
		}
		if _, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(6*time.Second)); err == nil {
			t.Fatal("Status with missing handoff history: expected error")
		}
	})
}

// Finding 3: Handoff current rating must match append-only Ratings history.
func TestF3_HandoffRatingVsHistoryMismatchRefused(t *testing.T) {
	e := newTestEnv(t)
	h1 := e.addNoCardHandoff("Consistency H1", e.now)
	if _, err := e.hs.RateNoCard(h1, inbox.RatingDisagree, "personal note", "user", "cli", "", e.now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	hPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "handoffs", config.ServerKey(e.socket)+".json")
	raw, err := os.ReadFile(hPath)
	if err != nil {
		t.Fatal(err)
	}
	var all []inbox.Handoff
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}

	// Case A: Personal rating in Ratings history, but Rating cleared to nil -> Pending must refuse (never treat as unrated!).
	caseA := append([]inbox.Handoff(nil), all...)
	caseA[0].Rating = nil
	dataA, _ := json.Marshal(caseA)
	_ = os.WriteFile(hPath, dataA, 0o600)
	if _, err := e.store.Pending("dev", e.now.Add(2*time.Second)); err == nil || !strings.Contains(err.Error(), "disagrees with ratings history") {
		t.Fatalf("Pending with nil Rating & personal Ratings: got %v, want mismatch error", err)
	}

	// Case B: Active chat Rating present, but Ratings array emptied -> Pending must refuse!
	caseB := append([]inbox.Handoff(nil), all...)
	caseB[0].Rating = &inbox.HandoffRating{Verdict: inbox.RatingAgree, Actor: "bot:" + testBot, Via: inbox.RatingViaOpenBotChat, Unverified: true, BatchID: "rb1", BatchHash: "sha256:x"}
	caseB[0].Ratings = nil
	dataB, _ := json.Marshal(caseB)
	_ = os.WriteFile(hPath, dataB, 0o600)
	if _, err := e.store.Pending("dev", e.now.Add(2*time.Second)); err == nil || !strings.Contains(err.Error(), "disagrees with ratings history") {
		t.Fatalf("Pending with Rating & empty Ratings: got %v, want mismatch error", err)
	}
}

// Finding 5: Every outgoing text field on decisions, handoffs, and bot Status goes through secret screening.
func TestF5_EveryOutboundFieldScreenedAndBotStatusFiltered(t *testing.T) {
	tok := "ghp_1234567890abcdefghij1234567890ab"
	e := newTestEnv(t)
	d1 := e.addBossDecision("Clean question?", e.now)
	r1 := fmt.Sprintf("dev:%d", d1)

	// Token in Type / Obvious / Rule.SHA256 / Source / Delivery -> screened out!
	if !DecisionContainsSecret(todo.DecisionRecord{Type: tok}) ||
		!DecisionContainsSecret(todo.DecisionRecord{Obvious: tok}) ||
		!DecisionContainsSecret(todo.DecisionRecord{Rule: &todo.RuleRef{ID: 1, SHA256: tok}}) ||
		!DecisionContainsSecret(todo.DecisionRecord{Who: tok}) ||
		!HandoffContainsSecret(inbox.Handoff{Source: tok}) ||
		!HandoffContainsSecret(inbox.Handoff{Delivery: tok}) {
		t.Fatal("DecisionContainsSecret/HandoffContainsSecret missed metadata token")
	}

	// Token in handoff Source/Delivery leaves ONLY ref in Pending SkippedSecretRefs.
	hSec := e.addHandoff("boss-dev", inbox.TypedGo, "Clean line", "Clean brief", "go", e.now.Add(time.Second))
	hPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "handoffs", config.ServerKey(e.socket)+".json")
	rawH, _ := os.ReadFile(hPath)
	_ = os.WriteFile(hPath, []byte(strings.Replace(string(rawH), `"delivery":"message"`, `"delivery":"`+tok+`"`, 1)), 0o600)

	pend, err := e.store.Pending("dev", e.now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(pend.SkippedSecretRefs) != 1 || pend.SkippedSecretRefs[0] != hSec {
		t.Fatalf("expected %s in SkippedSecretRefs, got %+v (items=%+v)", hSec, pend.SkippedSecretRefs, pend.Items)
	}

	// Token in user_reply / confirm_reply / undo_reason suppressed in bot Status, preserved in user Status.
	prop := e.proposeGreen("req-f5-p1", r1)
	if _, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-f5-a1",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{r1}, UserReply: "ok " + tok, ConfirmReply: "tak " + tok},
	}, e.now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Undo(prop.BatchID, "reason "+tok, e.now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	botSt, err := e.store.Status(prop.BatchID, testBot, true, nil, e.now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if botSt.UserReply != "" || botSt.ConfirmReply != "" || botSt.UndoReason != "" {
		t.Fatalf("bot Status leaked secret text: user=%q confirm=%q undo=%q", botSt.UserReply, botSt.ConfirmReply, botSt.UndoReason)
	}
	userSt, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(userSt.UserReply, tok) || !strings.Contains(userSt.UndoReason, tok) {
		t.Fatalf("local user Status lost audit text: %+v", userSt)
	}
}

// Finding 6 + Parked 2: First-item handoff & journal lock waits refuse with zero writes (apply_aborted),
// and mid-batch disable after item 0 commits returns UncertainApply with partial report.
func TestF6Parked2_SwitchRecheckedUnderLockJournalAndHandoff(t *testing.T) {
	// Parked 2: First-item HANDOFF lock-wait probe (fails if handoff_batch.go RecheckPolicy is removed!).
	t.Run("first-item handoff lock wait disables switch and writes zero ratings", func(t *testing.T) {
		e := newTestEnv(t)
		h1 := e.addNoCardHandoff("Locked handoff H1", e.now)
		prop := e.proposeGreen("req-p2-hp", h1)

		var mu sync.Mutex
		enabled := true
		checkPolicy := func(string) error {
			mu.Lock()
			ok := enabled
			mu.Unlock()
			if !ok {
				return Refused{Code: "disabled", Err: errors.New("disabled while waiting on handoff lock")}
			}
			return nil
		}

		hPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "handoffs", config.ServerKey(e.socket)+".json")
		hLock, err := openbot.LockSnapshot(hPath)
		if err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{})
		e.store.OnBeforeWriteItem = func(ref string) error {
			if ref == h1 {
				close(entered)
			}
			return nil
		}
		errCh := make(chan error, 1)
		go func() {
			_, aerr := e.store.Apply(ApplyRequest{
				BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-p2-ha",
				CheckProjectAllowed: checkPolicy,
				Payload:             ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{h1}, UserReply: "ok", ConfirmReply: "tak"},
			}, e.now.Add(time.Minute))
			errCh <- aerr
		}()
		<-entered
		time.Sleep(40 * time.Millisecond)
		mu.Lock()
		enabled = false
		mu.Unlock()
		_ = hLock.Close()

		if aerr := <-errCh; !isRefusedCode(aerr, "disabled") {
			t.Fatalf("handoff lock-wait disable: got %v, want Refused(disabled)", aerr)
		}
		hs, _ := e.hs.RecentNoCard(10)
		if hs[0].Rating != nil || len(hs[0].Ratings) != 0 {
			t.Fatalf("handoff rated despite lock-wait disable: %+v", hs[0])
		}
		// Batch returned to proposed via apply_aborted, while req-p2-ha remains burned!
		st, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(2*time.Minute))
		if err != nil || st.Status != StatusProposed {
			t.Fatalf("expected proposed after apply_aborted, got status=%s err=%v", st.Status, err)
		}
		mu.Lock()
		enabled = true
		mu.Unlock()
		e.store.OnBeforeWriteItem = nil
		if _, err := e.store.Apply(ApplyRequest{
			BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-p2-ha",
			CheckProjectAllowed: checkPolicy,
			Payload:             ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{h1}, UserReply: "ok", ConfirmReply: "tak"},
		}, e.now.Add(2*time.Minute)); !isRefusedCode(err, CodeRequestIDConflict) {
			t.Fatalf("reusing aborted request_id: got %v, want request_id_conflict", err)
		}
	})

	// Finding 6: Mid-apply disable after item 0 commits returns UncertainApply with Committed=nil and partial report.
	t.Run("mid-apply disable after item 0 returns UncertainApply with partial report", func(t *testing.T) {
		e := newTestEnv(t)
		// Sibling *.policy.json and *.approvals.json in handoffs/ must never break first Propose.
		hDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "handoffs")
		_ = os.MkdirAll(hDir, 0o700)
		_ = os.WriteFile(filepath.Join(hDir, "other.policy.json"), []byte(`{"require_cards":false}`), 0o600)
		_ = os.WriteFile(filepath.Join(hDir, "other.approvals.json"), []byte(`[{"id":"a1"}]`), 0o600)

		d1 := e.addBossDecision("Item 2 decision?", e.now)
		h1 := e.addNoCardHandoff("Item 1 handoff", e.now.Add(time.Second))
		r1 := fmt.Sprintf("dev:%d", d1)
		prop := e.proposeGreen("req-f6-p", h1, r1)

		enabled := true
		e.store.OnBeforeWriteItem = func(ref string) error {
			if ref == r1 {
				enabled = false
			}
			return nil
		}
		var ua UncertainApply
		_, err := e.store.Apply(ApplyRequest{
			BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-f6-a",
			CheckProjectAllowed: func(string) error {
				if !enabled {
					return Refused{Code: "disabled", Err: errors.New("disabled mid-apply")}
				}
				return nil
			},
			Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{h1, r1}, UserReply: "ok", ConfirmReply: "tak"},
		}, e.now.Add(time.Minute))
		if !errors.As(err, &ua) || ua.Output.Committed != nil || ua.Output.Summary.Applied != 1 || ua.Output.Summary.Errors != 1 {
			t.Fatalf("mid-apply disable: err=%v out=%+v, want UncertainApply(Applied=1, Errors=1, Committed=nil)", err, ua.Output)
		}
	})

	t.Run("resumed applying batch target-0 refusal never appends apply_aborted", func(t *testing.T) {
		e := newTestEnv(t)
		d1 := e.addBossDecision("Resumed item 2?", e.now)
		h1 := e.addNoCardHandoff("Resumed item 1", e.now.Add(time.Second))
		r1 := fmt.Sprintf("dev:%d", d1)
		prop := e.proposeGreen("req-f6-res-p", h1, r1)

		e.store.OnBeforeWriteItem = func(ref string) error {
			if ref == h1 {
				return errors.New("transient io failure on target 0")
			}
			return nil
		}
		applyReq := ApplyRequest{
			BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-f6-res-a",
			Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{h1, r1}, UserReply: "ok", ConfirmReply: "tak"},
		}
		if _, err := e.store.Apply(applyReq, e.now.Add(time.Minute)); !errors.As(err, new(UncertainApply)) {
			t.Fatalf("attempt 1: got %v, want UncertainApply", err)
		}
		enabled := true
		e.store.OnBeforeWriteItem = func(ref string) error {
			if ref == h1 {
				enabled = false
			}
			return nil
		}
		applyReq.CheckProjectAllowed = func(string) error {
			if !enabled {
				return Refused{Code: "disabled", Err: errors.New("disabled on resumed target 0")}
			}
			return nil
		}
		var ua UncertainApply
		if _, err := e.store.Apply(applyReq, e.now.Add(2*time.Minute)); !errors.As(err, &ua) || ua.Output.Committed != nil || ua.Output.Status != StatusApplying {
			t.Fatalf("resumed target-0 disable: err=%v out=%+v, want UncertainApply(StatusApplying)", err, ua.Output)
		}
		if uOut, err := e.store.Undo(prop.BatchID, "clean up partial", e.now.Add(3*time.Minute)); err != nil || uOut.UndoneCount != 1 {
			t.Fatalf("Undo after resumed partial refusal: out=%+v err=%v", uOut, err)
		}
	})
}

// Finding 7: Interrupted undo shows as "undoing" (no UndoneAt), blocks Apply, and finishes with its FIRST reason.
func TestF7_TwoPhaseCrashSafeUndoPreservesFirstReason(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.addBossDecision("Undo D1?", e.now)
	h1 := e.addNoCardHandoff("Undo H1", e.now.Add(time.Second))
	r1 := fmt.Sprintf("dev:%d", d1)
	prop := e.proposeGreen("req-f7-p", r1, h1)
	e.applyGreen(prop, "req-f7-a", r1, h1)

	// Interrupt Undo right after journal clear and BEFORE handoff undo.
	e.store.OnBeforeUndoHandoffs = func() error { return errors.New("simulated crash before handoff undo") }
	if _, err := e.store.Undo(prop.BatchID, "first reason", e.now.Add(4*time.Second)); err == nil {
		t.Fatal("expected simulated crash error")
	}

	// Status must report "undoing" with nil UndoneAt, and Apply must refuse.
	st, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(5*time.Second))
	if err != nil {
		t.Fatalf("Status during undoing: %v", err)
	}
	if st.Status != StatusUndoing || st.UndoneAt != nil || st.UndoReason != "first reason" {
		t.Fatalf("Status during undoing: status=%s undoneAt=%v reason=%q", st.Status, st.UndoneAt, st.UndoReason)
	}
	if _, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-f7-a",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{r1, h1}, UserReply: "zielone ok", ConfirmReply: "tak"},
	}, e.now.Add(5*time.Second)); !errors.As(err, new(Refused)) {
		t.Fatalf("Apply during undoing: got %v, want Refused", err)
	}

	// Retry Undo with a DIFFERENT reason, but crash right BEFORE undo_done (both stores already cleared!).
	e.store.OnBeforeUndoHandoffs = nil
	e.store.OnBeforeUndoDone = func() error { return errors.New("simulated crash before undo_done") }
	if _, err := e.store.Undo(prop.BatchID, "changed reason", e.now.Add(6*time.Second)); err == nil {
		t.Fatal("expected simulated crash before undo_done")
	}
	stMid, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(6*time.Second))
	if err != nil || stMid.Status != StatusUndoing || stMid.UndoneAt != nil {
		t.Fatalf("Status before undo_done: status=%s undoneAt=%v err=%v", stMid.Status, stMid.UndoneAt, err)
	}
	hs, _ := e.hs.RecentNoCard(10)
	if hs[0].Rating != nil || hs[0].Ratings[len(hs[0].Ratings)-1].UndoReason != "first reason" {
		t.Fatalf("H1 undo reason mismatch: %+v", hs[0].Ratings)
	}

	// Final retry finishes undo_done cleanly with zero duplicate clears and preserves "first reason".
	e.store.OnBeforeUndoDone = nil
	out, err := e.store.Undo(prop.BatchID, "third reason", e.now.Add(7*time.Second))
	if err != nil {
		t.Fatalf("Undo final retry: %v", err)
	}
	if out.Status != StatusUndone || out.UndoReason != "first reason" || out.UndoneCount != 0 || out.AlreadyUndoneCount != 2 {
		t.Fatalf("Undo final output: %+v", out)
	}
	stDone, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(8*time.Second))
	if err != nil || stDone.Status != StatusUndone || stDone.UndoneAt == nil {
		t.Fatalf("Status after undo_done: %+v err=%v", stDone, err)
	}
}

// Finding 9: State fingerprint covers Rule, Obvious, Source/Delivery, and last rating/clear seq (overlapping batches),
// plus concurrent user mutations between check and write.
func TestF9_ExpandedStateHashOverlappingBatchesAndConcurrentMutations(t *testing.T) {
	t.Run("changed rule, obvious->secret, source, delivery, and apply+undo of overlapping batch all skipped", func(t *testing.T) {
		e := newTestEnv(t)
		dRule := e.addManagerRuleDecision("Rule decision?", e.now)
		dObv := e.addManagerDecision("Obvious decision?", e.now.Add(3*time.Second))
		dOverlap := e.addBossDecision("Overlapping decision?", e.now.Add(6*time.Second))
		hSrc := e.addNoCardHandoff("Handoff source change", e.now.Add(7*time.Second))
		hOverlap := e.addNoCardHandoff("Handoff overlap", e.now.Add(8*time.Second))

		rRule, rObv, rOver := fmt.Sprintf("dev:%d", dRule), fmt.Sprintf("dev:%d", dObv), fmt.Sprintf("dev:%d", dOverlap)
		propA := e.proposeGreen("req-f9-pA", rOver, hOverlap)
		propB := e.proposeGreen("req-f9-pB", rRule, rObv, rOver, hSrc, hOverlap)

		// Apply and Undo batch A on (rOver, hOverlap) -> both now have cleared history!
		e.applyGreen(propA, "req-f9-aA", rOver, hOverlap)
		if _, err := e.store.Undo(propA.BatchID, "undo A", e.now.Add(10*time.Second)); err != nil {
			t.Fatal(err)
		}

		// Mutate hSrc's Delivery on disk.
		hPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "handoffs", config.ServerKey(e.socket)+".json")
		rawH, _ := os.ReadFile(hPath)
		_ = os.WriteFile(hPath, []byte(strings.Replace(string(rawH), `"delivery":"message"`, `"delivery":"paste"`, 1)), 0o600)

		// Mutate dRule's rule sha256 and dObv's obvious field to a token (removing list outbox so Recover accepts edits).
		stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		_ = os.Remove(filepath.Join(stateDir, "todo", config.ServerKey(e.socket)+"-boss-dev.json"))
		jPath := filepath.Join(stateDir, "openbot", "dev", "events.jsonl")
		rawJ, _ := os.ReadFile(jPath)
		mutJ := strings.ReplaceAll(string(rawJ), `"obvious":"obvious duplicate"`, `"obvious":"ghp_1234567890abcdefghij1234567890ab"`)
		mutJ = strings.ReplaceAll(mutJ, `"sha256":"`, `"sha256":"0`)
		if mutJ == string(rawJ) {
			t.Fatalf("failed to mutate obvious/rule sha256 in journal:\n%s", string(rawJ))
		}
		_ = os.WriteFile(jPath, []byte(mutJ), 0o600)

		outB := e.applyGreen(propB, "req-f9-aB", rRule, rObv, rOver, hSrc, hOverlap)
		if outB.Summary.Applied != 0 || outB.Summary.SkippedChanged != 5 {
			t.Fatalf("stale batch B should skip all 5 changed items: summary=%+v results=%+v", outB.Summary, outB.Results)
		}
	})

	t.Run("concurrent user mutations right before locked write are all skipped", func(t *testing.T) {
		e := newTestEnv(t)
		dPers := e.addBossDecision("Race personal?", e.now)
		dOver := e.addBossDecision("Race overrule?", e.now.Add(time.Second))
		dReopen := e.addBossDecision("Race reopen?", e.now.Add(2*time.Second))
		relayID, dBack := e.addManagerRelayedAnswer("Race relay?", "ok", e.now.Add(3*time.Second))
		hPers := e.addNoCardHandoff("Race H personal", e.now.Add(6*time.Second))
		hStop := e.addNoCardHandoff("Race H stop", e.now.Add(7*time.Second))

		rPers, rOver, rReopen, rBack := fmt.Sprintf("dev:%d", dPers), fmt.Sprintf("dev:%d", dOver), fmt.Sprintf("dev:%d", dReopen), fmt.Sprintf("dev:%d", dBack)
		recs, _ := e.dev.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, e.now.Add(8*time.Second))
		recBySeq := map[uint64]todo.DecisionRecord{}
		for _, r := range recs {
			recBySeq[r.Seq] = r
		}
		prop := e.proposeGreen("req-f9-race-p", rPers, rOver, rReopen, rBack, hPers, hStop)

		e.store.OnBeforeWriteItem = func(ref string) error {
			switch ref {
			case rPers:
				_, err := e.dev.Rate(dPers, "disagree", "user", "--fmt", "cli", nil, e.now.Add(9*time.Second))
				return err
			case rOver:
				_, _, err := e.dev.Overrule(recBySeq[dOver].Item, recBySeq[dOver].Question, "--fmt", "cli", e.now.Add(9*time.Second))
				return err
			case rReopen:
				_, err := e.dev.Reopen(recBySeq[dReopen].Item, recBySeq[dReopen].Question, e.now.Add(9*time.Second))
				return err
			case rBack:
				_, err := e.dev.Reopen(relayID, recBySeq[dBack].Question, e.now.Add(9*time.Second))
				return err
			case hPers:
				_, err := e.hs.RateNoCard(hPers, inbox.RatingDisagree, "user", "user", "cli", "", e.now.Add(9*time.Second))
				return err
			case hStop:
				_, _, _, _, err := e.hs.MarkFalseStart(hStop, "user", e.now.Add(9*time.Second))
				return err
			}
			return nil
		}
		out := e.applyGreen(prop, "req-f9-race-a", rPers, rOver, rReopen, rBack, hPers, hStop)
		if out.Summary.Applied != 0 || out.Summary.SkippedPersonalRating != 2 || out.Summary.SkippedOverruled != 1 || out.Summary.SkippedChanged != 3 {
			t.Fatalf("race summary=%+v results=%+v", out.Summary, out.Results)
		}
	})
}

// Parked 1 + Forged text: preserve exact reply whitespace/newlines, bound untrimmed length, reject unsafe runes.
func TestParked1AndForgedText_ReplyWhitespaceAndUnsafeRunes(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.addBossDecision("Whitespace check?", e.now)
	r1 := fmt.Sprintf("dev:%d", d1)
	prop := e.proposeGreen("req-p1-p", r1)

	// Reject padded reply exceeding MaxConfirmReplyRunes.
	if _, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-p1-long",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{r1}, UserReply: "ok", ConfirmReply: strings.Repeat(" ", MaxConfirmReplyRunes) + "x"},
	}, e.now.Add(time.Minute)); !errors.As(err, new(InvalidInput)) {
		t.Fatalf("over-length padded reply: got %v, want InvalidInput", err)
	}
	// Reject unsafe runes in rationale, reply, undo reason.
	for _, bad := range []string{"a\rb", "a\u2028b", "a\u2029b", "a\u202eb", "a\x1b[31mb"} {
		if _, err := checkSingleLineText("f", bad, 100, true); err == nil {
			t.Fatalf("checkSingleLineText accepted %q", bad)
		}
		if _, err := checkReplyText("f", bad, 100); err == nil {
			t.Fatalf("checkReplyText accepted %q", bad)
		}
	}

	// Preserve exact whitespace and trailing newline in user_reply and confirm_reply.
	rawUser, rawConfirm := "  OK \n", "tak\n"
	if _, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-p1-a",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{r1}, UserReply: rawUser, ConfirmReply: rawConfirm},
	}, e.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	st, err := e.store.Status(prop.BatchID, testBot, true, nil, e.now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if st.UserReply != rawUser || st.ConfirmReply != rawConfirm {
		t.Fatalf("Status trimmed replies: got user=%q confirm=%q, want %q and %q", st.UserReply, st.ConfirmReply, rawUser, rawConfirm)
	}
}
