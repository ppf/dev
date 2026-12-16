package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/memory"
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

// Exercise route guards after preflight. TestManagerFilteredShell covers the root check.
func managerRouteTestRoot() *cobra.Command {
	root := newRootCmd()
	root.PersistentPreRunE = nil
	return root
}

func TestCodexManagerCommandRoutesRefused(t *testing.T) {
	t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
	t.Setenv("DEV_AGENT", agent.Codex)
	t.Setenv("TMUX_PANE", "")

	outsideRole := func(action string) string {
		return "refused in the Codex manager: " + action + " is outside the manager's role"
	}
	// A missing file exposes a skipped CheckSave before writer.Save repeats it.
	missingBody := filepath.Join(t.TempDir(), "missing")
	const noSave = "codex in manager saves no memory"
	routes := []struct {
		name string
		args []string
		want string
	}{
		{"agent start project", []string{"agent", "start", "synth"}, outsideRole("dev agent start")},
		{"agent start with --boss spoof", []string{"agent", "start", "synth", "--boss", "boss-synth"}, outsideRole("dev agent start")},
		{"agent start --from", []string{"agent", "start", "--from", "synth-w1"}, outsideRole("dev agent start")},
		{"agent send-keys", []string{"agent", "send-keys", "boss-synth", "Enter"}, outsideRole("dev agent send-keys")},
		{"boss project", []string{"boss", "synth"}, outsideRole("dev boss")},
		{"boss project background", []string{"boss", "synth", "--background"}, outsideRole("dev boss")},
		{"boss project adopt", []string{"boss", "synth", "--background", "--adopt"}, outsideRole("dev boss")},
		{"boss bare", []string{"boss"}, outsideRole("dev boss")},
		{"boss manager", []string{"boss", "manager"}, outsideRole("dev boss")},
		{"root project launch", []string{"synth"}, outsideRole("dev")},
		{"new picker", []string{"new"}, outsideRole("dev new")},
		{"import-projects", []string{"import-projects"}, outsideRole("dev import-projects")},
		{"agent close with --boss", []string{"agent", "close", "synth-w1", "--boss", "boss-synth"}, outsideRole("dev agent close --boss")},
		// Stop at argument validation if the first guard disappears, before activeCallOwner repeats it.
		{"call before timeout validation", []string{"call", "synth", "--agent", "codex", "--topic", "demo", "--timeout", "0s"}, outsideRole("dev call")},
		{"memory set _global", []string{"memory", "set", "--global", "note", "--body-file", missingBody}, noSave},
		{"memory set manager", []string{"memory", "set", "manager", "note", "--body-file", missingBody}, noSave},
		{"memory set project", []string{"memory", "set", "synth", "note", "--body-file", missingBody}, noSave},
		{"memory rm _global", []string{"memory", "rm", "--global", "note"}, noSave},
		{"memory mcp", []string{"memory", "mcp", "synth", "s1"}, noSave},
		{"memory migrate apply", []string{"memory", "migrate", "--apply"}, outsideRole("dev memory migrate")},
	}

	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			root := managerRouteTestRoot()
			root.SetArgs(tc.args)
			root.SetIn(strings.NewReader(""))
			if err := root.Execute(); err == nil || err.Error() != tc.want {
				t.Fatalf("dev %s: got %v, want %q", strings.Join(tc.args, " "), err, tc.want)
			}
		})
	}

	t.Run("unmarked boss previews need tmux", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "")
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

func TestCodexManagerMemoryReadBoundary(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	devDir := filepath.Join(cfg, "dev")
	memRoot := filepath.Join(devDir, "memory")
	privDir := filepath.Join(t.TempDir(), "privateproject")
	sharedDir := filepath.Join(t.TempDir(), "sharedproj")
	for _, d := range []string{devDir, privDir, sharedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	projectsTOML := "[[project]]\nname = \"privateproject\"\npath = \"" + privDir + "\"\nshare_memory = false\n" +
		"[[project]]\nname = \"sharedproj\"\npath = \"" + sharedDir + "\"\nshare_memory = true\n"
	if err := os.WriteFile(filepath.Join(devDir, "projects.toml"), []byte(projectsTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	seed := []struct {
		scope, id, desc, body string
	}{
		{memory.ManagerScope, "mgr_topic", "manager desc", "MANAGER_SENTINEL"},
		{memory.GlobalScope, "glob_topic", "global desc", "GLOBAL_SENTINEL"},
		{"privateproject", "priv_topic", "private desc", "PRIVATE_SENTINEL"},
		{"sharedproj", "shared_topic", "shared desc", "SHARED_SENTINEL"},
	}
	for _, s := range seed {
		if _, _, err := memory.SetTopic(memRoot, s.scope, memory.Topic{
			ID: s.id, Description: s.desc, Type: "project", Body: s.body,
		}, now); err != nil {
			t.Fatal(err)
		}
	}

	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		// Exercise memory authorization independently of the shell identity gate.
		root := newMemoryCmd()
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args[1:])
		err := root.Execute()
		return out.String(), err
	}

	t.Run("Codex manager refused project memory reads and metadata", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "")

		denied := [][]string{
			{"memory", "list", "privateproject"},
			{"memory", "list", "sharedproj"},
			{"memory", "list", "--all"},
			{"memory", "list", "--all", "--json"},
			{"memory", "show", "privateproject", "priv_topic"},
			{"memory", "show", "privateproject", "priv_topic", "--raw"},
			{"memory", "show", "sharedproj", "shared_topic", "--json"},
			{"memory", "search", "PRIVATE_SENTINEL", "--project", "privateproject"},
			{"memory", "search", "SHARED_SENTINEL", "--project", "sharedproj"},
			{"memory", "search", "PRIVATE_SENTINEL", "--all"},
			{"memory", "context", "privateproject"},
			{"memory", "context", "sharedproj"},
			{"memory", "doctor"},
			{"memory", "doctor", "--project", "privateproject", "--json"},
			{"memory", "migrate"},
			{"memory", "migrate", "--dry-run", "--json"},
			{"memory", "migrate", "--project", "privateproject"},
		}
		for _, args := range denied {
			out, err := run(args...)
			if err == nil {
				t.Errorf("dev %s succeeded in Codex manager (out=%q), want refusal", strings.Join(args, " "), out)
			}
			for _, leak := range []string{"PRIVATE_SENTINEL", "SHARED_SENTINEL", "priv_topic", "shared_topic", "private desc", "shared desc"} {
				if strings.Contains(out, leak) {
					t.Errorf("dev %s leaked %q in output %q", strings.Join(args, " "), leak, out)
				}
			}
		}

		// Default unscoped search in Codex manager must search only manager and _global, never project scopes.
		out, err := run("memory", "search", "PRIVATE_SENTINEL")
		if err != nil {
			t.Fatalf("unscoped search in Codex manager returned error: %v", err)
		}
		if strings.Contains(out, "PRIVATE_SENTINEL") || strings.Contains(out, "privateproject") {
			t.Fatalf("unscoped search leaked privateproject: %q", out)
		}
		out, err = run("memory", "search", "SHARED_SENTINEL")
		if err != nil {
			t.Fatalf("unscoped search for shared sentinel returned error: %v", err)
		}
		if strings.Contains(out, "SHARED_SENTINEL") || strings.Contains(out, "sharedproj") {
			t.Fatalf("unscoped search leaked sharedproj: %q", out)
		}
	})

	t.Run("Codex manager allowed manager and _global reads", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "")

		allowed := []struct {
			args []string
			want string
		}{
			{[]string{"memory", "list", "manager"}, "mgr_topic"},
			{[]string{"memory", "list", "_global"}, "glob_topic"},
			{[]string{"memory", "list", "--global"}, "glob_topic"},
			{[]string{"memory", "show", "manager", "mgr_topic"}, "MANAGER_SENTINEL"},
			{[]string{"memory", "show", "_global", "glob_topic"}, "GLOBAL_SENTINEL"},
			{[]string{"memory", "show", "--global", "glob_topic"}, "GLOBAL_SENTINEL"},
			{[]string{"memory", "search", "MANAGER_SENTINEL"}, "mgr_topic"},
			{[]string{"memory", "search", "GLOBAL_SENTINEL"}, "glob_topic"},
			{[]string{"memory", "search", "MANAGER_SENTINEL", "--project", "manager"}, "mgr_topic"},
			{[]string{"memory", "search", "GLOBAL_SENTINEL", "--project", "_global"}, "glob_topic"},
			{[]string{"memory", "context", "manager"}, "mgr_topic"},
			{[]string{"memory", "context", "_global"}, "glob_topic"},
			{[]string{"memory", "context", "--global"}, "glob_topic"},
		}
		for _, tc := range allowed {
			out, err := run(tc.args...)
			if err != nil {
				t.Errorf("dev %s failed in Codex manager: %v (out=%q)", strings.Join(tc.args, " "), err, out)
				continue
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("dev %s output = %q, want substring %q", strings.Join(tc.args, " "), out, tc.want)
			}
		}

		// Allowed scopes (manager, _global) still work for DEV_AGENT=codex without TMUX_PANE,
		// while project scopes fail closed even if DEV_CODEX_MANAGER is unset.
		t.Setenv(herd.CodexManagerEnv, "")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "")
		if out, err := run("memory", "show", "--global", "glob_topic"); err != nil || !strings.Contains(out, "GLOBAL_SENTINEL") {
			t.Errorf("DEV_AGENT=codex without TMUX_PANE on --global = %q, %v; want GLOBAL_SENTINEL", out, err)
		}
		if out, err := run("memory", "search", "MANAGER_SENTINEL", "--project", "manager"); err != nil || !strings.Contains(out, "mgr_topic") {
			t.Errorf("DEV_AGENT=codex without TMUX_PANE on search --project manager = %q, %v; want mgr_topic", out, err)
		}
		if out, err := run("memory", "search", "GLOBAL_SENTINEL", "--project", "_global"); err != nil || !strings.Contains(out, "glob_topic") {
			t.Errorf("DEV_AGENT=codex without TMUX_PANE on search --project _global = %q, %v; want glob_topic", out, err)
		}
		if out, err := run("memory", "show", "privateproject", "priv_topic"); err == nil || strings.Contains(out, "PRIVATE_SENTINEL") {
			t.Errorf("DEV_AGENT=codex without TMUX_PANE on privateproject = %q, %v; want refusal", out, err)
		}
	})

	t.Run("Codex manager refuses symlinked allowed scopes and symlinked MEMORY.md", func(t *testing.T) {
		symCfg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", symCfg)
		t.Setenv(herd.CodexManagerEnv, "nonce:1:%1:/tmp/s,1,0")
		t.Setenv("DEV_AGENT", agent.Codex)
		t.Setenv("TMUX_PANE", "")

		symMem := filepath.Join(symCfg, "dev", "memory")
		if _, _, err := memory.SetTopic(symMem, "privateproject", memory.Topic{
			ID: "priv_topic", Description: "private desc", Type: "project", Body: "PRIVATE_SENTINEL",
		}, now); err != nil {
			t.Fatal(err)
		}
		// Redirect manager -> privateproject via directory symlink.
		if err := os.Symlink(filepath.Join(symMem, "privateproject"), filepath.Join(symMem, memory.ManagerScope)); err != nil {
			t.Fatal(err)
		}
		// Real _global dir, but MEMORY.md symlinked to privateproject/MEMORY.md.
		globDir := filepath.Join(symMem, memory.GlobalScope)
		if err := os.MkdirAll(globDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(symMem, "privateproject", memory.IndexFile), filepath.Join(globDir, memory.IndexFile)); err != nil {
			t.Fatal(err)
		}

		for _, args := range [][]string{
			{"memory", "list", "manager"},
			{"memory", "show", "manager", "priv_topic"},
			{"memory", "search", "PRIVATE_SENTINEL", "--project", "manager"},
			{"memory", "search", "PRIVATE_SENTINEL"},
			{"memory", "context", "manager"},
			{"memory", "list", "--global"},
			{"memory", "context", "--global"},
			{"memory", "search", "PRIVATE_SENTINEL", "--project", "_global"},
		} {
			out, err := run(args...)
			if err == nil {
				t.Errorf("symlinked allowed scope: dev %s succeeded (out=%q), want refusal", strings.Join(args, " "), out)
			}
			if strings.Contains(out, "PRIVATE_SENTINEL") || strings.Contains(out, "priv_topic") {
				t.Errorf("symlinked allowed scope: dev %s leaked privateproject data: %q", strings.Join(args, " "), out)
			}
		}

		// Real manager dir + symlinked _global dir -> privateproject:
		// `dev memory context manager` must refuse implicit global summary, while `--no-global` succeeds.
		symCfg2 := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", symCfg2)
		symMem2 := filepath.Join(symCfg2, "dev", "memory")
		if _, _, err := memory.SetTopic(symMem2, memory.ManagerScope, memory.Topic{
			ID: "mgr_only", Description: "mgr only desc", Type: "project", Body: "MGR_ONLY_SENTINEL",
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := memory.SetTopic(symMem2, "privateproject", memory.Topic{
			ID: "priv_hidden", Description: "priv hidden desc", Type: "project", Body: "PRIV_HIDDEN_SENTINEL",
		}, now); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(symMem2, "privateproject"), filepath.Join(symMem2, memory.GlobalScope)); err != nil {
			t.Fatal(err)
		}
		if out, err := run("memory", "context", "manager"); err == nil || strings.Contains(out, "Global") || strings.Contains(out, "priv_hidden") {
			t.Errorf("dev memory context manager with symlinked _global = %q, %v; want refusal without global summary", out, err)
		}
		if out, err := run("memory", "context", "manager", "--no-global"); err != nil || !strings.Contains(out, "mgr_only") || strings.Contains(out, "priv_hidden") {
			t.Errorf("dev memory context manager --no-global = %q, %v; want mgr_only without priv_hidden", out, err)
		}
	})

	t.Run("checkManagerShellPolicy rejects marker-stripping Codex configs", func(t *testing.T) {
		codexHome := t.TempDir()
		mgrDir := t.TempDir()

		// Clean config passes.
		if err := checkManagerShellPolicyAt(codexHome, mgrDir); err != nil {
			t.Fatalf("clean config rejected: %v", err)
		}
		// include_only retaining markers, tmux and profile paths passes.
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("[shell_environment_policy]\ninclude_only = [\"PATH\", \"DEV_AGENT\", \"DEV_CODEX_MANAGER\", \"TMUX\", \"TMUX_PANE\", \"CODEX_HOME\", \"HOME\", \"XDG_CONFIG_HOME\", \"XDG_STATE_HOME\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := checkManagerShellPolicyAt(codexHome, mgrDir); err != nil {
			t.Fatalf("valid include_only rejected: %v", err)
		}
		for _, tc := range []struct {
			name string
			toml string
		}{
			{"exclude DEV_AGENT", "[shell_environment_policy]\nexclude = [\"DEV_AGENT\"]\n"},
			{"exclude DEV_CODEX_MANAGER", "[shell_environment_policy]\nexclude = [\"DEV_CODEX_MANAGER\"]\n"},
			{"exclude wildcard DEV_*", "[shell_environment_policy]\nexclude = [\"DEV_*\"]\n"},
			{"exclude all *", "[shell_environment_policy]\nexclude = [\"*\"]\n"},
			{"include_only PATH only", "[shell_environment_policy]\ninclude_only = [\"PATH\"]\n"},
			{"include_only missing DEV_CODEX_MANAGER", "[shell_environment_policy]\ninclude_only = [\"PATH\", \"DEV_AGENT\"]\n"},
			{"include_only missing DEV_AGENT", "[shell_environment_policy]\ninclude_only = [\"PATH\", \"DEV_CODEX_MANAGER\"]\n"},
			{"set DEV_AGENT wrong", "[shell_environment_policy.set]\nDEV_AGENT = \"claude\"\n"},
			{"set DEV_CODEX_MANAGER empty", "[shell_environment_policy.set]\nDEV_CODEX_MANAGER = \"\"\n"},
			{"profile scripts", "[shell_environment_policy]\nexperimental_use_profile=true\n"},
			{"malformed toml", "[shell_environment_policy\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(tc.toml), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := checkManagerShellPolicyAt(codexHome, mgrDir); err == nil {
					t.Fatalf("checkManagerShellPolicyAt(%s) = nil, want refusal", tc.name)
				}
			})
		}

		// Launch-environment CODEX_HOME consistency: unverifiable tmux shell fails closed,
		// and launch shell's CODEX_HOME wins over invoking process's CODEX_HOME.
		t.Run("unverifiable launch shell fails closed", func(t *testing.T) {
			cBad := tmux.NewFake(func([]string) (string, error) { return "", errors.New("tmux unavailable") })
			if _, err := checkManagerShellPolicy(cBad, mgrDir); err == nil {
				t.Fatal("checkManagerShellPolicy with unreachable tmux = nil, want fail-closed error")
			}
		})
		t.Run("launch shell CODEX_HOME overrides caller env", func(t *testing.T) {
			cleanHome := t.TempDir()
			badHome := t.TempDir()
			if err := os.WriteFile(filepath.Join(badHome, "config.toml"), []byte("[shell_environment_policy]\ninclude_only = [\"PATH\"]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_HOME", cleanHome)
			cLaunch := tmux.NewFake(func([]string) (string, error) {
				return "/bin/sh\nCODEX_HOME=" + badHome + "\n", nil
			})
			if _, err := checkManagerShellPolicy(cLaunch, mgrDir); err == nil {
				t.Fatal("checkManagerShellPolicy ignored tmux launch CODEX_HOME config with unsafe include_only")
			}
		})
		t.Run("directory-dependent login shell validated in launch dir and bound to launch", func(t *testing.T) {
			cleanHome := t.TempDir()
			badHome := t.TempDir()
			if err := os.WriteFile(filepath.Join(badHome, "config.toml"), []byte("[shell_environment_policy]\ninclude_only = [\"PATH\"]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			realMgrDir, err := filepath.EvalSymlinks(mgrDir)
			if err != nil {
				t.Fatal(err)
			}
			// Synthetic login shell that selects cleanHome outside mgrDir and badHome inside mgrDir.
			dirShell := filepath.Join(t.TempDir(), "dir-shell.sh")
			script := "#!/bin/sh\n" +
				"case \"$PWD\" in\n" +
				"  " + realMgrDir + ") export CODEX_HOME=" + badHome + " ;;\n" +
				"  *) export CODEX_HOME=" + cleanHome + " ;;\n" +
				"esac\n" +
				"exec /bin/sh -c \"$4\"\n"
			if err := os.WriteFile(dirShell, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			cDirDep := tmux.NewFake(func([]string) (string, error) {
				return dirShell + "\nHOME=" + cleanHome + "\n", nil
			})
			if _, err := checkManagerShellPolicy(cDirDep, mgrDir); err == nil {
				t.Fatal("checkManagerShellPolicy failed to evaluate directory-dependent login shell in mgrDir")
			}

			// When mgrDir selects a clean home, checkManagerShellPolicy returns it and OpenManagerBackgroundWithCodexHome
			// binds CODEX_HOME=<verified> after login-shell init while preserving DEV_CODEX_MANAGER hook nonce.
			goodShell := filepath.Join(t.TempDir(), "good-shell.sh")
			goodScript := "#!/bin/sh\n" +
				"case \"$PWD\" in\n" +
				"  " + realMgrDir + ") export CODEX_HOME=" + cleanHome + " ;;\n" +
				"  *) export CODEX_HOME=" + badHome + " ;;\n" +
				"esac\n" +
				"exec /bin/sh -c \"$4\"\n"
			if err := os.WriteFile(goodShell, []byte(goodScript), 0o700); err != nil {
				t.Fatal(err)
			}
			cGood := tmux.NewFake(func([]string) (string, error) {
				return goodShell + "\nHOME=" + cleanHome + "\n", nil
			})
			verifiedHome, err := checkManagerShellPolicy(cGood, mgrDir)
			if err != nil {
				t.Fatalf("checkManagerShellPolicy(goodShell, mgrDir) = %v, want nil", err)
			}
			realCleanHome, _ := filepath.EvalSymlinks(cleanHome)
			if verifiedHome != realCleanHome {
				t.Fatalf("verifiedHome = %q, want %q", verifiedHome, realCleanHome)
			}
			var capturedNewSession string
			cBind := tmux.NewFake(func(args []string) (string, error) {
				if len(args) == 0 {
					return "", nil
				}
				switch args[0] {
				case "has-session":
					return "", errors.New("can't find session")
				case "start-server", "show-option":
					return "/bin/sh\n", nil
				case "new-session":
					capturedNewSession = strings.Join(args, " ")
					return "", errors.New("stop-after-capture")
				}
				return "", nil
			})
			_, _, _ = herd.OpenManagerBackgroundWithCodexHome(cBind, mgrDir, agent.Codex, &verifiedHome, agent.Start{})
			wantBind := tmux.ShellJoin("env", "CODEX_HOME="+verifiedHome)
			if !strings.Contains(capturedNewSession, wantBind) {
				t.Fatalf("launch command did not bind verified CODEX_HOME (%s) after shell init: %q", wantBind, capturedNewSession)
			}
			if !strings.Contains(capturedNewSession, herd.CodexManagerEnv+"=") {
				t.Fatalf("launch command lost hook nonce %s: %q", herd.CodexManagerEnv, capturedNewSession)
			}
		})

		t.Run("relative CODEX_HOME=.profile rejected before config read or launch (attached and background)", func(t *testing.T) {
			cfgRoot := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", cfgRoot)
			callerCwd := t.TempDir()
			mgrLaunchDir := filepath.Join(cfgRoot, "dev", "manager")
			if err := os.MkdirAll(filepath.Join(callerCwd, ".profile"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(mgrLaunchDir, ".profile"), 0o700); err != nil {
				t.Fatal(err)
			}
			// Clean .profile in caller cwd, unsafe include_only in mgrLaunchDir/.profile.
			if err := os.WriteFile(filepath.Join(mgrLaunchDir, ".profile", "config.toml"), []byte("[shell_environment_policy]\ninclude_only = [\"PATH\"]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(callerCwd)

			cRel := tmux.NewFake(func(args []string) (string, error) {
				if len(args) > 0 && args[0] == "new-session" {
					t.Error("new-session must not be invoked when CODEX_HOME is relative")
				}
				return "/bin/sh\nHOME=" + callerCwd + "\nCODEX_HOME=.profile\n", nil
			})
			if _, err := checkManagerShellPolicy(cRel, mgrLaunchDir); err == nil || !strings.Contains(err.Error(), "absolute") {
				t.Fatalf("checkManagerShellPolicy(CODEX_HOME=.profile) = %v, want absolute-path refusal", err)
			}
			if err := checkManagerShellPolicyAt(".profile", mgrLaunchDir); err == nil || !strings.Contains(err.Error(), "absolute") {
				t.Fatalf("checkManagerShellPolicyAt(.profile) = %v, want absolute-path refusal", err)
			}
			// Both attached (openManager) and background (openManagerBackground) must reject before launch.
			origHasTerm := hasTerminal
			t.Cleanup(func() { hasTerminal = origHasTerm })
			hasTerminal = func() bool { return true }
			if err := openManager(newHerdCmd(), cRel, agent.Codex, agent.Start{}, time.Second); err == nil || !strings.Contains(err.Error(), "absolute") {
				t.Fatalf("attached openManager(CODEX_HOME=.profile) = %v, want absolute-path refusal", err)
			}
			if err := openManagerBackground(newHerdCmd(), cRel, agent.Codex, agent.Start{}, time.Second, false); err == nil || !strings.Contains(err.Error(), "absolute") {
				t.Fatalf("background openManagerBackground(CODEX_HOME=.profile) = %v, want absolute-path refusal", err)
			}

			// Leading-space and whitespace-only CODEX_HOME are nonempty relative paths and must be rejected.
			for _, rawRel := range []string{" /tmp/profile", "   "} {
				cWS := tmux.NewFake(func([]string) (string, error) {
					return "/bin/sh\nHOME=" + callerCwd + "\nCODEX_HOME=" + rawRel + "\n", nil
				})
				if _, err := checkManagerShellPolicy(cWS, mgrLaunchDir); err == nil || !strings.Contains(err.Error(), "absolute") {
					t.Fatalf("checkManagerShellPolicy(CODEX_HOME=%q) = %v, want absolute-path refusal", rawRel, err)
				}
			}

			// Positive control 1: absolute CODEX_HOME (including legitimate trailing space) is preserved and passes.
			absHome := filepath.Join(t.TempDir(), "codex home ")
			if err := os.MkdirAll(absHome, 0o700); err != nil {
				t.Fatal(err)
			}
			realAbsHome, _ := filepath.EvalSymlinks(absHome)
			cAbs := tmux.NewFake(func([]string) (string, error) {
				return "/bin/sh\nHOME=" + callerCwd + "\nCODEX_HOME=" + absHome + "\n", nil
			})
			if got, err := checkManagerShellPolicy(cAbs, mgrLaunchDir); err != nil || got != realAbsHome {
				t.Fatalf("absolute CODEX_HOME control = %q, %v; want %q, nil", got, err, realAbsHome)
			}

			// Positive control 2: default empty CODEX_HOME resolves <HOME>/.codex and passes.
			cDef := tmux.NewFake(func([]string) (string, error) {
				return "/bin/sh\nHOME=" + callerCwd + "\n", nil
			})
			wantDef := filepath.Join(callerCwd, ".codex")
			if got, err := checkManagerShellPolicy(cDef, mgrLaunchDir); err != nil || got != wantDef {
				t.Fatalf("default CODEX_HOME control = %q, %v; want %q, nil", got, err, wantDef)
			}
		})
	})

	t.Run("legitimate user and other roles preserved", func(t *testing.T) {
		t.Setenv(herd.CodexManagerEnv, "")
		t.Setenv("DEV_AGENT", "")
		t.Setenv("TMUX_PANE", "")

		userReads := []struct {
			args []string
			want string
		}{
			{[]string{"memory", "list", "privateproject"}, "priv_topic"},
			{[]string{"memory", "list", "--all"}, "privateproject"},
			{[]string{"memory", "show", "privateproject", "priv_topic"}, "PRIVATE_SENTINEL"},
			{[]string{"memory", "search", "PRIVATE_SENTINEL", "--all"}, "priv_topic"},
			{[]string{"memory", "context", "privateproject"}, "priv_topic"},
			{[]string{"memory", "doctor", "--project", "privateproject"}, "privateproject"},
		}
		for _, tc := range userReads {
			out, err := run(tc.args...)
			if err != nil {
				t.Errorf("user dev %s failed: %v", strings.Join(tc.args, " "), err)
				continue
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("user dev %s output = %q, want substring %q", strings.Join(tc.args, " "), out, tc.want)
			}
		}

		// Non-Codex-manager roles pass checkCodexManagerMemoryRead for project scopes.
		for _, role := range []struct {
			name, pane, marker, row string
		}{
			{"Claude manager", "%1", agent.Claude, "2.1.0\tmanager\t\tcoordinator\t"},
			{"agy manager", "%1", agent.Agy, "agy\tmanager\t\tcoordinator\tagy"},
			{"Codex project boss", "%5", agent.Codex, "codex\tboss-synth\tsynth\tcoordinator\tcodex"},
			{"user shell beside Codex manager", "%2", "", "zsh\tmanager\t\t\tcodex"},
		} {
			t.Run(role.name, func(t *testing.T) {
				t.Setenv("TMUX_PANE", role.pane)
				t.Setenv("DEV_AGENT", role.marker)
				t.Setenv(herd.CodexManagerEnv, "")
				c := tmux.NewFake(func([]string) (string, error) { return role.row + "\n", nil })
				if err := checkCodexManagerMemoryRead(c, "privateproject"); err != nil {
					t.Errorf("%s checkCodexManagerMemoryRead(privateproject) = %v, want nil", role.name, err)
				}
			})
		}
	})
}
