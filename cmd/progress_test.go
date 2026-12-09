package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/desktop"
)

func TestAgentProgressDesktop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "claude-desktop")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-prog-1")

	hookDir := filepath.Join(dir, "dev", "desktop")
	if err := os.MkdirAll(hookDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(hookDir, "cli-prog-1.json")
	if err := os.WriteFile(hookPath, []byte(`{"state":"working","since":1,"active":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out, _, err := execute(t, "", "agent", "progress", "--done", "fetched 12; grouped 5", "--now", "drafting reply", "--next", "file remaining", "--count", "12 found, 4 filed", "--of", "4/12")
	if err != nil {
		t.Fatalf("agent progress: %v", err)
	}
	if !strings.Contains(out, "progress updated") {
		t.Errorf("stdout = %q", out)
	}
	h, err := desktop.ReadHook(hookPath)
	if err != nil {
		t.Fatalf("ReadHook: %v", err)
	}
	if h.Progress == nil || h.Progress.Now != "drafting reply" || len(h.Progress.Done) != 2 || h.Progress.Of == nil || *h.Progress.Of != [2]int{4, 12} {
		t.Fatalf("stored progress = %+v", h.Progress)
	}

	out, _, err = execute(t, "", "agent", "progress", "--clear")
	if err != nil {
		t.Fatalf("agent progress --clear: %v", err)
	}
	if !strings.Contains(out, "progress cleared") {
		t.Errorf("clear stdout = %q", out)
	}
	h, err = desktop.ReadHook(hookPath)
	if err != nil {
		t.Fatalf("ReadHook after clear: %v", err)
	}
	if h.Progress != nil {
		t.Errorf("progress after clear = %+v, want nil", h.Progress)
	}
}

func TestAgentProgressErrors(t *testing.T) {
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "")

	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"empty", []string{"agent", "progress"}, "give at least one"},
		{"clear with flag", []string{"agent", "progress", "--clear", "--now", "x"}, "--clear takes no"},
		{"bad of", []string{"agent", "progress", "--of", "13/12"}, "between 0 and 12"},
		{"too many done", []string{"agent", "progress", "--done", "a; b; c; d"}, "at most 3"},
		{"outside tmux", []string{"agent", "progress", "--now", "x"}, "not in a tmux agent pane"},
	} {
		if _, _, err := execute(t, "", tt.args...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
	}
}

func TestAgentCmdRegistersProgressAndStop(t *testing.T) {
	root := newAgentCmd()
	found := map[string]bool{}
	for _, c := range root.Commands() {
		found[c.Name()] = true
	}
	for _, want := range []string{"progress", "stop"} {
		if !found[want] {
			t.Errorf("dev agent missing subcommand %q", want)
		}
	}
}

func TestTodoDoingProgressFlags(t *testing.T) {
	todoEnv(t)
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_CODE_HOST_SESSION_ID", "local_boss")
	t.Setenv("CLAUDECODE", "1")

	if _, _, err := execute(t, "", "todo", "add", "batch triage", "--on", "boss"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, _, err := execute(t, "", "todo", "doing", "1", "--done", "a; b", "--now", "drafting", "--next", "summary", "--count", "4 filed", "--of", "4/12"); err != nil {
		t.Fatalf("doing with progress: %v", err)
	}
	out, _, err := execute(t, "", "todo", "--json")
	if err != nil {
		t.Fatalf("todo --json: %v", err)
	}
	for _, want := range []string{`"progress"`, `"drafting"`, `"4 filed"`, `4,`, `12`, `"a"`, `"b"`, `"summary"`} {
		if !strings.Contains(out, want) {
			t.Errorf("todo --json missing %s:\n%s", want, out)
		}
	}
	if _, _, err := execute(t, "", "todo", "doing", "1", "x", "--now", "y"); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("text + --now: err = %v", err)
	}
	if _, _, err := execute(t, "", "todo", "doing", "1", "--stop", "--of", "1/2"); err == nil || !strings.Contains(err.Error(), "--stop takes no") {
		t.Errorf("--stop + --of: err = %v", err)
	}
	// Single --now flag alone retains structured progress
	if _, _, err := execute(t, "", "todo", "doing", "1", "--now", "drafting only"); err != nil {
		t.Fatalf("doing --now alone: %v", err)
	}
	out, _, err = execute(t, "", "todo", "--json")
	if err != nil {
		t.Fatalf("todo --json after --now: %v", err)
	}
	if !strings.Contains(out, `"progress":`) || !strings.Contains(out, `"drafting only"`) {
		t.Errorf("--now alone dropped structured progress:\n%s", out)
	}
	// Legacy positional text leaves structured progress absent
	if _, _, err := execute(t, "", "todo", "doing", "1", "plain line"); err != nil {
		t.Fatalf("doing positional: %v", err)
	}
	out, _, err = execute(t, "", "todo", "--json")
	if err != nil {
		t.Fatalf("todo --json after positional: %v", err)
	}
	if strings.Contains(out, `"progress":`) {
		t.Errorf("legacy positional doing should not emit progress:\n%s", out)
	}
}

func TestTodoFromFlags(t *testing.T) {
	todoEnv(t)
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_CODE_HOST_SESSION_ID", "local_boss")
	t.Setenv("CLAUDECODE", "1")

	if _, _, err := execute(t, "", "todo", "add", "Evening mails", "--on", "boss"); err != nil {
		t.Fatalf("add batch: %v", err)
	}
	if _, _, err := execute(t, "", "todo", "add", "Invoice", "--no-details"); err != nil {
		t.Fatalf("add existing: %v", err)
	}
	if _, _, err := execute(t, "", "todo", "add", "Firewall window", "--no-details", "--from", "1"); err != nil {
		t.Fatalf("add topic --from: %v", err)
	}
	if _, _, err := execute(t, "", "todo", "add", "--replaces", "2", "--from", "1", "--details", "Stan: +2 mails"); err != nil {
		t.Fatalf("replace --from: %v", err)
	}
	out, _, err := execute(t, "", "todo", "--json")
	if err != nil {
		t.Fatalf("todo --json: %v", err)
	}
	for _, want := range []string{`"from": 1`, `"updated_from": 1`} {
		if !strings.Contains(out, want) {
			t.Errorf("todo --json missing %s:\n%s", want, out)
		}
	}
}
