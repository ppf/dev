package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
