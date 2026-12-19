package inbox

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

func TestPartC_RevokedApprovalBlockedAtQueueBoundary(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	s, err := OpenHandoffs(sock)
	r.must(err)

	a, err := s.IssueApproval(r.boss.Name, "ship card order", 1, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(a.ID, r.boss.Name, "ship card order", r.now.Add(time.Second))
	r.must(err)
	r.must(s.RevokeApproval(a.ID))

	// Queue boundary: Place must refuse a note carrying a revoked ApprovalID.
	fate, perr := r.boss.Place(r.c, control.RealClock, Note{
		Key: "m1", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "m1 from manager: ship card order",
	})
	if fate.Queued || perr == nil {
		t.Fatalf("Place of revoked approval %s = (%+v, %v), want refused (!Queued, non-nil err)", a.ID, fate, perr)
	}
	if st := r.state(); len(st.Notes) != 0 {
		t.Fatalf("boss inbox received revoked-approval note: %+v", st.Notes)
	}
	if pending, err := readPending(r.path); err != nil || len(pending) != 0 {
		t.Fatalf("pending.json received revoked-approval note: %+v, %v", pending, err)
	}
}

func TestPartC_RevokedApprovalDroppedAtDeliveryBoundaries(t *testing.T) {
	t.Run("socket_boundary", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		a, err := s.IssueApproval(r.boss.Name, "card socket order", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "card socket order", r.now.Add(time.Second))
		r.must(err)

		// Queue note while approval is valid, then revoke approval before socket delivery.
		n := Note{Key: "m1", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "CARD_SOCKET_" + a.ID}
		cPlace := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" {
				format := args[len(args)-1]
				switch {
				case strings.Contains(format, "@dev_resume_at"):
					return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
				case strings.Contains(format, "@agent_socket"):
					return tmux.FormatRow("", ""), nil
				case strings.Contains(format, "@agent_state"):
					return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
				}
			}
			return r.c.Run(args...)
		})
		f, err := r.boss.Place(cPlace, control.RealClock, n)
		r.must(err)
		if !f.Queued {
			t.Fatalf("Place failed: %+v", f)
		}
		r.must(s.RevokeApproval(a.ID))

		udsDir, err := os.MkdirTemp("/tmp", "dev-partc-")
		r.must(err)
		t.Cleanup(func() { _ = os.RemoveAll(udsDir) })
		udsPath := filepath.Join(udsDir, "c.sock")
		ln, err := net.Listen("unix", udsPath)
		r.must(err)
		defer func() { _ = ln.Close() }()
		received := make(chan string, 2)
		go func() {
			for {
				conn, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				buf := make([]byte, 4096)
				nr, _ := conn.Read(buf)
				_ = conn.Close()
				if nr > 0 {
					received <- string(buf[:nr])
				}
			}
		}()

		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" && strings.Contains(args[len(args)-1], "@agent_socket") {
				return tmux.FormatRow(udsPath, "default"), nil
			}
			return "", nil
		})
		done, err := send(c, control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Claude"}, false)
		r.must(err)
		if !done {
			t.Fatalf("send() = false, want true")
		}
		select {
		case got := <-received:
			t.Fatalf("revoked-approval note was written to Claude socket: %q", got)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("codex_boundary", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		a, err := s.IssueApproval(r.boss.Name, "card codex order", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "card codex order", r.now.Add(time.Second))
		r.must(err)
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m2"), ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "CARD_CODEX_" + a.ID, At: r.now.Unix(),
		}, r.now)
		r.must(err)
		r.must(s.RevokeApproval(a.ID))

		origQueue := codexQueue
		t.Cleanup(func() { codexQueue = origQueue })
		var queued []string
		codexQueue = func(_, _, _, text string) error {
			queued = append(queued, text)
			return nil
		}
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" {
				return "thread-1\t/opt/codex\t\n", nil
			}
			return "", nil
		})
		done, err := sendCodex(c, control.Clock{Now: func() time.Time { return r.now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}, r.boss, control.Agent{Session: r.boss.Name, Pane: "%2", Label: "Codex"}, false)
		r.must(err)
		if !done || len(queued) != 0 {
			t.Fatalf("revoked-approval note was queued to Codex: done=%v queued=%v", done, queued)
		}
	})

	t.Run("paste_and_hook_private_tmux", func(t *testing.T) {
		if _, err := exec.LookPath("tmux"); err != nil {
			t.Skip("tmux not installed")
		}
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("HOME", filepath.Join(tmp, "home"))
		confPath := filepath.Join(tmp, "tmux.conf")
		if err := os.WriteFile(confPath, []byte("set -g base-index 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sockName := fmt.Sprintf("dev-partc-%d", time.Now().UnixNano())
		c := tmux.NewIsolated(sockName, confPath)
		t.Cleanup(func() { _, _ = c.Run("kill-server") })

		stubDir := filepath.Join(tmp, "stub")
		if err := os.MkdirAll(stubDir, 0o700); err != nil {
			t.Fatal(err)
		}
		stubSrc := "package main\nimport (\"fmt\"; \"io\"; \"os\")\nfunc main() { fmt.Print(\"────────────────────\\n❯ \\n────────────────────\\n\"); _, _ = io.Copy(os.Stdout, os.Stdin) }\n"
		if err := os.WriteFile(filepath.Join(stubDir, "main.go"), []byte(stubSrc), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeClaude := filepath.Join(stubDir, "claude")
		if out, err := exec.Command("go", "build", "-o", fakeClaude, filepath.Join(stubDir, "main.go")).CombinedOutput(); err != nil {
			t.Fatalf("build claude stub: %v\n%s", err, out)
		}
		paneRaw, err := c.Run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "boss-card", fakeClaude)
		if err != nil {
			t.Fatal(err)
		}
		pane := strings.TrimSpace(paneRaw)
		sockRaw, err := c.Run("display-message", "-p", "-t", pane, "#{socket_path}")
		if err != nil {
			t.Fatal(err)
		}
		sock := strings.TrimSpace(sockRaw)
		sessRaw, err := c.Run("display-message", "-p", "-t", pane, "#{session_id}-#{session_created}")
		if err != nil {
			t.Fatal(err)
		}
		sessionID := strings.TrimSpace(sessRaw)
		if _, err := c.Run("set-option", "-t", "=boss-card:", "@dev_herd", "1"); err != nil {
			t.Fatal(err)
		}
		for _, opt := range [][2]string{
			{"@dev_boss_pane", "coordinator"},
			{"@agent_cmd", "claude"},
			{"@agent_state", string(agent.Idle)},
			{"@agent_prompts", "1"},
			{"@agent_session", "conv-card"},
			{"@agent_since", "1700000000"},
		} {
			if _, err := c.Run("set-option", "-p", "-t", pane, opt[0], opt[1]); err != nil {
				t.Fatal(err)
			}
		}
		awaitClaudeStub(t, c, pane)

		box, err := Open(sock, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		b := Boss{Name: "boss-card", Box: box, socket: sock}
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(1700000100, 0)
		a, err := s.IssueApproval(b.Name, "synth card paste", 1, 1, "page", now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimApproval(a.ID, b.Name, "synth card paste", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Box.Add(Note{
			Key: pendingKey("m3"), ApprovalID: a.ID, Kind: Message, Worker: Manager,
			Text: "SYNTH_REVOKED_CARD_" + a.ID, At: now.Unix(),
		}, now); err != nil {
			t.Fatal(err)
		}
		if err := s.RevokeApproval(a.ID); err != nil {
			t.Fatal(err)
		}

		// Paste boundary must drop the revoked-approval note without pasting.
		if _, _, err := deliver(c, control.Clock{Now: func() time.Time { return now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}, b); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		captured, err := c.Run("capture-pane", "-p", "-t", pane)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(captured, "SYNTH_REVOKED_CARD_"+a.ID) {
			t.Fatalf("revoked-approval note was pasted into private tmux pane!\ncaptured:\n%s", captured)
		}

		// Hook boundary must also drop a revoked-approval note.
		if _, err := b.Box.Add(Note{
			Key: pendingKey("m4"), ApprovalID: a.ID, Kind: Message, Worker: Manager,
			Text: "SYNTH_REVOKED_HOOK_" + a.ID, At: now.Unix(),
		}, now); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "session_id": "conv-card"})
		out, blocked, err := BossHook(c, pane, payload, nil)
		if err != nil {
			t.Fatalf("BossHook(Stop): %v", err)
		}
		if blocked || strings.Contains(out, "SYNTH_REVOKED_HOOK_"+a.ID) {
			t.Fatalf("BossHook(Stop) delivered revoked-approval note: blocked=%v out=%q", blocked, out)
		}
	})
}

func TestPartC_WithdrawApprovalFromQueuedAndTakenInbox(t *testing.T) {
	t.Run("queued", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		a, err := s.IssueApproval(r.boss.Name, "queued card order", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "queued card order", r.now.Add(time.Second))
		r.must(err)

		cPlace := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" {
				format := args[len(args)-1]
				switch {
				case strings.Contains(format, "@dev_resume_at"):
					return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
				case strings.Contains(format, "@agent_socket"):
					return tmux.FormatRow("", ""), nil
				case strings.Contains(format, "@agent_state"):
					return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
				}
			}
			return r.c.Run(args...)
		})
		f, err := r.boss.Place(cPlace, control.RealClock, Note{
			Key: "m10", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "m10 from manager: queued card order",
		})
		r.must(err)
		if !f.Queued {
			t.Fatalf("Place failed: %+v", f)
		}

		cancelled, taken, _, err := WithdrawApproval(sock, r.boss.Name, a.ID)
		r.must(err)
		if !cancelled || taken {
			t.Fatalf("WithdrawApproval(queued) = (cancelled=%v, taken=%v), want (true, false)", cancelled, taken)
		}
		if st := r.state(); len(st.Notes) != 0 {
			t.Fatalf("queued card note remained after WithdrawApproval: %+v", st.Notes)
		}
		if pending, err := readPending(r.path); err != nil || len(pending) != 0 {
			t.Fatalf("pending.json still holds withdrawn approval note: %+v, %v", pending, err)
		}
	})

	t.Run("in_flight", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		a, err := s.IssueApproval(r.boss.Name, "inflight card order", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a.ID, r.boss.Name, "inflight card order", r.now.Add(time.Second))
		r.must(err)

		cPlace := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" {
				format := args[len(args)-1]
				switch {
				case strings.Contains(format, "@dev_resume_at"):
					return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
				case strings.Contains(format, "@agent_socket"):
					return tmux.FormatRow("", ""), nil
				case strings.Contains(format, "@agent_state"):
					return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
				}
			}
			return r.c.Run(args...)
		})
		_, err = r.boss.Place(cPlace, control.RealClock, Note{
			Key: "m11", ApprovalID: a.ID, Kind: Message, Worker: Manager, Text: "m11 from manager: inflight card order",
		})
		r.must(err)
		bt, paste, err := r.boss.Box.TakeForSend(r.now.Add(2*time.Minute), false)
		r.must(err)
		if paste || len(bt.Notes) != 1 {
			t.Fatalf("TakeForSend = (%+v, paste=%v), want 1 note", bt, paste)
		}

		cancelled, taken, owner, err := WithdrawApproval(sock, r.boss.Name, a.ID)
		r.must(err)
		if cancelled || !taken || owner.Base() == "" {
			t.Fatalf("WithdrawApproval(in_flight) = (cancelled=%v, taken=%v, owner=%q), want (false, true, non-empty)", cancelled, taken, owner.Base())
		}
		if st := r.state(); st.InFlight == nil || len(st.InFlight.Notes) != 1 || !st.InFlight.Notes[0].Gone {
			t.Fatalf("InFlight approval note not marked Gone: %+v", st.InFlight)
		}
		// Expire must NOT redeliver the withdrawn approval note.
		expired, err := r.boss.Box.Expire(r.now.Add(10*time.Minute), r.now.Add(4*time.Minute))
		r.must(err)
		if !expired {
			t.Fatalf("expected InFlight batch to expire")
		}
		if st := r.state(); len(st.Notes) != 0 {
			t.Fatalf("withdrawn InFlight approval note was redelivered on Expire: %+v", st.Notes)
		}
	})
}

func TestPartC_DirectSendUnderApprovalsLockAndAlreadySent(t *testing.T) {
	t.Run("revoked_before_paste_blocks_paste", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/tmux-partc-lock-revoke/default"
		now := time.Unix(1700000000, 0)
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.IssueApproval("boss-synth", "deploy widget", 1, 1, "page", now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimApproval(a.ID, "boss-synth", "deploy widget", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		// Revoke lands between ClaimApproval and paste.
		st, err := s.RevokeApprovalWithStatus(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !st.Found || !st.Consumed || st.AlreadySent {
			t.Fatalf("RevokeApprovalWithStatus before paste = %+v, want Found=true Consumed=true AlreadySent=false", st)
		}

		pasted := false
		err = s.WithApprovalLock(a.ID, "boss-synth", "deploy widget", now.Add(2*time.Second), func() (bool, error) {
			pasted = true
			return true, nil
		})
		if err == nil || pasted {
			t.Fatalf("WithApprovalLock after revoke = (err=%v, pasted=%v), want ErrApprovalRevoked and pasted=false", err, pasted)
		}
	})

	t.Run("concurrent_revoke_waits_for_paste_lock_and_reports_already_sent", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/tmux-partc-lock-race/default"
		now := time.Unix(1700000000, 0)
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.IssueApproval("boss-synth", "deploy widget", 1, 1, "page", now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimApproval(a.ID, "boss-synth", "deploy widget", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}

		inPaste := make(chan struct{})
		revokeDone := make(chan RevokeStatus, 1)
		revokeErr := make(chan error, 1)

		go func() {
			<-inPaste
			st, rerr := s.RevokeApprovalWithStatus(a.ID)
			revokeDone <- st
			revokeErr <- rerr
		}()

		err = s.WithApprovalLock(a.ID, "boss-synth", "deploy widget", now.Add(2*time.Second), func() (bool, error) {
			close(inPaste)
			// Hold lock briefly so RevokeApprovalWithStatus contends on the same approvals lock.
			time.Sleep(50 * time.Millisecond)
			return true, nil
		})
		if err != nil {
			t.Fatalf("WithApprovalLock: %v", err)
		}
		if rerr := <-revokeErr; rerr != nil {
			t.Fatalf("RevokeApprovalWithStatus: %v", rerr)
		}
		st := <-revokeDone
		if !st.Found || !st.Consumed || !st.AlreadySent || st.TargetBoss != "boss-synth" {
			t.Fatalf("RevokeApprovalWithStatus after locked paste = %+v, want Found=true Consumed=true AlreadySent=true TargetBoss=boss-synth", st)
		}
	})
}

func TestReview1136_Finding4_PrunedApprovalPreservesQueuedOrderAndRefusesUnknown(t *testing.T) {
	t.Run("closed_boss_over_8_days_not_silently_dropped", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		a1, err := s.IssueApproval(r.boss.Name, "long waiting card order", 1, 1, "page", r.now)
		r.must(err)
		_, err = s.ClaimApproval(a1.ID, r.boss.Name, "long waiting card order", r.now.Add(time.Minute))
		r.must(err)

		// Queue note for boss while valid.
		cPlace := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" {
				format := args[len(args)-1]
				switch {
				case strings.Contains(format, "@dev_resume_at"):
					return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
				case strings.Contains(format, "@agent_socket"):
					return tmux.FormatRow("", ""), nil
				case strings.Contains(format, "@agent_state"):
					return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
				}
			}
			return r.c.Run(args...)
		})
		f, err := r.boss.Place(cPlace, control.RealClock, Note{
			Key: "m-old", ApprovalID: a1.ID, Kind: Message, Worker: Manager, Text: "m-old from manager: long waiting card order",
		})
		r.must(err)
		if !f.Queued {
			t.Fatalf("Place failed: %+v", f)
		}

		// 9 days later (> 24h TTL + 7d approvalPruneAge), another approval is issued.
		later := r.now.Add(9 * 24 * time.Hour)
		_, err = s.IssueApproval("boss-other", "unrelated newer order", 2, 1, "page", later)
		r.must(err)

		// Boss restarts and pulls/takes its queued order: must NOT silently drop the valid order!
		bt, err := r.boss.Box.Take()
		r.must(err)
		filtered, _, droppedAny, err := r.boss.filterStoppedBatch(bt)
		r.must(err)
		if droppedAny || len(filtered.Notes) != 1 || filtered.Notes[0].ApprovalID != a1.ID {
			t.Fatalf("valid undelivered approval order was silently dropped after 9 days: droppedAny=%v filtered=%+v", droppedAny, filtered.Notes)
		}
	})

	t.Run("unknown_fabricated_approval_refused", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		// Fabricated approval ID that never existed must fail closed at both Place and delivery.
		fate, err := r.boss.Place(r.c, control.RealClock, Note{
			Key: "m-fake", ApprovalID: "fabricated-unknown-id", Kind: Message, Worker: Manager, Text: "fake order",
		})
		if fate.Queued || err == nil {
			t.Fatalf("Place allowed fabricated ApprovalID: fate=%+v err=%v", fate, err)
		}
		_, err = r.boss.Box.Add(Note{
			Key: pendingKey("m-fake2"), ApprovalID: "fabricated-unknown-id", Kind: Message, Worker: Manager, Text: "fake order", At: r.now.Unix(),
		}, r.now)
		r.must(err)
		bt, err := r.boss.Box.Take()
		r.must(err)
		filtered, _, droppedAny, err := r.boss.filterStoppedBatch(bt)
		r.must(err)
		if !droppedAny || len(filtered.Notes) != 0 {
			t.Fatalf("delivery allowed fabricated ApprovalID: droppedAny=%v filtered=%+v", droppedAny, filtered.Notes)
		}
	})
}

func TestRecheck1138_Blocker2_RevokedApprovalExcludedAfterCompact(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-recheck1138-b2/default"
	now := time.Unix(1700000000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.IssueApproval("boss-synth", "OBSOLETE_REVOKED_BRIEF", 9, 1, "page", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeApproval(a.ID); err != nil {
		t.Fatal(err)
	}
	mgrBox, err := Open(sock, "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" && args[len(args)-1] == "#{socket_path}" {
			return sock + "\n", nil
		}
		return "", nil
	})
	lines, err := owedApprovals(c, mgrBox, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("owedApprovals: %v", err)
	}
	if strings.Contains(lines, a.ID) || strings.Contains(lines, "OBSOLETE_REVOKED_BRIEF") {
		t.Fatalf("owedApprovals leaked revoked approval after compact:\n%s", lines)
	}
}

func TestRecheck1138_Minor_UncertainPendingDeliverySurvivesPruning(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	s, err := OpenHandoffs(sock)
	r.must(err)

	a1, err := s.IssueApproval(r.boss.Name, "uncertain socket delivery", 1, 1, "page", r.now)
	r.must(err)
	_, err = s.ClaimApproval(a1.ID, r.boss.Name, "uncertain socket delivery", r.now.Add(time.Minute))
	r.must(err)

	cPlace := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			format := args[len(args)-1]
			switch {
			case strings.Contains(format, "@dev_resume_at"):
				return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
			case strings.Contains(format, "@agent_socket"):
				return tmux.FormatRow("", ""), nil
			case strings.Contains(format, "@agent_state"):
				return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
			}
		}
		return r.c.Run(args...)
	})
	f, err := r.boss.Place(cPlace, control.RealClock, Note{
		Key: "m-uncertain", ApprovalID: a1.ID, Kind: Message, Worker: Manager, Text: "m-uncertain from manager: uncertain socket delivery",
	})
	r.must(err)
	if !f.Queued {
		t.Fatalf("Place failed: %+v", f)
	}
	// Simulate socket send stamping SentAt, but boss closes before showing it (note remains in pending.json!).
	r.must(s.MarkApprovalsSent([]string{a1.ID}, r.now.Add(2*time.Minute)))

	// 9 days later (> 24h TTL + 7d approvalPruneAge), another approval is issued.
	later := r.now.Add(9 * 24 * time.Hour)
	_, err = s.IssueApproval("boss-other", "unrelated newer order", 2, 1, "page", later)
	r.must(err)

	// Boss restarts and pulls/takes the still-pending order: must NOT silently drop it!
	r.restart()
	r.must(r.boss.pull(later))
	bt, err := r.boss.Box.Take()
	r.must(err)
	filtered, _, droppedAny, err := r.boss.filterStoppedBatch(bt)
	r.must(err)
	if droppedAny || len(filtered.Notes) != 1 || filtered.Notes[0].ApprovalID != a1.ID {
		t.Fatalf("uncertain pending delivery was silently lost after pruning: droppedAny=%v filtered=%+v", droppedAny, filtered.Notes)
	}
}

// awaitClaudeStub waits until pane runs the stub named claude and shows its prompt: until then the pane is no agent pane.
func awaitClaudeStub(t *testing.T, c *tmux.Client, pane string) {
	t.Helper()
	var command, shown string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if command, err = c.Run("display-message", "-p", "-t", pane, "#{pane_current_command}"); err != nil {
			t.Fatal(err)
		}
		if shown, err = c.Run("capture-pane", "-p", "-t", pane); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(command) == "claude" && strings.Contains(shown, "❯") {
			return
		}
	}
	t.Fatalf("pane %s never ran the claude stub: command %q, screen:\n%s", pane, strings.TrimSpace(command), shown)
}
