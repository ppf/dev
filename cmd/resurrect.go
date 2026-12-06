package cmd

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/resurrect"
	"github.com/ppf/dev/internal/tmux"
)

func newResurrectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resurrect",
		Short: "tmux-resurrect hooks: save and rebuild dev session state",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return errors.New("usage: dev resurrect save <snapshot>|prune|pre-restore|restore|snapshot|close-last <session>")
		},
	}
	hook := func(use, short string, args cobra.PositionalArgs, run func(c *tmux.Client, args []string) error) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  args,
			RunE: func(_ *cobra.Command, a []string) error {
				return shown(run(tmux.New(), a))
			},
		}
	}
	cmd.AddCommand(
		hook("save <snapshot>", "post-save-layout: write <snapshot>.dev", cobra.ExactArgs(1),
			func(c *tmux.Client, a []string) error { return resurrect.Save(c, a[0]) }),
		hook("prune", "post-save-all: delete .dev files of deleted snapshots", cobra.NoArgs,
			func(c *tmux.Client, _ []string) error { return resurrect.Prune(c) }),
		hook("pre-restore", "pre-restore-all: record the live sessions", cobra.NoArgs,
			func(c *tmux.Client, _ []string) error { return resurrect.PreRestore(c) }),
		hook("restore", "post-restore-all: rebuild @project and sidebars", cobra.NoArgs,
			func(c *tmux.Client, _ []string) error { return resurrect.Restore(c) }),
		hook("snapshot", "after dev closes a session: save a snapshot without it", cobra.NoArgs,
			func(c *tmux.Client, _ []string) error { return resurrect.Snapshot(c) }),
		hook("close-last <session>", "close the server's last session: kill it, save a snapshot without it, let the server exit", cobra.ExactArgs(1),
			func(c *tmux.Client, a []string) error { return closeLast(c, a[0]) }),
	)
	return cmd
}

// closeLast kills session, the server's last one, saves, then turns exit-empty back on (the sidebar turned it off), so
// the server exits. One process, the server's job: a server stopped mid-save ends the save too (Snapshot).
func closeLast(c *tmux.Client, session string) error {
	_, killErr := c.Run("kill-session", "-t", tmux.SessionTarget(session))
	saveErr := resurrect.Snapshot(c)
	// Also after a failure: an empty server would stay up
	_, err := c.Run("set-option", "-g", "exit-empty", "on")
	return errors.Join(killErr, saveErr, err)
}

// shown marks a hook's error as already reported in tmux: printing it too would put hook output in
// front of the user, which bash never did.
func shown(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", open.ErrShown, err)
}
