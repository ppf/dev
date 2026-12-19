package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/auto"
)

func newAutoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auto",
		Short: "Control Auto Mode (enable, disable, or inspect status)",
		Long:  "Turn Auto Mode on for a fixed duration from a terminal, turn it off, or inspect its status.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAutoStatus(cmd, false)
		},
	}
	cmd.AddCommand(newAutoOnCmd(), newAutoOffCmd(), newAutoStatusCmd())
	return cmd
}

func newAutoOnCmd() *cobra.Command {
	var forDur, botID string
	cmd := &cobra.Command{
		Use:   "on --for <duration> [--bot <id>]",
		Short: "Enable Auto Mode for a bounded duration (terminal only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user enables Auto Mode (in a shell)")
			case !hasTerminal():
				return errors.New("refused outside a terminal: run dev auto on in a shell")
			}
			if strings.TrimSpace(forDur) == "" {
				return errors.New("--for <duration> is required (e.g. --for 1h)")
			}
			dur, err := time.ParseDuration(strings.TrimSpace(forDur))
			if err != nil || dur <= 0 {
				return fmt.Errorf("invalid --for %q: want a positive duration (e.g. 30m, 2h)", forDur)
			}
			store, err := auto.Open()
			if err != nil {
				return err
			}
			st, err := store.Enable(dur, botID, "terminal", time.Time{})
			if err != nil {
				return err
			}
			botPart := ""
			if st.BotID != "" {
				botPart = " (bot: " + st.BotID + ")"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Auto Mode ON until %s%s\n", st.Until.Local().Format("15:04"), botPart)
			return err
		},
	}
	cmd.Flags().StringVar(&forDur, "for", "", "how long Auto Mode stays enabled (e.g. 30m, 2h; required)")
	cmd.Flags().StringVar(&botID, "bot", "", "optional bot ID allowed to act while Auto Mode is active")
	return cmd
}

func newAutoOffCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "off",
		Short: "Disable Auto Mode immediately and reset the consecutive fuse",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user disables Auto Mode")
			}
			store, err := auto.Open()
			if err != nil {
				return err
			}
			if _, err := store.Disable("terminal", time.Time{}); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Auto Mode OFF")
			return err
		},
	}
}

func newAutoStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status [--json]",
		Short: "Show current Auto Mode status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAutoStatus(cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print status as JSON")
	return cmd
}

func runAutoStatus(cmd *cobra.Command, asJSON bool) error {
	store, err := auto.Open()
	if err != nil {
		return err
	}
	st, err := store.Status(time.Time{})
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(st)
	}
	if !st.Active {
		state := "OFF"
		if st.Enabled && !st.Until.IsZero() {
			state = "OFF (expired at " + st.Until.Local().Format("15:04") + ")"
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Auto Mode: %s (consecutive: %d, escalated: %d)\n", state, st.Consecutive, st.EscalatedCount)
		return err
	}
	botPart := ""
	if st.BotID != "" {
		botPart = " bot=" + st.BotID
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Auto Mode: ON until %s%s (by %s, consecutive: %d, escalated: %d)\n",
		st.Until.Local().Format("15:04"), botPart, st.EnabledBy, st.Consecutive, st.EscalatedCount)
	return err
}

// resetAutoModeOnUserIntervention resets the consecutive fuse and clears escalations for (project, itemID).
// Best-effort so a manual user answer is never blocked by auto-mode state, reporting any error to warn.
func resetAutoModeOnUserIntervention(warn io.Writer, boss string, itemID int) {
	store, err := auto.Open()
	if err != nil {
		reportAutoResetErr(warn, err)
		return
	}
	project := strings.TrimPrefix(boss, "boss-")
	if err := store.RecordUserIntervention(project, itemID, time.Time{}); err != nil {
		reportAutoResetErr(warn, err)
	}
}

func reportAutoResetErr(warn io.Writer, err error) {
	if warn == nil {
		warn = os.Stderr
	}
	fmt.Fprintf(warn, "⚠ dev auto: fuse reset failed: %v\n", err)
}

// resetAutoModeOnUserDialogIntervention resets the shared consecutive fuse and clears dialog escalations on manual reply.
// Always called after answers.log flock is released.
func resetAutoModeOnUserDialogIntervention(session, nonce string) {
	store, err := auto.Open()
	if err != nil {
		return
	}
	_ = store.RecordUserDialogIntervention(session, nonce, time.Now())
}
