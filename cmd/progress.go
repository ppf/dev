package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/tmux"
)

func newAgentProgressCmd() *cobra.Command {
	var doneList, nextList []string
	var nowText, count, of, on string
	var clear bool
	cmd := &cobra.Command{
		Use:   "progress [--done 'a; b'] [--now '…'] [--next 'a; b'] [--count '…'] [--of n/m] [--clear]",
		Short: "Report short stage-by-stage progress for boards (board-only state, no inbox note)",
		Long: `Report short stage-by-stage progress from a worker's own session (or --on <worker>):
done (at most 3, <= 80 chars each), now (<= 100 chars), next (at most 3, <= 80 chars each),
count (<= 60 chars) and --of <done>/<total> for a progress bar.
Stored on the session (tmux pane option @dev_progress, or a desktop app session's hook file) and
joined to any to do item linked to that session; never sends an inbox note or notification.
A new call replaces the previous progress; --clear removes it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var p progress.Progress
			if clear {
				if len(doneList) > 0 || nowText != "" || len(nextList) > 0 || count != "" || of != "" {
					return errors.New("--clear takes no progress flags")
				}
			} else {
				done, err := progress.SplitList(doneList)
				if err != nil {
					return fmt.Errorf("--done: %w", err)
				}
				next, err := progress.SplitList(nextList)
				if err != nil {
					return fmt.Errorf("--next: %w", err)
				}
				frac, err := progress.ParseOf(of)
				if err != nil {
					return err
				}
				p = progress.Progress{
					Done:  done,
					Now:   nowText,
					Next:  next,
					Count: count,
					Of:    frac,
					At:    time.Now().Unix(),
				}
				if err := progress.Clean(&p); err != nil {
					return err
				}
				if p.Empty() {
					return errors.New("give at least one of --done, --now, --next, --count, --of (or --clear)")
				}
			}
			out := cmd.OutOrStdout()
			pane := os.Getenv("TMUX_PANE")
			if on == "" && pane == "" {
				if !desktop.InApp() {
					return errors.New("not in a tmux agent pane: pass --on <worker>")
				}
				id := os.Getenv("CLAUDE_CODE_SESSION_ID")
				if id == "" {
					return errors.New("no CLAUDE_CODE_SESSION_ID: run it from the worker's own session")
				}
				dir, err := desktop.HookDir()
				if err != nil {
					return err
				}
				var ptr *progress.Progress
				if !clear {
					ptr = &p
				}
				if err := desktop.SetProgress(dir, id, ptr); err != nil {
					return err
				}
				fmt.Fprintln(out, progressSaid("this session", clear))
				return nil
			}
			c := tmux.New()
			if on != "" {
				if err := refuseCodexManager(c, "dev agent progress --on"); err != nil {
					return err
				}
			}
			a, err := control.Resolve(c, cmp.Or(on, pane))
			if err != nil {
				return err
			}
			if clear {
				err = progress.Unset(c, a.Pane)
			} else {
				err = progress.Set(c, a.Pane, p)
			}
			if err == nil {
				fmt.Fprintln(out, progressSaid(a.Session, clear))
			}
			return err
		},
	}
	cmd.Flags().StringArrayVar(&doneList, "done", nil, `completed stages, separated by ";" or repeated (at most 3, each <= 80 chars)`)
	cmd.Flags().StringVar(&nowText, "now", "", "current stage (<= 100 chars)")
	cmd.Flags().StringArrayVar(&nextList, "next", nil, `next stages, separated by ";" or repeated (at most 3, each <= 80 chars)`)
	cmd.Flags().StringVar(&count, "count", "", `short count summary (<= 60 chars, e.g. "12 found, 4 filed")`)
	cmd.Flags().StringVar(&of, "of", "", `progress fraction done/total (e.g. 4/12) for progress bars`)
	cmd.Flags().StringVar(&on, "on", "", "the worker (session name or pane id); default: this agent")
	cmd.Flags().BoolVar(&clear, "clear", false, "clear reported progress")
	return cmd
}

func progressSaid(who string, cleared bool) string {
	if cleared {
		return who + ": progress cleared"
	}
	return who + ": progress updated"
}
