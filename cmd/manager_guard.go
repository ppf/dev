package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
)

// callerIsCodexManager reports whether the caller is the Codex manager, failing closed when a Codex or manager
// caller's tmux pane cannot be verified.
func callerIsCodexManager(c *tmux.Client, action string) (bool, error) {
	if os.Getenv(agent.CodexManagerEnv) != "" {
		return true, nil
	}
	pane := os.Getenv("TMUX_PANE")
	markedCodex := os.Getenv(agent.MarkerEnv) == agent.Codex
	if pane == "" {
		if markedCodex {
			return false, fmt.Errorf("refused in the Codex manager check: %s requires TMUX_PANE to verify non-manager Codex role", action)
		}
		return false, nil
	}
	w, err := inbox.CurrentMemoryWriter(c, pane)
	if err != nil {
		if markedCodex {
			return false, fmt.Errorf("refused in the Codex manager check: cannot verify pane %s for %s: %w", pane, action, err)
		}
		// User or non-Codex caller with no tmux server or a stale pane from another server.
		if tmux.IsNoServer(err) || errors.Is(err, tmux.ErrNoSocket) || strings.Contains(err.Error(), "can't find pane") {
			return false, nil
		}
		if inManager(c, pane) {
			return false, fmt.Errorf("refused in the Codex manager check: cannot verify manager pane %s for %s: %w", pane, action, err)
		}
		return false, nil
	}
	return w.IsCodexManager(), nil
}

// refuseCodexManager refuses action when called from a Codex manager session (or a Codex caller whose tmux pane
// cannot be verified), while preserving user, project boss (Claude/Codex/agy), Claude manager, and agy manager paths.
func refuseCodexManager(c *tmux.Client, action string) error {
	isMgr, err := callerIsCodexManager(c, action)
	if err != nil {
		return err
	}
	if isMgr {
		return fmt.Errorf("refused in the Codex manager: %s is outside the manager's role", action)
	}
	return nil
}

// refuseCodexManagerEnv refuses action only for a confirmed Codex manager (DEV_CODEX_MANAGER set, or DEV_AGENT=codex
// on a pane verified as the Codex manager), so tmux server hooks inheriting DEV_AGENT=codex for other panes keep working.
func refuseCodexManagerEnv(c *tmux.Client, action string) error {
	if os.Getenv(agent.CodexManagerEnv) != "" {
		return fmt.Errorf("refused in the Codex manager: %s is outside the manager's role", action)
	}
	if os.Getenv(agent.MarkerEnv) != agent.Codex {
		return nil
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return nil
	}
	w, err := inbox.CurrentMemoryWriter(c, pane)
	if err == nil && w.IsCodexManager() {
		return fmt.Errorf("refused in the Codex manager: %s is outside the manager's role", action)
	}
	return nil
}

// refuseCodexManagerBot refuses bot commands invoked from a Codex manager (by DEV_CODEX_MANAGER, a Codex manager
// pane, or a pane verification error when marked Codex or inside manager), while preserving OpenBot tests with no pane.
func refuseCodexManagerBot(c *tmux.Client, action string) error {
	if os.Getenv(agent.CodexManagerEnv) != "" {
		return fmt.Errorf("refused in the Codex manager: %s is outside the manager's role", action)
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return nil
	}
	w, err := inbox.CurrentMemoryWriter(c, pane)
	if err != nil {
		if os.Getenv(agent.MarkerEnv) == agent.Codex {
			return fmt.Errorf("refused in the Codex manager: cannot verify caller pane for %s: %w", action, err)
		}
		if !tmux.IsNoServer(err) && !errors.Is(err, tmux.ErrNoSocket) && !strings.Contains(err.Error(), "can't find pane") && inManager(c, pane) {
			return fmt.Errorf("refused in the Codex manager: cannot verify caller pane for %s: %w", action, err)
		}
		return nil
	}
	if w.IsCodexManager() {
		return fmt.Errorf("refused in the Codex manager: %s is outside the manager's role", action)
	}
	return nil
}

// refuseCodexManagerTodoWrite refuses writes to any to-do list other than the manager's own when called from
// a Codex manager session (preventing work injection onto another boss's list without a confirmed hand-on card).
func refuseCodexManagerTodoWrite(c *tmux.Client, targetBoss, action string) error {
	target := strings.TrimSpace(targetBoss)
	if target == "" || strings.EqualFold(target, inbox.Manager) {
		return nil
	}
	return refuseCodexManager(c, action)
}

// verifyApprovalTarget re-checks under the approval lock that pane still belongs to session before pasting.
func verifyApprovalTarget(c *tmux.Client, pane, session string) error {
	out, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		return fmt.Errorf("verifying target pane %s for %s: %w", pane, session, err)
	}
	got := strings.TrimSpace(out)
	if got != session {
		return fmt.Errorf("target pane %s now belongs to %q, not %q: nothing sent", pane, got, session)
	}
	return nil
}

func checkAllowedScopeContained(scope string) error {
	memRoot, err := config.MemoryDir()
	if err != nil {
		return err
	}
	return memory.CheckScopeContained(memRoot, scope)
}

// checkCodexManagerMemoryRead limits Codex manager memory reads to unredirected manager and _global scopes
// while preserving legitimate reads for all other roles.
func checkCodexManagerMemoryRead(c *tmux.Client, scope string) error {
	isAllowedScope := scope == memory.ManagerScope || scope == memory.GlobalScope
	isMgr, err := callerIsCodexManager(c, "dev memory")
	if err != nil {
		if isAllowedScope {
			return checkAllowedScopeContained(scope)
		}
		return err
	}
	if !isMgr {
		return nil
	}
	if !isAllowedScope {
		return fmt.Errorf("refused in the Codex manager: memory scope %q is outside allowed read scopes (%s, %s)", scope, memory.ManagerScope, memory.GlobalScope)
	}
	return checkAllowedScopeContained(scope)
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
