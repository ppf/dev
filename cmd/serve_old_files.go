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
	return &cobra.Command{
		Use:   "old-files",
		Short: "List the old files dev serve would remove now, removing nothing",
		Long: `List what the hourly cleanup of dev serve would remove now from design/, results/ and handoff/ in
$XDG_STATE_HOME/dev; this command removes nothing. An entry there goes once nothing in it changed for 30 days, unless
a to-do list, note, inbox, contract, clear status, project memory, last-session file, skill or an entry that stays
names it. While one of those can't be read, nothing goes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			due, err := stateclean.Due(now())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			var total int64
			for _, t := range due {
				total += t.Size
				fmt.Fprintf(out, "%s  %s  unchanged since %s\n", t.Name, fileSize(t.Size), t.Changed.Format(time.DateOnly))
			}
			_, err = fmt.Fprintf(out, "%d to remove, %s\n", len(due), fileSize(total))
			return err
		},
	}
}

// cleanState removes the old files of the state directory (stateclean) now and every interval until ctx ends, saying
// on stderr what went.
func cleanState(ctx context.Context, interval time.Duration, now func() time.Time, stderr io.Writer) {
	prune := func() {
		removed, err := stateclean.Prune(now())
		for _, t := range removed {
			_, _ = fmt.Fprintf(stderr, "dev serve: removed %s (%s), unchanged since %s\n", t.Name, fileSize(t.Size), t.Changed.Format(time.DateOnly))
		}
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "⚠ dev serve: remove old files: %v\n", err)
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
