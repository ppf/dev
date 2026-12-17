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
		Short: "List the old files dev serve would move to its trash now and those held there; --restore brings one back",
		Long: `List what the hourly cleanup of dev serve would move now from design/, results/ and handoff/ in
$XDG_STATE_HOME/dev to its trash, .old-files there, and what the trash holds; this command moves nothing. An entry
moves once nothing in it changed for 30 days, unless a to-do list, note, inbox, contract, clear status, project
memory, last-session file, skill or an entry that stays names it or links into it. While one of those can't be read,
nothing moves. An entry goes for good once it waited 7 days and ` + fmt.Sprint(stateclean.Passes) + ` hourly passes in the trash, unchanged
and named by nothing; a change or a mention brings it back.

--restore <dir>/<name> brings an entry back now, to <name>.restored-<date> when its place is taken.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			if restore != "" {
				at, err := stateclean.Restore(restore, now())
				if at != "" { // also when the index then wasn't saved
					fmt.Fprintf(out, "restored %s\n", at)
				}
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
				fmt.Fprintf(out, "%s  %s  in the trash since %s, goes %s at the earliest (%d of %d passes)\n", e.Name, fileSize(e.Size),
					e.Moved.Format(time.DateOnly), e.Moved.Add(stateclean.Hold).Format(time.DateOnly), e.Passes, stateclean.Passes)
			}
			_, err = fmt.Fprintf(out, "%d in the trash, %s\n", len(held), fileSize(total))
			return err
		},
	}
	cmd.Flags().StringVar(&restore, "restore", "", "bring back the trash entry `dir/name`")
	return cmd
}

// cleanState runs a pass of the old files' cleanup (stateclean) now and every interval until ctx ends, saying on
// stderr what it did; only the passes at an interval count toward stateclean.Passes.
func cleanState(ctx context.Context, interval time.Duration, now func() time.Time, stderr io.Writer) {
	prune := func(counted bool) {
		pass, err := stateclean.Prune(now(), counted)
		for _, t := range pass.Moved {
			_, _ = fmt.Fprintf(stderr, "dev serve: moved %s (%s) to the trash, unchanged since %s\n", t.Name, fileSize(t.Size), t.Changed.Format(time.DateOnly))
		}
		for _, t := range pass.Restored {
			_, _ = fmt.Fprintf(stderr, "dev serve: restored %s from the trash\n", t.Name)
		}
		for _, t := range pass.Purged {
			_, _ = fmt.Fprintf(stderr, "dev serve: removed %s (%s) from the trash\n", t.Name, fileSize(t.Size))
		}
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "⚠ dev serve: old files: %v\n", err)
		}
	}
	prune(false)
	repeat(ctx, interval, func() { prune(true) })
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
