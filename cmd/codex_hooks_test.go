package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
trusted_hash = "sha256:7b835ea2b9f377586a6d444297277f78977a215758260047cd493f6ed1c4df3d"
`,
			true,
		},
		{
			"enabled false",
			`[hooks.state."` + key + `"]
enabled = false
trusted_hash = "sha256:7b835ea2b9f377586a6d444297277f78977a215758260047cd493f6ed1c4df3d"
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
trusted_hash = "sha256:7b835ea2b9f377586a6d444297277f78977a215758260047cd493f6ed1c4df3d"
`,
			false,
		},
		{
			"enabled true",
			`[hooks.state."` + key + `"]
enabled = true
trusted_hash = "sha256:7b835ea2b9f377586a6d444297277f78977a215758260047cd493f6ed1c4df3d"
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

			got := codexApprovalTrusted(cfg)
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

	t.Run("left out when config.toml has no trust", func(t *testing.T) {
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, codexApprovalHookFile), []byte(codexApprovalFlagText(exe)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var warn bytes.Buffer
		if codexApprovalHookEnabled(state, codexConfig{}, exe, &warn) {
			t.Error("got true, want false without Codex trust")
		}
		if warn.Len() != 0 {
			t.Errorf("unexpected warning: %q", warn.String())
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
