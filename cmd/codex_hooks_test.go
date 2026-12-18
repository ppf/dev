package cmd

import (
	"os"
	"path/filepath"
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
