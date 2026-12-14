package herd

import (
	"os"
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
		file, err := writePrompt("boss-"+project, agent.Codex)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		prompt := string(raw)
		for _, rule := range []string{"dev_memory", "dev memory set", "memory note", "list/show/search/set/context"} {
			if strings.Contains(prompt, rule) != want {
				t.Errorf("%s: want %q present = %t", project, rule, want)
			}
		}
		if strings.Contains(prompt, "Do not save to any shared memory") == want {
			t.Errorf("%s: save instructions do not match server availability", project)
		}
		if !want {
			for _, rule := range []string{"write a one-line record in one file, with no text for people", "dev memory list/show/search/context"} {
				if !strings.Contains(prompt, rule) {
					t.Errorf("%s: missing %q", project, rule)
				}
			}
		}
		cmd, err := coordinatorCmd(c, "boss-"+project, t.TempDir(), agent.Codex, nil)
		if err != nil || strings.Contains(strings.Join(cmd, " "), "mcp_servers.dev_memory=") != want {
			t.Errorf("%s: %q, %v; want save server %t", project, cmd, err, want)
		}
	}
}
