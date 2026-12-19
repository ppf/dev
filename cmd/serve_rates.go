package cmd

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/serve"
)

func newServeRatesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rates",
		Short: "List which paired devices may rate or overrule decisions",
		Long: `List the paired devices and whether each may rate decisions/handoffs and overrule decisions.
No pairing gives that right, not even --scope all: dev serve rates on <device> does, off takes it away, at once
and without pairing again. Unlike dev serve answers, browsers on a Mac are allowed. It holds for that one pairing.
With it a device also withdraws a decision rule's approval on /manager, as dev rules withdraw does; approving
a rule stays in a terminal.
Both are refused in an agent's session and outside a terminal: only the user does it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return listRates(cmd.OutOrStdout()) },
	}
	cmd.AddCommand(newServeRatesSetCmd(true), newServeRatesSetCmd(false))
	return cmd
}

func newServeRatesSetCmd(on bool) *cobra.Command {
	use, short, done := "off <device>", "Take the right to rate or overrule decisions from a paired device", "can no longer rate or overrule decisions"
	if on {
		use, short, done = "on <device>", "Let a paired device rate or overrule decisions", "can now rate and overrule decisions"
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
				return errors.New("refused outside a terminal: run dev serve rates in a shell")
			}
			dir, err := authDir()
			if err != nil {
				return err
			}
			if err := serve.SetRates(dir, args[0], on); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), args[0]+" "+done)
			return err
		},
	}
}

func listRates(out io.Writer) error {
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
		if d.Rates {
			may = "yes"
		}
		if _, err := fmt.Fprintf(out, "%s  %s  paired %s\n", may, d.Device, d.Paired.Format("2006-01-02 15:04")); err != nil {
			return err
		}
	}
	return nil
}

func newServeDevicesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "devices",
		Short: "List paired devices and their rights",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return listDevices(cmd.OutOrStdout()) },
	}
}

func listDevices(out io.Writer) error {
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
		if _, err := fmt.Fprintf(out, "%s  answers=%s  questions=%s  rates=%s  paired %s\n", d.Device, yesNo(d.Answers), yesNo(d.Questions), yesNo(d.Rates), d.Paired.Format("2006-01-02 15:04")); err != nil {
			return err
		}
	}
	return nil
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}
