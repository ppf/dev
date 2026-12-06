package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps the user's projects.toml (its project groups among them) and state (the selector log among it) out
// of the tests: a test that wants one writes its own (withConfig).
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "dev-cmd-config")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", dir); err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state")); err != nil {
		panic(err)
	}
	if err := os.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "claude")); err != nil {
		panic(err)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		panic(err)
	}
	os.Exit(code)
}
