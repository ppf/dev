package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/tmux"
	"github.com/spf13/cobra"
)

// The public command keeps this path disabled until the morning and evening rules are ready.
func openManagerMorning(cmd *cobra.Command, c *tmux.Client, kind string, start agent.Start, background, noServe bool, timeout time.Duration) error {
	dir, err := config.ManagerDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := checkManagerStart(kind); err != nil {
		return err
	}
	interactive := !background && hasTerminal()
	if interactive {
		if err := open.RestoreOnce(c, os.Getenv("HOME"), cmd.OutOrStdout()); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(timeout)
	created, ident, err := herd.OpenManagerBackground(c, dir, kind, start)
	if err != nil {
		return err
	}
	var session string
	if created {
		if ident.ID == "" || ident.Created == "" || ident.Pane == "" {
			return inbox.MorningUnavailable(c, time.Now())
		}
		session = ident.ID + "-" + ident.Created
	}
	if _, err := control.AwaitAgent(c, control.RealClock, herd.Manager, max(time.Until(deadline), 0)); err != nil {
		return inbox.MorningUnavailable(c, time.Now())
	}
	if err := agyBossReady(c, herd.Manager, max(time.Until(deadline), 0)); err != nil {
		return inbox.MorningUnavailable(c, time.Now())
	}
	status, err := inbox.ManagerMorning(c, control.RealClock, ident.Pane, session, deadline)
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.ErrOrStderr(), status)
	autoServe(cmd.ErrOrStderr(), noServe)
	if interactive {
		return herd.AttachManager(c, ident)
	}
	if background {
		fmt.Fprintln(cmd.OutOrStdout(), herd.Manager)
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "manager running: dev goto "+herd.Manager)
	}
	return nil
}
