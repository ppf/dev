package herd

import (
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

// The boss's Codex launch in vitay carries no save server; another project's does.
func TestCoordinatorCmdCodexSaveServer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) {
		if slices.Contains(args, "default-shell") {
			return "/bin/zsh\n", nil
		}
		return "/sock/dir/default\n", nil
	})
	for project, want := range map[string]bool{"vitay": false, "app": true} {
		cmd, err := coordinatorCmd(c, "boss-"+project, t.TempDir(), agent.Codex, nil)
		if err != nil || strings.Contains(strings.Join(cmd, " "), "mcp_servers.dev_memory=") != want {
			t.Errorf("%s: %q, %v; want save server %t", project, cmd, err, want)
		}
	}
}
