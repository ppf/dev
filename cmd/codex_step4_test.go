package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func setupCodexStep4RoutesEnv(t *testing.T) (c *tmux.Client, sock string, handoffs inbox.Handoffs, messages inbox.Messages, bossBox inbox.Box) {
	t.Helper()
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("DEV_AGENT", agent.Codex)
	t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
	sock = filepath.Join(t.TempDir(), "tmux.sock")

	var err error
	handoffs, err = inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	messages, err = inbox.OpenMessages(sock)
	if err != nil {
		t.Fatal(err)
	}
	bossBox, err = inbox.Open(sock, "$2-200")
	if err != nil {
		t.Fatal(err)
	}

	c = tmux.NewFake(func(args []string) (string, error) {
		if len(args) == 0 {
			return "", nil
		}
		joined := strings.Join(args, " ")
		last := args[len(args)-1]
		switch {
		case args[0] == "display-message" && last == tmux.Format[managerAgentRow]():
			return tmux.FormatRow("manager", agent.Codex, "codex"), nil
		case args[0] == "display-message" && last == "#{pane_current_command}\t#{session_name}\t#{@project}\t#{@dev_boss_pane}\t#{@dev_boss_agent}":
			return "codex\tmanager\t\tcoordinator\tcodex\n", nil
		case args[0] == "display-message" && last == "#{pane_id}\t#{@dev_herd}":
			if strings.Contains(joined, "=boss-other:") {
				return "%3\t1\n", nil
			}
			if strings.Contains(joined, "=boss-synth:") {
				return "%2\t1\n", nil
			}
			return "%1\t1\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			if strings.Contains(joined, "=boss-synth:") || strings.Contains(joined, "%2") {
				return tmux.FormatRow("$2", "200", "boss-synth", "1", "", sock), nil
			}
			if strings.Contains(joined, "=boss-other:") || strings.Contains(joined, "%3") {
				return tmux.FormatRow("$3", "300", "boss-other", "1", "", sock), nil
			}
			return tmux.FormatRow("$1", "100", "manager", "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_herd") && strings.Contains(joined, "#{socket_path}"):
			if strings.Contains(joined, "%2") || strings.Contains(joined, "=boss-synth:") {
				return tmux.FormatRow(sock, "boss-synth", "1", "$2", "200"), nil
			}
			if strings.Contains(joined, "%3") || strings.Contains(joined, "=boss-other:") {
				return tmux.FormatRow(sock, "boss-other", "1", "$3", "300"), nil
			}
			return tmux.FormatRow(sock, "manager", "1", "$1", "100"), nil
		case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
			return sock + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{session_id}-#{session_created}"):
			if strings.Contains(joined, "=boss-other:") {
				return "$3-300\n", nil
			}
			return "$2-200\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{session_name}"):
			if strings.Contains(joined, "%2") {
				return "boss-synth\n", nil
			}
			if strings.Contains(joined, "%3") {
				return "boss-other\n", nil
			}
			return "manager\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
			return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
			return tmux.FormatRow("", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
			return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
		case args[0] == "list-panes":
			if strings.Contains(joined, "=boss-synth:") {
				return tmux.FormatRow("boss-synth", "1", "%2", stateDir, "t", "claude", "working", "claude", "", "", "", "$2", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			if strings.Contains(joined, "=boss-other:") {
				return tmux.FormatRow("boss-other", "1", "%3", stateDir, "t", "claude", "working", "claude", "", "", "", "$3", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			if strings.Contains(joined, "=manager:") {
				return tmux.FormatRow("manager", "1", "%1", stateDir, "t", "codex", "idle", "codex", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			return tmux.FormatRow("manager", "1", "%1", stateDir, "t", "codex", "idle", "codex", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", "") +
				tmux.FormatRow("boss-synth", "1", "%2", stateDir, "t", "claude", "working", "claude", "", "", "", "$2", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", "") +
				tmux.FormatRow("boss-other", "1", "%3", stateDir, "t", "claude", "working", "claude", "", "", "", "$3", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		}
		return "", nil
	})
	return c, sock, handoffs, messages, bossBox
}

func TestStep4_CodexManagerPromptRouteMatrix(t *testing.T) {
	baseC, _, handoffs, _, _ := setupCodexStep4RoutesEnv(t)
	brief := "Run synthetic check for boss-synth"

	// Wrap baseC to track real paste-buffer calls and support control.Prompt + PromptWaitWithLock.
	var pastes atomic.Int32
	var prompts atomic.Int32
	prompts.Store(1)
	var failEnter atomic.Bool
	var targetSessionOverride atomic.Value
	targetSessionOverride.Store("")
	var onVerifyTarget func()

	promptC := tmux.NewFake(func(args []string) (string, error) {
		if len(args) == 0 {
			return "", nil
		}
		joined := strings.Join(args, " ")
		last := args[len(args)-1]
		switch {
		case args[0] == "display-message" && last == "#{session_name}":
			if onVerifyTarget != nil {
				onVerifyTarget()
			}
			if ov := targetSessionOverride.Load().(string); ov != "" {
				return ov + "\n", nil
			}
			return "boss-synth\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
			return tmux.FormatRow("2.1.0", "idle", "2.1.0", fmt.Sprintf("%d", prompts.Load()), "", "1700000000", "sess-1", ""), nil
		case args[0] == "load-buffer" || args[0] == "delete-buffer":
			return "", nil
		case args[0] == "paste-buffer":
			pastes.Add(1)
			prompts.Add(1)
			return "", nil
		case args[0] == "send-keys":
			if failEnter.Load() {
				return "", errors.New("send-keys Enter failed after paste-buffer")
			}
			return "", nil
		case args[0] == "capture-pane":
			return "❯ \n", nil
		}
		return baseC.Run(args...)
	})
	origAgentTmux := agentTmux
	agentTmux = func() *tmux.Client { return promptC }
	t.Cleanup(func() { agentTmux = origAgentTmux })
	origTodoTmux := todoTmux
	todoTmux = func() *tmux.Client { return promptC }
	t.Cleanup(func() { todoTmux = origTodoTmux })
	origClosedTmux := closedTmux
	closedTmux = func() *tmux.Client { return promptC }
	t.Cleanup(func() { closedTmux = origClosedTmux })

	execPrompt := func(extraArgs ...string) error {
		var out bytes.Buffer
		root := managerRouteTestRoot()
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append([]string{"agent", "prompt"}, extraArgs...))
		return root.Execute()
	}

	// 1. No card, chat "yes", factual question, pick, own, screenshot -> 0 pastes through real `dev agent prompt`.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no card work", []string{"boss-synth", brief, "--kind", "work"}},
		{"factual question", []string{"boss-synth", brief, "--kind", "question"}},
		{"pick", []string{"boss-synth", brief, "--kind", "pick"}},
		{"own", []string{"boss-synth", brief, "--kind", "own"}},
		{"chat yes --go", []string{"boss-synth", brief, "--kind", "work", "--go", "yes"}},
		{"chat yes --command", []string{"boss-synth", brief, "--kind", "work", "--command", "yes"}},
		{"screenshot", []string{"boss-synth", brief, "--kind", "work", "--screenshot"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := pastes.Load()
			if err := execPrompt(tc.args...); err == nil {
				t.Fatalf("dev agent prompt (%s) succeeded, want refusal", tc.name)
			}
			if pastes.Load() != before {
				t.Fatalf("dev agent prompt (%s) pasted %d times, want 0", tc.name, pastes.Load()-before)
			}
		})
	}

	// 2. Changed text, changed target, expired -> 0 pastes through real `dev agent prompt`.
	appr, err := handoffs.IssueApproval("boss-synth", brief, 1, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := execPrompt("boss-synth", brief+" extra", "--kind", "work", "--approval", appr.ID); err == nil {
		t.Fatal("changed text was not refused")
	}
	if err := execPrompt("boss-other", brief, "--kind", "work", "--approval", appr.ID); err == nil {
		t.Fatal("changed target was not refused")
	}
	expAppr, err := handoffs.IssueApproval("boss-synth", brief, 2, 1, "page", time.Now().Add(-inbox.ApprovalTTL-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := execPrompt("boss-synth", brief, "--kind", "work", "--approval", expAppr.ID); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired approval = %v, want expired refusal", err)
	}
	if pastes.Load() != 0 {
		t.Fatalf("refused prompt checks pasted %d times, want 0", pastes.Load())
	}

	// 3. Target pane session changed right before paste (under WithApprovalLock) on BOTH !wait and --wait -> 0 pastes.
	for _, withWait := range []bool{false, true} {
		mode := "nowait"
		if withWait {
			mode = "wait"
		}
		t.Run("pane_moved_before_paste_"+mode, func(t *testing.T) {
			targetSessionOverride.Store("boss-other")
			defer targetSessionOverride.Store("")
			args := []string{"boss-synth", brief, "--kind", "work", "--approval", appr.ID}
			if withWait {
				args = append(args, "--wait", "--timeout", "2s")
			}
			if err := execPrompt(args...); err == nil || !strings.Contains(err.Error(), "nothing sent") {
				t.Fatalf("prompt(%s) on moved pane = %v, want nothing sent refusal", mode, err)
			}
			if pastes.Load() != 0 {
				t.Fatalf("prompt(%s) pasted on moved pane: %d", mode, pastes.Load())
			}
		})
	}

	// 4. Withdrawn after claim and before send -> 0 pastes.
	t.Run("withdrawn_after_claim_before_send", func(t *testing.T) {
		wdAppr, err := handoffs.IssueApproval("boss-synth", brief, 3, 1, "page", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		// Revoke while WithApprovalLock has not run yet (after ClaimApproval inside gateHandOnFull?):
		// trigger revoke on verifyApprovalTarget? No — revoke BEFORE WithApprovalLock by revoking inside
		// a second test of ClaimApproval + RevokeApproval + WithApprovalLock via execPrompt? Even better:
		// revoke directly after ClaimApproval in WithApprovalLock, and verify 0 pastes.
		if _, err := handoffs.ClaimApproval(wdAppr.ID, "boss-synth", brief, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := handoffs.RevokeApproval(wdAppr.ID); err != nil {
			t.Fatal(err)
		}
		if err := handoffs.WithApprovalLock(wdAppr.ID, "boss-synth", brief, time.Now(), func() (bool, error) {
			pastes.Add(1)
			return true, nil
		}); !errors.Is(err, inbox.ErrApprovalRevoked) {
			t.Fatalf("WithApprovalLock after claim+revoke = %v, want ErrApprovalRevoked", err)
		}
		if pastes.Load() != 0 {
			t.Fatalf("withdrawn approval pasted %d times, want 0", pastes.Load())
		}
	})

	// 5. Confirmed card on real `dev agent prompt` (!wait): 8-way race -> exact 1 paste, replay refused!
	t.Run("confirmed_prompt_race_and_replay", func(t *testing.T) {
		before := pastes.Load()
		var wins atomic.Int32
		var wg sync.WaitGroup
		goCh := make(chan struct{})
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-goCh
				if err := execPrompt("boss-synth", brief, "--kind", "work", "--approval", appr.ID); err == nil {
					wins.Add(1)
				}
			}()
		}
		close(goCh)
		wg.Wait()
		if wins.Load() != 1 || pastes.Load()-before != 1 {
			t.Fatalf("concurrent prompt: wins=%d pastes=%d, want 1 and 1", wins.Load(), pastes.Load()-before)
		}
		if err := execPrompt("boss-synth", brief, "--kind", "work", "--approval", appr.ID); err == nil {
			t.Fatal("replay of confirmed prompt approval succeeded")
		}
		if pastes.Load()-before != 1 {
			t.Fatalf("replay caused extra paste: total=%d", pastes.Load()-before)
		}
	})

	// 6. Confirmed card on real `dev agent prompt --wait` -> exact 1 paste, SentAt stamped, replay refused.
	t.Run("confirmed_prompt_wait_exact_once", func(t *testing.T) {
		waitAppr, err := handoffs.IssueApproval("boss-synth", brief, 4, 1, "page", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		before := pastes.Load()
		if err := execPrompt("boss-synth", brief, "--kind", "work", "--approval", waitAppr.ID, "--wait", "--timeout", "2s"); err != nil {
			t.Fatalf("confirmed prompt --wait failed: %v", err)
		}
		if pastes.Load()-before != 1 {
			t.Fatalf("prompt --wait pastes = %d, want 1", pastes.Load()-before)
		}
		if err := execPrompt("boss-synth", brief, "--kind", "work", "--approval", waitAppr.ID, "--wait", "--timeout", "2s"); err == nil {
			t.Fatal("replay of confirmed prompt --wait succeeded")
		}
		if pastes.Load()-before != 1 {
			t.Fatalf("prompt --wait replay caused extra paste: %d", pastes.Load()-before)
		}
	})

	// 7. Unknown outcome on real `dev agent prompt` (paste-buffer ran, send-keys Enter failed):
	// SentAt stamped, ReleaseApproval does not reopen, retry refused with 0 extra pastes.
	t.Run("unknown_outcome_never_retried", func(t *testing.T) {
		unkAppr, err := handoffs.IssueApproval("boss-synth", brief, 5, 1, "page", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		before := pastes.Load()
		failEnter.Store(true)
		err = execPrompt("boss-synth", brief, "--kind", "work", "--approval", unkAppr.ID)
		failEnter.Store(false)
		if err == nil {
			t.Fatal("prompt with failing Enter succeeded, want unknown-outcome error")
		}
		if pastes.Load()-before != 1 {
			t.Fatalf("unknown-outcome prompt pastes = %d, want 1", pastes.Load()-before)
		}
		if err := handoffs.ReleaseApproval(unkAppr.ID); err != nil {
			t.Fatalf("ReleaseApproval: %v", err)
		}
		if err := execPrompt("boss-synth", brief, "--kind", "work", "--approval", unkAppr.ID); err == nil {
			t.Fatal("retry after unknown outcome succeeded, want refusal")
		}
		if pastes.Load()-before != 1 {
			t.Fatalf("retry after unknown outcome pasted again: %d", pastes.Load()-before)
		}
	})

	// 7b. Minor: dialog opens while --wait is waiting for WithApprovalLock -> CheckPromptWaitReady refuses with 0 pastes and releases approval.
	t.Run("prompt_wait_dialog_opened_before_lock_refuses_zero_pastes", func(t *testing.T) {
		dlgAppr, err := handoffs.IssueApproval("boss-synth", brief, 6, 1, "page", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		before := pastes.Load()
		var stateReads atomic.Int32
		dlgC := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			if len(args) > 0 && args[0] == "display-message" && strings.Contains(joined, "@agent_state") {
				// First read (before WithApprovalLock) sees idle; second read (inside WithApprovalLock) sees waiting (dialog opened)!
				if stateReads.Add(1) >= 2 {
					return tmux.FormatRow("2.1.0", "waiting", "2.1.0", "1", "Bash: rm -rf tmp", "1700000000", "sess-1", ""), nil
				}
				return tmux.FormatRow("2.1.0", "idle", "2.1.0", "1", "", "1700000000", "sess-1", ""), nil
			}
			return promptC.Run(args...)
		})
		agentTmux = func() *tmux.Client { return dlgC }
		defer func() { agentTmux = func() *tmux.Client { return promptC } }()

		if err := execPrompt("boss-synth", brief, "--kind", "work", "--approval", dlgAppr.ID, "--wait", "--timeout", "2s"); err == nil {
			t.Fatal("prompt --wait pasted into dialog opened while waiting for lock")
		}
		if pastes.Load() != before {
			t.Fatalf("prompt --wait pasted %d times after dialog opened, want 0", pastes.Load()-before)
		}
		// Approval must be released (ConsumedAt == 0, SentAt == 0) since nothing was sent!
		got, ok, err := handoffs.GetApproval(dlgAppr.ID)
		if err != nil || !ok || got.ConsumedAt != 0 || got.SentAt != 0 {
			t.Fatalf("approval after pre-send dialog refusal = (%+v, ok=%v, err=%v), want released", got, ok, err)
		}
	})

	// 8. Non-coordinator Codex pane inside session "manager" fails closed in gateHandOnFull.
	t.Run("non-coordinator Codex pane in manager fails closed", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "%9")
		cSide := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			last := args[len(args)-1]
			switch {
			case args[0] == "display-message" && last == "#{pane_id}\t#{@dev_herd}":
				if strings.Contains(joined, "=boss-other:") {
					return "%3\t1\n", nil
				}
				if strings.Contains(joined, "=boss-synth:") {
					return "%2\t1\n", nil
				}
				return "%1\t1\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				// Not coordinator: @dev_boss_pane is empty, so inbox.Coordinator returns ok=false, err=nil.
				return tmux.FormatRow("$1", "100", "manager", "1", "", "/tmp/s"), nil
			case args[0] == "display-message" && last == "#{pane_current_command}\t#{session_name}\t#{@project}\t#{@dev_boss_pane}\t#{@dev_boss_agent}":
				return "codex\tmanager\t\t\tcodex\n", nil
			}
			return "", nil
		})
		if _, err := gateHandOnFull(cSide, "", "", "", "", "", "boss-synth", "BYPASS", false); err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("non-coordinator Codex pane in manager = %v, want Codex manager refusal", err)
		}
	})
}

func TestStep4_CodexManagerMessageReplyAndContinuationsMatrix(t *testing.T) {
	c, _, handoffs, messages, bossBox := setupCodexStep4RoutesEnv(t)
	origTodoTmux := todoTmux
	todoTmux = func() *tmux.Client { return c }
	t.Cleanup(func() { todoTmux = origTodoTmux })
	origClosedTmux := closedTmux
	closedTmux = func() *tmux.Client { return c }
	t.Cleanup(func() { closedTmux = origClosedTmux })

	runMessage := func(kind, goW, cmdW, appr, target, text string, shot bool) error {
		var out, stderr bytes.Buffer
		return sendGated(&out, &stderr, c, kind, goW, cmdW, appr, "", text, shot, true,
			func(s inbox.Messages, from string, now time.Time, gate func(string) (string, error)) (inbox.Msg, inbox.Boss, error) {
				b, err := inbox.Recipient(c, target)
				if err != nil {
					return inbox.Msg{}, b, err
				}
				full, err := gate(b.Name)
				if err != nil {
					return inbox.Msg{}, b, err
				}
				msg, err := s.Post(from, b.Name, full, false, now)
				return msg, b, err
			})
	}
	runReply := func(kind, goW, cmdW, appr, replyTo, text string, more, shot bool) error {
		var out, stderr bytes.Buffer
		return sendGated(&out, &stderr, c, kind, goW, cmdW, appr, "", text, shot, false,
			func(s inbox.Messages, from string, now time.Time, gate func(string) (string, error)) (inbox.Msg, inbox.Boss, error) {
				var b inbox.Boss
				msg, err := s.Reply(from, replyTo, text, !more, now, func(to string) (_ string, err error) {
					if b, err = inbox.Recipient(c, to); err != nil {
						return "", err
					}
					return gate(to)
				})
				return msg, b, err
			})
	}

	// Seed an open thread started by boss-synth to manager so we can test reply, --more, and continuations.
	incoming, err := messages.Post("boss-synth", inbox.Manager, "Need approval to proceed?", false, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	// 1. All negative controls on message and reply (including --more): 0 deliveries!
	validAppr, err := handoffs.IssueApproval("boss-synth", "Exact brief", 1, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	expAppr, err := handoffs.IssueApproval("boss-synth", "Exact brief", 2, 1, "page", time.Now().Add(-inbox.ApprovalTTL-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	wrongBossAppr, err := handoffs.IssueApproval("boss-other", "Exact brief", 3, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	negCases := []struct {
		name string
		fn   func() error
	}{
		{"message no card", func() error { return runMessage(inbox.KindWork, "", "", "", "boss-synth", "Exact brief", false) }},
		{"message factual question", func() error {
			return runMessage(inbox.KindQuestion, "", "", "", "boss-synth", "What is CI status?", false)
		}},
		{"message chat yes --go", func() error { return runMessage(inbox.KindWork, "yes", "", "", "boss-synth", "Exact brief", false) }},
		{"message changed text", func() error {
			return runMessage(inbox.KindWork, "", "", validAppr.ID, "boss-synth", "Exact brief!", false)
		}},
		{"message changed target", func() error {
			return runMessage(inbox.KindWork, "", "", validAppr.ID, "boss-other", "Exact brief", false)
		}},
		{"message expired", func() error {
			return runMessage(inbox.KindWork, "", "", expAppr.ID, "boss-synth", "Exact brief", false)
		}},
		{"reply no card", func() error { return runReply(inbox.KindWork, "", "", "", incoming.ID, "Exact brief", false, false) }},
		{"reply --more no card", func() error { return runReply(inbox.KindWork, "", "", "", incoming.ID, "Exact brief", true, false) }},
		{"reply --more question", func() error {
			return runReply(inbox.KindQuestion, "", "", "", incoming.ID, "Any blockers?", true, false)
		}},
		{"reply --more chat yes", func() error { return runReply(inbox.KindWork, "yes", "", "", incoming.ID, "Exact brief", true, false) }},
		{"reply --more changed text", func() error {
			return runReply(inbox.KindWork, "", "", validAppr.ID, incoming.ID, "Tampered", true, false)
		}},
		{"reply --more wrong target", func() error {
			return runReply(inbox.KindWork, "", "", wrongBossAppr.ID, incoming.ID, "Exact brief", true, false)
		}},
		{"reply --more expired", func() error {
			return runReply(inbox.KindWork, "", "", expAppr.ID, incoming.ID, "Exact brief", true, false)
		}},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); err == nil {
				t.Fatalf("%s succeeded, want refusal", tc.name)
			}
		})
	}
	if bt, err := bossBox.Take(); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("boss inbox received notes on refused sends: %+v, %v", bt.Notes, err)
	}

	// 2. Confirmed card on message: 16-way race -> exact-once delivery, replay refused.
	var msgWins atomic.Int32
	var errsMu sync.Mutex
	var otherErr error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := runMessage(inbox.KindWork, "", "", validAppr.ID, "boss-synth", "Exact brief", false); err == nil {
				msgWins.Add(1)
			} else if !strings.Contains(err.Error(), "already used") {
				errsMu.Lock()
				if otherErr == nil {
					otherErr = err
				}
				errsMu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if msgWins.Load() != 1 {
		t.Fatalf("concurrent message wins = %d, want 1 (other err: %v)", msgWins.Load(), otherErr)
	}
	bt, err := bossBox.Take()
	if err != nil || len(bt.Notes) != 1 || bt.Notes[0].ApprovalID != validAppr.ID {
		t.Fatalf("boss inbox after raced message = (%+v, %v), want 1 note with %s", bt.Notes, err, validAppr.ID)
	}
	if err := inbox.HookPrinted(c, "%2"); err != nil {
		t.Fatalf("HookPrinted after message: %v", err)
	}
	if err := runMessage(inbox.KindWork, "", "", validAppr.ID, "boss-synth", "Exact brief", false); err == nil {
		t.Fatal("replay of confirmed message approval succeeded")
	}

	// 3. Reply --more and continuation: each step needs its own confirmed hand-on card!
	// Open a thread started by manager so manager can send a --more reply and a follow-up continuation.
	mgrThread, err := messages.Post(inbox.Manager, "boss-synth", "Initial approved thread", false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	bossResp, err := messages.Reply("boss-synth", mgrThread.ID, "Clarifying question?", false, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	moreBrief := "Proceed with step A"
	moreAppr, err := handoffs.IssueApproval("boss-synth", moreBrief, 4, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Concurrent 16-way race on reply --more -> exact-once delivery!
	var replyWins atomic.Int32
	var rwg sync.WaitGroup
	rStart := make(chan struct{})
	for range 16 {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			<-rStart
			if err := runReply(inbox.KindWork, "", "", moreAppr.ID, bossResp.ID, moreBrief, true, false); err == nil {
				replyWins.Add(1)
			}
		}()
	}
	close(rStart)
	rwg.Wait()
	if replyWins.Load() != 1 {
		t.Fatalf("concurrent reply --more wins = %d, want 1", replyWins.Load())
	}
	btMore, err := bossBox.Take()
	if err != nil || len(btMore.Notes) != 1 || btMore.Notes[0].ApprovalID != moreAppr.ID {
		t.Fatalf("boss inbox after reply --more = (%+v, %v), want 1 note", btMore.Notes, err)
	}
	if err := inbox.HookPrinted(c, "%2"); err != nil {
		t.Fatalf("HookPrinted after reply --more: %v", err)
	}
	// Continuation on the same open thread: replaying moreAppr OR omitting a card MUST fail with 0 deliveries!
	bossResp2, err := messages.Reply("boss-synth", bossResp.ID, "Step A done; continue to step B?", false, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runReply(inbox.KindWork, "", "", moreAppr.ID, bossResp2.ID, moreBrief, false, false); err == nil {
		t.Fatal("continuation replaying previous --more approval succeeded")
	}
	if err := runReply(inbox.KindWork, "", "", "", bossResp2.ID, "Continue to step B", false, false); err == nil {
		t.Fatal("continuation without card succeeded")
	}
	if btCheck, err := bossBox.Take(); err != nil || len(btCheck.Notes) != 0 {
		t.Fatalf("refused continuations delivered notes: %+v, %v", btCheck.Notes, err)
	}
	// Withdrawn after claim and before Place on message & reply -> 0 deliveries.
	wdMsgAppr, err := handoffs.IssueApproval("boss-synth", "Withdrawn before place", 6, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := handoffs.RevokeApproval(wdMsgAppr.ID); err != nil {
		t.Fatal(err)
	}
	if err := runMessage(inbox.KindWork, "", "", wdMsgAppr.ID, "boss-synth", "Withdrawn before place", false); err == nil {
		t.Fatal("revoked message approval succeeded")
	}
	if err := runReply(inbox.KindWork, "", "", wdMsgAppr.ID, bossResp2.ID, "Withdrawn before place", true, false); err == nil {
		t.Fatal("revoked reply approval succeeded")
	}
	if btCheck, err := bossBox.Take(); err != nil || len(btCheck.Notes) != 0 {
		t.Fatalf("revoked message/reply delivered notes: %+v, %v", btCheck.Notes, err)
	}
	// Continuation with its OWN second confirmed card succeeds exact-once!
	contBrief := "Continue to step B"
	contAppr, err := handoffs.IssueApproval("boss-synth", contBrief, 5, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := runReply(inbox.KindWork, "", "", contAppr.ID, bossResp2.ID, contBrief, false, false); err != nil {
		t.Fatalf("confirmed continuation failed: %v", err)
	}
	btCont, err := bossBox.Take()
	if err != nil || len(btCont.Notes) != 1 || btCont.Notes[0].ApprovalID != contAppr.ID {
		t.Fatalf("boss inbox after continuation = (%+v, %v), want 1 note", btCont.Notes, err)
	}
	if err := inbox.HookPrinted(c, "%2"); err != nil {
		t.Fatalf("HookPrinted after continuation: %v", err)
	}

	// 4. Lost pane identity / spoofed pane with DEV_CODEX_MANAGER -> refused with 0 deliveries.
	t.Run("lost_pane_and_spoofed_pane_refused", func(t *testing.T) {
		t.Setenv("TMUX_PANE", "")
		if err := runMessage(inbox.KindWork, "", "", "", "boss-synth", "No pane", false); err == nil || !strings.Contains(err.Error(), "coordinator pane") {
			t.Fatalf("message with empty TMUX_PANE = %v, want coordinator pane refusal", err)
		}
		t.Setenv("TMUX_PANE", "%2") // spoofed boss-synth coordinator pane while DEV_CODEX_MANAGER is set
		if err := runMessage("", "", "", "", "boss-other", "Spoofed boss pane", false); err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("message with spoofed project boss pane + DEV_CODEX_MANAGER = %v, want Codex manager refusal", err)
		}
		if btEmpty, err := bossBox.Take(); err != nil || len(btEmpty.Notes) != 0 {
			t.Fatalf("lost/spoofed pane delivered notes: %+v, %v", btEmpty.Notes, err)
		}
	})
}

func TestStep4_CodexManagerUnguardedRoutesRefused(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
	t.Setenv("DEV_AGENT", agent.Codex)
	t.Setenv("TMUX_PANE", "")

	routes := []struct {
		name  string
		extra map[string]string
		args  []string
		want  string
	}{
		{"wait-until --on", nil, []string{"agent", "wait-until", "+5m", "run deploy", "--on", "boss-synth"}, "Codex manager"},
		{"agent clear", nil, []string{"agent", "clear", "boss-synth", "--force"}, "Codex manager"},
		{"channels poll", nil, []string{"channels", "poll"}, "Codex manager"},
		{"agent stop", nil, []string{"agent", "stop"}, "Codex manager"},
		{"agent handoffs --allow-no-cards", nil, []string{"agent", "handoffs", "--allow-no-cards"}, "Codex manager"},
		{"agent handoffs --require-cards", nil, []string{"agent", "handoffs", "--require-cards"}, "Codex manager"},
		{"todo add --boss other", nil, []string{"todo", "add", "--boss", "boss-synth", "Do work", "--on", "boss", "--no-details"}, "Codex manager"},
		{"todo set --boss other", nil, []string{"todo", "set", "--boss", "boss-synth", "Do work"}, "Codex manager"},
		{"todo ask --boss other", nil, []string{"todo", "ask", "--boss", "boss-synth", "Proceed?", "--option", "Yes (Recommended)", "--option", "No"}, "Codex manager"},
		{"todo done --boss other", nil, []string{"todo", "done", "--boss", "boss-synth", "1", "--result", "done"}, "Codex manager"},
		{"todo clear --boss other", nil, []string{"todo", "clear", "--boss", "boss-synth"}, "Codex manager"},
		{"todo check --boss other", nil, []string{"todo", "check", "--boss", "boss-synth"}, "Codex manager"},
		{"todo doing --boss other", nil, []string{"todo", "doing", "--boss", "boss-synth", "1", "working"}, "Codex manager"},
		{"todo note said --boss other", nil, []string{"todo", "note", "said", "--boss", "boss-synth", "user approved", "--until", "2099-01-01"}, "Codex manager"},
		{"todo note drop --boss other", nil, []string{"todo", "note", "drop", "--boss", "boss-synth", "1"}, "Codex manager"},
		{"todo answer bare self-confirm", nil, []string{"todo", "answer", "manager", "1", "Hand it on", "--question", "Hand on?"}, "agent's session"},
		{"todo answer legacy --via manager", nil, []string{"todo", "answer", "boss-synth", "1", "Yes", "--via", "manager", "--question", "Proceed?"}, "Codex manager"},
		{"todo answer --via manager --chat", nil, []string{"todo", "answer", "boss-synth", "1", "Yes", "--via", "manager", "--chat", "yes", "--question", "Proceed?"}, "manager"},
		{"todo answer --recommended on manager own card", nil, []string{"todo", "answer", "manager", "1", "Hand it on", "--via", "manager", "--recommended", "--question", "Hand on?"}, "manager"},
		{"todo asking", nil, []string{"todo", "asking", "boss-synth", "1", "--question", "Proceed?"}, "Codex manager"},
		{"todo start", nil, []string{"todo", "start", "boss-synth", "1", "--question", "work"}, "agent's session"},
		{"todo reopen", nil, []string{"todo", "reopen", "boss-synth", "1", "--question", "work"}, "agent's session"},
		{"todo overrule", nil, []string{"todo", "overrule", "boss-synth", "1", "Yes", "--question", "Q?"}, "agent's session"},
		{"todo doing user form", nil, []string{"todo", "doing", "boss-synth", "1", "me", "--question", "work"}, "agent's session"},
		{"desktop answer", nil, []string{"desktop", "answer", "local_1", "tu_1"}, "agent's session"},
		{"bot message with OPENBOT env", map[string]string{agent.OpenBotMarkerEnv: "1"}, []string{"bot", "message", "synth", "--text", "work", "--request-id", "r1"}, "Codex manager"},
		{"bot reply with OPENBOT env", map[string]string{agent.OpenBotMarkerEnv: "1"}, []string{"bot", "reply", "synth", "m1", "--text", "work", "--request-id", "r2"}, "Codex manager"},
		{"bot relay with OPENBOT env", map[string]string{agent.OpenBotMarkerEnv: "1"}, []string{"bot", "relay", "synth", "--ask", "k", "--rev", "1", "--pick", "Yes", "--quote", "yes"}, "Codex manager"},
		{"bot todo add with OPENBOT env", map[string]string{agent.OpenBotMarkerEnv: "1"}, []string{"bot", "todo", "add", "synth", "work", "--by", "Bot", "--details", "d"}, "Codex manager"},
		{"bot todo done with OPENBOT env", map[string]string{agent.OpenBotMarkerEnv: "1"}, []string{"bot", "todo", "done", "1", "--list", "boss-synth", "--by", "Bot", "--text", "x", "--reason", "done now"}, "Codex manager"},
		{"bot triage send with OPENBOT env", map[string]string{agent.OpenBotMarkerEnv: "1"}, []string{"bot", "triage", "send", "--by", "Bot", "--request-id", "r1", "--input", "-"}, "Codex manager"},
		{"agent bot message", nil, []string{"agent", "message", "bot:openbot-manager", "hi", "--json", "--request-id", "r1"}, "Codex manager"},
		{"resurrect restore", nil, []string{"resurrect", "restore"}, "Codex manager"},
		{"sidebar close-worktree", nil, []string{"sidebar", "close-worktree", "a", "b", "c", "d"}, "Codex manager"},
		{"sidebar exited", nil, []string{"sidebar", "exited", "0", "%9"}, "Codex manager"},
		{"agent progress --on", nil, []string{"agent", "progress", "--on", "boss-synth", "--now", "hi"}, "Codex manager"},
		{"opencode-run", nil, []string{"opencode-run", "/tmp"}, "Codex manager"},
		{"serve unpair", nil, []string{"serve", "unpair"}, "Codex manager"},
		{"serve --install", nil, []string{"serve", "--install"}, "Codex manager"},
		{"serve --uninstall", nil, []string{"serve", "--uninstall"}, "Codex manager"},
		{"manager wake", nil, []string{"manager", "wake"}, "Codex manager"},
	}

	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.extra {
				t.Setenv(k, v)
			}
			var out bytes.Buffer
			root := managerRouteTestRoot()
			root.SetOut(&out)
			root.SetErr(&out)
			root.SetIn(strings.NewReader(""))
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil {
				t.Fatalf("dev %s succeeded in Codex manager (out=%q), want refusal", strings.Join(tc.args, " "), out.String())
			}
			got := err.Error() + " " + out.String()
			if !strings.Contains(got, tc.want) {
				t.Fatalf("dev %s error = %q, want substring %q", strings.Join(tc.args, " "), got, tc.want)
			}
		})
	}

	// Verify dev todo take-over <list> is refused in Codex manager (requires a real store + takeOverTmux).
	t.Run("todo take-over", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "takeover.sock")
		c := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_herd"):
				return tmux.FormatRow(sock, "manager", "1", "$1", "100"), nil
			case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
				return sock + "\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "#{@project}"):
				return "codex\tmanager\t\tcoordinator\tcodex\n", nil
			case args[0] == "list-sessions":
				return "manager\t$1\t100\t\n", nil
			}
			return "", nil
		})
		origTakeOver := takeOverTmux
		takeOverTmux = func() *tmux.Client { return c }
		t.Cleanup(func() { takeOverTmux = origTakeOver })
		origTodo := todoTmux
		todoTmux = func() *tmux.Client { return c }
		t.Cleanup(func() { todoTmux = origTodo })
		t.Setenv("TMUX_PANE", "%1")
		var out bytes.Buffer
		root := managerRouteTestRoot()
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"todo", "take-over", "boss-synth"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("dev todo take-over = %v, want Codex manager refusal", err)
		}
	})

	// Verify refuseCodexManagerBot fails closed on DEV_AGENT=codex pane verification errors.
	t.Run("bot_guard_fails_closed_on_codex_pane_lookup_error", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "%999")
		cFail := tmux.NewFake(func(args []string) (string, error) {
			return "", errors.New("can't find pane: %999")
		})
		if err := refuseCodexManagerBot(cFail, "dev bot message"); err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("refuseCodexManagerBot on DEV_AGENT=codex lookup error = %v, want fail-closed refusal", err)
		}
	})

	// Positive controls:
	// 1. Codex manager CAN still write its own list (targetBoss == "" or "manager") via refuseCodexManagerTodoWrite.
	if err := refuseCodexManagerTodoWrite(tmux.NewFake(func([]string) (string, error) { return "", nil }), "", "dev todo ask"); err != nil {
		t.Fatalf("Codex manager own list (empty target) refused: %v", err)
	}
	if err := refuseCodexManagerTodoWrite(tmux.NewFake(func([]string) (string, error) { return "", nil }), inbox.Manager, "dev todo ask"); err != nil {
		t.Fatalf("Codex manager own list (manager) refused: %v", err)
	}
	// 2. User tmux hooks (no DEV_CODEX_MANAGER) — including when tmux server inherited DEV_AGENT=codex for non-manager panes —
	// are NOT blocked by refuseCodexManagerEnv, while a confirmed Codex manager pane IS refused!
	t.Run("user_tmux_hooks_preserved_even_with_inherited_codex_marker", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "")
		t.Setenv("DEV_AGENT", "")
		t.Setenv("TMUX_PANE", "%1")
		cBoss := tmux.NewFake(func([]string) (string, error) {
			return "codex\tboss-synth\tsynth\tcoordinator\tcodex\n", nil
		})
		if err := refuseCodexManagerEnv(cBoss, "dev resurrect restore"); err != nil {
			t.Fatalf("user tmux hook blocked by refuseCodexManagerEnv: %v", err)
		}
		// tmux server inherited DEV_AGENT=codex with empty TMUX_PANE (e.g., restore or exited hook).
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "")
		if err := refuseCodexManagerEnv(cBoss, "dev resurrect restore"); err != nil {
			t.Fatalf("inherited DEV_AGENT=codex (no pane) blocked restore hook: %v", err)
		}
		if err := refuseCodexManagerEnv(cBoss, "dev sidebar exited"); err != nil {
			t.Fatalf("inherited DEV_AGENT=codex (no pane) blocked sidebar exited hook: %v", err)
		}
		if err := refuseCodexManagerEnv(cBoss, "dev sidebar close-worktree"); err != nil {
			t.Fatalf("inherited DEV_AGENT=codex (no pane) blocked sidebar close-worktree hook: %v", err)
		}
		// Inherited DEV_AGENT=codex on a project boss pane -> STILL allowed!
		t.Setenv("TMUX_PANE", "%2")
		if err := refuseCodexManagerEnv(cBoss, "dev sidebar exited"); err != nil {
			t.Fatalf("project boss pane with DEV_AGENT=codex blocked sidebar exited: %v", err)
		}
		// Confirmed Codex manager pane with DEV_AGENT=codex -> REFUSED!
		cMgr := tmux.NewFake(func([]string) (string, error) {
			return "codex\tmanager\t\tcoordinator\tcodex\n", nil
		})
		if err := refuseCodexManagerEnv(cMgr, "dev resurrect restore"); err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("confirmed Codex manager pane allowed restore: %v", err)
		}
	})
	// 3. Claude manager, agy manager, and project bosses can still write cross-boss todos, clear, wait-until, etc.
	t.Run("non_codex_managers_and_project_bosses_preserved", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "")
		for _, tc := range []struct {
			name, marker, row string
		}{
			{"Claude manager", agent.Claude, "2.1.0\tmanager\t\tcoordinator\t"},
			{"agy manager", agent.Agy, "agy\tmanager\t\tcoordinator\tagy"},
			{"Codex project boss", agent.Codex, "codex\tboss-synth\tsynth\tcoordinator\tcodex"},
			{"Claude project boss", agent.Claude, "2.1.0\tboss-synth\tsynth\tcoordinator\t"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("TMUX_PANE", "%5")
				t.Setenv("DEV_AGENT", tc.marker)
				c := tmux.NewFake(func([]string) (string, error) { return tc.row + "\n", nil })
				if err := refuseCodexManagerTodoWrite(c, "boss-other", "dev todo add"); err != nil {
					t.Errorf("%s blocked on todo write: %v", tc.name, err)
				}
				if err := refuseCodexManager(c, "dev agent clear"); err != nil {
					t.Errorf("%s blocked on agent clear: %v", tc.name, err)
				}
				if err := refuseCodexManager(c, "dev agent wait-until"); err != nil {
					t.Errorf("%s blocked on wait-until: %v", tc.name, err)
				}
				if err := refuseCodexManager(c, "dev agent handoffs"); err != nil {
					t.Errorf("%s blocked on agent handoffs: %v", tc.name, err)
				}
				if err := refuseCodexManager(c, "dev serve unpair"); err != nil {
					t.Errorf("%s blocked on serve unpair: %v", tc.name, err)
				}
				if err := refuseCodexManager(c, "dev manager wake"); err != nil {
					t.Errorf("%s blocked on manager wake: %v", tc.name, err)
				}
			})
		}
	})

	// 4. Plain terminal / launchd (no agent env, no TMUX_PANE) can still run dev serve unpair and dev manager wake.
	t.Run("plain_terminal_and_launchd_preserved", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "")
		t.Setenv("DEV_AGENT", "")
		t.Setenv("CLAUDECODE", "")
		t.Setenv("TMUX_PANE", "")
		t.Setenv("DEV_MANAGER_AUTO_START", "0")
		var out bytes.Buffer
		root := newRootCmd()
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"serve", "unpair"})
		if err := root.Execute(); err != nil {
			t.Fatalf("plain terminal dev serve unpair failed: %v (out=%q)", err, out.String())
		}
		if err := refuseCodexManager(tmux.New(), "dev manager wake"); err != nil {
			t.Fatalf("plain terminal / launchd blocked on dev manager wake: %v", err)
		}
		if err := refuseCodexManager(tmux.New(), "dev agent handoffs"); err != nil {
			t.Fatalf("plain terminal blocked on dev agent handoffs: %v", err)
		}
	})
}

func TestStep4_CodexManagerDialogsAndNoKeyAfterChange(t *testing.T) {
	// 1. Codex manager cannot send-keys to a waiting worker dialog.
	t.Run("codex_manager_send_keys_refused", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "%1")
		root := managerRouteTestRoot()
		root.SetArgs([]string{"agent", "send-keys", "w", "1"})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("Codex manager send-keys = %v, want Codex manager refusal", err)
		}
	})

	// 2. Authorised /manager page dialog reply sends zero keys when dialog changed (nonce, command SHA, screen),
	// zero keys when unauthorised, and exact-once when authorised and unchanged.
	t.Run("manager_page_zero_keys_on_change_or_unauthorised", func(t *testing.T) {
		p := newPromptPane(t, "claude-permission-read-dir", readDir())
		shown := p.shown(t)
		req := replyTo(shown, 1)

		// Unauthorised device -> 0 keys.
		if _, err := p.d.reply(req, testPhone, func() bool { return false }); err == nil || len(p.keys) != 0 {
			t.Fatalf("unauthorised reply = %v, keys=%q; want refusal and 0 keys", err, p.keys)
		}
		// Dialog nonce changed -> ReplyChanged, 0 keys.
		changed := readDir()
		changed.Nonce = "n-changed"
		p.ask(t, changed)
		if res, err := p.d.reply(req, testPhone, yes); err != nil || res.Result != serve.ReplyChanged || len(p.keys) != 0 {
			t.Fatalf("changed nonce reply = (%+v, %v), keys=%q; want ReplyChanged and 0 keys", res, err, p.keys)
		}
		// Command SHA changed -> ReplyChanged, 0 keys.
		reqBadSHA := replyTo(p.shown(t), 1)
		reqBadSHA.CommandSHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
		if res, err := p.d.reply(reqBadSHA, testPhone, yes); err != nil || res.Result != serve.ReplyChanged || len(p.keys) != 0 {
			t.Fatalf("changed command SHA reply = (%+v, %v), keys=%q; want ReplyChanged and 0 keys", res, err, p.keys)
		}
		// Screen text changed -> ReplyChanged, 0 keys.
		reqScreen := replyTo(p.shown(t), 1)
		origScreen := p.screen
		p.screen = strings.Replace(p.screen, "Yes", "Allow once", 1)
		if p.screen == origScreen {
			t.Fatal("fixture screen did not contain expected text to mutate")
		}
		if res, err := p.d.reply(reqScreen, testPhone, yes); err != nil || res.Result != serve.ReplyChanged || len(p.keys) != 0 {
			t.Fatalf("changed screen reply = (%+v, %v), keys=%q; want ReplyChanged and 0 keys", res, err, p.keys)
		}
		p.screen = origScreen
		// Refresh view for the unchanged dialog and answer once with authorisation -> 1 key, replay refused (still 1 key).
		req2 := replyTo(p.shown(t), 1)
		p.stays = true
		if res, err := p.d.reply(req2, testPhone, yes); err != nil || res.Result != serve.ReplyOpen || len(p.keys) != 1 {
			t.Fatalf("authorised unchanged reply = (%+v, %v), keys=%q; want ReplyOpen and 1 key", res, err, p.keys)
		}
		if _, err := p.d.reply(req2, testPhone, yes); err == nil || len(p.keys) != 1 {
			t.Fatalf("replay dialog reply = %v, keys=%q; want refusal and still 1 key", err, p.keys)
		}
	})

	// 3. Codex manager CAN still write to manager's own list via real `dev todo add` (positive control).
	t.Run("codex_manager_can_write_own_list", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateDir)
		t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(t.TempDir(), "s")
		c := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_herd"):
				return tmux.FormatRow(sock, "manager", "1", "$1", "100"), nil
			case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
				return sock + "\n", nil
			case args[0] == "display-message" && strings.Contains(joined, "#{@project}"):
				return "codex\tmanager\t\tcoordinator\tcodex\n", nil
			}
			return "", nil
		})
		orig := todoTmux
		todoTmux = func() *tmux.Client { return c }
		t.Cleanup(func() { todoTmux = orig })
		var out bytes.Buffer
		root := managerRouteTestRoot()
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"todo", "add", "Manager own reminder", "--no-details"})
		if err := root.Execute(); err != nil {
			t.Fatalf("Codex manager own-list dev todo add failed: %v (out=%q)", err, out.String())
		}
		s, err := todo.ForPane(c, "%1")
		if err != nil {
			t.Fatalf("todo.ForPane: %v", err)
		}
		list, err := s.Read(time.Now())
		if err != nil || len(list.Items) != 1 || list.Items[0].Text != "Manager own reminder" {
			t.Fatalf("manager own list items = (%+v, %v), want 1 item", list.Items, err)
		}
	})
}
