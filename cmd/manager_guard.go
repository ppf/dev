package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

// refuseCodexManager refuses action when called from a Codex manager session (or a Codex caller whose tmux pane
// cannot be verified), while preserving user, project boss (Claude/Codex/agy), Claude manager, and agy manager paths.
func refuseCodexManager(c *tmux.Client, action string) error {
	if os.Getenv(agent.CodexManagerEnv) != "" {
		return fmt.Errorf("refused in the Codex manager: %s is outside the manager's role", action)
	}
	pane := os.Getenv("TMUX_PANE")
	markedCodex := os.Getenv(agent.MarkerEnv) == agent.Codex
	if pane == "" {
		if markedCodex {
			return fmt.Errorf("refused in the Codex manager check: %s requires TMUX_PANE to verify non-manager Codex role", action)
		}
		return nil
	}
	w, err := inbox.CurrentMemoryWriter(c, pane)
	if err != nil {
		if markedCodex {
			return fmt.Errorf("refused in the Codex manager check: cannot verify pane %s for %s: %w", pane, action, err)
		}
		// User or non-Codex caller with no tmux server or a stale pane from another server.
		if tmux.IsNoServer(err) || errors.Is(err, tmux.ErrNoSocket) || strings.Contains(err.Error(), "can't find pane") {
			return nil
		}
		if inManager(c, pane) {
			return fmt.Errorf("refused in the Codex manager check: cannot verify manager pane %s for %s: %w", pane, action, err)
		}
		return nil
	}
	if w.IsCodexManager() {
		return fmt.Errorf("refused in the Codex manager: %s is outside the manager's role", action)
	}
	return nil
}

type managerAgentRow struct {
	Session   string `tmux:"session_name"`
	BossAgent string `tmux:"@dev_boss_agent"`
	PaneCmd   string `tmux:"pane_current_command"`
}

// isCodexManagerHandoffPane reports whether the verified manager coordinator pane is running Codex.
// It uses tmux.Display and fails closed on empty, truncated, malformed, or inconsistent manager identity.
func isCodexManagerHandoffPane(c *tmux.Client, pane string) (bool, error) {
	if os.Getenv(agent.CodexManagerEnv) != "" || os.Getenv(agent.MarkerEnv) == agent.Codex {
		return true, nil
	}
	if pane == "" {
		return false, errors.New("checking manager agent kind: missing TMUX_PANE")
	}
	row, err := tmux.Display[managerAgentRow](c, pane)
	if err != nil {
		return false, fmt.Errorf("checking manager agent kind for %s: %w", pane, err)
	}
	if strings.TrimSpace(row.Session) != inbox.Manager {
		return false, fmt.Errorf("checking manager agent kind for %s: expected session %q, got %q", pane, inbox.Manager, strings.TrimSpace(row.Session))
	}
	bossAgent := strings.TrimSpace(row.BossAgent)
	paneCmd := strings.TrimSpace(row.PaneCmd)
	return bossAgent == agent.Codex || agent.CodexCommand(paneCmd), nil
}
