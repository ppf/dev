package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

const testCodexApprovalHash = "sha256:7b835ea2b9f377586a6d444297277f78977a215758260047cd493f6ed1c4df3d"

func writeTrustedCodexConfig(t *testing.T, dir, extra string) {
	t.Helper()
	writeTrustedCodexConfigHash(t, dir, extra, testCodexApprovalHash)
}

func writeTrustedCodexConfigHash(t *testing.T, dir, extra, hash string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := extra + `[hooks.state."` + codexApprovalKey + `"]
trusted_hash = "` + hash + `"
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestQuestionCodexFlag(t *testing.T) {
	origExe := codexHookExe
	codexHookExe = func() (string, error) { return "/usr/local/bin/dev", nil }
	t.Cleanup(func() { codexHookExe = origExe })

	var out bytes.Buffer
	cmd := newQuestionCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--codex", "--flag"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("question --codex --flag: %v", err)
	}
	want := shellLine(agent.CodexApprovalHook("/usr/local/bin/dev")) + "\n"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}

	// --flag without --codex is refused
	cmd2 := newQuestionCmd()
	cmd2.SetOut(&bytes.Buffer{})
	cmd2.SetErr(&bytes.Buffer{})
	cmd2.SetArgs([]string{"--flag"})
	if err := cmd2.Execute(); err == nil || !strings.Contains(err.Error(), "--codex") {
		t.Errorf("question --flag without --codex: got %v, want error naming --codex", err)
	}
}

func TestServeApprovalsCodex(t *testing.T) {
	_, state := setupRulesEnv(t)
	withTerminal(t, true)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	t.Setenv("CODEX_HOME", codexHome)

	origExe := codexHookExe
	exe := "/usr/local/bin/dev"
	codexHookExe = func() (string, error) { return exe, nil }
	t.Cleanup(func() { codexHookExe = origExe })

	run := func(args ...string) (string, string, error) {
		var out, errBuf bytes.Buffer
		cmd := newServeApprovalsCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), errBuf.String(), err
	}

	// Off by default
	out, _, err := run("codex")
	if err != nil {
		t.Fatalf("status off: %v", err)
	}
	if !strings.Contains(out, "off") {
		t.Errorf("default status = %q, want off", out)
	}

	// Refused before Codex trusts the hook
	if _, _, err := run("codex", "on"); err == nil || !strings.Contains(err.Error(), "question --codex --flag") {
		t.Errorf("on without trust: err = %v, want error naming dev question --codex --flag", err)
	}

	// Trusted in Codex config.toml -> on writes exact flag text to state dir
	writeTrustedCodexConfig(t, codexHome, "")
	out, _, err = run("codex", "on")
	if err != nil {
		t.Fatalf("on with trust: %v", err)
	}
	if !strings.Contains(out, "on") {
		t.Errorf("on output = %q, want on", out)
	}
	stored, err := os.ReadFile(filepath.Join(state, codexApprovalHookFile))
	if err != nil {
		t.Fatalf("read stored hook: %v", err)
	}
	wantFlag := codexApprovalFlagText(exe)
	gotFlag, gotHash := parseCodexApprovalHookState(stored)
	if gotFlag != wantFlag || gotHash != testCodexApprovalHash {
		t.Errorf("stored = (%q, %q), want (%q, %q)", gotFlag, gotHash, wantFlag, testCodexApprovalHash)
	}

	// Status shows on
	out, _, err = run("codex")
	if err != nil {
		t.Fatalf("status on: %v", err)
	}
	if strings.TrimSpace(out) != "codex approvals hook: on" {
		t.Errorf("status on = %q", out)
	}

	// Changed exe -> status reports flag changed; on refuses while config.toml still holds old hash
	exe = "/opt/other/bin/dev"
	out, _, err = run("codex")
	if err != nil {
		t.Fatalf("status changed: %v", err)
	}
	if !strings.Contains(out, "off") || !strings.Contains(out, "dev serve approvals codex on") {
		t.Errorf("status after exe change = %q, want off + command", out)
	}
	if _, _, err := run("codex", "on"); err == nil || !strings.Contains(err.Error(), "previous hook's trust hash") {
		t.Errorf("on with stale trust hash after exe change: err = %v, want stale trust hash refusal", err)
	}

	// Re-trusted in Codex config.toml with new hash -> on succeeds and auto_review warns
	const newHash = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	writeTrustedCodexConfigHash(t, codexHome, "approvals_reviewer = \"auto_review\"\n", newHash)
	out, errOut, err := run("codex", "on")
	if err != nil {
		t.Fatalf("on with new trust hash: %v", err)
	}
	if !strings.Contains(out, "on") {
		t.Errorf("on output = %q, want on", out)
	}
	if !strings.Contains(errOut, "auto_review") {
		t.Errorf("stderr = %q, want auto_review warning", errOut)
	}
	out, _, err = run("codex")
	if err != nil {
		t.Fatalf("status with auto_review: %v", err)
	}
	if !strings.Contains(out, "off") || !strings.Contains(out, "auto_review") {
		t.Errorf("status with auto_review = %q, want off + auto_review", out)
	}

	// Off removes the state file
	out, _, err = run("codex", "off")
	if err != nil {
		t.Fatalf("off: %v", err)
	}
	if !strings.Contains(out, "off") {
		t.Errorf("off output = %q, want off", out)
	}
	if _, err := os.Stat(filepath.Join(state, codexApprovalHookFile)); !os.IsNotExist(err) {
		t.Errorf("state file still exists after off: %v", err)
	}
}

func TestServeApprovalsCodexGuards(t *testing.T) {
	setupRulesEnv(t)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	t.Setenv("CODEX_HOME", codexHome)
	writeTrustedCodexConfig(t, codexHome, "")

	for _, sub := range []string{"on", "off"} {
		t.Run("outside terminal "+sub, func(t *testing.T) {
			withTerminal(t, false)
			cmd := newServeApprovalsCmd()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"codex", sub})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "terminal") {
				t.Errorf("%s outside terminal: err = %v, want terminal refusal", sub, err)
			}
		})
		t.Run("in agent session "+sub, func(t *testing.T) {
			withTerminal(t, true)
			t.Setenv("DEV_AGENT", "claude")
			cmd := newServeApprovalsCmd()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"codex", sub})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "agent") {
				t.Errorf("%s in agent: err = %v, want agent refusal", sub, err)
			}
		})
	}
}
