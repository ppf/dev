package cmd

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/stateclean"
)

func newServeOldFilesCmd(now func() time.Time) *cobra.Command {
	var restore string
	cmd := &cobra.Command{
		Use:   "old-files",
		Short: "List the old files dev serve would move to its trash now and those there; --restore brings one back",
		Long: `List what the hourly cleanup of dev serve would move now from design/, results/ and handoff/ in
$XDG_STATE_HOME/dev to its trash, .old-files there, and what the trash holds; the list moves nothing. An entry
moves once nothing in it changed for 30 days, unless a to-do list, note, inbox, contract, clear status, project
memory, last-session file, skill or an entry that stays names it or links into it. While one of those can't be read,
nothing moves. dev never removes a file: empty the trash yourself.

--restore <dir>/<name> brings an entry back now, to <name>.restored-<time> when its place is taken.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			if restore != "" {
				at, err := stateclean.Restore(restore, now())
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(out, "restored %s\n", at)
				return err
			}
			due, err := stateclean.Due(now())
			if err != nil {
				return err
			}
			var total int64
			for _, t := range due {
				total += t.Size
				fmt.Fprintf(out, "%s  %s  unchanged since %s\n", t.Name, fileSize(t.Size), t.Changed.Format(time.DateOnly))
			}
			fmt.Fprintf(out, "%d to move to the trash, %s\n", len(due), fileSize(total))
			held, err := stateclean.Held()
			if err != nil {
				return err
			}
			total = 0
			for _, e := range held {
				total += e.Size
				fmt.Fprintf(out, "%s  %s  in the trash since %s\n", e.Name, fileSize(e.Size), e.Moved.Format(time.DateOnly))
			}
			_, err = fmt.Fprintf(out, "%d in the trash, %s\n", len(held), fileSize(total))
			return err
		},
	}
	cmd.Flags().StringVar(&restore, "restore", "", "bring back the trash entry `dir/name`")
	return cmd
}

// cleanState runs a pass of the old files' cleanup (stateclean) now and every interval until ctx ends, saying on
// stderr what it did; a pass with the wall clock set apart from boot (the time since boot) moves nothing.
func cleanState(ctx context.Context, interval time.Duration, now func() time.Time, boot func() (time.Duration, error), stderr io.Writer) {
	var guard stateclean.Guard
	prune := func() {
		at := now()
		since, err := boot()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "⚠ dev serve: old files stay: time since boot: %v\n", err)
			return
		}
		if off := guard.Off(at, since); off != 0 {
			_, _ = fmt.Fprintf(stderr, "⚠ dev serve: old files stay: the clock moved %s against the time since boot\n", off.Round(time.Minute))
			return
		}
		pass, err := stateclean.Prune(at)
		for _, t := range pass.Moved {
			_, _ = fmt.Fprintf(stderr, "dev serve: moved %s (%s) to the trash, unchanged since %s\n", t.Name, fileSize(t.Size), t.Changed.Format(time.DateOnly))
		}
		for _, t := range pass.Restored {
			_, _ = fmt.Fprintf(stderr, "dev serve: restored %s from the trash\n", t.Name)
		}
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "⚠ dev serve: old files: %v\n", err)
		}
	}
	prune()
	repeat(ctx, interval, prune)
}

// fileSize is n bytes as "512 B", "1.5 KB" or "20.8 MB".
func fileSize(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case n < 1000*1000:
		return fmt.Sprintf("%.1f KB", float64(n)/1e3)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/1e6)
}
