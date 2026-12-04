package herd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/tmux"
)

// OptAgent is the session option holding a boss's coordinator agent when it isn't Claude: agent.Codex.
const OptAgent = "@dev_boss_agent"

// codexRules follow coordinatorPrompt for a coordinator on Codex.
const codexRules = `You run on Codex, not Claude Code: where these rules name AskUserQuestion, put the question with dev todo ask; ` +
	`/clear and Claude's hooks don't apply, dev's own hooks bring your list and notes. Each inbox batch carries an id ` +
	`("` + "[dev boss inbox] batch b<n>, ..." + `"). dev may deliver a batch again when it can't tell you got it: a batch whose ` +
	`id you already acted on is done already, so don't act on it again; say so in one line.`

// Kind is the agent boss session's coordinator runs: agent.Codex, or agent.Claude for one without OptAgent.
func Kind(c *tmux.Client, session string) (string, error) {
	out, err := c.Run("show-option", "-qv", "-t", tmux.SessionTarget(session), OptAgent)
	if err != nil {
		return "", err
	}
	if kind := strings.TrimSpace(out); kind != "" {
		return kind, nil
	}
	return agent.Claude, nil
}

// codexArgv is a Codex coordinator's argv in dir with args: its rules from the prompt file as developer_instructions,
// read by sh from a file (20 KB inline outgrows tmux's command size; a -p profile is rewritten by Codex, which lost
// the key in the trial); the workspace-write sandbox with network and writable roots for the repository's git
// directory (worktrees, branches), dev's state and config, and tmux's socket; and the whole environment in its
// shells, so its dev commands see TMUX and TMUX_PANE, and agent.MarkerEnv set there (which a policy's exclude can't
// drop). Any -c makes codex run embedded, without the shared app server, so its hooks get the pane's environment and
// codex queue reaches it.
func codexArgv(c *tmux.Client, dir, prompt string, args ...string) ([]string, error) {
	rules, err := os.ReadFile(prompt)
	if err != nil {
		return nil, err
	}
	value, err := tomlValue(string(rules))
	if err != nil {
		return nil, err
	}
	file, err := writeStateFile("boss-codex", ".toml", value)
	if err != nil {
		return nil, err
	}
	roots, err := codexRoots(c, dir)
	if err != nil {
		return nil, err
	}
	list, err := tomlValue(roots)
	if err != nil {
		return nil, err
	}
	argv := []string{"sh", "-c", `r=$(cat "$0") || exit; exec codex "$@" -c "developer_instructions=$r"`, file}
	argv = append(argv, args...)
	return append(argv, "-s", "workspace-write", "-c", "sandbox_workspace_write.network_access=true",
		"-c", "sandbox_workspace_write.writable_roots="+list, "-c", `shell_environment_policy.inherit="all"`,
		"-c", "shell_environment_policy.set."+agent.MarkerEnv+"="+agent.Codex), nil
}

// codexRoots are the directories outside dir a Codex coordinator writes: the repository's git directory (none outside
// a repository), dev's state and config directories, and tmux's socket directory.
func codexRoots(c *tmux.Client, dir string) ([]string, error) {
	var roots []string
	git := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	git.Env = append(os.Environ(), "LC_ALL=C") // its message read below
	out, err := git.Output()
	switch e, ok := errors.AsType[*exec.ExitError](err); {
	case err == nil:
		roots = append(roots, strings.TrimSpace(string(out)))
	case ok && strings.Contains(string(e.Stderr), "not a git repository"):
	default:
		if ok {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(e.Stderr)))
		}
		return nil, fmt.Errorf("git directory of %s: %w", dir, err)
	}
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	cfg, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	// In start-server's chain: a server with no session yet exits between two commands (exit-empty)
	socket, err := c.RunFromHome("start-server", ";", "display-message", "-p", "#{socket_path}")
	if err != nil {
		return nil, err
	}
	return append(roots, state, filepath.Dir(cfg), filepath.Dir(strings.TrimSpace(socket))), nil
}

// tomlValue is v as a TOML value, for codex -c key=value (which reads a value that isn't TOML as a string).
func tomlValue(v any) (string, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(map[string]any{"v": v}); err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(buf.String()), "v = "), nil
}
