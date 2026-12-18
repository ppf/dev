package inbox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

// TestMain points dev's config and state at a temporary directory: a boss's start hook writes its last-session file there.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "dev-inbox-config-")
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
	for _, k := range agent.ToolMarkers {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		panic(err)
	}
	os.Exit(code)
}
