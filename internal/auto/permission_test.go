package auto

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/todo"
)

func testPermProject(name string, perm, todoOn bool, maxConsec int) config.Project {
	return config.Project{
		Name: name,
		Path: "/tmp/" + name,
		AutoMode: &config.AutoModeConfig{
			Enabled:        true,
			Todo:           todoOn,
			Permission:     perm,
			AllowActions:   []string{ActionTodoAnswer},
			MaxConsecutive: maxConsec,
		},
	}
}

func testPermDialog(project, session, nonce, key string) PermissionDialog {
	return PermissionDialog{
		Session:       session,
		Project:       project,
		Boss:          "boss-" + project,
		Agent:         "Claude Code",
		Tool:          "Bash",
		Nonce:         nonce,
		Key:           key,
		Title:         "Do you want to proceed?",
		Head:          "Bash command",
		Body:          "go test ./...",
		CommandSHA256: "abc123",
		Options: []PermissionOption{
			{Num: 1, Label: "Yes"},
			{Num: 2, Label: "Yes, and don't ask again for go test", Permanent: true, Keeps: "project"},
			{Num: 3, Label: "Yes, and switch to auto mode", Permanent: true, Keeps: "mode"},
			{Num: 4, Label: "No"},
		},
	}
}

func testQuestionDialog(project, session, nonce, key string) PermissionDialog {
	return PermissionDialog{
		Session: session,
		Project: project,
		Boss:    "boss-" + project,
		Agent:   "Claude Code",
		Tool:    "AskUserQuestion",
		Nonce:   nonce,
		Key:     key,
		Title:   "Pick format",
		Questions: []PermissionQuestion{
			{
				Question: "Pick format",
				Header:   "Format",
				Options: []PermissionQuestionOption{
					{Label: "JSON", Desc: "Machine readable"},
					{Label: "Text", Desc: "Human readable"},
				},
			},
		},
	}
}

func TestPermissionGateChecksAllConditions(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testPermProject("alpha", true, false, 5)
	st := State{Enabled: true, Until: now.Add(time.Hour)}

	t.Run("disabled expired bot_mismatch", func(t *testing.T) {
		dlg := testPermDialog("alpha", "w1", "n1", "k1")
		if err := CheckPendingPermissionGate(State{Enabled: false}, proj, "bot-1", dlg, now); gateCode(err) != GateDisabled {
			t.Fatalf("got %v, want %s", err, GateDisabled)
		}
		if err := CheckPendingPermissionGate(State{Enabled: true, Until: now}, proj, "bot-1", dlg, now); gateCode(err) != GateExpired {
			t.Fatalf("got %v, want %s", err, GateExpired)
		}
		if err := CheckPendingPermissionGate(State{Enabled: true, Until: now.Add(time.Hour), BotID: "bot-a"}, proj, "bot-b", dlg, now); gateCode(err) != GateBotMismatch {
			t.Fatalf("got %v, want %s", err, GateBotMismatch)
		}
	})

	t.Run("project permission flag off", func(t *testing.T) {
		dlg := testPermDialog("alpha", "w1", "n1", "k1")
		pOff := config.Project{Name: "alpha"}
		if err := CheckPendingPermissionGate(st, pOff, "bot-1", dlg, now); gateCode(err) != GateProjectDisabled {
			t.Fatalf("got %v, want %s", err, GateProjectDisabled)
		}
		pTodoOnly := testPermProject("alpha", false, true, 5)
		if err := CheckPendingPermissionGate(st, pTodoOnly, "bot-1", dlg, now); gateCode(err) != GatePermissionDisabled {
			t.Fatalf("got %v, want %s", err, GatePermissionDisabled)
		}
	})

	t.Run("read_only answered cut no_right blocked", func(t *testing.T) {
		for name, mod := range map[string]func(*PermissionDialog){
			"read_only": func(d *PermissionDialog) { d.ReadOnly = true },
			"answered":  func(d *PermissionDialog) { d.Answered = true },
			"cut":       func(d *PermissionDialog) { d.Cut = true },
			"no_right":  func(d *PermissionDialog) { d.NoRight = true },
		} {
			dlg := testPermDialog("alpha", "w1", "n1", "k1")
			mod(&dlg)
			if err := CheckPendingPermissionGate(st, proj, "bot-1", dlg, now); gateCode(err) != GateReadOnly {
				t.Errorf("%s: got %v, want %s", name, err, GateReadOnly)
			}
		}
	})

	t.Run("permanent options hard blocked, allow_once and deny allowed", func(t *testing.T) {
		dlg := testPermDialog("alpha", "w1", "n1", "k1")
		// Safe allow_once option #1.
		opt, dec, err := ResolvePermissionOption(dlg, 1, DecisionAllowOnce)
		if err != nil || opt.Num != 1 || dec != DecisionAllowOnce {
			t.Fatalf("option 1 allow_once = (%+v, %q, %v)", opt, dec, err)
		}
		// Safe deny option #4 by decision alone.
		opt, dec, err = ResolvePermissionOption(dlg, 0, DecisionDeny)
		if err != nil || opt.Num != 4 || dec != DecisionDeny {
			t.Fatalf("decision deny = (%+v, %q, %v)", opt, dec, err)
		}
		// Permanent options #2 (KeepsProject) and #3 (KeepsMode) hard blocked.
		for _, num := range []int{2, 3} {
			if _, _, err := ResolvePermissionOption(dlg, num, ""); gateCode(err) != GatePermanentOption {
				t.Errorf("option %d: got %v, want %s", num, err, GatePermanentOption)
			}
		}
		// Even if Permanent=false, KeepsSession / KeepsProject / KeepsMode or "Allow always" label is hard blocked.
		sneaky := PermissionDialog{
			Session: "w1", Project: "alpha", Tool: "Bash", Nonce: "n2", Key: "k2",
			Options: []PermissionOption{
				{Num: 1, Label: "Allow always"},
				{Num: 2, Label: "Yes", Keeps: "session"},
				{Num: 3, Label: "Yes", Keeps: "project"},
				{Num: 4, Label: "Yes", Keeps: "mode"},
				{Num: 5, Label: "Yes, allow for this session"},
			},
		}
		for _, num := range []int{1, 2, 3, 4, 5} {
			if _, _, err := ResolvePermissionOption(sneaky, num, ""); gateCode(err) != GatePermanentOption {
				t.Errorf("sneaky option %d: got %v, want %s", num, err, GatePermanentOption)
			}
		}
		// Dialog with ONLY permanent options fails CheckPermissionDialog.
		if err := CheckPermissionDialog(sneaky); gateCode(err) != GatePermanentOption {
			t.Fatalf("all-permanent dialog: got %v, want %s", err, GatePermanentOption)
		}
		// Decision mismatch with option number fails.
		if _, _, err := ResolvePermissionOption(dlg, 1, DecisionDeny); gateCode(err) != GateInvalidChoice {
			t.Fatalf("option 1 with deny: got %v, want %s", err, GateInvalidChoice)
		}
		// AllowedPermissionOptions strips permanent options.
		safe := AllowedPermissionOptions(dlg)
		if len(safe) != 2 || safe[0].Num != 1 || safe[0].Decision != DecisionAllowOnce || safe[1].Num != 4 || safe[1].Decision != DecisionDeny {
			t.Fatalf("AllowedPermissionOptions = %+v", safe)
		}
	})

	t.Run("invisible chars in every dialog field and bot fields", func(t *testing.T) {
		bad := "clean\u202ehidden"
		mutations := []struct {
			name string
			mod  func(*PermissionDialog)
		}{
			{"unseen_flag", func(d *PermissionDialog) { d.Unseen = true }},
			{"session", func(d *PermissionDialog) { d.Session = bad }},
			{"boss", func(d *PermissionDialog) { d.Boss = bad }},
			{"agent", func(d *PermissionDialog) { d.Agent = bad }},
			{"tool", func(d *PermissionDialog) { d.Tool = bad }},
			{"title", func(d *PermissionDialog) { d.Title = bad }},
			{"command", func(d *PermissionDialog) { d.Command = bad }},
			{"file", func(d *PermissionDialog) { d.File = bad }},
			{"url", func(d *PermissionDialog) { d.URL = "https://example.com/" + bad }},
			{"head", func(d *PermissionDialog) { d.Head = bad }},
			{"body", func(d *PermissionDialog) { d.Body = bad }},
			{"note", func(d *PermissionDialog) { d.Note = bad }},
			{"cwd", func(d *PermissionDialog) { d.Cwd = bad }},
			{"tabs", func(d *PermissionDialog) { d.Tabs = []string{bad} }},
			{"option_label", func(d *PermissionDialog) { d.Options[0].Label = bad }},
			{"option_desc", func(d *PermissionDialog) { d.Options[0].Desc = bad }},
			{"question_text", func(d *PermissionDialog) {
				*d = testQuestionDialog("alpha", "w1", "n1", "k1")
				d.Questions[0].Question = bad
			}},
			{"question_header", func(d *PermissionDialog) {
				*d = testQuestionDialog("alpha", "w1", "n1", "k1")
				d.Questions[0].Header = bad
			}},
			{"question_option_label", func(d *PermissionDialog) {
				*d = testQuestionDialog("alpha", "w1", "n1", "k1")
				d.Questions[0].Options[0].Label = bad
			}},
			{"question_option_desc", func(d *PermissionDialog) {
				*d = testQuestionDialog("alpha", "w1", "n1", "k1")
				d.Questions[0].Options[0].Desc = bad
			}},
			{"question_option_preview", func(d *PermissionDialog) {
				*d = testQuestionDialog("alpha", "w1", "n1", "k1")
				d.Questions[0].Options[0].Preview = bad
			}},
		}
		for _, m := range mutations {
			dlg := testPermDialog("alpha", "w1", "n1", "k1")
			m.mod(&dlg)
			if err := CheckPendingPermissionGate(st, proj, "bot-1", dlg, now); gateCode(err) != GateInvisibleChars {
				t.Errorf("%s: got %v, want %s", m.name, err, GateInvisibleChars)
			}
		}

		// Bot reason and question pick text with invisible chars must fail.
		badReasonReq := PermissionDecideRequest{
			Kind:      KindPermission,
			Session:   "w1",
			Nonce:     "n1",
			Key:       "k1",
			Decision:  DecisionAllowOnce,
			Reason:    "looks\u200bgood",
			BotID:     "bot-1",
			RequestID: "perm-bad-reason",
		}
		if err := CheckPermissionDecisionGate(st, proj, badReasonReq, now); gateCode(err) != GateInvisibleChars {
			t.Fatalf("bad bot reason: got %v, want %s", err, GateInvisibleChars)
		}
		badPickReq := PermissionDecideRequest{
			Kind:      KindQuestion,
			Session:   "w1",
			Nonce:     "n1",
			Key:       "k1",
			Picks:     []PermissionPick{{Text: "answer\u202ehidden"}},
			Reason:    "safe reason",
			BotID:     "bot-1",
			RequestID: "perm-bad-pick",
		}
		if err := CheckPermissionDecisionGate(st, proj, badPickReq, now); gateCode(err) != GateInvisibleChars {
			t.Fatalf("bad pick text: got %v, want %s", err, GateInvisibleChars)
		}
	})
}

func TestPermissionEscalationPersistsUntilDialogChangesOrUserIntervention(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testPermProject("alpha", true, false, 5)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	dlg := testPermDialog("alpha", "w1", "n1", "k1")
	if err := st.EscalatePermission(proj, PermissionEscalateRequest{
		Kind:    KindPermission,
		Session: "w1",
		Nonce:   "n1",
		Key:     "k1",
		Tool:    "Bash",
		BotID:   "bot-1",
		Reason:  "uncertain command",
	}, now); err != nil {
		t.Fatalf("EscalatePermission: %v", err)
	}

	// Same dialog is filtered out from pending.
	kept, err := st.FilterPendingPermissions(proj, "bot-1", []PermissionDialog{dlg}, now)
	if err != nil {
		t.Fatalf("FilterPendingPermissions: %v", err)
	}
	if len(kept) != 0 {
		t.Fatalf("escalated dialog returned in pending: %+v", kept)
	}

	// Status reports escalated count.
	status, err := st.Status(now)
	if err != nil || status.EscalatedCount != 1 {
		t.Fatalf("status = %+v, err=%v; want escalated_count=1", status, err)
	}

	// Deciding on escalated dialog is refused with GateEscalated.
	_, err = st.DecidePermission(proj, PermissionDecideRequest{
		Kind:      KindPermission,
		Session:   "w1",
		Nonce:     "n1",
		Key:       "k1",
		Decision:  DecisionAllowOnce,
		Reason:    "retry",
		BotID:     "bot-1",
		RequestID: "esc-dec-1",
	}, func(string, func() error) (PermissionExecResult, error) {
		t.Fatal("execute should not run on escalated dialog")
		return PermissionExecResult{}, nil
	}, now)
	if gateCode(err) != GateEscalated {
		t.Fatalf("decide on escalated = %v, want %s", err, GateEscalated)
	}

	// New nonce/key is eligible.
	dlg2 := testPermDialog("alpha", "w1", "n2", "k2")
	kept, err = st.FilterPendingPermissions(proj, "bot-1", []PermissionDialog{dlg2}, now)
	if err != nil || len(kept) != 1 {
		t.Fatalf("new dialog kept = %+v, err=%v", kept, err)
	}

	// User dialog intervention clears escalation for (session, nonce).
	if err := st.RecordUserDialogIntervention("w1", "n1", now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordUserDialogIntervention: %v", err)
	}
	kept, err = st.FilterPendingPermissions(proj, "bot-1", []PermissionDialog{dlg}, now.Add(time.Minute))
	if err != nil || len(kept) != 1 {
		t.Fatalf("after user intervention kept = %+v, err=%v", kept, err)
	}
}

func TestPermissionDecideIdempotencySharedFuseAndRollback(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testPermProject("alpha", true, true, 2)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	// 1st decision is a V1 todo decision -> consecutive = 1.
	_, err := st.Decide(proj, DecideRequest{
		ItemID: 1, Rev: 1, Pick: "Merge", Reason: "green", BotID: "bot-1", Action: ActionTodoAnswer, RequestID: "shared-1",
	}, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		it := testItem(1, 1)
		return todo.AutoDecisionResult{Item: it, Seq: 1, Rev: 1}, check(it)
	}, now)
	if err != nil {
		t.Fatalf("V1 Decide: %v", err)
	}

	// Reusing V1 request-id for permission -> ErrRequestIDConflict.
	_, err = st.DecidePermission(proj, PermissionDecideRequest{
		Kind: KindPermission, Session: "w1", Nonce: "n1", Key: "k1", Decision: DecisionAllowOnce,
		Reason: "ok", BotID: "bot-1", RequestID: "shared-1",
	}, func(string, func() error) (PermissionExecResult, error) {
		t.Fatal("execute must not run on request_id conflict")
		return PermissionExecResult{}, nil
	}, now)
	if !errors.Is(err, ErrRequestIDConflict) {
		t.Fatalf("cross-kind conflict err = %v, want ErrRequestIDConflict", err)
	}

	// Failed execute (nothing sent) rolls back consecutive slot!
	_, err = st.DecidePermission(proj, PermissionDecideRequest{
		Kind: KindPermission, Session: "w1", Nonce: "n-gone", Key: "k-gone", Decision: DecisionAllowOnce,
		Reason: "ok", BotID: "bot-1", RequestID: "shared-gone",
	}, func(string, func() error) (PermissionExecResult, error) {
		return PermissionExecResult{Committed: false}, GateError{Code: GateDialogChanged, Message: "dialog gone"}
	}, now)
	if gateCode(err) != GateDialogChanged {
		t.Fatalf("gone err = %v, want %s", err, GateDialogChanged)
	}
	status, _ := st.Status(now)
	if status.Consecutive != 1 {
		t.Fatalf("consecutive after rollback = %d, want 1", status.Consecutive)
	}

	// 2nd decision is V2 permission -> consecutive = 2 (reaches cap 2).
	execCalls := 0
	permReq := PermissionDecideRequest{
		Kind: KindPermission, Session: "w1", Nonce: "n1", Key: "k1", CommandSHA256: "abc123",
		Option: 1, Decision: DecisionAllowOnce, Reason: "safe test run", BotID: "bot-1", RequestID: "shared-2",
	}
	res, err := st.DecidePermission(proj, permReq, func(_ string, checkActive func() error) (PermissionExecResult, error) {
		if err := checkActive(); err != nil {
			return PermissionExecResult{}, err
		}
		execCalls++
		return PermissionExecResult{Committed: true, Result: "sent", Tool: "Bash", Option: 1, Pick: "Yes", Action: ActionPermissionAllowOnce}, nil
	}, now)
	if err != nil || res.Idempotent || execCalls != 1 || res.Receipt.Option != 1 {
		t.Fatalf("V2 DecidePermission = %+v, calls=%d, err=%v", res, execCalls, err)
	}

	// Idempotent replay does not re-execute and does not fail max_consecutive.
	resAgain, err := st.DecidePermission(proj, permReq, func(string, func() error) (PermissionExecResult, error) {
		t.Fatal("idempotent replay must not re-execute")
		return PermissionExecResult{}, nil
	}, now.Add(time.Second))
	if err != nil || !resAgain.Idempotent || resAgain.Receipt.RequestID != "shared-2" {
		t.Fatalf("idempotent replay = %+v, err=%v", resAgain, err)
	}

	// Conflicting request-id -> ErrRequestIDConflict.
	conflictReq := permReq
	conflictReq.Decision = DecisionDeny
	if _, err := st.DecidePermission(proj, conflictReq, func(string, func() error) (PermissionExecResult, error) {
		return PermissionExecResult{}, nil
	}, now.Add(time.Second)); !errors.Is(err, ErrRequestIDConflict) {
		t.Fatalf("conflict err = %v, want ErrRequestIDConflict", err)
	}

	// 3rd decision blocked by shared max_consecutive = 2.
	_, err = st.DecidePermission(proj, PermissionDecideRequest{
		Kind: KindPermission, Session: "w1", Nonce: "n2", Key: "k2", Decision: DecisionDeny,
		Reason: "block", BotID: "bot-1", RequestID: "shared-3",
	}, func(string, func() error) (PermissionExecResult, error) {
		t.Fatal("must not execute past max_consecutive")
		return PermissionExecResult{}, nil
	}, now.Add(2*time.Second))
	if gateCode(err) != GateMaxConsecutive {
		t.Fatalf("3rd decision err = %v, want %s", err, GateMaxConsecutive)
	}

	// Manual user dialog intervention resets shared consecutive counter -> 3rd succeeds!
	if err := st.RecordUserDialogIntervention("w1", "n99", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	res3, err := st.DecidePermission(proj, PermissionDecideRequest{
		Kind: KindPermission, Session: "w1", Nonce: "n2", Key: "k2", Decision: DecisionDeny,
		Reason: "block", BotID: "bot-1", RequestID: "shared-3",
	}, func(_ string, checkActive func() error) (PermissionExecResult, error) {
		if err := checkActive(); err != nil {
			return PermissionExecResult{}, err
		}
		return PermissionExecResult{Committed: true, Result: "sent", Tool: "Bash", Option: 4, Pick: "No", Action: ActionPermissionDeny}, nil
	}, now.Add(4*time.Second))
	if err != nil || res3.Receipt.Action != ActionPermissionDeny {
		t.Fatalf("3rd decision after reset = %+v, err=%v", res3, err)
	}
}

func TestPermissionConsecutiveFuseAtomicUnderRace(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testPermProject("alpha", true, true, 5)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	var succeeded atomic.Int32
	var wg sync.WaitGroup
	for i := 1; i <= 12; i++ {
		wg.Go(func() {
			if i%2 == 0 {
				_, err := st.Decide(proj, DecideRequest{
					ItemID: i, Rev: 1, Pick: "Merge", Reason: "green", BotID: "bot-1", Action: ActionTodoAnswer,
					RequestID: fmt.Sprintf("mix-todo-%d", i),
				}, func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
					it := testItem(i, 1)
					return todo.AutoDecisionResult{Item: it, Seq: uint64(i), Rev: 1}, check(it)
				}, now)
				if err == nil {
					succeeded.Add(1)
				}
				return
			}
			_, err := st.DecidePermission(proj, PermissionDecideRequest{
				Kind: KindPermission, Session: "w1", Nonce: fmt.Sprintf("n%d", i), Key: fmt.Sprintf("k%d", i),
				Decision: DecisionAllowOnce, Reason: "safe", BotID: "bot-1", RequestID: fmt.Sprintf("mix-perm-%d", i),
			}, func(_ string, checkActive func() error) (PermissionExecResult, error) {
				if err := checkActive(); err != nil {
					return PermissionExecResult{}, err
				}
				return PermissionExecResult{Committed: true, Result: "sent", Tool: "Bash", Option: 1, Pick: "Yes", Action: ActionPermissionAllowOnce}, nil
			}, now)
			if err == nil {
				succeeded.Add(1)
			}
		})
	}
	wg.Wait()

	if got := succeeded.Load(); got != 5 {
		t.Fatalf("concurrent mixed decisions succeeded = %d, want exact cap 5", got)
	}
	status, err := st.Status(now)
	if err != nil || status.Consecutive != 5 {
		t.Fatalf("status = %+v, err=%v; want consecutive=5", status, err)
	}
}

func TestPermissionTOCTOUDisableBeforeExecute(t *testing.T) {
	st := OpenDir(t.TempDir())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	proj := testPermProject("alpha", true, false, 5)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	sent := false
	_, err := st.DecidePermission(proj, PermissionDecideRequest{
		Kind: KindPermission, Session: "w1", Nonce: "n1", Key: "k1", Decision: DecisionAllowOnce,
		Reason: "safe", BotID: "bot-1", RequestID: "toctou-1",
	}, func(_ string, checkActive func() error) (PermissionExecResult, error) {
		// Simulate `dev auto off` racing before send-keys!
		if _, derr := st.Disable("terminal", now.Add(time.Second)); derr != nil {
			t.Fatalf("Disable during execute: %v", derr)
		}
		if err := checkActive(); err != nil {
			return PermissionExecResult{Committed: false}, err
		}
		sent = true
		return PermissionExecResult{Committed: true, Result: "sent"}, nil
	}, now)
	if sent {
		t.Fatal("action must NOT execute after concurrent disable")
	}
	if gateCode(err) != GateDisabled {
		t.Fatalf("err = %v, want %s", err, GateDisabled)
	}
	status, _ := st.Status(now.Add(2 * time.Second))
	if status.Enabled || status.Consecutive != 0 {
		t.Fatalf("status after TOCTOU disable = %+v, want disabled & consecutive=0", status)
	}
}

func TestPermissionTOCTOUExpireBeforeExecute(t *testing.T) {
	st := OpenDir(t.TempDir())
	proj := testPermProject("alpha", true, false, 5)
	start := time.Now()
	if _, err := st.Enable(25*time.Millisecond, "bot-1", "terminal", start); err != nil {
		t.Fatal(err)
	}

	sent := false
	_, err := st.DecidePermission(proj, PermissionDecideRequest{
		Kind: KindPermission, Session: "w1", Nonce: "n-exp", Key: "k-exp", Decision: DecisionAllowOnce,
		Reason: "safe", BotID: "bot-1", RequestID: "toctou-exp-1",
	}, func(_ string, checkActive func() error) (PermissionExecResult, error) {
		time.Sleep(40 * time.Millisecond)
		if err := checkActive(); err != nil {
			return PermissionExecResult{Committed: false}, err
		}
		sent = true
		return PermissionExecResult{Committed: true, Result: "sent"}, nil
	}, start)
	if sent {
		t.Fatal("action must NOT execute after TTL expires before send")
	}
	if gateCode(err) != GateExpired {
		t.Fatalf("err = %v, want %s", err, GateExpired)
	}
	status, _ := st.Status(time.Now())
	if status.Consecutive != 0 {
		t.Fatalf("consecutive after expired rollback = %d, want 0", status.Consecutive)
	}
}

func TestPermissionAuditLogNoRestrictedContent(t *testing.T) {
	dir := t.TempDir()
	st := OpenDir(dir)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	if _, err := st.Enable(time.Hour, "bot-1", "terminal", now); err != nil {
		t.Fatal(err)
	}

	restrictedProj := config.Project{Name: "secret-proj", Path: "/tmp/secret-proj"}
	secretDlg := testPermDialog("secret-proj", "w-sec", "n-sec", "k-sec")
	secretDlg.Body = "TOP_SECRET_CMD_PASSWORD_999"
	secretDlg.Title = "TOP_SECRET_TITLE_888"
	_, _ = st.FilterPendingPermissions(restrictedProj, "bot-1", []PermissionDialog{secretDlg}, now)

	raw, err := os.ReadFile(filepath.Join(dir, "auto-mode-audit.jsonl"))
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if strings.Contains(string(raw), "TOP_SECRET_CMD_PASSWORD_999") || strings.Contains(string(raw), "TOP_SECRET_TITLE_888") {
		t.Fatalf("audit log leaked restricted dialog text: %s", string(raw))
	}
}
