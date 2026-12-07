package cmd

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/tmux"
)

func newNotifyUnansweredCmd() *cobra.Command {
	var h notify.Held
	cmd := &cobra.Command{
		Use:    notify.UnansweredCmd + " <pane> <since>",
		Short:  "Timer of a notification held back for the boss above: send it if the prompt or failure still waits",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			h.Pane, h.Since = args[0], args[1]
			return inbox.NotifyHeld(tmux.New(), control.RealClock, h, os.Getenv("__CFBundleIdentifier"))
		},
	}
	cmd.Flags().StringVar(&h.Failed, "failed", "", "the failure's text (else a decision)")
	cmd.Flags().StringVar(&h.Prompts, "prompts", "", "the pane's prompt count when it was held back")
	cmd.Flags().StringVar(&h.Session, "session", "", "the pane's conversation when it was held back")
	return cmd
}
