package cmd

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/serve"
)

func newServeAnswersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "answers",
		Short: "List which paired devices may answer permission prompts on /manager",
		Long: `List the paired devices and whether each may answer Claude's permission prompts on /manager, with any option a prompt
has, an OpenCode worker's, and a Codex approval its hook holds there (dev question --codex). No pairing gives that right, not even --scope all: dev serve answers on <device> does, off takes it away, at once
and without pairing again. It holds for that one pairing. Both are refused in an agent's session and outside a terminal:
only the user does it. Every answer from a device with the right is logged in $XDG_STATE_HOME/dev/serve/answers.log.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return listAnswers(cmd.OutOrStdout()) },
	}
	cmd.AddCommand(newServeAnswersSetCmd(true), newServeAnswersSetCmd(false))
	return cmd
}

func newServeAnswersSetCmd(on bool) *cobra.Command {
	use, short, done := "off <device>", "Take the right to answer permission prompts from a paired device", "can no longer answer permission prompts"
	if on {
		use, short, done = "on <device>", "Let a paired device answer permission prompts", "can now answer permission prompts"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user gives or takes this right (in a shell)")
			case !hasTerminal():
				return errors.New("refused outside a terminal: run dev serve answers in a shell")
			}
			dir, err := authDir()
			if err != nil {
				return err
			}
			if err := serve.SetAnswers(dir, args[0], on); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), args[0]+" "+done)
			return err
		},
	}
}

func listAnswers(out io.Writer) error {
	dir, err := authDir()
	if err != nil {
		return err
	}
	devices, err := serve.Devices(dir)
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		_, err = fmt.Fprintln(out, "no paired devices")
		return err
	}
	for _, d := range devices {
		may := "no "
		if d.Answers {
			may = "yes"
		}
		if _, err := fmt.Fprintf(out, "%s  %s  paired %s\n", may, d.Device, d.Paired.Format("2006-01-02 15:04")); err != nil {
			return err
		}
	}
	return nil
}
