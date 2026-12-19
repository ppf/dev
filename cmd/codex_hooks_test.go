package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

func TestCodexApprovalTrusted(t *testing.T) {
	tmp := t.TempDir()

	// The approval key as Codex writes it in config.toml
	key := "/<session-flags>/config.toml:permission_request:0:0"

	tests := []struct {
		name   string
		config string
		want   bool
	}{
		{
			"trusted",
			`[hooks.state."` + key + `"]
trusted_hash = "` + testCodexApprovalHash + `"
`,
			true,
		},
		{
			"enabled false",
			`[hooks.state."` + key + `"]
enabled = false
trusted_hash = "` + testCodexApprovalHash + `"
`,
			false,
		},
		{
			"another hook's trust",
			`[hooks.state."` + key + `"]
trusted_hash = "sha256:883fcbb9d361d8c333c0c4baaf305c1b8153e84e847c46c92dd67531af3d0178"
`,
			false,
		},
		{
			"empty trusted_hash",
			`[hooks.state."` + key + `"]
trusted_hash = ""
`,
			false,
		},
		{
			"wrong key",
			`[hooks.state."/x/hooks.json:stop:0:0"]
enabled = true
trusted_hash = "` + testCodexApprovalHash + `"
`,
			false,
		},
		{
			"enabled true",
			`[hooks.state."` + key + `"]
enabled = true
trusted_hash = "` + testCodexApprovalHash + `"
`,
			true,
		},
		{
			"missing file",
			"",
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configFile := filepath.Join(tmp, "config.toml")
			if tt.config != "" {
				if err := os.WriteFile(configFile, []byte(tt.config), 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				// Remove file if it exists from a previous iteration
				_ = os.Remove(configFile)
			}

			cfg, err := readCodexConfig(configFile)
			if err != nil {
				t.Fatalf("readCodexConfig: %v", err)
			}

			got := codexApprovalTrusted(cfg, "/usr/local/bin/dev")
			if got != tt.want {
				t.Errorf("codexApprovalTrusted = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCodexApprovalHookEnabled(t *testing.T) {
	const exe = "/usr/local/bin/dev"
	const otherExe = "/opt/new/bin/dev"
	trustedCfg := func(extra string) codexConfig {
		dir := t.TempDir()
		writeTrustedCodexConfig(t, dir, extra)
		cfg, err := readCodexConfig(filepath.Join(dir, "config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	t.Run("switched off: no state file", func(t *testing.T) {
		var warn bytes.Buffer
		if codexApprovalHookEnabled(t.TempDir(), trustedCfg(""), exe, &warn) {
			t.Error("got true, want false when state file missing")
		}
		if warn.Len() != 0 {
			t.Errorf("unexpected warning: %q", warn.String())
		}
	})

	t.Run("trusted and matching flag text", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		if !codexApprovalHookEnabled(state, trustedCfg(""), exe, &warn) {
			t.Error("got false, want true")
		}
		if warn.Len() != 0 {
			t.Errorf("unexpected warning: %q", warn.String())
		}
	})

	t.Run("changed path gives no flag and warns naming command", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		if codexApprovalHookEnabled(state, trustedCfg(""), otherExe, &warn) {
			t.Error("got true, want false when exe path changed")
		}
		if !strings.Contains(warn.String(), "dev serve approvals codex on") {
			t.Errorf("warning = %q, want it to name dev serve approvals codex on", warn.String())
		}
	})

	t.Run("left out when approvals_reviewer is guardian_subagent", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		if codexApprovalHookEnabled(state, trustedCfg("approvals_reviewer = \"guardian_subagent\"\n"), exe, &warn) {
			t.Error("got true, want false with guardian_subagent")
		}
		if warn.Len() != 0 {
			t.Errorf("unexpected warning: %q", warn.String())
		}
	})

	t.Run("left out when approvals_reviewer is auto_review", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		if codexApprovalHookEnabled(state, trustedCfg("approvals_reviewer = \"auto_review\"\n"), exe, &warn) {
			t.Error("got true, want false with auto_review")
		}
		if warn.Len() != 0 {
			t.Errorf("unexpected warning: %q", warn.String())
		}
	})

	t.Run("allowed when approvals_reviewer is user", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		if !codexApprovalHookEnabled(state, trustedCfg("approvals_reviewer = \"user\"\n"), exe, &warn) {
			t.Error("got false, want true with user")
		}
		if warn.Len() != 0 {
			t.Errorf("unexpected warning: %q", warn.String())
		}
	})

	// A state of the dev before recorded the old trust with the new flag
	for name, stored := range map[string]string{"": "", ", its hash recorded": testCodexApprovalHash + "\n"} {
		t.Run("another hook's trust gives no flag and warns"+name, func(t *testing.T) {
			state := t.TempDir()
			if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(otherExe)+"\n"+stored), 0o600); err != nil {
				t.Fatal(err)
			}
			var warn bytes.Buffer
			if codexApprovalHookEnabled(state, trustedCfg(""), otherExe, &warn) {
				t.Error("got true, want false with the trust of another path's hook")
			}
			if !strings.Contains(warn.String(), "dev serve approvals codex on") {
				t.Errorf("warning = %q, want it to name dev serve approvals codex on", warn.String())
			}
		})
	}

	t.Run("left out when config.toml has no trust and warns", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		if codexApprovalHookEnabled(state, codexConfig{}, exe, &warn) {
			t.Error("got true, want false without Codex trust")
		}
		if !strings.Contains(warn.String(), "dev serve approvals codex on") {
			t.Errorf("warning = %q, want it to name dev serve approvals codex on", warn.String())
		}
	})
}

func TestUseCodexApprovalHook(t *testing.T) {
	_, state := setupRulesEnv(t)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	writeTrustedCodexConfig(t, codexHome, "")

	origExe := codexHookExe
	exe := "/usr/local/bin/dev"
	codexHookExe = func() (string, error) { return exe, nil }
	t.Cleanup(func() { codexHookExe = origExe })

	c := shellFake("/bin/sh", codexHome)
	var warn bytes.Buffer
	if useCodexApprovalHook(c, &warn) {
		t.Error("got true before state file exists")
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !useCodexApprovalHook(c, &warn) {
		t.Errorf("got false with matching state file and trusted config, warn=%q", warn.String())
	}
	exe = "/opt/moved/dev"
	if useCodexApprovalHook(c, &warn) {
		t.Error("got true after exe changed")
	}
	if !strings.Contains(warn.String(), "dev serve approvals codex on") {
		t.Errorf("warn = %q, want command name", warn.String())
	}
}

func TestOpenProjectCodexApprovalHook(t *testing.T) {
	_, state := setupRulesEnv(t)
	projectDir := t.TempDir()
	withConfig(t, "[[project]]\nname = \"app\"\npath = \""+projectDir+"\"\nagents = [\"codex\"]\n")

	codexHome := filepath.Join(t.TempDir(), "codex-home")
	writeTrustedCodexConfig(t, codexHome, "")
	t.Setenv("CODEX_HOME", codexHome)

	origExe := codexHookExe
	exe := "/usr/local/bin/dev"
	codexHookExe = func() (string, error) { return exe, nil }
	t.Cleanup(func() { codexHookExe = origExe })

	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runOpen := func(mark func(string) error) string {
		startsDir := filepath.Join(state, "starts")
		_ = os.RemoveAll(startsDir)
		var log strings.Builder
		fake := tmux.NewFake(func(args []string) (string, error) {
			log.WriteString(strings.Join(args, " "))
			log.WriteByte('\n')
			if len(args) > 0 && args[0] == "has-session" {
				return "", exec.Command("false").Run()
			}
			return "/bin/sh\nTERM=screen\nCODEX_HOME=" + codexHome + "\n", nil
		})
		cmd := newRootCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if _, err := openProjectWith(fake, cmd, "app", "", true, false, mark, agent.Codex, "", agent.Start{}); err != nil {
			t.Fatalf("openProjectWith: %v", err)
		}
		matches, err := filepath.Glob(filepath.Join(startsDir, "start-*.sh"))
		if err != nil {
			t.Fatalf("glob start scripts: %v", err)
		}
		for _, m := range matches {
			raw, err := os.ReadFile(m)
			if err != nil {
				t.Fatalf("read start script: %v", err)
			}
			log.Write(raw)
		}
		return log.String()
	}

	// Worker (mark != nil) gets the approval hook flag when enabled and trusted.
	if got := runOpen(func(string) error { return nil }); !strings.Contains(got, "hooks.PermissionRequest=") {
		t.Errorf("worker start script = %q, want hooks.PermissionRequest=", got)
	}

	// Plain session (mark == nil) never gets the approval hook flag.
	if got := runOpen(nil); strings.Contains(got, "hooks.PermissionRequest=") {
		t.Errorf("plain session start script = %q, want no hooks.PermissionRequest=", got)
	}

	// Worker without state file gets no approval hook flag.
	if err := os.Remove(filepath.Join(state, codexApprovalHookFile)); err != nil {
		t.Fatal(err)
	}
	if got := runOpen(func(string) error { return nil }); strings.Contains(got, "hooks.PermissionRequest=") {
		t.Errorf("worker without state file start script = %q, want no hooks.PermissionRequest=", got)
	}
}
