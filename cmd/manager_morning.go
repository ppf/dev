package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/tmux"
	"github.com/spf13/cobra"
)

func openManagerMorning(cmd *cobra.Command, c *tmux.Client, kind string, start agent.Start, background, noServe bool, timeout time.Duration) error {
	dir, codexHome, err := prepareManager(cmd, c, kind)
	if err != nil {
		return err
	}
	interactive := !background && hasTerminal()
	if interactive {
		if err := open.RestoreOnce(c, os.Getenv("HOME"), cmd.OutOrStdout()); err != nil {
			return err
		}
	}
	began := time.Now()
	deadline := began.Add(timeout)
	created, ident, err := herd.OpenManagerBackgroundWithCodexHome(c, dir, kind, codexHome, start)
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
	if err := awaitManager(c, began, timeout); err != nil {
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
