package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestStep4_ApprovalReadyToQueueAndReleaseSentGuard(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	s, err := OpenHandoffs(r.boss.socket)
	r.must(err)

	// 1. Unclaimed approval refused at PlaceIf.
	unclaimed, err := s.IssueApproval(r.boss.Name, "order 1", 1, 1, "page", r.now)
	r.must(err)
	if f, err := r.boss.Place(r.c, control.Clock{Now: func() time.Time { return r.now }}, Note{
		Key: "m-unclaimed", ApprovalID: unclaimed.ID, Kind: Message, Worker: Manager, Text: "m1 from manager: order 1",
	}); f.Queued || !errors.Is(err, ErrApprovalRevoked) {
		t.Fatalf("Place(unclaimed) = (%+v, %v), want refused ErrApprovalRevoked", f, err)
	}

	// 2. Wrong target boss refused at PlaceIf.
	wrongTarget, err := s.IssueApproval("boss-other", "order 2", 2, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(wrongTarget.ID, "boss-other", "order 2", r.now.Add(time.Second))
	r.must(err)
	if f, err := r.boss.Place(r.c, control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Second) }}, Note{
		Key: "m-target", ApprovalID: wrongTarget.ID, Kind: Message, Worker: Manager, Text: "m2 from manager: order 2",
	}); f.Queued || !errors.Is(err, ErrApprovalTargetMismatch) {
		t.Fatalf("Place(wrong target) = (%+v, %v), want refused ErrApprovalTargetMismatch", f, err)
	}

	// 3. Claimed before expiry, then expired before PlaceIf -> refused with zero deliveries.
	expAppr, err := s.IssueApproval(r.boss.Name, "order 3", 3, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(expAppr.ID, r.boss.Name, "order 3", r.now.Add(time.Minute))
	r.must(err)
	afterExpiry := r.now.Add(ApprovalTTL + time.Second)
	if f, err := r.boss.Place(r.c, control.Clock{Now: func() time.Time { return afterExpiry }}, Note{
		Key: "m-exp", ApprovalID: expAppr.ID, Kind: Message, Worker: Manager, Text: "m3 from manager: order 3",
	}); f.Queued || !errors.Is(err, ErrApprovalExpired) {
		t.Fatalf("Place(expired) = (%+v, %v), want refused ErrApprovalExpired", f, err)
	}

	// 4. Already sent approval refused at PlaceIf AND cannot be released by ReleaseApproval.
	sentAppr, err := s.IssueApproval(r.boss.Name, "order 4", 4, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(sentAppr.ID, r.boss.Name, "order 4", r.now.Add(time.Second))
	r.must(err)
	r.must(s.MarkApprovalsSent([]string{sentAppr.ID}, r.now.Add(2*time.Second)))
	r.must(s.ReleaseApproval(sentAppr.ID))
	if _, err := s.ClaimApproval(sentAppr.ID, r.boss.Name, "order 4", r.now.Add(3*time.Second)); err == nil {
		t.Fatal("ReleaseApproval unexpectedly cleared ConsumedAt on an already-sent approval")
	}
	if f, err := r.boss.Place(r.c, control.Clock{Now: func() time.Time { return r.now.Add(3 * time.Second) }}, Note{
		Key: "m-sent", ApprovalID: sentAppr.ID, Kind: Message, Worker: Manager, Text: "m4 from manager: order 4",
	}); f.Queued || !errors.Is(err, ErrApprovalAlreadySent) {
		t.Fatalf("Place(already sent) = (%+v, %v), want refused ErrApprovalAlreadySent", f, err)
	}

	// Zero notes should have entered the boss inbox or pending.json across all 4 negative cases.
	if st := r.state(); len(st.Notes) != 0 {
		t.Fatalf("boss inbox leaked refused approval notes: %+v", st.Notes)
	}
	if pending, err := readPending(r.path); err != nil || len(pending) != 0 {
		t.Fatalf("pending.json leaked refused approval notes: %+v, %v", pending, err)
	}
}

func TestStep4_WithBatchApprovalLockExactOnceAndConcurrentRevoke(t *testing.T) {
	t.Run("16_way_race_delivers_exact_once", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := filepath.Join(t.TempDir(), "s")
		now := time.Unix(1700000000, 0)
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.IssueApproval("boss-synth", "race order", 1, 1, "page", now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimApproval(a.ID, "boss-synth", "race order", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}

		var deliveries atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				blocked, err := s.WithBatchApprovalLock("boss-synth", []string{a.ID}, now.Add(2*time.Second), func() (bool, error) {
					deliveries.Add(1)
					return true, nil
				})
				if err != nil {
					t.Errorf("WithBatchApprovalLock err: %v", err)
				}
				_ = blocked
			}()
		}
		close(start)
		wg.Wait()
		if got := deliveries.Load(); got != 1 {
			t.Fatalf("concurrent batch deliveries = %d, want 1", got)
		}
	})

	t.Run("revoke_blocks_delivery_under_lock", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := filepath.Join(t.TempDir(), "s")
		now := time.Unix(1700000000, 0)
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.IssueApproval("boss-synth", "locked order", 1, 1, "page", now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimApproval(a.ID, "boss-synth", "locked order", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}

		inSend := make(chan struct{})
		release := make(chan struct{})
		sendDone := make(chan error, 1)
		go func() {
			_, serr := s.WithBatchApprovalLock("boss-synth", []string{a.ID}, now.Add(2*time.Second), func() (bool, error) {
				close(inSend)
				<-release
				return true, nil
			})
			sendDone <- serr
		}()
		<-inSend

		revokeDone := make(chan RevokeStatus, 1)
		go func() {
			st, rerr := s.RevokeApprovalWithStatus(a.ID)
			if rerr != nil {
				t.Errorf("RevokeApprovalWithStatus: %v", rerr)
			}
			revokeDone <- st
		}()

		select {
		case st := <-revokeDone:
			t.Fatalf("RevokeApprovalWithStatus did not wait for WithBatchApprovalLock: %+v", st)
		case <-time.After(40 * time.Millisecond):
		}
		close(release)
		if err := <-sendDone; err != nil {
			t.Fatalf("WithBatchApprovalLock: %v", err)
		}
		st := <-revokeDone
		if !st.Found || !st.Consumed || !st.AlreadySent || st.TargetBoss != "boss-synth" {
			t.Fatalf("RevokeApprovalWithStatus after batch send = %+v, want AlreadySent=true", st)
		}
	})
}

func TestStep4_AgyBossHookFiltersRevokedAndStampsSent(t *testing.T) {
	newAgyRig := func(t *testing.T) (*sureRig, *tmux.Client, Handoffs) {
		t.Helper()
		r := newSureRig(t, agent.Agy)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		c := tmux.NewFake(func(args []string) (string, error) {
			if len(args) == 0 {
				return "", nil
			}
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, OptAgyInit):
				return "conv-1\t\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
				return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_herd"):
				sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
				return tmux.FormatRow(r.boss.socket, r.boss.Name, "1", sid, created), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_pane"):
				return "coordinator\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_handoff"):
				return "\t\t\n", nil
			case args[0] == "display-message" && args[len(args)-1] == "#{socket_path}":
				return r.boss.socket + "\n", nil
			case args[0] == "list-panes":
				sid, _, _ := strings.Cut(r.boss.Box.Session(), "-")
				return tmux.FormatRow(r.boss.Name, "1", "%2", "/tmp", "t", "agy", "idle", "agy", "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			return r.c.Run(args...)
		})
		return r, c, s
	}

	noHint := func(todo.Store) string { return "" }

	t.Run("PreInvocation_drops_revoked_approval", func(t *testing.T) {
		r, c, s := newAgyRig(t)
		a, err := s.IssueApproval(r.boss.Name, "agy revoked order", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "agy revoked order", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m-agy-1"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "AGY_REVOKED_" + a.ID, At: r.now.Unix(),
		}, r.now)
		r.must(err)
		r.must(s.RevokeApproval(a.ID))

		inv := 0
		raw, _ := json.Marshal(map[string]any{"hookEventName": "PreInvocation", "conversationId": "conv-1", "invocationNum": inv, "prompt": "hi"})
		out, _, err := AgyBossHook(c, "%2", raw, noHint)
		if err != nil {
			t.Fatalf("AgyBossHook PreInvocation err: %v", err)
		}
		if strings.Contains(out, "AGY_REVOKED_") {
			t.Fatalf("AgyBossHook PreInvocation delivered revoked approval: %s", out)
		}
	})

	t.Run("PreInvocation_delivers_confirmed_exact_once_and_stamps_SentAt", func(t *testing.T) {
		r, c, s := newAgyRig(t)
		a, err := s.IssueApproval(r.boss.Name, "agy pre valid", 10, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "agy pre valid", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m-agy-pre-ok"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "AGY_PRE_OK_" + a.ID, At: r.now.Unix(),
		}, r.now)
		r.must(err)

		inv := 0
		raw, _ := json.Marshal(map[string]any{"hookEventName": "PreInvocation", "conversationId": "conv-pre", "invocationNum": inv, "prompt": "hi"})
		out, _, err := AgyBossHook(c, "%2", raw, noHint)
		if err != nil {
			t.Fatalf("AgyBossHook PreInvocation err: %v", err)
		}
		if !strings.Contains(out, "AGY_PRE_OK_"+a.ID) {
			t.Fatalf("AgyBossHook PreInvocation did not deliver confirmed approval: out=%s", out)
		}
		if st, err := s.RevokeApprovalWithStatus(a.ID); err != nil || !st.AlreadySent {
			t.Fatalf("expected SentAt stamped after PreInvocation, got %+v, err=%v", st, err)
		}
		// Replay attempt with the same already-sent approval ID is dropped.
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m-agy-pre-replay"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "AGY_PRE_REPLAY_" + a.ID, At: r.now.Unix(),
		}, r.now)
		r.must(err)
		raw2, _ := json.Marshal(map[string]any{"hookEventName": "PreInvocation", "conversationId": "conv-pre", "invocationNum": 1, "prompt": "next"})
		out2, _, err := AgyBossHook(c, "%2", raw2, noHint)
		if err != nil {
			t.Fatalf("AgyBossHook PreInvocation replay err: %v", err)
		}
		if strings.Contains(out2, "AGY_PRE_REPLAY_") {
			t.Fatalf("AgyBossHook PreInvocation replayed already-sent approval: %s", out2)
		}
	})

	t.Run("Stop_drops_revoked_approval", func(t *testing.T) {
		r, c, s := newAgyRig(t)
		a, err := s.IssueApproval(r.boss.Name, "agy stop revoked", 2, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "agy stop revoked", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m-agy-2"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "AGY_STOP_REVOKED_" + a.ID, At: r.now.Unix(),
		}, r.now)
		r.must(err)
		r.must(s.RevokeApproval(a.ID))

		raw, _ := json.Marshal(map[string]any{"hookEventName": "Stop", "conversationId": "conv-1"})
		out, busy, err := AgyBossHook(c, "%2", raw, noHint)
		if err != nil {
			t.Fatalf("AgyBossHook Stop err: %v", err)
		}
		if busy || strings.Contains(out, "AGY_STOP_REVOKED_") {
			t.Fatalf("AgyBossHook Stop delivered revoked approval: busy=%v out=%s", busy, out)
		}
	})

	t.Run("Stop_delivers_confirmed_exact_once_and_stamps_SentAt", func(t *testing.T) {
		r, c, s := newAgyRig(t)
		a, err := s.IssueApproval(r.boss.Name, "agy valid order", 3, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "agy valid order", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m-agy-3"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "AGY_VALID_" + a.ID, At: r.now.Unix(),
		}, r.now)
		r.must(err)

		raw, _ := json.Marshal(map[string]any{"hookEventName": "Stop", "conversationId": "conv-1"})
		out, busy, err := AgyBossHook(c, "%2", raw, noHint)
		if err != nil {
			t.Fatalf("AgyBossHook Stop err: %v", err)
		}
		if !busy || !strings.Contains(out, "AGY_VALID_"+a.ID) {
			t.Fatalf("AgyBossHook Stop missed valid approval: busy=%v out=%s", busy, out)
		}
		// SentAt must now be recorded, preventing any duplicate delivery even if re-queued.
		got, ok, err := s.GetApproval(a.ID)
		r.must(err)
		if !ok || got.SentAt == 0 {
			t.Fatalf("expected SentAt > 0 after AgyBossHook Stop, got %+v ok=%v", got, ok)
		}
		// Re-add the same approval note to simulate a replay/crash recovery: WithBatchApprovalLock must drop it!
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m-agy-3-replay"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "AGY_VALID_REPLAY_" + a.ID, At: r.now.Unix(),
		}, r.now)
		r.must(err)
		r.must(r.boss.Box.got("")) // ensure Held cleared
		// Clear Held directly by marking printed.
		r.must(r.boss.Box.update(func(st *state) error { st.Held = nil; return nil }))
		out2, busy2, err := AgyBossHook(c, "%2", raw, noHint)
		if err != nil {
			t.Fatalf("second AgyBossHook Stop err: %v", err)
		}
		if busy2 || strings.Contains(out2, "AGY_VALID_REPLAY_") {
			t.Fatalf("AgyBossHook Stop delivered replay of already-sent approval: busy=%v out=%s", busy2, out2)
		}
	})
}

func TestStep4_UnknownOutcomeNeverRetries(t *testing.T) {
	t.Run("paste_unknown_outcome_marks_sent_and_never_retries", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "paste unknown order", 10, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "paste unknown order", r.now.Add(time.Second))
		r.must(err)
		key := pendingKey("m-paste-unk")
		_, err = r.boss.Box.Add(Note{Key: key, ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "PASTE_UNK_" + a.ID, At: r.now.Unix()}, r.now)
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: "w-keep", Kind: Finished, Worker: "w1", Text: "non-approval note", At: r.now.Unix()}, r.now)
		r.must(err)

		var pastes int
		sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
		cPaste := tmux.NewFake(func(args []string) (string, error) {
			if len(args) == 0 {
				return "", nil
			}
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
				return tmux.FormatRow("", "0", "", "", "", "", "", "", "", ""), nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
				return tmux.FormatRow("", ""), nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
				return tmux.FormatRow("claude", "idle", "claude", "1", "", "1700000000", "conv-1", ""), nil
			case args[0] == "list-panes":
				return tmux.FormatRow(r.boss.Name, "1", "%2", "/tmp", "t", "claude", "idle", "claude", "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			case args[0] == "capture-pane":
				return "────────────────────\n❯ \n────────────────────\n", nil
			case args[0] == "set-buffer" || args[0] == "load-buffer" || args[0] == "delete-buffer":
				return "", nil
			case args[0] == "paste-buffer":
				pastes++
				return "", nil
			case args[0] == "send-keys":
				return "", errors.New("enter failed after paste")
			}
			return "", nil
		})
		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		_, _, err = deliver(cPaste, clk, r.boss)
		if err == nil || pastes != 1 {
			t.Fatalf("deliver unknown paste outcome = (err=%v, pastes=%d), want non-nil err and 1 paste", err, pastes)
		}
		got, ok, err := s.GetApproval(a.ID)
		r.must(err)
		if !ok || got.SentAt == 0 {
			t.Fatalf("approval after paste unknown outcome = %+v ok=%v, want SentAt > 0", got, ok)
		}
		// Only the non-approval note remains; the approval note is dropped and never retried!
		st := r.state()
		if len(st.Notes) != 1 || st.Notes[0].ApprovalID != "" || st.Notes[0].Worker != "w1" {
			t.Fatalf("inbox after unknown paste outcome = %+v, want only non-approval note w1", st.Notes)
		}
	})

	t.Run("codex_queue_error_marks_sent_and_never_retries", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "codex unknown order", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "codex unknown order", r.now.Add(time.Second))
		r.must(err)
		note := Note{Key: pendingKey("m-codex-unk"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "CODEX_UNK_" + a.ID, At: r.now.Unix()}
		_, err = r.boss.Box.Add(note, r.now)
		r.must(err)
		r.must(AddPendingNote(r.boss.socket, r.boss.Name, Note{Key: "m-codex-unk", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: note.Text, At: r.now.Unix()}))

		origQueue := codexQueue
		t.Cleanup(func() { codexQueue = origQueue })
		var calls int
		codexQueue = func(_, _, _, _ string) error {
			calls++
			return errors.New("codex queue timed out after enqueuing")
		}
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" {
				return "thread-1\t/opt/codex\t\n", nil
			}
			return "", nil
		})
		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		done, err := sendCodex(c, clk, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Codex"}, false)
		if err == nil || !done || calls != 1 {
			t.Fatalf("sendCodex unknown outcome = (done=%v, err=%v, calls=%d), want (true, non-nil, 1)", done, err, calls)
		}
		// Approval must be stamped SentAt > 0 and note must NOT remain in inbox for retry.
		got, ok, err := s.GetApproval(a.ID)
		r.must(err)
		if !ok || got.SentAt == 0 {
			t.Fatalf("approval after codexQueue error = %+v ok=%v, want SentAt > 0", got, ok)
		}
		if st := r.state(); len(st.Notes) != 0 || st.InFlight != nil {
			t.Fatalf("inbox retained approval note after unknown codexQueue outcome: notes=%+v inFlight=%+v", st.Notes, st.InFlight)
		}
		// A second sendCodex must perform zero additional calls.
		done2, err2 := sendCodex(c, clk, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Codex"}, false)
		if err2 != nil || !done2 || calls != 1 {
			t.Fatalf("second sendCodex = (done=%v, err=%v, calls=%d), want (true, nil, 1)", done2, err2, calls)
		}
	})

	t.Run("Box_Expire_drops_approval_notes_and_keeps_normal_notes", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		_, err := r.boss.Box.Add(Note{Key: pendingKey("m-appr"), ApprovalID: "appr-1", Kind: Message, Worker: Manager, Text: "approval order", At: r.now.Unix()}, r.now)
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: "w1-done", Kind: Finished, Worker: "w1", Text: "normal done", At: r.now.Unix()}, r.now)
		r.must(err)

		bt, _, err := r.boss.Box.TakeForSend(r.now.Add(2*time.Minute), false)
		r.must(err)
		if len(bt.Notes) != 2 {
			t.Fatalf("TakeForSend notes = %d, want 2", len(bt.Notes))
		}
		rest := r.now.Add(2 * time.Minute)
		expired, droppedKeys, err := r.boss.Box.expireWithDropped(rest.Add(flightTimeout+time.Second), rest)
		r.must(err)
		if !expired || len(droppedKeys) != 1 {
			t.Fatalf("expireWithDropped = (expired=%v, droppedKeys=%v), want true and 1 dropped key", expired, droppedKeys)
		}
		st := r.state()
		if len(st.Notes) != 1 || st.Notes[0].ApprovalID != "" || st.Notes[0].Worker != "w1" || !st.PasteNext {
			t.Fatalf("state after Expire = notes:%+v PasteNext:%v, want only non-approval note w1 with PasteNext=true", st.Notes, st.PasteNext)
		}
	})

	t.Run("Box_ExpireCodex_never_resends_or_pastes_approval_notes", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		_, err := r.boss.Box.Add(Note{Key: pendingKey("m-cappr"), ApprovalID: "appr-c1", Kind: Message, Worker: Manager, Text: "codex approval order", At: r.now.Unix()}, r.now)
		r.must(err)

		q, _, err := r.boss.Box.takeForCodex(r.now.Add(2*time.Minute), false, "th-1")
		r.must(err)
		if q.Text == "" {
			t.Fatal("takeForCodex returned empty batch")
		}
		rest := r.now.Add(2 * time.Minute)
		lost, droppedKeys, err := r.boss.Box.expireCodexWithDropped(rest.Add(flightTimeout+time.Second), rest, func(string) (bool, error) { return false, nil })
		r.must(err)
		if lost || len(droppedKeys) != 1 {
			t.Fatalf("expireCodexWithDropped = (lost=%v, droppedKeys=%v), want false and 1 dropped key", lost, droppedKeys)
		}
		st := r.state()
		if st.InFlight != nil || len(st.Notes) != 0 || st.PasteNext {
			t.Fatalf("state after ExpireCodex = inFlight:%+v notes:%+v PasteNext:%v, want empty/no-retry", st.InFlight, st.Notes, st.PasteNext)
		}
	})

	t.Run("closed_boss_pending_withdrawn_before_restart_gives_zero_deliveries", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "offline order", 9, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "offline order", r.now.Add(time.Second))
		r.must(err)

		// Boss is closed (b.gone returns true when view reports a different session instance) -> Place queues directly to pending.json.
		cClosed := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" && strings.Contains(strings.Join(args, " "), "@dev_boss_inbox") {
				return tmux.FormatRow("$999", "999", r.boss.Name, "1", "", r.boss.socket), nil
			}
			return r.c.Run(args...)
		})
		f, err := r.boss.Place(cClosed, control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Second) }}, Note{
			Key: "m-offline", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "OFFLINE_" + a.ID,
		})
		r.must(err)
		if !f.Queued || f.Waits != keptForNext {
			t.Fatalf("Place to closed boss = %+v, want Queued=true Waits=%q", f, keptForNext)
		}

		// User withdraws approval while boss is offline.
		st, err := s.RevokeApprovalWithStatus(a.ID)
		r.must(err)
		if !st.Found || !st.Consumed || st.AlreadySent {
			t.Fatalf("RevokeApprovalWithStatus while offline = %+v, want Found=true Consumed=true AlreadySent=false", st)
		}
		cancelled, taken, _, err := WithdrawApproval(r.boss.socket, r.boss.Name, a.ID)
		r.must(err)
		if !cancelled || taken {
			t.Fatalf("WithdrawApproval offline = (cancelled=%v, taken=%v), want (true, false)", cancelled, taken)
		}

		// Boss restarts and pulls pending -> zero notes delivered.
		r.restart()
		r.must(r.boss.pull(r.now.Add(time.Hour)))
		bt, err := r.boss.Box.Take()
		r.must(err)
		if len(bt.Notes) != 0 {
			t.Fatalf("restarted boss received withdrawn offline order: %+v", bt.Notes)
		}
	})
}

func TestStep4_CodexManagerDialogDirectOnly(t *testing.T) {
	// 1. Note.String() formatting: Codex manager gets DirectOnly wording, Claude/agy manager keeps legacy wording.
	workerDirect := Note{Worker: "synth-w1", Kind: Decision, Text: "Bash: rm -rf tmp", Of: "boss-synth", DirectOnly: true}
	if got := workerDirect.String(); !strings.Contains(got, "dev goto synth-w1") || !strings.Contains(got, "/manager") || strings.Contains(got, "then send-keys") {
		t.Fatalf("DirectOnly worker decision = %q, want dev goto + /manager and no send-keys instruction", got)
	}
	bossDirect := Note{Worker: "boss-synth", Kind: Decision, Text: "Bash: git push", DirectOnly: true}
	if got := bossDirect.String(); !strings.Contains(got, "dev goto boss-synth") || !strings.Contains(got, "/manager") || strings.Contains(got, "then send-keys") {
		t.Fatalf("DirectOnly boss decision = %q, want dev goto + /manager and no send-keys instruction", got)
	}
	claudeWorker := Note{Worker: "synth-w1", Kind: Decision, Text: "Bash: rm -rf tmp", Of: "boss-synth"}
	if got := claudeWorker.String(); !strings.Contains(got, "then send-keys only their pick") {
		t.Fatalf("Claude worker decision wording regressed: %q", got)
	}

	// 2. handOver and remindManager set DirectOnly when manager runs Codex, and leave it false when manager runs Claude or agy.
	for _, mgrAgent := range []string{agent.Codex, agent.Claude, agent.Agy} {
		t.Run("manager_"+mgrAgent, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			sock := filepath.Join(t.TempDir(), "s")
			mgrBox, err := Open(sock, "$1-100")
			if err != nil {
				t.Fatal(err)
			}
			bossBox, err := Open(sock, "$2-200")
			if err != nil {
				t.Fatal(err)
			}
			c := tmux.NewFake(func(args []string) (string, error) {
				if len(args) == 0 {
					return "", nil
				}
				joined := strings.Join(args, " ")
				last := args[len(args)-1]
				switch {
				case args[0] == "display-message" && last == tmux.Format[workerView]():
					return tmux.FormatRow(Manager, "boss-synth", "", "", "", "", "1"), nil
				case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_agent"):
					return mgrAgent + "\n", nil
				case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
					return tmux.FormatRow("$1", "100", Manager, "1", "", sock), nil
				case args[0] == "display-message" && strings.Contains(joined, "#{pane_dead}"):
					return "0\n", nil
				case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
					return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
				case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
					return tmux.FormatRow("", ""), nil
				case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
					return tmux.FormatRow("working", "1", mgrAgent, "", "", "", "1700000000", ""), nil
				case args[0] == "list-panes":
					return tmux.FormatRow(Manager, "1", "%1", "/tmp", "t", mgrAgent, "working", mgrAgent, "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
				}
				return "", nil
			})
			clk := control.Clock{Now: func() time.Time { return time.Unix(1700000000, 0) }, Sleep: func(time.Duration) {}}
			boss := Boss{Name: "boss-synth", Box: bossBox, socket: sock}
			mgr := Boss{Name: Manager, Box: mgrBox, socket: sock}
			w := workerView{Session: "synth-w1", Since: "1700000000"}

			handed, err := handOver(c, clk, boss, w, Note{Worker: "synth-w1", Kind: Decision, Text: "Bash: echo hi"})
			if err != nil || !handed {
				t.Fatalf("handOver = (%v, %v), want (true, nil)", handed, err)
			}
			bt, err := mgr.Box.Take()
			if err != nil || len(bt.Notes) != 1 {
				t.Fatalf("mgr Take = (%+v, %v), want 1 note", bt.Notes, err)
			}
			wantDirect := mgrAgent == agent.Codex
			if bt.Notes[0].DirectOnly != wantDirect {
				t.Fatalf("handOver DirectOnly = %v, want %v (line: %s)", bt.Notes[0].DirectOnly, wantDirect, bt.Notes[0].String())
			}

			// Boss's own decision via deliverNote to manager.
			if err := deliverNote(c, clk, mgr, workerView{Session: "boss-synth", Since: "1700000010"}, Note{Worker: "boss-synth", Kind: Decision, Text: "Bash: ls"}, "Notification"); err != nil {
				t.Fatalf("deliverNote: %v", err)
			}
			bt2, err := mgr.Box.Take()
			if err != nil || len(bt2.Notes) != 1 {
				t.Fatalf("mgr Take(2) = (%+v, %v), want 1 note", bt2.Notes, err)
			}
			if bt2.Notes[0].DirectOnly != wantDirect {
				t.Fatalf("deliverNote DirectOnly = %v, want %v (line: %s)", bt2.Notes[0].DirectOnly, wantDirect, bt2.Notes[0].String())
			}

			// Stuck reminder via remindManager.
			if err := remindManager(c, clk, boss, mgr, []Note{{Worker: "synth-w1", Kind: Stuck, Handed: true, Text: "waiting 3m"}}); err != nil {
				t.Fatalf("remindManager: %v", err)
			}
			bt3, err := mgr.Box.Take()
			if err != nil || len(bt3.Notes) != 1 {
				t.Fatalf("mgr Take(3) = (%+v, %v), want 1 note", bt3.Notes, err)
			}
			if bt3.Notes[0].DirectOnly != wantDirect {
				t.Fatalf("remindManager DirectOnly = %v, want %v (line: %s)", bt3.Notes[0].DirectOnly, wantDirect, bt3.Notes[0].String())
			}
		})
	}
}

// TestStep4_TakeForSendBatchIDRace proves TakeForSend assigns a unique batch ID so dropping/clearing or unsending
// an older socket batch B1 cannot wipe a newer concurrent batch B2 taken into s.InFlight.
func TestStep4_TakeForSendBatchIDRace(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	s, err := OpenHandoffs(r.boss.socket)
	r.must(err)
	a1, err := s.IssueApproval(r.boss.Name, "batch 1 order", 1, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(a1.ID, r.boss.Name, "batch 1 order", r.now.Add(time.Second))
	r.must(err)

	_, err = r.boss.Box.Add(Note{Key: "b1-key", ApprovalID: a1.ID, Kind: Message, Worker: Manager, Text: "B1_REVOKED", At: r.now.Unix()}, r.now)
	r.must(err)
	bt1, paste, err := r.boss.Box.TakeForSend(r.now.Add(2*time.Minute), false)
	r.must(err)
	if paste || len(bt1.Notes) != 1 || bt1.id == "" {
		t.Fatalf("TakeForSend(B1) = (notes=%d id=%q paste=%v), want 1 note with non-empty batch ID", len(bt1.Notes), bt1.id, paste)
	}

	// Simulate B1's approval note being dropped before send, releasing s.InFlight.
	bt1After, err := r.boss.dropBlockedApprovals(bt1, map[string]bool{a1.ID: true})
	r.must(err)
	if len(bt1After.Notes) != 0 {
		t.Fatalf("expected B1 empty after dropBlockedApprovals, got %+v", bt1After.Notes)
	}

	// A concurrent sender immediately queues and takes B2 into s.InFlight.
	_, err = r.boss.Box.Add(Note{Key: "b2-key", Kind: Message, Worker: Manager, Text: "B2_LIVE_NOTE", At: r.now.Unix()}, r.now)
	r.must(err)
	bt2, paste, err := r.boss.Box.TakeForSend(r.now.Add(3*time.Minute), false)
	r.must(err)
	if paste || len(bt2.Notes) != 1 || bt2.id == "" || bt2.id == bt1.id {
		t.Fatalf("TakeForSend(B2) = (notes=%d id=%q paste=%v), want distinct batch ID != %q", len(bt2.Notes), bt2.id, paste, bt1.id)
	}

	// Now B1 finishes cleanup (finishEmptyOrQuiet, unsendIf, unsendWithoutApprovals scoped to bt1.id):
	// NONE of these may touch B2 in s.InFlight!
	same1 := func(f *flight) bool { return f.ID == bt1.id }
	if empty, err := r.boss.finishEmptyOrQuiet(bt1After, true); err != nil || !empty {
		t.Fatalf("finishEmptyOrQuiet(B1) = (%v, %v), want (true, nil)", empty, err)
	}
	r.must(r.boss.Box.unsendIf(same1))
	if _, _, err := r.boss.Box.unsendWithoutApprovals(same1); err != nil {
		t.Fatalf("unsendWithoutApprovals(B1): %v", err)
	}

	st := r.state()
	if st.InFlight == nil || st.InFlight.ID != bt2.id || len(st.InFlight.Notes) != 1 || st.InFlight.Notes[0].Text != "B2_LIVE_NOTE" {
		t.Fatalf("B1 cleanup clobbered concurrent B2 in s.InFlight: got %+v, want ID=%q note=B2_LIVE_NOTE", st.InFlight, bt2.id)
	}
	if len(st.Notes) != 0 {
		t.Fatalf("B1 cleanup unexpectedly restored B2 to s.Notes: %+v", st.Notes)
	}
}

func TestStep4_BossHookAndPreSendLockErrorBehavior(t *testing.T) {
	t.Run("BossHook_Stop_and_UserPromptSubmit_exact_once_and_midbatch_drop", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
		c := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
			case args[0] == "display-message" && args[len(args)-1] == "#{socket_path}":
				return r.boss.socket + "\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_clearing"):
				return tmux.FormatRow("", "", ""), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_herd"):
				return tmux.FormatRow(r.boss.socket, r.boss.Name, "1", sid, created), nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_prompts"):
				return "3\n", nil
			case args[0] == "list-panes":
				return tmux.FormatRow(r.boss.Name, "1", "%2", "/tmp", "t", "claude", "idle", "claude", "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			return "", nil
		})

		// Stop hook: 1 valid approval + 1 already-sent (blocked) approval + 1 normal note.
		aOK, err := s.IssueApproval(r.boss.Name, "hook valid", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(aOK.ID, r.boss.Name, "hook valid", r.now.Add(time.Second))
		r.must(err)
		aAlreadySent, err := s.IssueApproval(r.boss.Name, "hook already sent", 2, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(aAlreadySent.ID, r.boss.Name, "hook already sent", r.now.Add(time.Second))
		r.must(err)
		r.must(s.MarkApprovalsSent([]string{aAlreadySent.ID}, r.now.Add(2*time.Second)))

		_, err = r.boss.Box.Add(Note{Key: pendingKey("hk-ok"), ApprovalID: aOK.ID, Kind: Message, Worker: Manager, Text: "HOOK_OK_" + aOK.ID, At: r.now.Unix()}, r.now)
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: pendingKey("hk-dup"), ApprovalID: aAlreadySent.ID, Kind: Message, Worker: Manager, Text: "HOOK_DUP_" + aAlreadySent.ID, At: r.now.Unix()}, r.now)
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: pendingKey("hk-plain"), Kind: Message, Worker: "boss-other", Text: "HOOK_PLAIN_NOTE", At: r.now.Unix()}, r.now)
		r.must(err)

		stopIn, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "session_id": "s1"})
		out, blocked, err := BossHookWithRules(c, "%2", agent.Claude, "", stopIn, nil)
		if err != nil || !blocked {
			t.Fatalf("BossHookWithRules(Stop) = (blocked=%v, err=%v), want (true, nil)", blocked, err)
		}
		if !strings.Contains(out, "HOOK_OK_"+aOK.ID) || !strings.Contains(out, "HOOK_PLAIN_NOTE") {
			t.Fatalf("Stop hook missing expected notes: %s", out)
		}
		if strings.Contains(out, "HOOK_DUP_"+aAlreadySent.ID) {
			t.Fatalf("Stop hook delivered already-sent approval note: %s", out)
		}
		if st, err := s.RevokeApprovalWithStatus(aOK.ID); err != nil || !st.AlreadySent {
			t.Fatalf("Stop hook did not stamp SentAt for %s: %+v, err=%v", aOK.ID, st, err)
		}

		// UserPromptSubmit hook: replay of aOK must be dropped, while a fresh confirmed approval delivers exact-once.
		aUPS, err := s.IssueApproval(r.boss.Name, "ups valid", 3, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(aUPS.ID, r.boss.Name, "ups valid", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: pendingKey("ups-replay"), ApprovalID: aOK.ID, Kind: Message, Worker: Manager, Text: "UPS_REPLAY_" + aOK.ID, At: r.now.Unix()}, r.now)
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: pendingKey("ups-ok"), ApprovalID: aUPS.ID, Kind: Message, Worker: Manager, Text: "UPS_OK_" + aUPS.ID, At: r.now.Unix()}, r.now)
		r.must(err)

		upsIn, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "hello"})
		out2, _, err := BossHookWithRules(c, "%2", agent.Claude, "", upsIn, nil)
		if err != nil {
			t.Fatalf("BossHookWithRules(UserPromptSubmit): %v", err)
		}
		if !strings.Contains(out2, "UPS_OK_"+aUPS.ID) {
			t.Fatalf("UserPromptSubmit missing valid approval note: %s", out2)
		}
		if strings.Contains(out2, "UPS_REPLAY_"+aOK.ID) {
			t.Fatalf("UserPromptSubmit replayed already-sent approval note: %s", out2)
		}
		if st, err := s.RevokeApprovalWithStatus(aUPS.ID); err != nil || !st.AlreadySent {
			t.Fatalf("UserPromptSubmit did not stamp SentAt for %s: %+v, err=%v", aUPS.ID, st, err)
		}
	})

	t.Run("pre_send_approval_store_error_preserves_unsent_note", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "preserve on lock error", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "preserve on lock error", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: "k-preserve", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "PRESERVE_" + a.ID, At: r.now.Unix()}, r.now)
		r.must(err)

		// Corrupt approvals.json AFTER filterStoppedBatch? No: make readApprovals fail inside WithBatchApprovalLock
		// by swapping approvals.json to invalid JSON right before sendCodex's lock step (after TakeForCodex).
		bin := filepath.Join(t.TempDir(), "codex-stub")
		r.must(os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755))
		origQueue := codexQueue
		queueCalls := 0
		codexQueue = func(string, string, string, string) error {
			queueCalls++
			return nil
		}
		t.Cleanup(func() { codexQueue = origQueue })

		c := tmux.NewFake(func(args []string) (string, error) {
			if len(args) > 0 && args[0] == "display-message" {
				return "thread-1\t" + bin + "\t\n", nil
			}
			return "", nil
		})
		// Corrupt approvals.json so WithBatchApprovalLock fails before codexQueue runs.
		// Note: filterStoppedCodex runs first, so we test via unsendIf directly on a corrupt file.
		r.must(os.WriteFile(s.approvalsPath(), []byte("{corrupt"), 0o600))
		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		done, qerr := sendCodex(c, clk, r.boss, control.Agent{Pane: "%2", Session: r.boss.Name, Label: "Codex"}, false)
		if done || qerr == nil {
			t.Fatalf("sendCodex on corrupt approvals.json = (done=%v, err=%v), want (false, error)", done, qerr)
		}
		if queueCalls != 0 {
			t.Fatalf("codexQueue called %d times on corrupt approvals.json, want 0", queueCalls)
		}
		st := r.state()
		if len(st.Notes) != 1 || st.Notes[0].ApprovalID != a.ID {
			t.Fatalf("pre-send approvals error dropped unsent approval note! state notes=%+v inFlight=%+v", st.Notes, st.InFlight)
		}
	})
}
