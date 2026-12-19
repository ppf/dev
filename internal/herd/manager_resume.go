package herd

import (
	"os"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// ManagerResume pins the saved coordinator to the restored session and pane IDs.
type ManagerResume struct {
	Session, Coordinator, Previews, Dir, Home, Thread, Saved string
	Start                                                    agent.Start
}

// AdoptCodexManager launches the preflighted manager in its verified shells.
func AdoptCodexManager(c *tmux.Client, r ManagerResume) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	session, coordinator, previews := r.Session, r.Coordinator, r.Previews
	args := append([]string{"resume", r.Thread}, r.Start.CodexArgs()...)
	cmd, err := coordinatorCmd(c, Manager, r.Dir, agent.Codex, &r.Home, args...)
	if err != nil {
		return err
	}
	if err := sidebar.MarkBossStart(c, Manager); err != nil {
		return err
	}
	if err := bind(c, session, exe, coordinator, previews); err != nil {
		return err
	}
	// Keep the launch and owner registration in one queue ahead of the first hook.
	launch := []string{"set-option", "-p", "-t", coordinator, inbox.OptCodexSaved, r.Saved,
		";", "set-option", "-p", "-t", coordinator, inbox.OptCodexHome, r.Home,
		";", "respawn-pane", "-k", "-t", previews, previewsCommand(r.Dir, exe),
		";", "respawn-pane", "-k", "-t", coordinator}
	launch = append(launch, cmd...)
	launch = append(launch, ";", "set-option", "-t", session, OptAgent, agent.Codex,
		";", "set-option", "-t", session, "@project", Manager,
		";", "set-option", "-t", session, OptHerd, "1")
	if set := r.Start.SetOptions(session); set != nil {
		launch = append(launch, ";")
		launch = append(launch, set...)
	}
	_, err = c.Run(launch...)
	return err
}
