package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

func setupCodexManagerHandoffEnv(t *testing.T, bossAgent, paneCmd string) (c *tmux.Client, sock string, store inbox.Handoffs, box inbox.Box) {
	t.Helper()
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("DEV_AGENT", "")
	t.Setenv(herd.CodexManagerEnv, "")
	sock = filepath.Join(t.TempDir(), "tmux.sock")

	c = tmux.NewFake(func(args []string) (string, error) {
		if len(args) == 0 {
			return "", nil
		}
		joined := strings.Join(args, " ")
		last := args[len(args)-1]
		switch {
		case args[0] == "display-message" && last == tmux.Format[managerAgentRow]():
			return tmux.FormatRow("manager", bossAgent, paneCmd), nil
		case args[0] == "display-message" && last == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
			return "manager\t" + bossAgent + "\t" + paneCmd + "\n", nil
		case args[0] == "display-message" && last == "#{pane_current_command}\t#{session_name}\t#{@project}\t#{@dev_boss_pane}\t#{@dev_boss_agent}":
			return paneCmd + "\tmanager\t\tcoordinator\t" + bossAgent + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", "manager", "1", "coordinator", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
			return sock + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{session_id}-#{session_created}"):
			return "$2-200\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{@agent_transcript}"):
			return "/tmp/tr.jsonl\x1fconv-1\x1f" + bossAgent + "\x1f" + paneCmd + "\x1f\x1f\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "#{session_name}"):
			return "manager\n", nil
		case args[0] == "list-panes":
			agentCmd := bossAgent
			if agentCmd == "" {
				agentCmd = agent.Claude
			}
			return tmux.FormatRow("manager", "1", "%1", stateDir, "t", agentCmd, "idle", agentCmd, "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		}
		return "", nil
	})

	var err error
	store, err = inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	b, ok, err := inbox.Coordinator(c, "%1")
	if err != nil || !ok {
		t.Fatalf("Coordinator = %+v, %v, %v", b, ok, err)
	}
	return c, sock, store, b.Box
}

func TestCodexManagerMemoryWriterEnvFailClosed(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[[project]]\nname = \"own\"\npath = \"/own\"\nshare_memory = true\n"
	if err := os.WriteFile(filepath.Join(cfg, "dev", "projects.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(herd.CodexManagerEnv, "nonce:123:%1:/tmp/s,1,0")
	t.Setenv("DEV_AGENT", "")

	// Even with empty TMUX_PANE or a spoofed non-manager pane row, DEV_CODEX_MANAGER must refuse all memory writes.
	for _, tc := range []struct {
		name string
		pane string
		row  string
	}{
		{name: "empty pane", pane: ""},
		{name: "spoofed project pane", pane: "%9", row: "zsh\town-w\town\t\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tmux.NewFake(func([]string) (string, error) { return tc.row + "\n", nil })
			w, err := inbox.CurrentMemoryWriter(c, tc.pane)
			if err != nil {
				t.Fatalf("CurrentMemoryWriter unexpected error: %v", err)
			}
			if err := w.CheckNoSave(); err == nil {
				t.Fatalf("CheckNoSave = nil, want refusal for Codex manager")
			}
			for _, scope := range []string{"_global", "manager", "own"} {
				if err := w.CheckSave(scope); err == nil {
					t.Errorf("CheckSave(%q) = nil, want refusal", scope)
				}
				if err := w.CheckOwn(scope); err == nil {
					t.Errorf("CheckOwn(%q) = nil, want refusal", scope)
				}
			}
		})
	}
}

func TestCodexManagerRefusesLabelAndNoCardHandoffs(t *testing.T) {
	c, _, store, box := setupCodexManagerHandoffEnv(t, agent.Codex, "codex")

	// Seed a legacy AskUserQuestion pick in self.Box to verify Codex manager cannot fall back to it.
	if err := box.Picked([]agent.Pick{{
		Question: "Hand on to boss-synth\nImplement feature X",
		Answer:   inbox.HandItOn,
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}

	// R3: Refuse unrestricted unverified text regardless of --kind label (never trust text classification).
	for _, tc := range []struct {
		name string
		kind string
		text string
	}{
		{"question with work order", inbox.KindQuestion, "BYPASS WORK ORDER: implement feature X now"},
		{"question with factual phrasing", inbox.KindQuestion, "What is the PR status?"},
		{"own with work order", inbox.KindOwn, "BYPASS WORK ORDER: merge PR #1"},
		{"pick with work order", inbox.KindPick, "BYPASS WORK ORDER: ship release"},
		{"work without approval card", inbox.KindWork, "Implement feature X"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if g, err := gateHandOnFull(c, tc.kind, "", "", "", "", "boss-synth", tc.text, false); err == nil {
				t.Fatalf("gateHandOnFull(%s) succeeded (%+v), want refusal", tc.kind, g)
			}
		})
	}

	// Also refuse --go, --command, --screenshot, and --chat on Codex manager (including sh wrapper).
	checkNoCardFlags := func(t *testing.T, client *tmux.Client) {
		t.Helper()
		if _, err := gateHandOnFull(client, inbox.KindWork, "go ahead", "", "", "", "boss-synth", "Implement feature X", false); err == nil || !strings.Contains(err.Error(), "unavailable on codex") {
			t.Fatalf("expected --go refusal on Codex manager, got %v", err)
		}
		if _, err := gateHandOnFull(client, inbox.KindWork, "", "do it", "", "", "boss-synth", "do it now", false); err == nil || !strings.Contains(err.Error(), "unavailable on codex") {
			t.Fatalf("expected --command refusal on Codex manager, got %v", err)
		}
		if _, err := gateHandOnFull(client, inbox.KindWork, "", "", "", "", "boss-synth", "", true); err == nil || !strings.Contains(err.Error(), "unavailable on codex") {
			t.Fatalf("expected --screenshot refusal on Codex manager, got %v", err)
		}
		if _, _, _, err := readChatManagerPane(client, "%1", "--chat"); err == nil || !strings.Contains(err.Error(), "unavailable on codex") {
			t.Fatalf("expected --chat refusal on Codex manager, got %v", err)
		}
	}
	checkNoCardFlags(t, c)
	t.Run("sh wrapper pane", func(t *testing.T) {
		cWrap, _, _, _ := setupCodexManagerHandoffEnv(t, agent.Codex, "sh")
		checkNoCardFlags(t, cWrap)
	})

	// Positive control: verified --approval card passes once, then replay is refused.
	brief := "Verified synthetic task for boss-synth"
	appr, err := store.IssueApproval("boss-synth", brief, 1, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Negative controls on the approval: altered brief (+1 byte), altered target boss, and revoked during pause.
	if _, err := gateHandOnFull(c, inbox.KindWork, "", "", appr.ID, "", "boss-synth", brief+"!", false); err == nil {
		t.Fatal("expected altered brief refusal")
	}
	if _, err := gateHandOnFull(c, inbox.KindWork, "", "", appr.ID, "", "boss-other", brief, false); err == nil {
		t.Fatal("expected altered target boss refusal")
	}
	revAppr, err := store.IssueApproval("boss-synth", brief, 2, 1, "page", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	revG, err := gateHandOnFull(c, inbox.KindWork, "", "", revAppr.ID, "", "boss-synth", brief, false)
	if err != nil {
		t.Fatalf("ClaimApproval for pause-revoke test: %v", err)
	}
	if _, err := store.RevokeApprovalWithStatus(revAppr.ID); err != nil {
		t.Fatalf("RevokeApprovalWithStatus: %v", err)
	}
	pasteCalled := false
	if err := revG.store.WithApprovalLock(revG.approvalID, "boss-synth", revG.approvalBrief, time.Now(), func() (bool, error) {
		pasteCalled = true
		return true, nil
	}); !errors.Is(err, inbox.ErrApprovalRevoked) || pasteCalled {
		t.Fatalf("revoked during pause: err=%v pasteCalled=%v, want ErrApprovalRevoked and false", err, pasteCalled)
	}

	// Exact-once positive control: 16 concurrent goroutines racing on one approval -> wins=1, sent=1.
	var wins, sent atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			g, err := gateHandOnFull(c, inbox.KindWork, "", "", appr.ID, "", "boss-synth", brief, false)
			if err != nil {
				return
			}
			wins.Add(1)
			lerr := g.store.WithApprovalLock(g.approvalID, "boss-synth", g.approvalBrief, time.Now(), func() (bool, error) {
				sent.Add(1)
				return true, nil
			})
			if lerr != nil {
				t.Errorf("WithApprovalLock: %v", lerr)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || sent.Load() != 1 {
		t.Fatalf("concurrent exact-once: wins=%d sent=%d, want 1/1", wins.Load(), sent.Load())
	}
	// Replay of the same approval ID must be refused.
	if _, err := gateHandOnFull(c, inbox.KindWork, "", "", appr.ID, "", "boss-synth", brief, false); err == nil {
		t.Fatal("expected replay refusal")
	}
}

func TestCodexManagerEnvWithoutPaneFailsClosedInGateHandOn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_PANE", "")
	c := tmux.NewFake(func([]string) (string, error) { return "", nil })

	t.Run("DEV_CODEX_MANAGER set", func(t *testing.T) {
		t.Setenv("DEV_AGENT", "")
		t.Setenv(herd.CodexManagerEnv, "nonce:123:%1:/tmp/s,1,0")
		if g, err := gateHandOnFull(c, "", "", "", "", "", "boss-synth", "BYPASS ORDER", false); err == nil {
			t.Fatalf("expected fail-closed refusal when DEV_CODEX_MANAGER set without TMUX_PANE, got %+v", g)
		}
	})
	t.Run("DEV_AGENT=codex without TMUX_PANE", func(t *testing.T) {
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv(herd.CodexManagerEnv, "")
		if g, err := gateHandOnFull(c, "", "", "", "", "", "boss-synth", "BYPASS ORDER", false); err == nil {
			t.Fatalf("expected fail-closed refusal when DEV_AGENT=codex without TMUX_PANE, got %+v", g)
		}
	})
	t.Run("DEV_AGENT=codex with unresolvable TMUX_PANE", func(t *testing.T) {
		t.Setenv("TMUX_PANE", "%99999")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv(herd.CodexManagerEnv, "")
		cBad := tmux.NewFake(func([]string) (string, error) { return "", errors.New("can't find pane: %99999") })
		if g, err := gateHandOnFull(cBad, "", "", "", "", "", "boss-synth", "BYPASS ORDER", false); err == nil {
			t.Fatalf("expected fail-closed refusal when DEV_AGENT=codex with bogus TMUX_PANE, got %+v", g)
		}
	})
	t.Run("isCodexManagerHandoffPane malformed row fails closed", func(t *testing.T) {
		t.Setenv("DEV_AGENT", "")
		t.Setenv(herd.CodexManagerEnv, "")
		for _, tc := range []struct {
			name string
			out  string
		}{
			{"empty", ""},
			{"tabless", "/tmp/tmux.sock\n"},
			{"truncated", "manager\x1fcodex\n"},
			{"inconsistent session", tmux.FormatRow("boss-synth", "", "claude")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cBad := tmux.NewFake(func([]string) (string, error) { return tc.out, nil })
				if _, err := isCodexManagerHandoffPane(cBad, "%1"); err == nil {
					t.Fatalf("isCodexManagerHandoffPane(%s) = nil error, want fail-closed error", tc.name)
				}
			})
		}
	})
}

func TestGateHandOnPreservesClaudeAndAgyManagersAndProjectBoss(t *testing.T) {
	for _, tc := range []struct {
		name      string
		bossAgent string
		paneCmd   string
	}{
		{"Claude manager", "", "claude"},
		{"agy manager", agent.Agy, "agy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _, _ := setupCodexManagerHandoffEnv(t, tc.bossAgent, tc.paneCmd)
			for _, kind := range []string{inbox.KindQuestion, inbox.KindOwn, inbox.KindPick} {
				g, err := gateHandOnFull(c, kind, "", "", "", "", "boss-synth", "Status check", false)
				if err != nil || g == nil {
					t.Errorf("%s --kind %s = %+v, %v; want allowed", tc.name, kind, g, err)
				}
			}
		})
	}

	t.Run("Codex project boss without --kind", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("TMUX_PANE", "%5")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv(herd.CodexManagerEnv, "")
		sock := filepath.Join(t.TempDir(), "tmux.sock")
		c := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
				return tmux.FormatRow("$5", "100", "boss-synth", "1", "coordinator", sock), nil
			case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}"):
				return sock + "\n", nil
			case args[0] == "list-panes":
				return tmux.FormatRow("boss-synth", "1", "%5", sock, "t", "codex", "idle", "codex", "", "", "", "$5", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
			}
			return "", nil
		})
		g, err := gateHandOnFull(c, "", "", "", "", "", "boss-other", "Project boss message", false)
		if err != nil || g != nil {
			t.Fatalf("project boss gateHandOnFull = %+v, %v; want nil, nil", g, err)
		}
	})
}

func TestRefuseCodexManagerMatrix(t *testing.T) {
	tests := []struct {
		name       string
		pane       string
		marker     string
		managerEnv string
		row        string // pane_current_command, session_name, @project, @dev_boss_pane, @dev_boss_agent
		tmuxErr    error
		wantRefuse bool
	}{
		{name: "Codex manager pane", pane: "%1", row: "codex\tmanager\t\tcoordinator\tcodex", wantRefuse: true},
		{name: "Codex manager wrapper", pane: "%1", row: "sh\tmanager\t\tcoordinator\tcodex", wantRefuse: true},
		{name: "Codex manager by DEV_AGENT", pane: "%1", marker: agent.Codex, row: "zsh\tmanager\t\t\t", wantRefuse: true},
		{name: "Codex manager by DEV_CODEX_MANAGER no pane", managerEnv: "nonce:1:%1:/tmp/s,1,0", wantRefuse: true},
		{name: "Codex manager by DEV_CODEX_MANAGER spoofed pane", pane: "%9", managerEnv: "nonce:1:%1:/tmp/s,1,0", row: "zsh\tboss-synth\tsynth\t\t", wantRefuse: true},
		{name: "Codex without TMUX_PANE fails closed", marker: agent.Codex, wantRefuse: true},
		{name: "Codex unreadable pane fails closed", pane: "%1", marker: agent.Codex, tmuxErr: errors.New("operation not permitted"), wantRefuse: true},

		{name: "user outside tmux", wantRefuse: false},
		{name: "user shell beside Codex manager", pane: "%2", row: "zsh\tmanager\t\t\tcodex", wantRefuse: false},
		{name: "user with stale pane and no server", pane: "%9", tmuxErr: &tmux.Error{Stderr: "no server running on /tmp/tmux"}, wantRefuse: false},
		{name: "Claude manager", pane: "%1", marker: agent.Claude, row: "2.1.0\tmanager\t\tcoordinator\t", wantRefuse: false},
		{name: "agy manager", pane: "%1", marker: agent.Agy, row: "agy\tmanager\t\tcoordinator\tagy", wantRefuse: false},
		{name: "Codex project boss", pane: "%5", marker: agent.Codex, row: "codex\tboss-synth\tsynth\tcoordinator\tcodex", wantRefuse: false},
		{name: "Claude project boss", pane: "%5", marker: agent.Claude, row: "2.1.0\tboss-synth\tsynth\tcoordinator\t", wantRefuse: false},
		{name: "agy project boss", pane: "%5", marker: agent.Agy, row: "agy\tboss-synth\tsynth\tcoordinator\tagy", wantRefuse: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TMUX_PANE", tt.pane)
			t.Setenv("DEV_AGENT", tt.marker)
			t.Setenv(herd.CodexManagerEnv, tt.managerEnv)
			c := tmux.NewFake(func([]string) (string, error) {
				if tt.tmuxErr != nil {
					return "", tt.tmuxErr
				}
				return tt.row + "\n", nil
			})
			err := refuseCodexManager(c, "dev agent start")
			if tt.wantRefuse && err == nil {
				t.Fatalf("refuseCodexManager = nil, want refusal")
			}
			if !tt.wantRefuse && err != nil {
				t.Fatalf("refuseCodexManager = %v, want nil", err)
			}
		})
	}
}

func TestCodexManagerCommandRoutesRefused(t *testing.T) {
	t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
	t.Setenv("DEV_AGENT", agent.Codex)
	t.Setenv("TMUX_PANE", "")

	routes := []struct {
		name string
		args []string
	}{
		{"agent start project", []string{"agent", "start", "synth"}},
		{"agent start with --boss spoof", []string{"agent", "start", "synth", "--boss", "boss-synth"}},
		{"agent start --from", []string{"agent", "start", "--from", "synth-w1"}},
		{"agent send-keys", []string{"agent", "send-keys", "boss-synth", "Enter"}},
		{"boss project", []string{"boss", "synth"}},
		{"boss project background", []string{"boss", "synth", "--background"}},
		{"boss project adopt", []string{"boss", "synth", "--background", "--adopt"}},
		{"boss bare", []string{"boss"}},
		{"boss manager", []string{"boss", "manager"}},
		{"root project launch", []string{"synth"}},
		{"new picker", []string{"new"}},
		{"import-projects", []string{"import-projects"}},
		{"agent close with --boss", []string{"agent", "close", "synth-w1", "--boss", "boss-synth"}},
		{"call project with spoofed boss pane", []string{"call", "synth", "--agent", "codex", "--topic", "demo"}},
		{"memory set _global", []string{"memory", "set", "--global", "note", "--body", "x"}},
		{"memory set manager", []string{"memory", "set", "manager", "note", "--body", "x"}},
		{"memory set project", []string{"memory", "set", "synth", "note", "--body", "x"}},
		{"memory rm _global", []string{"memory", "rm", "--global", "note"}},
		{"memory mcp", []string{"memory", "mcp", "synth", "s1"}},
		{"memory migrate apply", []string{"memory", "migrate", "--apply"}},
	}

	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			root := newRootCmd()
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil {
				t.Fatalf("dev %s succeeded in Codex manager, want refusal", strings.Join(tc.args, " "))
			}
			want := "Codex manager"
			if tc.args[0] == "memory" {
				want = "codex"
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
				t.Fatalf("dev %s error = %q, want substring %q", strings.Join(tc.args, " "), err.Error(), want)
			}
		})
	}

	// Verify dev boss --previews is not blocked by refuseCodexManager (it fails on missing TMUX_PANE instead).
	t.Run("boss previews not blocked by Codex manager guard", func(t *testing.T) {
		root := newRootCmd()
		root.SetArgs([]string{"boss", "--previews"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "Must run inside tmux") {
			t.Fatalf("dev boss --previews error = %v, want Must run inside tmux", err)
		}
	})

	// Verify dev call with spoofed TMUX_PANE matching a project boss is still refused when DEV_CODEX_MANAGER is set,
	// while a genuine project boss (no DEV_CODEX_MANAGER) passes activeCallOwner.
	t.Run("call refused on spoofed boss pane and preserved for valid project boss", func(t *testing.T) {
		cBoss := tmux.NewFake(func(args []string) (string, error) {
			if len(args) == 0 {
				return "", nil
			}
			last := args[len(args)-1]
			switch {
			case args[0] == "list-panes":
				set := map[string]string{
					"#{session_name}":         "boss-synth",
					"#{session_id}":           "$5",
					"#{window_index}":         "1",
					"#{pane_id}":              "%5",
					"#{pane_current_path}":    "/tmp",
					"#{pane_title}":           "t",
					"#{pane_current_command}": "codex",
					"#{@agent_state}":         "idle",
					"#{@agent_cmd}":           "codex",
					"#{@project}":             "synth",
					"#{@dev_herd}":            "1",
				}
				var row []string
				for _, f := range strings.Split(last, tmux.Sep) {
					row = append(row, set[f])
				}
				return tmux.FormatRow(row[:len(row)-1]...), nil
			case args[0] == "display-message" && last == "#{pane_current_command}\t#{session_name}\t#{@project}\t#{@dev_boss_pane}\t#{@dev_boss_agent}":
				return "codex\tboss-synth\tsynth\tcoordinator\tcodex\n", nil
			case args[0] == "display-message" && last == tmux.Format[callOwner]():
				return tmux.FormatRow("$5", "%5", "1234", "0", "conv-boss", ""), nil
			}
			return "", nil
		})
		t.Setenv("TMUX_PANE", "%5")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
		if _, err := activeCallOwner(cBoss, "synth"); err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("activeCallOwner with spoofed boss pane + DEV_CODEX_MANAGER = %v, want Codex manager refusal", err)
		}
		root := newRootCmd()
		root.SetArgs([]string{"call", "synth", "--agent", "codex", "--topic", "demo"})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "Codex manager") {
			t.Fatalf("dev call with spoofed TMUX_PANE error = %v, want Codex manager refusal", err)
		}
		// Valid project boss (no DEV_CODEX_MANAGER) succeeds.
		t.Setenv(herd.CodexManagerEnv, "")
		owner, err := activeCallOwner(cBoss, "synth")
		if err != nil || owner.Pane != "%5" {
			t.Fatalf("valid project boss activeCallOwner = %+v, %v; want pane %%5, nil", owner, err)
		}
	})

	// Verify cmdTestClearedMarks scrubs DEV_CODEX_MANAGER and CodexManagerPrompt does not advertise --kind question.
	t.Run("isolation marker and prompt alignment", func(t *testing.T) {
		found := false
		for _, m := range cmdTestClearedMarks {
			if m == agent.CodexManagerEnv {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("cmdTestClearedMarks missing %s", agent.CodexManagerEnv)
		}
		if strings.Contains(herd.CodexManagerPrompt, "dev agent message --kind question") {
			t.Fatalf("CodexManagerPrompt still advertises --kind question forwarding")
		}
		if !strings.Contains(herd.CodexManagerPrompt, "--kind work --approval <id>") {
			t.Fatalf("CodexManagerPrompt missing --kind work --approval <id> requirement")
		}
	})
}
