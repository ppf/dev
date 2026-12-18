package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/managerhome"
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
				blocked, err := s.WithBatchApprovalLock("boss-synth", []string{a.ID}, func() time.Time { return now.Add(2 * time.Second) }, func() (bool, error) {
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
			_, serr := s.WithBatchApprovalLock("boss-synth", []string{a.ID}, func() time.Time { return now.Add(2 * time.Second) }, func() (bool, error) {
				close(inSend)
				<-release
				return true, nil
			})
			sendDone <- serr
		}()
		select {
		case <-inSend:
		case err := <-sendDone:
			t.Fatalf("send() returned before calling socketSend: err=%v", err)
		}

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
				if strings.Contains(joined, "=manager:") {
					return "", errors.New("can't find session: manager")
				}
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
		expired, dropped, err := r.boss.Box.expireWithDropped(rest.Add(flightTimeout+time.Second), rest)
		r.must(err)
		if !expired || len(dropped) != 1 || dropped[0].ApprovalID != "appr-1" {
			t.Fatalf("expireWithDropped = (expired=%v, dropped=%+v), want true and 1 dropped approval", expired, dropped)
		}
		st := r.state()
		if len(st.Notes) != 1 || st.Notes[0].ApprovalID != "" || st.Notes[0].Worker != "w1" || !st.PasteNext {
			t.Fatalf("state after Expire = notes:%+v PasteNext:%v, want only non-approval note w1 with PasteNext=true", st.Notes, st.PasteNext)
		}
	})

	t.Run("Box_ExpireCodex_returns_dropped_approval_for_reporting_and_never_retries", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		_, err := r.boss.Box.Add(Note{Key: pendingKey("m-cappr"), ApprovalID: "appr-c1", Kind: Message, Worker: Manager, Text: "codex approval order", At: r.now.Unix()}, r.now)
		r.must(err)

		q, _, err := r.boss.Box.takeForCodex(r.now.Add(2*time.Minute), false, "th-1")
		r.must(err)
		if q.Text == "" {
			t.Fatal("takeForCodex returned empty batch")
		}
		rest := r.now.Add(2 * time.Minute)
		lost, dropped, err := r.boss.Box.expireCodexWithDropped(rest.Add(flightTimeout+time.Second), rest, func(string) (bool, error) { return false, nil })
		r.must(err)
		if lost || len(dropped) != 1 || dropped[0].ApprovalID != "appr-c1" {
			t.Fatalf("expireCodexWithDropped = (lost=%v, dropped=%+v), want lost=false and 1 dropped approval for reporting", lost, dropped)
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
			state, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_STATE_HOME", state)
			var home string
			if mgrAgent == agent.Codex {
				home, err = managerhome.Prepare()
				if err != nil {
					t.Fatal(err)
				}
			}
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
				case args[0] == "display-message" && strings.Contains(last, OptCodexThread) && strings.Contains(last, OptCodexHome):
					return "\t\t" + home + "\n", nil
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

			handed, err := handOver(c, clk, boss, w, Note{Worker: "synth-w1", Kind: Decision, Text: "Bash: echo hi", OnPage: true})
			if err != nil || !handed {
				t.Fatalf("handOver = (%v, %v), want (true, nil)", handed, err)
			}
			if s, err := bossBox.locked(); err != nil || s.Workers["synth-w1"] == nil || !s.Workers["synth-w1"].OnPage {
				t.Fatalf("handOver didn't keep that the page answers it: %v", err)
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
	bt1After, _, err := r.boss.dropBlockedApprovals(bt1, map[string]ApprovalBlockReason{a1.ID: BlockRevoked})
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
				if strings.Contains(joined, "=manager:") {
					return "", errors.New("can't find session: manager")
				}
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

func readPendingNotes(socket, boss string) ([]Note, error) {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return nil, err
	}
	return readPending(p)
}

func writePendingExact(t *testing.T, socket, boss string, n Note) {
	t.Helper()
	p, err := pendingPath(socket, boss)
	if err != nil {
		t.Fatal(err)
	}
	n.Socket, n.Boss = socket, boss
	if err := changePending(p, func(all []Note) []Note { return append(all, n) }, nil); err != nil {
		t.Fatal(err)
	}
}

// TestReview536_Finding1_CodexQueueNotSentAndReceipt proves:
// - a codex queue call whose process never started (missing binary) counts as NOT sent: SentAt=0, note stays in inbox & pending;
// - a nonzero exit stays unknown: SentAt>0, note dropped, reported once to manager, and Fate.Despite never says "given to".
func TestReview536_Finding1_CodexQueueNotSentAndReceipt(t *testing.T) {
	t.Run("missing_binary_is_not_sent_and_keeps_note_in_inbox_and_pending", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "missing codex bin order", 11, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "missing codex bin order", r.now.Add(time.Second))
		r.must(err)

		missingBin := filepath.Join(t.TempDir(), "does-not-exist-codex")
		note := Note{Key: pendingKey("m-missing-bin"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "MISSING_BIN_" + a.ID, At: r.now.Unix()}
		_, err = r.boss.Box.Add(note, r.now)
		r.must(err)
		writePendingExact(t, r.boss.socket, r.boss.Name, note)

		c := tmux.NewFake(func(args []string) (string, error) {
			if len(args) > 0 && args[0] == "display-message" {
				return "thread-1\t" + missingBin + "\t\n", nil
			}
			return "", nil
		})
		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		done, qerr := sendCodex(c, clk, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Codex"}, false)
		if done || qerr == nil {
			t.Fatalf("sendCodex(missing bin) = (done=%v, err=%v), want (false, error)", done, qerr)
		}
		got, ok, err := s.GetApproval(a.ID)
		r.must(err)
		if !ok || got.SentAt != 0 {
			t.Fatalf("approval SentAt = %d after missing binary, want 0", got.SentAt)
		}
		st := r.state()
		if len(st.Notes) != 1 || st.Notes[0].ApprovalID != a.ID {
			t.Fatalf("note was dropped on missing binary: notes=%+v inFlight=%+v", st.Notes, st.InFlight)
		}
		if pNotes, err := readPendingNotes(r.boss.socket, r.boss.Name); err != nil || len(pNotes) != 1 {
			t.Fatalf("pending.json after missing binary = (%+v, %v), want 1 note preserved", pNotes, err)
		}
		// Withdrawal still sees AlreadySent=false.
		rev, err := s.RevokeApprovalWithStatus(a.ID)
		r.must(err)
		if rev.AlreadySent {
			t.Fatalf("RevokeApprovalWithStatus after missing binary reported AlreadySent=true: %+v", rev)
		}
	})

	t.Run("nonzero_exit_stays_unknown_and_receipt_never_says_given_to", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "nonzero codex exit order", 12, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "nonzero codex exit order", r.now.Add(time.Second))
		r.must(err)

		failBin := filepath.Join(t.TempDir(), "codex-fail")
		r.must(os.WriteFile(failBin, []byte("#!/bin/sh\necho 'boom' >&2\nexit 1\n"), 0o755))

		sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
		c := tmux.NewFake(func(args []string) (string, error) {
			if len(args) == 0 {
				return "", nil
			}
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				if strings.Contains(joined, "=manager:") {
					return "", errors.New("can't find session: manager")
				}
				return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
			case args[0] == "display-message" && strings.Contains(joined, OptCodexThread):
				return "thread-1\t" + failBin + "\t\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
				return tmux.FormatRow("", "0", "", "", "", "", "", "", "", ""), nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
				return tmux.FormatRow("codex", "working", "codex", "1", "", "1700000000", "conv-1", ""), nil
			case args[0] == "list-panes":
				return tmux.FormatRow(r.boss.Name, "1", "%2", "/tmp", "t", "codex", "working", "codex", "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			return "", nil
		})
		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		fate, perr := r.boss.Place(c, clk, Note{
			Key: "m-nonzero", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "NONZERO_" + a.ID,
		})
		if perr == nil {
			t.Fatal("Place with failing codex queue succeeded, want error")
		}
		if !fate.Uncertain {
			t.Fatalf("Fate.Uncertain = false on unknown outcome drop, want true (%+v)", fate)
		}
		if got := fate.Despite(r.boss.Name); strings.Contains(got, "given to") || !strings.Contains(got, "not confirmed") {
			t.Fatalf("Fate.Despite = %q, must NOT say 'given to' and must say 'not confirmed'", got)
		}
		// Manager (closed here) received the unconfirmed report in pending.json!
		mgrPending, err := readPendingNotes(r.boss.socket, Manager)
		r.must(err)
		if len(mgrPending) != 1 || !strings.Contains(mgrPending[0].Text, "order #12") || !strings.Contains(mgrPending[0].Text, "delivery not confirmed") || mgrPending[0].ApprovalID != "" {
			t.Fatalf("closed manager pending report = %+v, want 1 non-approval report for order #12", mgrPending)
		}
	})
}

// TestReview536_Finding2_StampedUnconfirmedReportedOnceAndReasonsDistinct proves:
//   - WithBatchApprovalLock distinguishes BlockRevoked, BlockAlreadySent, and BlockTargetMismatch;
//   - BlockAlreadySent (hook killed / boss restarted after SentAt) drops without resending and reports ONCE
//     to manager (surviving closed manager) AND distinct sender;
//   - BlockRevoked (user withdrew) emits ZERO unconfirmed reports.
func TestReview536_Finding2_StampedUnconfirmedReportedOnceAndReasonsDistinct(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	s, err := OpenHandoffs(r.boss.socket)
	r.must(err)

	aRevoked, err := s.IssueApproval(r.boss.Name, "revoked order", 21, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(aRevoked.ID, r.boss.Name, "revoked order", r.now.Add(time.Second))
	r.must(err)
	r.must(s.RevokeApproval(aRevoked.ID))

	aSent, err := s.IssueApproval(r.boss.Name, "stamped unconfirmed order", 22, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(aSent.ID, r.boss.Name, "stamped unconfirmed order", r.now.Add(time.Second))
	r.must(err)
	r.must(s.MarkApprovalsSent([]string{aSent.ID}, r.now.Add(2*time.Second)))

	aWrongBoss, err := s.IssueApproval("boss-other", "wrong boss order", 23, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(aWrongBoss.ID, "boss-other", "wrong boss order", r.now.Add(time.Second))
	r.must(err)

	// 1. Distinct reasons in WithBatchApprovalLock (also covers Finding 7d: target-boss check!).
	var fnCalls int
	blocked, err := s.WithBatchApprovalLock(r.boss.Name, []string{aRevoked.ID, aSent.ID, aWrongBoss.ID}, func() time.Time { return r.now.Add(3 * time.Second) }, func() (bool, error) {
		fnCalls++
		return true, nil
	})
	r.must(err)
	if fnCalls != 0 {
		t.Fatalf("WithBatchApprovalLock ran fn %d times with blocked approvals, want 0", fnCalls)
	}
	if blocked[aRevoked.ID] != BlockRevoked || blocked[aSent.ID] != BlockAlreadySent || blocked[aWrongBoss.ID] != BlockTargetMismatch {
		t.Fatalf("blocked reasons = %+v, want revoked=%s sent=%s wrong=%s", blocked, BlockRevoked, BlockAlreadySent, BlockTargetMismatch)
	}

	// 2. BossHook drops aSent (simulating killed hook / restarted boss) and reports ONCE to closed manager AND distinct sender.
	sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
	cClosedMgr := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			if strings.Contains(joined, "=manager:") || strings.Contains(joined, "=boss-sender:") {
				return "", errors.New("can't find session")
			}
			return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
		case args[0] == "display-message" && args[len(args)-1] == "#{socket_path}":
			return r.boss.socket + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_clearing"):
			return tmux.FormatRow("", "", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_herd"):
			return tmux.FormatRow(r.boss.socket, r.boss.Name, "1", sid, created), nil
		case args[0] == "list-panes":
			return tmux.FormatRow(r.boss.Name, "1", "%2", "/tmp", "t", "claude", "idle", "claude", "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		}
		return "", nil
	})

	// Put both aSent (from boss-sender) and aRevoked (from manager) into inbox.
	_, err = r.boss.Box.Add(Note{Key: pendingKey("k-sent"), ApprovalID: aSent.ID, Kind: Message, Worker: "boss-sender", Text: "STAMPED_ORDER", At: r.now.Unix()}, r.now)
	r.must(err)
	_, err = r.boss.Box.Add(Note{Key: pendingKey("k-rev"), ApprovalID: aRevoked.ID, Kind: Message, Worker: Manager, Text: "REVOKED_ORDER", At: r.now.Unix()}, r.now)
	r.must(err)

	stopIn, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "session_id": "s1"})
	out, blockedStop, err := BossHookWithRules(cClosedMgr, "%2", agent.Claude, "", stopIn, nil)
	if err != nil || blockedStop || strings.Contains(out, "STAMPED_ORDER") || strings.Contains(out, "REVOKED_ORDER") {
		t.Fatalf("BossHookWithRules = (out=%q, blocked=%v, err=%v), want empty/no-resend", out, blockedStop, err)
	}

	// Closed manager gets exactly 1 report (for aSent, NOT for aRevoked), non-approval-gated.
	mgrPending, err := readPendingNotes(r.boss.socket, Manager)
	r.must(err)
	if len(mgrPending) != 1 {
		t.Fatalf("closed manager pending reports = %+v, want exactly 1", mgrPending)
	}
	rep := mgrPending[0]
	if rep.ApprovalID != "" || !strings.Contains(rep.Text, "order #22") || !strings.Contains(rep.Text, r.boss.Name) ||
		!strings.Contains(rep.Text, "delivery not confirmed") || !strings.Contains(rep.Text, "not sent again") || !strings.Contains(rep.Text, "check "+r.boss.Name) {
		t.Fatalf("unexpected manager report note: %+v", rep)
	}
	// Distinct sender boss-sender also got the report once.
	senderPending, err := readPendingNotes(r.boss.socket, "boss-sender")
	r.must(err)
	if len(senderPending) != 1 || !strings.Contains(senderPending[0].Text, "order #22") {
		t.Fatalf("sender pending reports = %+v, want 1 report for order #22", senderPending)
	}

	// Second drop of the same aSent emits ZERO duplicate reports!
	_, err = r.boss.Box.Add(Note{Key: pendingKey("k-sent-2"), ApprovalID: aSent.ID, Kind: Message, Worker: "boss-sender", Text: "STAMPED_ORDER", At: r.now.Unix()}, r.now)
	r.must(err)
	_, _, err = BossHookWithRules(cClosedMgr, "%2", agent.Claude, "", stopIn, nil)
	r.must(err)
	mgrPending2, err := readPendingNotes(r.boss.socket, Manager)
	r.must(err)
	if len(mgrPending2) != 1 {
		t.Fatalf("second drop duplicated manager report: got %d notes", len(mgrPending2))
	}

	// Verify the queued report actually survives and reaches the manager when the manager starts later!
	mgrBox, err := Open(r.boss.socket, "$99-999")
	r.must(err)
	mgrBoss := Boss{Name: Manager, Box: mgrBox, socket: r.boss.socket}
	r.must(mgrBoss.pull(r.now.Add(time.Hour)))
	btMgr, err := mgrBoss.Box.Take()
	r.must(err)
	if len(btMgr.Notes) != 1 || !strings.Contains(btMgr.Notes[0].Text, "order #22") {
		t.Fatalf("reopened manager did not receive report from pending.json: %+v", btMgr.Notes)
	}
}

// TestReview536_Finding3_ExpiryReportsAndTruthfulMessages proves 5-minute expiry across Codex and Claude socket:
//   - approval-only batch on Codex & Claude socket returns truthful error (never silent, never "kept for its next turn"),
//     drops pending.json copy (Finding 7f), and queues unconfirmed report to closed manager;
//   - mixed batch preserves ordinary notes, reports dropped approval, and error mentions both;
//   - corrupt pending.json (dropPendingKeys failure) still builds the expiry message and delivers the manager report.
func TestReview536_Finding3_ExpiryReportsAndTruthfulMessages(t *testing.T) {
	makeDeliverFake := func(r *sureRig, label string) *tmux.Client {
		sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
		cmdName := "claude"
		if label == "Codex" {
			cmdName = "codex"
		}
		return tmux.NewFake(func(args []string) (string, error) {
			if len(args) == 0 {
				return "", nil
			}
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				if strings.Contains(joined, "=manager:") {
					return "", errors.New("can't find session: manager")
				}
				return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
				return tmux.FormatRow("", "0", "", "", "", "", "", "", "", ""), nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
				return tmux.FormatRow("", ""), nil
			case args[0] == "display-message" && strings.Contains(joined, OptCodexTranscript):
				return "\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
				return tmux.FormatRow(cmdName, "idle", cmdName, "1", "", fmt.Sprintf("%d", r.now.Unix()), "conv-1", ""), nil
			case args[0] == "list-panes":
				return tmux.FormatRow(r.boss.Name, "1", "%2", "/tmp", "t", cmdName, "idle", cmdName, "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			case args[0] == "capture-pane":
				return "❯ \n", nil
			}
			return "", nil
		})
	}

	t.Run("codex_approval_only_expiry_is_reported_and_drops_pending", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "codex expired order", 31, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "codex expired order", r.now.Add(time.Second))
		r.must(err)
		r.must(s.MarkApprovalsSent([]string{a.ID}, r.now.Add(2*time.Second)))
		note := Note{Key: pendingKey("m-cexp"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "CODEX_EXP", At: r.now.Unix()}
		_, err = r.boss.Box.Add(note, r.now)
		r.must(err)
		writePendingExact(t, r.boss.socket, r.boss.Name, note)
		_, _, err = r.boss.Box.takeForCodex(r.now.Add(time.Minute), false, "th-1")
		r.must(err)

		clk := control.Clock{Now: func() time.Time { return r.now.Add(time.Minute + flightTimeout + 5*time.Second) }, Sleep: func(time.Duration) {}}
		_, _, derr := deliver(makeDeliverFake(r, "Codex"), clk, r.boss)
		if derr == nil || !strings.Contains(derr.Error(), "approved order(s) dropped") || strings.Contains(derr.Error(), "3 times") {
			t.Fatalf("Codex first-attempt expiry err = %v, want truthful approved-dropped error (not 3 times)", derr)
		}
		// Finding 7f: pending.json copy must be deleted after expiry!
		if pNotes, err := readPendingNotes(r.boss.socket, r.boss.Name); err != nil || len(pNotes) != 0 {
			t.Fatalf("pending.json still holds expired approval note: %+v, %v", pNotes, err)
		}
		// Closed manager received the unconfirmed report.
		mgrPending, err := readPendingNotes(r.boss.socket, Manager)
		r.must(err)
		if len(mgrPending) != 1 || !strings.Contains(mgrPending[0].Text, "order #31") {
			t.Fatalf("closed manager missing Codex expiry report: %+v", mgrPending)
		}
	})

	t.Run("claude_socket_approval_only_and_mixed_batch_and_pending_error", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "claude expired order", 32, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "claude expired order", r.now.Add(time.Second))
		r.must(err)
		r.must(s.MarkApprovalsSent([]string{a.ID}, r.now.Add(2*time.Second)))
		note := Note{Key: pendingKey("m-shexp"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "SOCK_EXP", At: r.now.Unix()}
		_, err = r.boss.Box.Add(note, r.now)
		r.must(err)
		writePendingExact(t, r.boss.socket, r.boss.Name, note)
		_, _, err = r.boss.Box.TakeForSend(r.now.Add(time.Minute), false)
		r.must(err)

		// Corrupt boss pending.json so dropPendingKeys fails — expiry error AND manager report must STILL happen!
		pPath, err := pendingPath(r.boss.socket, r.boss.Name)
		r.must(err)
		r.must(os.WriteFile(pPath, []byte("{corrupt"), 0o600))

		clk := control.Clock{Now: func() time.Time { return r.now.Add(time.Minute + flightTimeout + 5*time.Second) }, Sleep: func(time.Duration) {}}
		_, _, derr := deliver(makeDeliverFake(r, "Claude"), clk, r.boss)
		if derr == nil || !strings.Contains(derr.Error(), "approved order(s) dropped") || strings.Contains(derr.Error(), "kept for its next turn") {
			t.Fatalf("Claude approval-only expiry err = %v, want truthful dropped msg (never 'kept for its next turn')", derr)
		}
		mgrPending, err := readPendingNotes(r.boss.socket, Manager)
		r.must(err)
		if len(mgrPending) != 1 || !strings.Contains(mgrPending[0].Text, "order #32") {
			t.Fatalf("closed manager missing Claude expiry report when dropPendingKeys failed: %+v", mgrPending)
		}

		// Mixed batch expiry on Claude socket (valid pending.json): ordinary note restored for paste + approval dropped + truthful message.
		r2 := newSureRig(t, agent.Claude)
		s2, err := OpenHandoffs(r2.boss.socket)
		r2.must(err)
		a2, err := s2.IssueApproval(r2.boss.Name, "mixed expired order", 33, 1, "page", r2.now)
		r2.must(err)
		_, err = s2.ClaimApproval(a2.ID, r2.boss.Name, "mixed expired order", r2.now.Add(time.Second))
		r2.must(err)
		r2.must(s2.MarkApprovalsSent([]string{a2.ID}, r2.now.Add(2*time.Second)))
		nAppr := Note{Key: pendingKey("m-mix-appr"), ApprovalID: a2.ID, Kind: Message, Worker: Manager, Text: "MIX_APPR", At: r2.now.Unix()}
		nOrd := Note{Key: "w-mix-ord", Kind: Finished, Worker: "w1", Text: "ordinary finished", At: r2.now.Unix()}
		_, err = r2.boss.Box.Add(nAppr, r2.now)
		r2.must(err)
		_, err = r2.boss.Box.Add(nOrd, r2.now)
		r2.must(err)
		writePendingExact(t, r2.boss.socket, r2.boss.Name, nAppr)
		_, _, err = r2.boss.Box.TakeForSend(r2.now.Add(time.Minute), false)
		r2.must(err)

		clk2 := control.Clock{Now: func() time.Time { return r2.now.Add(time.Minute + flightTimeout + 5*time.Second) }, Sleep: func(time.Duration) {}}
		_, _, derr2 := deliver(makeDeliverFake(r2, "Claude"), clk2, r2.boss)
		if derr2 == nil || !strings.Contains(derr2.Error(), "pasting remaining notes") || !strings.Contains(derr2.Error(), "approved order(s) dropped") {
			t.Fatalf("mixed batch expiry err = %v, want both 'pasting remaining notes' and 'approved order(s) dropped'", derr2)
		}
		if pNotes, err := readPendingNotes(r2.boss.socket, r2.boss.Name); err != nil || len(pNotes) != 0 {
			t.Fatalf("mixed batch expiry did not drop pending.json entry: %+v, %v", pNotes, err)
		}

		// Withdrawn in-flight approval (RevokedAt > 0, Gone = true) at 5-minute expiry emits ZERO unconfirmed reports.
		r3 := newSureRig(t, agent.Claude)
		s3, err := OpenHandoffs(r3.boss.socket)
		r3.must(err)
		a3, err := s3.IssueApproval(r3.boss.Name, "withdrawn inflight", 34, 1, "page", r3.now)
		r3.must(err)
		_, err = s3.ClaimApproval(a3.ID, r3.boss.Name, "withdrawn inflight", r3.now.Add(time.Second))
		r3.must(err)
		r3.must(s3.MarkApprovalsSent([]string{a3.ID}, r3.now.Add(2*time.Second)))
		_, err = r3.boss.Box.Add(Note{Key: pendingKey("m-wd-exp"), ApprovalID: a3.ID, Kind: Message, Worker: Manager, Text: "WD_EXP", At: r3.now.Unix()}, r3.now)
		r3.must(err)
		_, _, err = r3.boss.Box.TakeForSend(r3.now.Add(time.Minute), false)
		r3.must(err)
		r3.must(s3.RevokeApproval(a3.ID))
		_, _, err = r3.boss.Box.WithdrawApprovalNote(a3.ID)
		r3.must(err)
		clk3 := control.Clock{Now: func() time.Time { return r3.now.Add(time.Minute + flightTimeout + 5*time.Second) }, Sleep: func(time.Duration) {}}
		_, _, _ = deliver(makeDeliverFake(r3, "Claude"), clk3, r3.boss)
		if mgrPending, err := readPendingNotes(r3.boss.socket, Manager); err != nil || len(mgrPending) != 0 {
			t.Fatalf("withdrawn in-flight approval emitted spurious unconfirmed report at expiry: %+v, %v", mgrPending, err)
		}
	})
}

// TestReview536_Finding5_ApprovalQueueTimeoutBoundsLock proves a hung codexQueue process under
// WithBatchApprovalLock times out within approvalQueueTimeout, marks SentAt (unknown outcome), and releases the lock.
func TestReview536_Finding5_ApprovalQueueTimeoutBoundsLock(t *testing.T) {
	r := newSureRig(t, agent.Codex)
	s, err := OpenHandoffs(r.boss.socket)
	r.must(err)
	a, err := s.IssueApproval(r.boss.Name, "timeout bounded order", 51, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(a.ID, r.boss.Name, "timeout bounded order", r.now.Add(time.Second))
	r.must(err)
	_, err = r.boss.Box.Add(Note{Key: pendingKey("m-hang"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "HANG_" + a.ID, At: r.now.Unix()}, r.now)
	r.must(err)

	hangBin := filepath.Join(t.TempDir(), "codex-hang")
	r.must(os.WriteFile(hangBin, []byte("#!/bin/sh\nsleep 5\n"), 0o755))

	origTimeout := approvalQueueTimeout
	approvalQueueTimeout = 150 * time.Millisecond
	t.Cleanup(func() { approvalQueueTimeout = origTimeout })

	c := tmux.NewFake(func(args []string) (string, error) {
		if len(args) > 0 && args[0] == "display-message" {
			return "thread-1\t" + hangBin + "\t\n", nil
		}
		return "", nil
	})
	clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
	start := time.Now()
	_, qerr := sendCodex(c, clk, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Codex"}, false)
	elapsed := time.Since(start)
	if qerr == nil {
		t.Fatal("hung codexQueue succeeded, want timeout error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("hung codexQueue held approvals lock for %s, want bounded near %s", elapsed, approvalQueueTimeout)
	}
	got, ok, err := s.GetApproval(a.ID)
	r.must(err)
	if !ok || got.SentAt == 0 {
		t.Fatalf("timed-out codexQueue approval = %+v ok=%v, want SentAt > 0 (unknown outcome)", got, ok)
	}

	// paste-buffer context.DeadlineExceeded is an unknown outcome (!control.NotSent): SentAt stamped, never retried.
	rP := newSureRig(t, agent.Claude)
	sP, err := OpenHandoffs(rP.boss.socket)
	rP.must(err)
	aP, err := sP.IssueApproval(rP.boss.Name, "paste timeout order", 52, 1, "page", rP.now)
	rP.must(err)
	_, err = sP.ClaimApproval(aP.ID, rP.boss.Name, "paste timeout order", rP.now.Add(time.Second))
	rP.must(err)
	_, err = rP.boss.Box.Add(Note{Key: pendingKey("m-ptmo"), ApprovalID: aP.ID, Kind: Message, Worker: Manager, Text: "PASTE_TMO", At: rP.now.Unix()}, rP.now)
	rP.must(err)
	sid, created, _ := strings.Cut(rP.boss.Box.Session(), "-")
	cTimeout := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			if strings.Contains(joined, "=manager:") {
				return "", errors.New("can't find session: manager")
			}
			return tmux.FormatRow(sid, created, rP.boss.Name, "1", "", rP.boss.socket), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
			return tmux.FormatRow("", "0", "", "", "", "", "", "", "", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
			return tmux.FormatRow("", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
			return tmux.FormatRow("claude", "idle", "claude", "1", "", "1700000000", "conv-1", ""), nil
		case args[0] == "list-panes":
			return tmux.FormatRow(rP.boss.Name, "1", "%2", "/tmp", "t", "claude", "idle", "claude", "", "", "", sid, "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		case args[0] == "capture-pane":
			return "────────────────────\n❯ \n────────────────────\n", nil
		case args[0] == "paste-buffer":
			return "", context.DeadlineExceeded
		}
		return "", nil
	})
	clkP := control.Clock{Now: func() time.Time { return rP.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
	_, _, perr := deliver(cTimeout, clkP, rP.boss)
	if perr == nil || !errors.Is(perr, context.DeadlineExceeded) {
		t.Fatalf("deliver on paste-buffer timeout = %v, want context.DeadlineExceeded", perr)
	}
	gotP, okP, err := sP.GetApproval(aP.ID)
	rP.must(err)
	if !okP || gotP.SentAt == 0 {
		t.Fatalf("paste-buffer timeout approval = %+v ok=%v, want SentAt > 0 (unknown outcome)", gotP, okP)
	}
	if st := rP.state(); len(st.Notes) != 0 {
		t.Fatalf("paste-buffer timeout restored approval note for retry: %+v", st.Notes)
	}
}

// TestReview536_Finding7_ClaudeSocketAndPostSendStampFail covers all remaining uncaught removals from review-536.md:
// - 7a: Claude socket send() holds WithBatchApprovalLock (stamps SentAt & blocks concurrent revoke);
// - 7b: socketNotSent preserves approval note and SentAt=0 (no drop, no unconfirmed report);
// - 7c: unknown socket write error stamps SentAt, drops approval from inbox & pending, keeps ordinary note, reports once;
// - 7e: post-send approvals.json writeJSON failure in deliver (paste) and sendCodex does NOT duplicate ordinary notes or clear @dev_active_handoff.
func TestReview536_Finding7_ClaudeSocketAndPostSendStampFail(t *testing.T) {
	marked := false
	makeSocketFake := func(r *sureRig) *tmux.Client {
		sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
		return tmux.NewFake(func(args []string) (string, error) {
			if len(args) == 0 {
				return "", nil
			}
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "set-option -p -t %2 "+control.OptSent+" "):
				marked = true
			case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
				return tmux.FormatRow("/tmp/fake-claude.sock", "default"), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				if strings.Contains(joined, "=manager:") {
					return "", errors.New("can't find session: manager")
				}
				return tmux.FormatRow(sid, created, r.boss.Name, "1", "", r.boss.socket), nil
			}
			return "", nil
		})
	}

	t.Run("7a_socket_send_holds_approval_lock_and_stamps_SentAt", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "socket lock order", 71, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "socket lock order", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: pendingKey("m-sock-ok"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "SOCK_OK", At: r.now.Unix()}, r.now)
		r.must(err)

		origSend := socketSend
		t.Cleanup(func() { socketSend = origSend })
		inSend := make(chan struct{})
		release := make(chan struct{})
		socketSend = func(_, _ string) error {
			close(inSend)
			<-release
			return nil
		}

		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		sendDone := make(chan error, 1)
		go func() {
			_, serr := send(makeSocketFake(r), clk, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Claude"}, false)
			sendDone <- serr
		}()
		select {
		case <-inSend:
		case err := <-sendDone:
			t.Fatalf("send() returned before calling socketSend: err=%v", err)
		}
		revokeDone := make(chan RevokeStatus, 1)
		go func() {
			st, _ := s.RevokeApprovalWithStatus(a.ID)
			revokeDone <- st
		}()
		select {
		case st := <-revokeDone:
			t.Fatalf("RevokeApprovalWithStatus did not wait for Claude socket approval lock! got %+v", st)
		case <-time.After(40 * time.Millisecond):
		}
		close(release)
		if err := <-sendDone; err != nil {
			t.Fatalf("socket send failed: %v", err)
		}
		if st := <-revokeDone; !st.AlreadySent {
			t.Fatalf("RevokeApprovalWithStatus after socket send = %+v, want AlreadySent=true", st)
		}
	})

	t.Run("7b_socketNotSent_preserves_approval_and_SentAt_zero", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "socket dial fail order", 72, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "socket dial fail order", r.now.Add(time.Second))
		r.must(err)
		note := Note{Key: pendingKey("m-sock-dial"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "SOCK_DIAL", At: r.now.Unix()}
		_, err = r.boss.Box.Add(note, r.now)
		r.must(err)
		writePendingExact(t, r.boss.socket, r.boss.Name, note)

		origSend := socketSend
		t.Cleanup(func() { socketSend = origSend })
		marked = false
		socketSend = func(_, _ string) error {
			// A close by dev serve must see that notes are on their way
			if !marked {
				t.Error("notes went over the socket before the pane was marked")
			}
			return socketNotSent{errors.New("dial unix: connection refused")}
		}

		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		done, serr := send(makeSocketFake(r), clk, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Claude"}, false)
		if done || serr == nil {
			t.Fatalf("send(socketNotSent) = (%v, %v), want (false, err)", done, serr)
		}
		if got, _, _ := s.GetApproval(a.ID); got.SentAt != 0 {
			t.Fatalf("socketNotSent stamped SentAt=%d, want 0", got.SentAt)
		}
		if st := r.state(); len(st.Notes) != 1 || st.Notes[0].ApprovalID != a.ID {
			t.Fatalf("socketNotSent dropped approval note: %+v", st.Notes)
		}
		if pNotes, err := readPendingNotes(r.boss.socket, r.boss.Name); err != nil || len(pNotes) != 1 {
			t.Fatalf("socketNotSent dropped pending.json note: %+v, %v", pNotes, err)
		}
		if mgrPending, err := readPendingNotes(r.boss.socket, Manager); err != nil || len(mgrPending) != 0 {
			t.Fatalf("socketNotSent emitted bogus unconfirmed report: %+v", mgrPending)
		}
	})

	t.Run("7c_socket_unknown_write_error_drops_approval_keeps_ordinary_and_reports", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "socket write fail order", 73, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "socket write fail order", r.now.Add(time.Second))
		r.must(err)
		nAppr := Note{Key: pendingKey("m-sock-wr"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "SOCK_WR", At: r.now.Unix()}
		nOrd := Note{Key: "w-sock-ord", Kind: Finished, Worker: "w1", Text: "ordinary done", At: r.now.Unix()}
		_, err = r.boss.Box.Add(nAppr, r.now)
		r.must(err)
		_, err = r.boss.Box.Add(nOrd, r.now)
		r.must(err)
		writePendingExact(t, r.boss.socket, r.boss.Name, nAppr)

		origSend := socketSend
		t.Cleanup(func() { socketSend = origSend })
		socketSend = func(_, _ string) error {
			return errors.New("write unix: broken pipe")
		}

		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		done, serr := send(makeSocketFake(r), clk, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Claude"}, false)
		if done || serr == nil {
			t.Fatalf("send(write err, mixed) = (%v, %v), want (false, err) so ordinary note can paste", done, serr)
		}
		if got, _, _ := s.GetApproval(a.ID); got.SentAt == 0 {
			t.Fatal("unknown socket write error did not stamp SentAt")
		}
		if st := r.state(); len(st.Notes) != 1 || st.Notes[0].ApprovalID != "" || st.Notes[0].Worker != "w1" {
			t.Fatalf("inbox after unknown socket write error = %+v, want only ordinary note w1", st.Notes)
		}
		if pNotes, err := readPendingNotes(r.boss.socket, r.boss.Name); err != nil || len(pNotes) != 0 {
			t.Fatalf("pending.json still holds dropped socket approval: %+v, %v", pNotes, err)
		}
		if mgrPending, err := readPendingNotes(r.boss.socket, Manager); err != nil || len(mgrPending) != 1 || !strings.Contains(mgrPending[0].Text, "order #73") {
			t.Fatalf("closed manager missing unknown-socket report: %+v, %v", mgrPending, err)
		}
	})

	t.Run("7e_post_send_stamp_write_failure_does_not_duplicate_ordinary_notes", func(t *testing.T) {
		// 1. deliver (paste): paste succeeds (transportErr == nil), then writeJSON fails (approvals dir read-only).
		r := newSureRig(t, agent.Claude)
		s, err := OpenHandoffs(r.boss.socket)
		r.must(err)
		a, err := s.IssueApproval(r.boss.Name, "paste stamp fail", 74, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "paste stamp fail", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: pendingKey("m-pst"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "PASTE_STAMP", At: r.now.Unix()}, r.now)
		r.must(err)
		_, err = r.boss.Box.Add(Note{Key: "w-pst-ord", HandoffID: "H74", Kind: Finished, Worker: "w1", Text: "ordinary", At: r.now.Unix()}, r.now)
		r.must(err)

		apprDir := filepath.Dir(s.approvalsPath())
		t.Cleanup(func() { _ = os.Chmod(apprDir, 0o700) })
		clearedHandoff := false
		sid, created, _ := strings.Cut(r.boss.Box.Session(), "-")
		cPaste := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				if strings.Contains(joined, "=manager:") {
					return "", errors.New("can't find session: manager")
				}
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
			case args[0] == "paste-buffer":
				// Make approvals dir read-only AFTER readApprovals & lockPath succeeded, so writeJSON fails!
				_ = os.Chmod(apprDir, 0o500)
				return "", nil
			case args[0] == "set-option" && strings.Contains(joined, "-pu") && strings.Contains(joined, "@dev_active_handoff"):
				clearedHandoff = true
				return "", nil
			}
			return "", nil
		})
		clk := control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		_, _, perr := deliver(cPaste, clk, r.boss)
		_ = os.Chmod(apprDir, 0o700)
		if perr == nil {
			t.Fatal("deliver with read-only approvals dir succeeded, want writeJSON error")
		}
		if st := r.state(); len(st.Notes) != 0 {
			t.Fatalf("post-send writeJSON failure duplicated ordinary notes in inbox: %+v", st.Notes)
		}
		if clearedHandoff {
			t.Fatal("post-send writeJSON failure cleared @dev_active_handoff for a delivered batch")
		}

		// 2. sendCodex: codexQueue succeeds (transportErr == nil), then writeJSON fails -> returns done=true, ordinary note NOT restored!
		r2 := newSureRig(t, agent.Codex)
		s2, err := OpenHandoffs(r2.boss.socket)
		r2.must(err)
		a2, err := s2.IssueApproval(r2.boss.Name, "codex stamp fail", 75, 1, "page", r2.now)
		r2.must(err)
		_, err = s2.ClaimApproval(a2.ID, r2.boss.Name, "codex stamp fail", r2.now.Add(time.Second))
		r2.must(err)
		_, err = r2.boss.Box.Add(Note{Key: pendingKey("m-cst"), ApprovalID: a2.ID, Kind: Message, Worker: Manager, Text: "CODEX_STAMP", At: r2.now.Unix()}, r2.now)
		r2.must(err)
		_, err = r2.boss.Box.Add(Note{Key: "w-cst-ord", Kind: Finished, Worker: "w1", Text: "ordinary codex", At: r2.now.Unix()}, r2.now)
		r2.must(err)

		apprDir2 := filepath.Dir(s2.approvalsPath())
		t.Cleanup(func() { _ = os.Chmod(apprDir2, 0o700) })
		origQueue := codexQueue
		t.Cleanup(func() { codexQueue = origQueue })
		codexQueue = func(_, _, _, _ string) error {
			_ = os.Chmod(apprDir2, 0o500)
			return nil
		}
		cCodex := tmux.NewFake(func(args []string) (string, error) {
			if len(args) > 0 && args[0] == "display-message" {
				return "thread-1\t/opt/codex\t\n", nil
			}
			return "", nil
		})
		clk2 := control.Clock{Now: func() time.Time { return r2.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}
		done, qerr := sendCodex(cCodex, clk2, r2.boss, control.Agent{Session: r2.boss.Name, Pane: "%2", Label: "Codex"}, false)
		_ = os.Chmod(apprDir2, 0o700)
		if !done || qerr == nil {
			t.Fatalf("sendCodex with writeJSON failure = (done=%v, err=%v), want (true, error)", done, qerr)
		}
		if st := r2.state(); len(st.Notes) != 0 || st.InFlight == nil {
			t.Fatalf("sendCodex post-send writeJSON failure restored notes or cleared InFlight: notes=%+v inFlight=%+v", st.Notes, st.InFlight)
		}
	})
}
