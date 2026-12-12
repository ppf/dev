package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/closelist"
	"github.com/ppf/dev/internal/tmux"
	"github.com/spf13/cobra"
)

func newAgentCloseListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "close-list", Short: "List idle sessions and what would keep them open, without closing or notifying",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := tmux.NewIsolated("default", "")
			if os.Getenv(agent.ProofEnv) == "1" && os.Getenv("TMUX") != "" {
				c = tmux.New()
			}
			rows, err := closelist.List(c, time.Now())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cmd.OutOrStdout(), rows)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "SESSION\tIDLE SINCE\tVERDICT\tREASON")
			for _, r := range rows {
				since := "-"
				if !r.IdleSince.IsZero() {
					since = r.IdleSince.Local().Format("2006-01-02 15:04")
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Session, since, r.Verdict, r.Reason)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON array")
	return cmd
}

func serveCloseList(ctx context.Context, stderr io.Writer) {
	c := tmux.NewIsolated("default", "")
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var failed time.Time
	for {
		// A failed round may not have saved its time: retrying it each minute would repeat its GitHub calls and notes
		if now := time.Now(); now.Sub(failed) >= closelist.Interval {
			if err := closelist.Tick(c, now); err != nil {
				failed = now
				fmt.Fprintln(stderr, "dev serve: close-list:", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
