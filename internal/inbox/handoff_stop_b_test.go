package inbox

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

func TestPartB_BareStopNeverFallsBackToOlder(t *testing.T) {
	t.Run("pending_newest", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/tmux-partb-bare-pending/default"
		now := time.Unix(1700000000, 0)
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		h1, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: "boss-a", Line: "older work", Go: "go", Source: SourceTyped,
			Session: "$1-100", At: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		h2, err := s.ReserveNoCard(Handoff{
			Kind: TypedGo, Boss: "boss-b", Line: "sending work", Go: "go now", Source: SourceTyped,
			Session: "$2-100", At: now.Add(time.Second).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := StopHandoff(nil, sock, "", "/stop", now.Add(2*time.Second))
		if err != nil {
			t.Fatalf("bare /stop while newest is Pending: %v", err)
		}
		if res.Handoff.ID != h2.ID {
			t.Fatalf("bare /stop picked %s, want newest pending %s (must never fall back to %s)", res.Handoff.ID, h2.ID, h1.ID)
		}
		if res.CancelState == CancelInactive {
			t.Fatalf("pending stop CancelState = %q, must not be final inactive", res.CancelState)
		}
		all, err := s.read()
		if err != nil {
			t.Fatal(err)
		}
		if all[0].ID != h1.ID || all[0].FalseStart {
			t.Fatalf("older handoff %s was wrongly stopped: %+v", h1.ID, all[0])
		}
	})

	t.Run("already_stopped_newest", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/tmux-partb-bare-stopped/default"
		now := time.Unix(1700000000, 0)
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		h1, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: "boss-a", Line: "older work", Go: "go", Source: SourceTyped,
			Session: "$1-100", At: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		h2, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: "boss-b", Line: "newer stopped", Go: "go", Source: SourceTyped,
			Session: "$2-100", FalseStart: true, CancelState: CancelConfirmed, At: now.Add(time.Second).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := StopHandoff(nil, sock, "", "/stop", now.Add(2*time.Second))
		if err != nil {
			t.Fatalf("bare /stop when newest is already confirmed stopped: %v", err)
		}
		if res.Handoff.ID != h2.ID || !res.AlreadyStopped {
			t.Fatalf("bare /stop = %+v, want AlreadyStopped on %s (never fall back to %s)", res, h2.ID, h1.ID)
		}
		all, err := s.read()
		if err != nil {
			t.Fatal(err)
		}
		if all[0].ID != h1.ID || all[0].FalseStart {
			t.Fatalf("older handoff %s was wrongly stopped: %+v", h1.ID, all[0])
		}
	})
}

func TestPartB_StopDuringPendingSendBlocksQueueBoundary(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	s, err := OpenHandoffs(sock)
	r.must(err)

	h, err := s.ReserveNoCard(Handoff{
		Kind: TypedGo, Boss: r.boss.Name, Line: "deploy staging", Go: "go", Source: SourceTyped,
		Session: r.boss.Box.session, At: r.now.Unix(),
	})
	r.must(err)

	// Stop arrives while the send is still Pending (before Place).
	res, err := StopHandoff(nil, sock, h.ID, "/stop", r.now.Add(time.Second))
	if err != nil {
		t.Fatalf("StopHandoff(%s) while Pending failed: %v", h.ID, err)
	}
	if res.Handoff.ID != h.ID || !res.Handoff.FalseStart {
		t.Fatalf("StopHandoff(%s) = %+v, want FalseStart=true", h.ID, res)
	}
	if res.CancelState == CancelInactive {
		t.Fatalf("StopHandoff(%s) while Pending stored final CancelInactive", h.ID)
	}

	// Queue boundary: Place must refuse a handoff already stopped.
	fate, perr := r.boss.Place(r.c, control.RealClock, Note{
		Key: "handoff:" + h.ID, HandoffID: h.ID, Kind: Message, Worker: Manager, Text: "handoff " + h.ID,
	})
	if fate.Queued || perr == nil {
		t.Fatalf("Place of stopped handoff %s = (%+v, %v), want refused (!Queued, non-nil err)", h.ID, fate, perr)
	}
	if got := r.state(); len(got.Notes) != 0 {
		t.Fatalf("boss inbox received stopped handoff: %+v", got.Notes)
	}
	if pending, err := readPending(r.path); err != nil || len(pending) != 0 {
		t.Fatalf("pending.json received stopped handoff: %+v, %v", pending, err)
	}

	// Drop after refused send must preserve the false-start record and confirm cancellation.
	r.must(s.Drop(h))
	all, err := s.read()
	r.must(err)
	if len(all) != 1 || all[0].ID != h.ID || !all[0].FalseStart || all[0].Pending || all[0].CancelState != CancelConfirmed {
		t.Fatalf("handoff after Drop of stopped pending = %+v, want preserved FalseStart=true Pending=false CancelConfirmed", all)
	}
}

func TestPartB_StopAlreadyTakenInFlightBatch(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	s, err := OpenHandoffs(sock)
	r.must(err)

	h, err := s.AddRecord(Handoff{
		Kind: TypedGo, Boss: r.boss.Name, Line: "run migration", Go: "go", Source: SourceTyped,
		Session: r.boss.Box.session, Delivery: "message", MessageID: "handoff:H1", At: r.now.Unix(),
	})
	r.must(err)
	placeQueuedHandoff(t, r, h.MessageID, h.ID)

	// Simulate batch already taken from inbox into InFlight (e.g. sent to Claude socket, not shown yet).
	bt, paste, err := r.boss.Box.TakeForSend(r.now.Add(2*time.Minute), false)
	r.must(err)
	if paste || len(bt.Notes) != 1 {
		t.Fatalf("TakeForSend = (%+v, paste=%v), want 1 note", bt, paste)
	}

	origResolve, origStatus, origActive, origList, origStartedBy, origRecipient :=
		stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient
	t.Cleanup(func() {
		stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient =
			origResolve, origStatus, origActive, origList, origStartedBy, origRecipient
	})
	// Boss is resting / turn hasn't counted the socket message yet.
	stopResolve = func(_ *tmux.Client, target string) (control.Agent, error) {
		return control.Agent{Session: target, Pane: "%2", Label: "Claude", State: agent.Idle}, nil
	}
	stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) {
		return control.Status{State: string(agent.Idle), Prompts: "5", Session: "conv-1"}, nil
	}
	stopReadActiveHandoffs = func(_ *tmux.Client, _ string) ([]string, int, bool) {
		return []string{h.ID}, 6, true
	}
	stopList = func(_ *tmux.Client) ([]control.Agent, error) { return nil, nil }
	stopStartedBy = func(_ *tmux.Client, _ []control.Agent, _ string) ([]control.Agent, error) { return nil, nil }
	stopRecipient = func(_ *tmux.Client, _ string) (Boss, error) { return r.boss, nil }

	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" && args[len(args)-1] == "#{session_id}-#{session_created}" {
			return r.boss.Box.session + "\n", nil
		}
		return "", nil
	})

	if !StoppableHandoffs(c, sock, []Handoff{h})[h.ID] {
		t.Fatalf("StoppableHandoffs(%s) while InFlight = false, want true", h.ID)
	}

	res, err := StopHandoff(c, sock, h.ID, "/stop", r.now.Add(3*time.Minute))
	r.must(err)
	if res.CancelState == CancelInactive {
		t.Fatalf("stop of InFlight handoff stored final CancelInactive: %+v", res)
	}
	if !res.NoteSent {
		t.Fatalf("stop of InFlight handoff sent no stop note: %+v", res)
	}
	st := r.state()
	if st.InFlight == nil || len(st.InFlight.Notes) != 1 || !st.InFlight.Notes[0].Gone {
		t.Fatalf("InFlight note not marked Gone after stop: %+v", st.InFlight)
	}
	if !slices.ContainsFunc(st.Notes, func(n Note) bool { return n.Key == "stop:"+h.ID }) {
		t.Fatalf("stop note not queued in boss inbox: %+v", st.Notes)
	}
	if pending, err := readPending(r.path); err != nil || len(pending) != 0 {
		t.Fatalf("pending.json still holds stopped InFlight handoff: %+v, %v", pending, err)
	}

	// Expire of the InFlight batch must NOT redeliver the stopped handoff!
	expired, err := r.boss.Box.Expire(r.now.Add(10*time.Minute), r.now.Add(4*time.Minute))
	r.must(err)
	if !expired {
		t.Fatalf("expected InFlight batch to expire")
	}
	stAfter := r.state()
	if slices.ContainsFunc(stAfter.Notes, func(n Note) bool { return n.HandoffID == h.ID }) {
		t.Fatalf("stopped InFlight handoff was redelivered on Expire: %+v", stAfter.Notes)
	}
}

func TestPartB_InactiveNotFinalWhileOrderWaitsOrRuns(t *testing.T) {
	t.Run("still_waiting_in_inbox", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		h, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: r.boss.Name, Line: "delayed order", Go: "go", Source: SourceTyped,
			Session: r.boss.Box.session, Delivery: "message", MessageID: "handoff:H1", At: r.now.Unix(),
		})
		r.must(err)
		placeQueuedHandoff(t, r, h.MessageID, h.ID)
		// Simulate an earlier stop recorded as CancelInactive while the note still waits in the inbox.
		_, _, _, _, err = s.MarkFalseStart(h.ID, "/stop", r.now.Add(500*time.Millisecond))
		r.must(err)
		h, err = s.setCancelState(h.ID, CancelInactive)
		r.must(err)

		if !StoppableHandoffs(nil, sock, []Handoff{h})[h.ID] {
			t.Fatalf("StoppableHandoffs for CancelInactive handoff still queued = false, want true")
		}
		res, err := StopHandoff(nil, sock, h.ID, "/stop", r.now.Add(time.Second))
		r.must(err)
		if res.AlreadyStopped || !res.CancelledQueued || res.CancelState != CancelConfirmed {
			t.Fatalf("retry /stop on CancelInactive queued handoff = %+v, want CancelledQueued=true CancelConfirmed", res)
		}
	})

	t.Run("now_running_on_boss", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		h, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: r.boss.Name, Line: "late start order", Go: "go", Source: SourceTyped,
			Session: r.boss.Box.session, BossPrompts: intPtr(5), BossConv: "conv-1",
			FalseStart: true, CancelState: CancelInactive, At: r.now.Unix(),
		})
		r.must(err)

		origSendKeys, origResolve, origStatus, origActive, origList, origStartedBy, origRecipient :=
			stopSendKeys, stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient
		t.Cleanup(func() {
			stopSendKeys, stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient =
				origSendKeys, origResolve, origStatus, origActive, origList, origStartedBy, origRecipient
		})

		var escPanes []string
		stopSendKeys = func(_ *tmux.Client, pane string, keys []string) error {
			if slices.Contains(keys, "esc") {
				escPanes = append(escPanes, pane)
			}
			return nil
		}
		stopResolve = func(_ *tmux.Client, target string) (control.Agent, error) {
			return control.Agent{Session: target, Pane: "%2", Label: "Claude", State: agent.Working}, nil
		}
		stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) {
			return control.Status{Command: "claude", StateCmd: "claude", State: string(agent.Working), Prompts: "6", Session: "conv-1"}, nil
		}
		stopReadActiveHandoffs = func(_ *tmux.Client, _ string) ([]string, int, bool) {
			return []string{h.ID}, 6, true
		}
		stopList = func(_ *tmux.Client) ([]control.Agent, error) { return nil, nil }
		stopStartedBy = func(_ *tmux.Client, _ []control.Agent, _ string) ([]control.Agent, error) { return nil, nil }
		stopRecipient = func(_ *tmux.Client, _ string) (Boss, error) { return r.boss, nil }

		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "display-message" && args[len(args)-1] == "#{session_id}-#{session_created}" {
				return r.boss.Box.session + "\n", nil
			}
			return "", nil
		})

		if !StoppableHandoffs(c, sock, []Handoff{h})[h.ID] {
			t.Fatalf("StoppableHandoffs for CancelInactive handoff now running = false, want true")
		}
		res, err := StopHandoff(c, sock, h.ID, "/stop", r.now.Add(2*time.Second))
		r.must(err)
		if res.AlreadyStopped || res.CancelState != CancelConfirmed || !slices.Contains(escPanes, "%2") {
			t.Fatalf("retry /stop on CancelInactive running handoff = %+v (esc=%v), want CancelConfirmed + Esc on %%2", res, escPanes)
		}
	})
}

func TestPartB_DeliveryDropsStoppedHandoffAtBoundaries(t *testing.T) {
	t.Run("socket_boundary", func(t *testing.T) {
		r := newSureRig(t, agent.Claude)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		h, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: r.boss.Name, Line: "stopped before socket", Go: "go", Source: SourceTyped,
			Session: r.boss.Box.session, Delivery: "message", MessageID: "handoff:H1", At: r.now.Unix(),
		})
		r.must(err)
		placeQueuedHandoff(t, r, h.MessageID, h.ID)

		// Mark FalseStart directly in handoffs.json without removing from inbox (simulates lock-gap race).
		_, _, _, _, err = s.MarkFalseStart(h.ID, "/stop", r.now.Add(time.Second))
		r.must(err)

		// Synthetic Claude unix socket listener (short /tmp path for macOS 104-byte sun_path limit).
		udsDir, err := os.MkdirTemp("/tmp", "dev-partb-")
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
				n, _ := conn.Read(buf)
				_ = conn.Close()
				if n > 0 {
					received <- string(buf[:n])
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
			t.Fatalf("send() returned done=false, want true (stopped note dropped cleanly)")
		}
		select {
		case got := <-received:
			t.Fatalf("stopped handoff was written to Claude socket: %q", got)
		case <-time.After(100 * time.Millisecond):
		}
		if st := r.state(); st.InFlight != nil || len(st.Notes) != 0 {
			t.Fatalf("inbox still has stopped handoff after socket drop: Notes=%+v InFlight=%+v", st.Notes, st.InFlight)
		}
	})

	t.Run("codex_boundary", func(t *testing.T) {
		r := newSureRig(t, agent.Codex)
		sock := r.boss.socket
		s, err := OpenHandoffs(sock)
		r.must(err)

		h, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: r.boss.Name, Line: "stopped before codex", Go: "go", Source: SourceTyped,
			Session: r.boss.Box.session, Delivery: "message", MessageID: "handoff:H1", At: r.now.Unix(),
		})
		r.must(err)
		placeQueuedHandoff(t, r, h.MessageID, h.ID)
		_, _, _, _, err = s.MarkFalseStart(h.ID, "/stop", r.now.Add(time.Second))
		r.must(err)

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
		if !done {
			t.Fatalf("sendCodex() = false, want true")
		}
		if len(queued) != 0 {
			t.Fatalf("stopped handoff was queued to Codex: %v", queued)
		}
	})

	t.Run("hook_boundary", func(t *testing.T) {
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
		sockName := fmt.Sprintf("dev-partb-hook-%d", time.Now().UnixNano())
		c := tmux.NewIsolated(sockName, confPath)
		t.Cleanup(func() { _, _ = c.Run("kill-server") })

		stubDir := filepath.Join(tmp, "stub")
		if err := os.MkdirAll(stubDir, 0o700); err != nil {
			t.Fatal(err)
		}
		stubSrc := "package main\nimport \"time\"\nfunc main() { time.Sleep(time.Hour) }\n"
		if err := os.WriteFile(filepath.Join(stubDir, "main.go"), []byte(stubSrc), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeClaude := filepath.Join(stubDir, "claude")
		if out, err := exec.Command("go", "build", "-o", fakeClaude, filepath.Join(stubDir, "main.go")).CombinedOutput(); err != nil {
			t.Fatalf("build claude stub: %v\n%s", err, out)
		}
		paneRaw, err := c.Run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "boss-hook", fakeClaude)
		if err != nil {
			t.Fatalf("new-session: %v", err)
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
		if _, err := c.Run("set-option", "-t", "=boss-hook:", "@dev_herd", "1"); err != nil {
			t.Fatal(err)
		}
		for _, opt := range [][2]string{
			{"@dev_boss_pane", "coordinator"},
			{"@agent_cmd", "claude"},
			{"@agent_state", string(agent.Idle)},
			{"@agent_prompts", "1"},
			{"@agent_session", "conv-hook"},
		} {
			if _, err := c.Run("set-option", "-p", "-t", pane, opt[0], opt[1]); err != nil {
				t.Fatal(err)
			}
		}

		box, err := Open(sock, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(1700000100, 0)
		h, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: "boss-hook", Line: "stopped before hook", Go: "go", Source: SourceTyped,
			Session: sessionID, Delivery: "message", MessageID: "handoff:H1", At: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := box.Add(Note{
			Key: pendingKey(h.MessageID), HandoffID: h.ID, Kind: Message, Worker: Manager,
			Text: "SYNTH_HOOK_STOPPED_" + h.ID, At: now.Unix(),
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, err := s.MarkFalseStart(h.ID, "/stop", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}

		payload, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "session_id": "conv-hook"})
		out, blocked, err := BossHook(c, pane, payload, nil)
		if err != nil {
			t.Fatalf("BossHook(Stop): %v", err)
		}
		if blocked || strings.Contains(out, "SYNTH_HOOK_STOPPED_"+h.ID) {
			t.Fatalf("BossHook(Stop) delivered stopped handoff: blocked=%v out=%q", blocked, out)
		}
		st, err := box.locked()
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Notes) != 0 || st.Held != nil {
			t.Fatalf("hook_boundary left stopped handoff in box: Notes=%+v Held=%+v", st.Notes, st.Held)
		}
	})

	t.Run("paste_boundary_private_tmux", func(t *testing.T) {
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
		sockName := fmt.Sprintf("dev-partb-%d", time.Now().UnixNano())
		c := tmux.NewIsolated(sockName, confPath)
		t.Cleanup(func() { _, _ = c.Run("kill-server") })

		// Synthetic isolated boss pane: compiled "claude" stub printing an idle prompt and echoing stdin.
		stubDir := filepath.Join(tmp, "stub")
		if err := os.MkdirAll(stubDir, 0o700); err != nil {
			t.Fatal(err)
		}
		stubSrc := "package main\nimport (\"fmt\"; \"io\"; \"os\")\nfunc main() { fmt.Print(\"────────────────────\\n❯ \\n────────────────────\\n\"); _, _ = io.Copy(os.Stdout, os.Stdin) }\n"
		if err := os.WriteFile(filepath.Join(stubDir, "main.go"), []byte(stubSrc), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeClaude := filepath.Join(stubDir, "claude")
		build := exec.Command("go", "build", "-o", fakeClaude, filepath.Join(stubDir, "main.go"))
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build claude stub: %v\n%s", err, out)
		}
		paneRaw, err := c.Run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "boss-synth", fakeClaude)
		if err != nil {
			t.Fatalf("new-session: %v", err)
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
		// Mark pane as an idle Claude coordinator with inbox enabled.
		if _, err := c.Run("set-option", "-t", "=boss-synth:", "@dev_herd", "1"); err != nil {
			t.Fatalf("set-option @dev_herd: %v", err)
		}
		for _, opt := range [][2]string{
			{"@dev_boss_pane", "coordinator"},
			{"@agent_name", "Claude"},
			{"@agent_cmd", "claude"},
			{"@agent_state", string(agent.Idle)},
			{"@agent_prompts", "1"},
			{"@agent_session", "conv-synth"},
			{"@agent_since", "1700000000"},
		} {
			if _, err := c.Run("set-option", "-p", "-t", pane, opt[0], opt[1]); err != nil {
				t.Fatalf("set-option %s: %v", opt[0], err)
			}
		}
		// Give fakeClaude a moment to print its idle prompt line.
		time.Sleep(100 * time.Millisecond)

		box, err := Open(sock, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		b := Boss{Name: "boss-synth", Box: box, socket: sock}
		s, err := OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(1700000100, 0)
		h, err := s.AddRecord(Handoff{
			Kind: TypedGo, Boss: b.Name, Line: "synth paste order", Go: "go", Source: SourceTyped,
			Session: sessionID, Delivery: "message", MessageID: "handoff:H1", At: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Queue note directly into boss box (simulating a note waiting for paste).
		if _, err := b.Box.Add(Note{
			Key: pendingKey(h.MessageID), HandoffID: h.ID, Kind: Message, Worker: Manager,
			Text: "SYNTH_STOPPED_PAYLOAD_" + h.ID, At: now.Unix(),
		}, now); err != nil {
			t.Fatal(err)
		}
		// Mark FalseStart directly in handoffs.json (simulating lock-gap race before paste).
		if _, _, _, _, err := s.MarkFalseStart(h.ID, "/stop", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}

		// Deliver after collectWindow -> paste boundary MUST drop the stopped handoff without pasting!
		_, _, err = deliver(c, control.Clock{Now: func() time.Time { return now.Add(2 * time.Minute) }, Sleep: func(time.Duration) {}}, b)
		if err != nil {
			t.Fatalf("deliver: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		captured, err := c.Run("capture-pane", "-p", "-t", pane)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(captured, "SYNTH_STOPPED_PAYLOAD_"+h.ID) {
			t.Fatalf("stopped handoff was pasted into private tmux pane!\ncaptured:\n%s", captured)
		}
	})
}

func TestPartB_MixedBatchDropsOnlyStoppedHandoff(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	s, err := OpenHandoffs(sock)
	r.must(err)

	h, err := s.AddRecord(Handoff{
		Kind: TypedGo, Boss: r.boss.Name, Line: "stopped item", Go: "go", Source: SourceTyped,
		Session: r.boss.Box.session, Delivery: "message", MessageID: "handoff:H1", At: r.now.Unix(),
	})
	r.must(err)
	placeQueuedHandoff(t, r, h.MessageID, h.ID)
	// Also queue a normal unrelated note in the same box.
	_, err = r.boss.Box.Add(Note{
		Key: "worker:w1", Kind: WorkDone, Worker: "w1", Text: "worker finished cleanly", At: r.now.Unix(),
	}, r.now)
	r.must(err)

	// Mark H1 stopped directly in handoffs.json (simulating lock-gap race).
	_, _, _, _, err = s.MarkFalseStart(h.ID, "/stop", r.now.Add(time.Second))
	r.must(err)

	udsDir, err := os.MkdirTemp("/tmp", "dev-partb-mix-")
	r.must(err)
	t.Cleanup(func() { _ = os.RemoveAll(udsDir) })
	udsPath := filepath.Join(udsDir, "c.sock")
	ln, err := net.Listen("unix", udsPath)
	r.must(err)
	defer func() { _ = ln.Close() }()
	received := make(chan string, 2)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		_ = conn.Close()
		if n > 0 {
			received <- string(buf[:n])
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
		if strings.Contains(got, h.ID) {
			t.Fatalf("mixed batch still delivered stopped handoff %s: %q", h.ID, got)
		}
		if !strings.Contains(got, "worker finished cleanly") {
			t.Fatalf("mixed batch dropped unrelated note: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for unrelated note on socket")
	}
	// Verify H1 was upgraded to CancelConfirmed when dropped before delivery.
	all, err := s.read()
	r.must(err)
	if len(all) != 1 || all[0].CancelState != CancelConfirmed {
		t.Fatalf("handoff after drop before socket = %+v, want CancelConfirmed", all)
	}
	// Verify InFlight holds only the unrelated note so Arrived() clears it cleanly.
	st := r.state()
	if st.InFlight == nil || len(st.InFlight.Notes) != 1 || st.InFlight.Notes[0].Worker != "w1" {
		t.Fatalf("InFlight after mixed filter = %+v, want only w1 note", st.InFlight)
	}
}

func TestPartB_ConcurrentStopAndQueueRace(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	s, err := OpenHandoffs(sock)
	r.must(err)

	for i := range 8 {
		h, err := s.ReserveNoCard(Handoff{
			Kind: TypedGo, Boss: r.boss.Name, Line: fmt.Sprintf("race order %d", i), Go: "go", Source: SourceTyped,
			Session: r.boss.Box.session, Delivery: "message", At: r.now.Add(time.Duration(i) * time.Second).Unix(),
		})
		r.must(err)

		var wg sync.WaitGroup
		wg.Add(2)
		delivered := false
		go func() {
			defer wg.Done()
			_, _ = StopHandoff(nil, sock, h.ID, "/stop", r.now.Add(time.Duration(i)*time.Second))
		}()
		go func() {
			defer wg.Done()
			fate, _ := r.boss.Place(r.c, control.RealClock, Note{
				Key: "handoff:" + h.ID, HandoffID: h.ID, Kind: Message, Worker: Manager, Text: "handoff " + h.ID,
			})
			if !fate.Queued {
				_ = s.Drop(h)
				return
			}
			bt, err := r.boss.Box.Take()
			if err == nil && len(bt.Notes) > 0 {
				bt, _, droppedAny, _ := r.boss.filterStoppedBatch(bt)
				if droppedAny && len(bt.Notes) == 0 && bt.id != "" {
					_ = r.boss.Box.got(bt.id)
				} else if slices.ContainsFunc(bt.Notes, func(n Note) bool { return n.HandoffID == h.ID }) {
					delivered = true
				}
			}
		}()
		wg.Wait()
		// Every stopped handoff that was NOT delivered must be FalseStart=true and not left queued in s.Notes.
		if !delivered {
			if st := r.state(); slices.ContainsFunc(st.Notes, func(n Note) bool { return n.HandoffID == h.ID }) {
				t.Fatalf("stopped handoff %s remained queued after concurrent stop+deliver race: %+v", h.ID, st.Notes)
			}
		}
	}
}

func TestReview1136_Finding1_WithNoCardLockBlocksPasteAfterStop(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-r1136-nocard-lock/default"
	now := time.Unix(1700000000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.ReserveNoCard(Handoff{
		Kind: TypedGo, Boss: "boss-synth", Line: "direct paste order", Go: "go", Source: SourceTyped,
		Session: "$2-100", At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StopHandoff(nil, sock, h.ID, "/stop", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	pasted := false
	err = s.WithNoCardLock(h.ID, func() (bool, error) {
		pasted = true
		return true, nil
	})
	if err == nil || pasted {
		t.Fatalf("WithNoCardLock after /stop = (err=%v, pasted=%v), want ErrHandoffStopped and pasted=false", err, pasted)
	}
	all, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Pending || all[0].CancelState != CancelConfirmed {
		t.Fatalf("handoff after blocked WithNoCardLock = %+v, want Pending=false CancelConfirmed", all)
	}
}

func TestReview1136_Finding1_StopPendingHandoffAlreadyInFlight(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	s, err := OpenHandoffs(sock)
	r.must(err)

	// ReserveNoCard writes Pending=true BEFORE Delivery or MessageID is set.
	h, err := s.ReserveNoCard(Handoff{
		Kind: TypedGo, Boss: r.boss.Name, Line: "busy boss send", Go: "go", Source: SourceTyped,
		Session: r.boss.Box.session, At: r.now.Unix(),
	})
	r.must(err)
	if h.Delivery != "" || h.MessageID != "" || !h.Pending {
		t.Fatalf("unexpected ReserveNoCard record: %+v", h)
	}

	// Simulate busy-boss Place + immediate TakeForSend (e.g. socket/Codex queue in flight) BEFORE g.done(true).
	placeQueuedHandoff(t, r, "handoff:"+h.ID, h.ID)
	bt, paste, err := r.boss.Box.TakeForSend(r.now.Add(2*time.Minute), false)
	r.must(err)
	if paste || len(bt.Notes) != 1 {
		t.Fatalf("TakeForSend = (%+v, paste=%v), want 1 note", bt, paste)
	}

	// /stop arrives while h is still Pending (empty Delivery and MessageID).
	res, err := StopHandoff(nil, sock, h.ID, "/stop", r.now.Add(3*time.Minute))
	r.must(err)
	if !res.NoteSent {
		t.Fatalf("StopHandoff on Pending in-flight handoff sent no stop note: %+v", res)
	}
	st := r.state()
	if st.InFlight == nil || len(st.InFlight.Notes) != 1 || !st.InFlight.Notes[0].Gone {
		t.Fatalf("InFlight note not marked Gone when stopped while Pending: %+v", st.InFlight)
	}
	if !slices.ContainsFunc(st.Notes, func(n Note) bool { return n.Key == "stop:"+h.ID }) {
		t.Fatalf("stop note not queued in boss inbox: %+v", st.Notes)
	}
	if pending, err := readPending(r.path); err != nil || len(pending) != 0 {
		t.Fatalf("pending.json still holds stopped Pending in-flight handoff: %+v, %v", pending, err)
	}
}

func TestRecheck1138_Blocker1_StopAfterEnterBeforeHook(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pending   bool
		delivery  string
		bossState string
		prompts   string
		activeIDs []string
		expectedP int
	}{
		{
			name:      "pending_after_enter_before_hook",
			pending:   true,
			delivery:  "prompt",
			bossState: string(agent.Idle),
			prompts:   "5",
			activeIDs: []string{"H1"},
			expectedP: 6,
		},
		{
			name:      "sent_after_enter_before_hook",
			pending:   false,
			delivery:  "prompt",
			bossState: string(agent.Idle),
			prompts:   "5",
			activeIDs: []string{"H1"},
			expectedP: 6,
		},
		{
			name:      "prompt_queued_unrelated_working_turn",
			pending:   false,
			delivery:  "prompt_queued",
			bossState: string(agent.Working),
			prompts:   "5",
			activeIDs: nil,
			expectedP: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSureRig(t, agent.Claude)
			sock := r.boss.socket
			s, err := OpenHandoffs(sock)
			r.must(err)

			h := Handoff{
				Kind: TypedGo, Boss: r.boss.Name, Line: "direct paste order", Go: "go", Source: SourceTyped,
				Session: r.boss.Box.session, Delivery: tc.delivery, BossPrompts: intPtr(5), BossConv: "conv-1", At: r.now.Unix(),
			}
			if tc.pending {
				h, err = s.ReserveNoCard(h)
			} else {
				h, err = s.AddRecord(h)
			}
			r.must(err)

			origSendKeys, origResolve, origStatus, origActive, origList, origStartedBy, origRecipient :=
				stopSendKeys, stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient
			t.Cleanup(func() {
				stopSendKeys, stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient =
					origSendKeys, origResolve, origStatus, origActive, origList, origStartedBy, origRecipient
			})

			var escPanes []string
			stopSendKeys = func(_ *tmux.Client, pane string, keys []string) error {
				if slices.Contains(keys, "esc") {
					escPanes = append(escPanes, pane)
				}
				return nil
			}
			stopResolve = func(_ *tmux.Client, target string) (control.Agent, error) {
				return control.Agent{Session: target, Pane: "%2", Label: "Claude", State: tc.bossState}, nil
			}
			stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) {
				return control.Status{Command: "claude", StateCmd: "claude", State: tc.bossState, Prompts: tc.prompts, Session: "conv-1"}, nil
			}
			stopReadActiveHandoffs = func(_ *tmux.Client, _ string) ([]string, int, bool) {
				return tc.activeIDs, tc.expectedP, len(tc.activeIDs) > 0 && tc.expectedP > 0
			}
			stopList = func(_ *tmux.Client) ([]control.Agent, error) { return nil, nil }
			stopStartedBy = func(_ *tmux.Client, _ []control.Agent, _ string) ([]control.Agent, error) { return nil, nil }
			stopRecipient = func(_ *tmux.Client, _ string) (Boss, error) { return r.boss, nil }

			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "display-message" && args[len(args)-1] == "#{session_id}-#{session_created}" {
					return r.boss.Box.session + "\n", nil
				}
				return "", nil
			})

			res, err := StopHandoff(c, sock, h.ID, "/stop", r.now.Add(time.Second))
			r.must(err)
			if len(escPanes) != 0 {
				t.Fatalf("unrelated/pre-hook boss pane was interrupted with Escape: %v", escPanes)
			}
			if !res.NoteSent {
				t.Fatalf("StopHandoff(%s) after Enter before hook queued no stop note: %+v", h.ID, res)
			}
			if res.CancelState != CancelUnverified {
				t.Fatalf("CancelState = %q, want %q (not final inactive)", res.CancelState, CancelUnverified)
			}
			if st := r.state(); !slices.ContainsFunc(st.Notes, func(n Note) bool { return n.Key == "stop:"+h.ID }) {
				t.Fatalf("stop note missing from boss inbox: %+v", st.Notes)
			}
		})
	}
}

func TestCheck1139_FreshPaneEmptyPromptFirstDirectPaste(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pending       bool
		bossState     string
		prompts       string
		activeIDs     []string
		expectedP     int
		wantStoppable bool
		wantNote      bool
		wantState     string
	}{
		{
			name:          "fresh_pane_pending_first_paste_no_wait_or_wait",
			pending:       true,
			bossState:     string(agent.Idle),
			prompts:       "",
			activeIDs:     []string{"H1"},
			expectedP:     1,
			wantStoppable: true,
			wantNote:      true,
			wantState:     CancelUnverified,
		},
		{
			name:          "fresh_pane_sent_first_paste_pre_hook",
			pending:       false,
			bossState:     string(agent.Idle),
			prompts:       "",
			activeIDs:     []string{"H1"},
			expectedP:     1,
			wantStoppable: true,
			wantNote:      true,
			wantState:     CancelUnverified,
		},
		{
			name:          "fresh_pane_unrelated_work_no_false_cancel",
			pending:       false,
			bossState:     string(agent.Working),
			prompts:       "",
			activeIDs:     []string{"H2"},
			expectedP:     1,
			wantStoppable: false,
			wantNote:      false,
			wantState:     CancelInactive,
		},
		{
			name:          "corrupt_prompt_count_fails_closed",
			pending:       false,
			bossState:     string(agent.Working),
			prompts:       "corrupt",
			activeIDs:     []string{"H1"},
			expectedP:     1,
			wantStoppable: false,
			wantNote:      false,
			wantState:     CancelUnverified,
		},
		{
			name:          "negative_prompt_count_fails_closed",
			pending:       false,
			bossState:     string(agent.Working),
			prompts:       "-1",
			activeIDs:     []string{"H1"},
			expectedP:     1,
			wantStoppable: false,
			wantNote:      false,
			wantState:     CancelUnverified,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSureRig(t, agent.Claude)
			sock := r.boss.socket
			s, err := OpenHandoffs(sock)
			r.must(err)

			h := Handoff{
				Kind: TypedGo, Boss: r.boss.Name, Line: "first paste on fresh pane", Go: "go", Source: SourceTyped,
				Session: r.boss.Box.session, Delivery: "prompt", BossPrompts: intPtr(0), BossConv: "conv-fresh", At: r.now.Unix(),
			}
			if tc.pending {
				h, err = s.ReserveNoCard(h)
			} else {
				h, err = s.AddRecord(h)
			}
			r.must(err)

			origSendKeys, origResolve, origStatus, origActive, origList, origStartedBy, origRecipient :=
				stopSendKeys, stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient
			t.Cleanup(func() {
				stopSendKeys, stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopRecipient =
					origSendKeys, origResolve, origStatus, origActive, origList, origStartedBy, origRecipient
			})

			var escPanes []string
			stopSendKeys = func(_ *tmux.Client, pane string, keys []string) error {
				if slices.Contains(keys, "esc") {
					escPanes = append(escPanes, pane)
				}
				return nil
			}
			stopResolve = func(_ *tmux.Client, target string) (control.Agent, error) {
				return control.Agent{Session: target, Pane: "%2", Label: "Claude", State: tc.bossState}, nil
			}
			stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) {
				return control.Status{Command: "claude", StateCmd: "claude", State: tc.bossState, Prompts: tc.prompts, Session: "conv-fresh"}, nil
			}
			stopReadActiveHandoffs = func(_ *tmux.Client, _ string) ([]string, int, bool) {
				return tc.activeIDs, tc.expectedP, len(tc.activeIDs) > 0 && tc.expectedP > 0
			}
			stopList = func(_ *tmux.Client) ([]control.Agent, error) { return nil, nil }
			stopStartedBy = func(_ *tmux.Client, _ []control.Agent, _ string) ([]control.Agent, error) { return nil, nil }
			stopRecipient = func(_ *tmux.Client, _ string) (Boss, error) { return r.boss, nil }

			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "display-message" && args[len(args)-1] == "#{session_id}-#{session_created}" {
					return r.boss.Box.session + "\n", nil
				}
				return "", nil
			})

			if got := StoppableHandoffs(c, sock, []Handoff{h})[h.ID]; got != tc.wantStoppable {
				t.Fatalf("StoppableHandoffs = %v, want %v", got, tc.wantStoppable)
			}
			res, err := StopHandoff(c, sock, h.ID, "/stop", r.now.Add(time.Second))
			r.must(err)
			if len(escPanes) != 0 {
				t.Fatalf("unexpected Escape sent to %v", escPanes)
			}
			if res.NoteSent != tc.wantNote || res.CancelState != tc.wantState {
				t.Fatalf("StopHandoff = (NoteSent=%v, CancelState=%q), want (NoteSent=%v, CancelState=%q)",
					res.NoteSent, res.CancelState, tc.wantNote, tc.wantState)
			}
		})
	}
}
