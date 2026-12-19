package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/tmux"
)

// Without a terminal, bare dev boss starts the manager detached in its own folder: never the picker.
func TestBossWithoutTerminalStartsManager(t *testing.T) {
	path := withConfig(t, projectsTOML)
	orig := hasTerminal
	t.Cleanup(func() { hasTerminal = orig })
	hasTerminal = func() bool { return false }
	for _, name := range []string{"boss", "herd"} {
		// No tmux server here: reaching tmux proves it went for the manager
		if _, _, err := execute(t, "", name, "--model", "opus"); !errors.Is(err, tmux.ErrNoSocket) {
			t.Errorf("%s: err = %v, want ErrNoSocket", name, err)
		}
	}
	if info, err := os.Stat(filepath.Join(filepath.Dir(path), "manager")); err != nil || !info.IsDir() {
		t.Errorf("manager folder not made: %v", err)
	}
}

func TestBossProject(t *testing.T) {
	withConfig(t, projectsTOML)
	if _, _, err := execute(t, "", "boss", "app"); !errors.Is(err, tmux.ErrNoSocket) {
		t.Errorf("boss app: err = %v, want ErrNoSocket", err)
	}
	if _, _, err := execute(t, "", "boss", "nope"); err == nil || err.Error() != "project nope not found" {
		t.Errorf("boss nope: err = %v, want project nope not found", err)
	}
}

func TestBossModelChoice(t *testing.T) {
	withConfig(t, `[[project]]
name = "app"
path = "/app"
agents = ["codex"]
boss_effort = "high"
[project.models]
claude = ["opus", "sonnet"]
`)
	if _, _, err := execute(t, "", "boss", "app", "--agent", "codex", "--background"); !errors.Is(err, tmux.ErrNoSocket) {
		t.Errorf("Codex without a model should reach hook checks, got %v", err)
	}
	if _, _, err := execute(t, "", "boss", "app", "--agent", "codex", "--effort", "high"); err == nil || !strings.Contains(err.Error(), "needs --model") {
		t.Errorf("explicit Codex effort without a model: %v", err)
	}
	if _, _, err := execute(t, "", "boss", "app"); err == nil || !strings.Contains(err.Error(), "claude requires --model from the allowed models list (opus, sonnet") {
		t.Errorf("plain Claude boss should require a choice, got %v", err)
	}
	if !strings.Contains(newHerdCmd().Long, "For any project agent with several allowed models, specify --model") {
		t.Error("boss help must explain the choice for every project agent")
	}
}

func TestBossManagerAgentFlags(t *testing.T) {
	withConfig(t, projectsTOML)
	orig := hasTerminal
	t.Cleanup(func() { hasTerminal = orig })
	hasTerminal = func() bool { return false }

	if help := newHerdCmd().Long; strings.Contains(help, "the manager runs on Claude only") {
		t.Errorf("boss --help still claims manager runs on Claude only")
	}

	if _, _, err := execute(t, "", "boss", "--agent", "codex"); err == nil || !strings.Contains(err.Error(), "the manager runs on Claude or agy") {
		t.Errorf("boss --agent codex: err = %v, want Claude-or-agy refusal", err)
	}

	// Without agy hooks, --agent agy is refused before starting tmux, naming all missing events.
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, _, err := execute(t, "", "boss", "--agent", "agy"); err == nil ||
		!strings.Contains(err.Error(), "PreInvocation, Stop, PreToolUse") {
		t.Errorf("boss --agent agy without hooks: err = %v, want missing PreInvocation, Stop, PreToolUse", err)
	}

	// PreInvocation + Stop without PreToolUse is refused naming PreToolUse (required for ask_question relay).
	hooksDir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	partialHooks := `{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}]}}`
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(partialHooks), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "", "boss", "--agent", "agy"); err == nil ||
		!strings.Contains(err.Error(), "hooks for PreToolUse:") {
		t.Errorf("boss --agent agy without PreToolUse: err = %v, want missing PreToolUse", err)
	}

	// PreToolUse matched only to run_command or shell-glob ask_* (regex asks for ask + zero-or-more _)
	// misses ask_question and must be refused.
	for _, narrow := range []string{
		`{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"matcher":"run_command","hooks":[{"command":"dev state --agy working"}]}]}}`,
		`{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"matcher":"run_command","command":"dev state --agy working"}]}}`,
		`{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"matcher":"ask_*","hooks":[{"command":"dev state --agy working"}]}]}}`,
	} {
		if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(narrow), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := execute(t, "", "boss", "--agent", "agy"); err == nil ||
			!strings.Contains(err.Error(), "PreToolUse (matching ask_question)") {
			t.Errorf("boss --agent agy with narrow PreToolUse (%s): err = %v, want missing ask_question matcher", narrow, err)
		}
	}

	// PreToolUse covering ask_question (unmatched, "*", regex union, regex "ask_.*") reaches tmux cleanly.
	for _, valid := range []string{
		`{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"command":"dev state --agy working"}]}}`,
		`{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"matcher":"*","hooks":[{"command":"dev state --agy working"}]}]}}`,
		`{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"matcher":"run_command|ask_question","hooks":[{"command":"dev state --agy working"}]}]}}`,
		`{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}],"PreToolUse":[{"matcher":"ask_.*","hooks":[{"command":"dev state --agy working"}]}]}}`,
	} {
		if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(valid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := execute(t, "", "boss", "--agent", "agy"); !errors.Is(err, tmux.ErrNoSocket) {
			t.Errorf("boss --agent agy with valid PreToolUse (%s): err = %v, want ErrNoSocket", valid, err)
		}
	}
}

func fakeAgentRow(session, pane, cmd, state, stateCmd string) string {
	return tmux.FormatRow(
		session, "1", pane, "/app", "", cmd, state, stateCmd, "", "app", "",
		"$1", "", "1", "", "", "", "", "", "", "", "", "/tmp/tmux-test/default", "100", "", "", "",
	)
}

func TestBossAttachResolvesKindAndSkipsAgyChecks(t *testing.T) {
	withConfig(t, `[[project]]
name = "app"
path = "/app"
agents = ["claude", "codex", "agy"]
[project.models]
claude = ["opus", "sonnet"]
codex = ["gpt-5", "gpt-5-mini"]
agy = ["gemini-3-pro", "gemini-3-flash"]
`)
	p := config.Project{Name: "app", Path: "/app"}
	cmd := &cobra.Command{}
	cmd.SetErr(&bytes.Buffer{})

	// Attaching to an existing Codex boss with --model and omitted --agent resolves kind and skips checkCodexFlags.
	cCodex := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "show-option":
			if args[len(args)-1] == herd.OptAgent {
				return agent.Codex + "\n", nil
			}
		case "list-panes":
			return fakeAgentRow("boss-app", "%1", "codex", "idle", "codex"), nil
		}
		return "", nil
	})
	fresh, err := prepareProjectBoss(cmd, cCodex, p, "/app", "", agent.Start{Model: "gpt-5"}, time.Second)
	if err != nil || fresh != nil {
		t.Fatalf("attach codex with --model gpt-5: fresh=%v err=%v, want nil, nil", fresh, err)
	}

	// Attaching to a running agy boss with a state skips checkAgyModel and agyHooked even without hooks.json.
	t.Setenv("HOME", t.TempDir())
	cAgyRunning := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "list-panes":
			return fakeAgentRow("boss-app", "%1", "agy", "idle", "agy"), nil
		}
		return "", nil
	})
	if fresh, err := prepareProjectBoss(cmd, cAgyRunning, p, "/app", agent.Agy, agent.Start{Model: "gemini-3-pro"}, time.Second); err != nil || fresh != nil {
		t.Fatalf("attach running agy boss: fresh=%v err=%v, want nil, nil", fresh, err)
	}

	// Attaching to an unstated agy boss still checks agyHooked, even when --agent is omitted.
	for _, passKind := range []string{agent.Agy, ""} {
		cAgyUnstated := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "has-session":
				return "", nil
			case "show-option":
				if args[len(args)-1] == herd.OptAgent {
					return agent.Agy + "\n", nil
				}
			case "list-panes":
				return fakeAgentRow("boss-app", "%1", "agy", "", ""), nil
			}
			return "", nil
		})
		if _, err := prepareProjectBoss(cmd, cAgyUnstated, p, "/app", passKind, agent.Start{}, time.Second); err == nil || !strings.Contains(err.Error(), "agy runs no dev state --agy hooks") {
			t.Fatalf("attach unstated agy boss (kind=%q) without hooks: err=%v, want missing hooks error", passKind, err)
		}
	}

	// Failed herd.Kind lookup on an existing session propagates the error instead of falling back to Claude.
	kindErr := errors.New("show-option failed")
	cKindFail := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "show-option":
			if args[len(args)-1] == herd.OptAgent {
				return "", kindErr
			}
		}
		return "", nil
	})
	if _, err := prepareProjectBoss(cmd, cKindFail, p, "/app", "", agent.Start{}, time.Second); !errors.Is(err, kindErr) {
		t.Fatalf("attach with failed herd.Kind lookup: err=%v, want %v", err, kindErr)
	}
}

func TestBossOpenBackgroundAwaitsExistingAgent(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	// Existing session with a coordinator pane still starting: openBackground must call AwaitAgent and time out instead of skipping.
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "show-option":
			if args[len(args)-1] == herd.OptHerd {
				return "1\n", nil
			}
			return "", nil
		case "list-panes":
			if len(args) > 1 && args[1] == "-s" {
				return herd.RoleCoordinator + "\t0\n" + herd.RolePreviews + "\t0\n", nil
			}
			return fakeAgentRow("boss-app", "%1", "zsh", "", ""), nil
		case "capture-pane":
			return "starting...\n", nil
		default:
			return "", nil
		}
	})
	err := openBackground(cmd, c, "app", "/app", "", agent.Start{}, nil, 0, false, false)
	if !errors.Is(err, control.ErrTimeout) {
		t.Fatalf("openBackground existing unready session: err = %v, want control.ErrTimeout", err)
	}

	// Existing session whose coordinator pane was killed or died (remain-on-exit) fails immediately via resolveBoss instead of timing out in AwaitAgent.
	for _, panes := range []string{
		herd.RolePreviews + "\t0\n",
		herd.RoleCoordinator + "\t1\n" + herd.RolePreviews + "\t0\n",
	} {
		cGone := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "has-session":
				return "", nil
			case "show-option":
				switch args[len(args)-1] {
				case herd.OptHerd:
					return "1\n", nil
				case herd.OptAgent:
					return agent.Codex + "\n", nil
				}
				return "", nil
			case "list-panes":
				if len(args) > 1 && args[1] == "-s" {
					return panes, nil
				}
				return fakeAgentRow("boss-app", "%2", "dev", "", ""), nil
			default:
				return "", nil
			}
		})
		err = openBackground(cmd, cGone, "app", "/app", agent.Codex, agent.Start{}, nil, 10*time.Second, false, false)
		if want := "boss-app has no running codex: unless it is still starting, close the session, then run dev boss app --agent codex"; err == nil || err.Error() != want {
			t.Fatalf("openBackground coordinator pane gone (%q): err = %v, want %q", panes, err, want)
		}
	}

	// Existing session whose agent registers on a subsequent poll succeeds and prints the session name.
	var out bytes.Buffer
	cmd.SetOut(&out)
	polls := 0
	cReady := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "show-option":
			if args[len(args)-1] == herd.OptHerd {
				return "1\n", nil
			}
			return "", nil
		case "list-panes":
			if len(args) > 1 && args[1] == "-s" {
				return herd.RoleCoordinator + "\t0\n" + herd.RolePreviews + "\t0\n", nil
			}
			polls++
			if polls == 1 {
				return fakeAgentRow("boss-app", "%1", "zsh", "", ""), nil
			}
			return fakeAgentRow("boss-app", "%1", "claude", "idle", "claude"), nil
		case "display-message":
			return tmux.FormatRow("$1", "100", "boss-app", "1", "", "/tmp/tmux-test/default"), nil
		default:
			return "", nil
		}
	})
	if err := openBackground(cmd, cReady, "app", "/app", "", agent.Start{}, nil, time.Second, false, false); err != nil {
		t.Fatalf("openBackground existing session becoming ready: %v", err)
	}
	if polls < 2 {
		t.Errorf("polls = %d, want >= 2", polls)
	}
	if got := strings.TrimSpace(out.String()); got != "boss-app" {
		t.Errorf("output = %q, want %q", got, "boss-app")
	}
}

func TestCodexBossReadyManagerRetryMessage(t *testing.T) {
	withConfig(t, projectsTOML)
	orig := hasTerminal
	t.Cleanup(func() { hasTerminal = orig })
	hasTerminal = func() bool { return false }

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "show-option":
			if args[len(args)-1] == herd.OptAgent {
				return agent.Codex + "\n", nil
			}
			return "", nil
		case "list-panes":
			return fakeAgentRow(herd.Manager, "%1", "codex", "", ""), nil
		case "capture-pane":
			return "Sign in to Codex\n", nil
		default:
			return "", nil
		}
	})
	err := codexBossReady(c, herd.Manager, 0)
	if err == nil {
		t.Fatal("codexBossReady(manager): got nil, want error")
	}
	if !strings.Contains(err.Error(), "run dev boss again") {
		t.Errorf("codexBossReady(manager) = %q, want %q", err.Error(), "run dev boss again")
	}
	if strings.Contains(err.Error(), "--agent codex") || strings.Contains(err.Error(), "dev boss manager") {
		t.Errorf("codexBossReady(manager) = %q, must not recommend forbidden command", err.Error())
	}
	// The recommended command must pass CLI validation (reaching tmux).
	if _, _, cliErr := execute(t, "", "boss"); !errors.Is(cliErr, tmux.ErrNoSocket) {
		t.Errorf("recommended 'dev boss' rejected by CLI: %v, want ErrNoSocket", cliErr)
	}

	cNoAgent := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "list-panes" {
			return fakeAgentRow(herd.Manager, "%1", "zsh", "", ""), nil
		}
		return "", nil
	})
	if _, err := resolveBoss(cNoAgent, herd.Manager, agent.Codex); err == nil ||
		!strings.Contains(err.Error(), "then run dev boss") || strings.Contains(err.Error(), "--agent codex") {
		t.Errorf("resolveBoss(manager, codex) = %v, want 'then run dev boss' without '--agent codex'", err)
	}
}
