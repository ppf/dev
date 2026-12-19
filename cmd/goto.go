package cmd

import (
	"strconv"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

func newGotoCmd() *cobra.Command {
	var client string
	cmd := &cobra.Command{
		Use:   "goto <n|session>",
		Short: "Switch to the n-th session in sidebar order (prefix+1..9), or to the named session (outside tmux: attach it)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			n, err := strconv.Atoi(args[0])
			if err != nil {
				return sidebar.GotoSession(tmux.New(), args[0], client)
			}
			return sidebar.Goto(tmux.New(), n, client)
		},
	}
	cmd.Flags().StringVar(&client, "client", "", "client tty to switch (default: tmux's current client)")
	return cmd
}

func newNewCmd() *cobra.Command {
	var client string
	cmd := &cobra.Command{
		Use:   "new",
		Short: "Open the project picker in a popup: a project's boss, or with ctrl-o its plain session (prefix+0)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			c := tmux.New()
			if err := refuseCodexManager(c, "dev new"); err != nil {
				return err
			}
			return sidebar.OpenPicker(c, client)
		},
	}
	cmd.Flags().StringVar(&client, "client", "", "client tty to show the popup on (default: tmux's current client)")
	return cmd
}
