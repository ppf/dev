package cmd

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
)

func newServeAutoModeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auto-mode",
		Short: "List which paired off-Mac devices may enable Auto Mode from /manager",
		Long: `List paired devices and whether each may enable Auto Mode from /manager.
No pairing gives that right, not even --scope all: dev serve auto-mode on <device> does, off takes it away.
Refused for browsers on a Mac (like dev serve answers), in an agent's session, and outside a terminal.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return listAutoModeDevices(cmd.OutOrStdout()) },
	}
	cmd.AddCommand(newServeAutoModeSetCmd(true), newServeAutoModeSetCmd(false))
	return cmd
}

func newServeAutoModeSetCmd(on bool) *cobra.Command {
	use, short, done := "off <device>", "Take the right to enable Auto Mode from a paired device", "can no longer enable Auto Mode"
	if on {
		use, short, done = "on <device>", "Let a paired off-Mac device enable Auto Mode from /manager", "can now enable Auto Mode"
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
				return errors.New("refused outside a terminal: run dev serve auto-mode in a shell")
			}
			dir, err := authDir()
			if err != nil {
				return err
			}
			if err := serve.SetAutoMode(dir, args[0], on); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), args[0]+" "+done)
			return err
		},
	}
}

func listAutoModeDevices(out io.Writer) error {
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
		if d.AutoMode {
			may = "yes"
		}
		if _, err := fmt.Fprintf(out, "%s  %s  paired %s\n", may, d.Device, d.Paired.Format("2006-01-02 15:04")); err != nil {
			return err
		}
	}
	return nil
}

func pageAutoModeStatus() (auto.Status, error) {
	store, err := auto.Open()
	if err != nil {
		return auto.Status{}, err
	}
	return store.Status(time.Time{})
}

func pageAutoModeAudit(filter string, limit int) (serve.AutoModeAuditResponse, error) {
	store, err := auto.Open()
	if err != nil {
		return serve.AutoModeAuditResponse{}, err
	}
	entries, total, err := store.ReadAudit(filter, limit)
	if err != nil {
		return serve.AutoModeAuditResponse{}, err
	}
	return serve.AutoModeAuditResponse{
		Entries: entries,
		Total:   total,
		Filter:  filter,
	}, nil
}

func pageAutoModeEnable(duration time.Duration, botID string, device *openbot.Device) (auto.Status, error) {
	if device == nil || device.Test || serve.IsMacDevice(device.Label) {
		return auto.Status{}, serve.Refused{Code: http.StatusForbidden, Err: errors.New("enabling Auto Mode from the UI requires a paired off-Mac device")}
	}
	store, err := auto.Open()
	if err != nil {
		return auto.Status{}, err
	}
	if _, err := store.EnableKeepBot(duration, botID, "ui:"+device.Label, time.Time{}); err != nil {
		return auto.Status{}, serve.Refused{Code: http.StatusBadRequest, Err: err}
	}
	return store.Status(time.Time{})
}

func pageAutoModeDisable(device *openbot.Device) (auto.Status, error) {
	store, err := auto.Open()
	if err != nil {
		return auto.Status{}, err
	}
	by := "ui"
	if device != nil && device.Label != "" {
		by = "ui:" + device.Label
	}
	if _, err := store.Disable(by, time.Time{}); err != nil {
		return auto.Status{}, err
	}
	return store.Status(time.Time{})
}
