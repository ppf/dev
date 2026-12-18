package ratingbatch

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/todo"
)

var errSwitchOff = Refused{Code: CodeForbiddenProject, Err: errors.New("bot_decision_ratings is off")}

// switchAfter returns a project check that passes on its first n calls and is revoked from then on.
func switchAfter(n int) (check func(string) error, calls *int) {
	calls = new(int)
	return func(string) error {
		*calls++
		if *calls > n {
			return errSwitchOff
		}
		return nil
	}, calls
}

func (e *testEnv) logBytes() string {
	e.t.Helper()
	data, err := os.ReadFile(e.store.logPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		e.t.Fatal(err)
	}
	return string(data)
}

func TestApplyAndStatusUnderAnotherSignature(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.addBossDecision("Signature D1?", e.now)
	h1 := e.addNoCardHandoff("Signature H1", e.now.Add(time.Second))
	r1 := fmt.Sprintf("dev:%d", d1)
	prop := e.proposeGreen("req-sig-p", r1, h1)

	const applier = "Other Bot"
	out, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: applier, RequestID: "req-sig-a",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{r1, h1}, UserReply: "ok", ConfirmReply: "tak"},
	}, e.now.Add(time.Minute))
	if err != nil || out.Summary.Applied != 2 {
		t.Fatalf("Apply by %s: out=%+v err=%v", applier, out, err)
	}
	st, err := e.store.Status(prop.BatchID, applier, true, nil, e.now.Add(2*time.Minute))
	if err != nil || st.By != testBot || st.AppliedBy != applier {
		t.Fatalf("Status by %s: by=%q applied_by=%q err=%v", applier, st.By, st.AppliedBy, err)
	}
	// The log reloads with the applier kept apart from the proposer.
	reopened, err := Open(e.socket)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := reopened.Status(prop.BatchID, testBot, true, nil, e.now.Add(2*time.Minute)); err != nil || st.AppliedBy != applier {
		t.Fatalf("Status after reload: applied_by=%q err=%v", st.AppliedBy, err)
	}

	recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, e.now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Seq == d1 && (r.Rating == nil || r.Rating.Bot != applier || r.Rating.Actor != "bot:"+applier || r.Rating.ProposedBy != testBot) {
			t.Fatalf("decision rating attribution: %+v", r.Rating)
		}
	}
	hs, err := e.hs.RecentNoCard(10)
	if err != nil || len(hs) != 1 || hs[0].Rating == nil {
		t.Fatalf("handoffs: %+v, %v", hs, err)
	}
	if r := hs[0].Rating; r.Bot != applier || r.Actor != "bot:"+applier || r.ProposedBy != testBot {
		t.Fatalf("handoff rating attribution: bot=%q actor=%q proposed_by=%q", r.Bot, r.Actor, r.ProposedBy)
	}
}

func TestProposeRechecksSwitchUnderLock(t *testing.T) {
	e := newTestEnv(t)
	ref := fmt.Sprintf("dev:%d", e.addBossDecision("Propose switch?", e.now))
	items := []ProposeItemInput{{Ref: ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}}
	req := ProposeRequest{Project: "dev", By: testBot, RequestID: "req-sw-p", Items: items}

	// Revoked before the lock: nothing is read or written, and a stored receipt is not replayed.
	prop := e.proposeGreen("req-sw-p", ref)
	before := e.logBytes()
	req.CheckProjectAllowed, _ = switchAfter(0)
	if _, err := e.store.Propose(req, e.now.Add(time.Minute)); !errors.Is(err, errSwitchOff) {
		t.Fatalf("retry of %s with switch off: got %v, want the off refusal", prop.BatchID, err)
	}
	req.RequestID = "req-sw-p2"
	if _, err := e.store.Propose(req, e.now.Add(time.Minute)); !errors.Is(err, errSwitchOff) {
		t.Fatalf("new propose with switch off: got %v, want the off refusal", err)
	}

	// Revoked between the live read and the commit.
	check, calls := switchAfter(1)
	req.CheckProjectAllowed = check
	if _, err := e.store.Propose(req, e.now.Add(time.Minute)); !errors.Is(err, errSwitchOff) || *calls != 2 {
		t.Fatalf("propose revoked before commit: got %v after %d checks, want the off refusal after 2", err, *calls)
	}
	if after := e.logBytes(); after != before {
		t.Fatalf("log changed with the switch off:\n%s", strings.TrimPrefix(after, before))
	}
}

func TestApplyAndStatusRevealNothingWithSwitchOff(t *testing.T) {
	e := newTestEnv(t)
	ref := fmt.Sprintf("dev:%d", e.addBossDecision("Reveal switch?", e.now))
	prop := e.proposeGreen("req-rv-p", ref)
	before := e.logBytes()

	off, _ := switchAfter(0)
	var errs []string
	for _, id := range []string{prop.BatchID, "rb99"} {
		for _, by := range []string{testBot, "Other Bot"} {
			_, aerr := e.store.Apply(ApplyRequest{
				BatchID: id, BatchHash: prop.BatchHash, By: by, RequestID: "req-rv-a", CheckProjectAllowed: off,
				Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{ref}, UserReply: "ok", ConfirmReply: "tak"},
			}, e.now.Add(time.Minute))
			_, serr := e.store.Status(id, by, true, off, e.now.Add(time.Minute))
			errs = append(errs, fmt.Sprint(aerr), fmt.Sprint(serr))
		}
	}
	for _, got := range errs {
		if got != errSwitchOff.Error() {
			t.Fatalf("with switch off got %q, want only %q for every batch id and signature", got, errSwitchOff.Error())
		}
	}

	// Status revoked after its reads returns no view.
	check, calls := switchAfter(1)
	if st, err := e.store.Status(prop.BatchID, testBot, true, check, e.now.Add(time.Minute)); !errors.Is(err, errSwitchOff) || st.BatchID != "" || *calls != 2 {
		t.Fatalf("status revoked before return: st=%+v err=%v checks=%d", st, err, *calls)
	}
	// Apply revoked between the reads and apply_begin writes nothing.
	check, _ = switchAfter(1)
	if _, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-rv-a2", CheckProjectAllowed: check,
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{ref}, UserReply: "ok", ConfirmReply: "tak"},
	}, e.now.Add(time.Minute)); !errors.Is(err, errSwitchOff) {
		t.Fatalf("apply revoked before apply_begin: got %v", err)
	}
	if after := e.logBytes(); after != before {
		t.Fatalf("log changed with the switch off:\n%s", strings.TrimPrefix(after, before))
	}
}

func TestApplyRevokedMidwayHidesQueue(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.addBossDecision("Mid D1?", e.now)
	h1 := e.addNoCardHandoff("Mid H1", e.now.Add(time.Second))
	r1 := fmt.Sprintf("dev:%d", d1)
	prop := e.proposeGreen("req-mid-p", h1, r1)
	// An unrelated decision created after the proposal must not show.
	e.addBossDecision("Unrelated later?", e.now.Add(10*time.Second))

	enabled := true
	e.store.OnBeforeWriteItem = func(ref string) error {
		if ref == r1 {
			enabled = false
		}
		return nil
	}
	var ua UncertainApply
	_, err := e.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-mid-a",
		CheckProjectAllowed: func(string) error {
			if !enabled {
				return errSwitchOff
			}
			return nil
		},
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{h1, r1}, UserReply: "ok", ConfirmReply: "tak"},
	}, e.now.Add(time.Minute))
	if !errors.As(err, &ua) {
		t.Fatalf("mid-apply revoke: got %v, want UncertainApply", err)
	}
	o := ua.Output
	if o.Committed != nil || o.Summary.Applied != 1 || o.Summary.Errors != 1 || len(o.Results) != 2 || !strings.Contains(o.Error, "switched off during apply") {
		t.Fatalf("partial-write report lost: %+v", o)
	}
	if len(o.RemainingRefs) != 0 || o.Summary.RemainingUnrated != 0 || o.Summary.RemainingSkippedSecrets != 0 {
		t.Fatalf("queue details shown after revoke: remaining_refs=%v summary=%+v", o.RemainingRefs, o.Summary)
	}
}

// lastCheckRevoked counts the switch checks of one call with the switch on (pinned to want, so a dropped
// check fails), then returns a check that revokes the switch at that call's last check.
func lastCheckRevoked(t *testing.T, want int, run func(check func(string) error) error) func(string) error {
	t.Helper()
	n := 0
	if err := run(func(string) error { n++; return nil }); err != nil {
		t.Fatalf("counting run: %v", err)
	}
	if n != want {
		t.Fatalf("counting run made %d switch checks, want %d", n, want)
	}
	check, _ := switchAfter(n - 1)
	return check
}

func TestSwitchRevokedAtLastCheckHidesQueueAndReceipts(t *testing.T) {
	type env struct {
		*testEnv
		ref  string
		prop ProposeOutput
	}
	// Each env points the process at its own state dir, so a twin env made first sizes the first apply.
	setup := func() env {
		e := newTestEnv(t)
		ref := fmt.Sprintf("dev:%d", e.addBossDecision("Last D1?", e.now))
		e.addBossDecision("Last unrelated?", e.now.Add(time.Second))
		return env{e, ref, e.proposeGreen("req-last-p", ref)}
	}
	apply := func(e env, check func(string) error) (ApplyOutput, error) {
		return e.store.Apply(ApplyRequest{
			BatchID: e.prop.BatchID, BatchHash: e.prop.BatchHash, By: testBot, RequestID: "req-last-a", CheckProjectAllowed: check,
			Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{e.ref}, UserReply: "ok", ConfirmReply: "tak"},
		}, e.now.Add(time.Minute))
	}
	twin := setup()
	// 5 checks: before the log, before apply_begin, at the item write, after the writes, after the queue read.
	check := lastCheckRevoked(t, 5, func(c func(string) error) error { _, err := apply(twin, c); return err })

	e := setup()
	var ua UncertainApply
	if _, err := apply(e, check); !errors.As(err, &ua) {
		t.Fatalf("apply revoked at last check: got %v, want UncertainApply", err)
	}
	if o := ua.Output; o.Committed != nil || o.Summary.Applied != 1 || len(o.RemainingRefs) != 0 || o.Summary.RemainingUnrated != 0 {
		t.Fatalf("apply revoked after queue read: %+v", o)
	}
	if strings.Contains(e.logBytes(), kindApplyDone) {
		t.Fatal("apply_done written with the switch off")
	}

	// Resumed with the switch on it finishes; a replay revoked at its last check returns no receipt.
	if out, err := apply(e, nil); err != nil || out.Committed == nil || !*out.Committed {
		t.Fatalf("resumed apply: out=%+v err=%v", out, err)
	}
	check = lastCheckRevoked(t, 2, func(c func(string) error) error { _, err := apply(e, c); return err })
	if out, err := apply(e, check); !errors.Is(err, errSwitchOff) || out.BatchID != "" {
		t.Fatalf("apply replay revoked: out=%+v err=%v", out, err)
	}

	propose := func(check func(string) error) error {
		_, err := e.store.Propose(ProposeRequest{Project: "dev", By: testBot, RequestID: "req-last-p", CheckProjectAllowed: check,
			Items: []ProposeItemInput{{Ref: e.ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}}}, e.now.Add(2*time.Second))
		return err
	}
	if err := propose(lastCheckRevoked(t, 2, propose)); !errors.Is(err, errSwitchOff) {
		t.Fatalf("propose replay revoked: got %v", err)
	}
}
