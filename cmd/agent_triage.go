package cmd

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/triage"
)

// triageTmux is the client dev agent triage tells the manager's pane by; a test swaps it.
var triageTmux = tmux.New

// inTriagePane refuses a run outside the manager's coordinator pane.
func inTriagePane() error {
	_, err := managerSelf(triageTmux(), "dev agent triage")
	return err
}

func newAgentTriageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "triage",
		Short: "The manager's batches of uncertain cards from a bot: list, show, give verdicts",
		Long: `A bot (dev bot triage send) hands the manager batches of To Do cards it isn't sure are still needed. The manager
checks each with its boss (dev agent message), then gives a verdict on every card of the batch: nieaktualne (no longer
needed: the bot closes it) or zostaje (still needed: left open). The cards never go on the manager's own list. Runs
only in the manager's coordinator pane.`,
	}
	cmd.AddCommand(newAgentTriageListCmd(), newAgentTriageShowCmd(), newAgentTriageVerdictCmd())
	return cmd
}

func newAgentTriageListCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the batches waiting for verdicts (--all: answered ones too)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := inTriagePane(); err != nil {
				return err
			}
			s, _, err := triageStore(triageTmux())
			if err != nil {
				return err
			}
			batches, err := s.List()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			n := 0
			for _, b := range batches {
				if b.Status != triage.StatusPending && !all {
					continue
				}
				n++
				fmt.Fprintf(out, "%s\t%s\t%d cards\tfrom %s\t%s\n", b.ID, b.Status, len(b.Cards), b.By, time.Unix(b.CreatedAt, 0).Format("2006-01-02 15:04"))
			}
			if n == 0 {
				fmt.Fprintln(out, "no batch waits for verdicts")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "answered batches too")
	return cmd
}

func newAgentTriageShowCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <batch-id>",
		Short: "Show a batch's cards: project, list, number, title, made, due, done when, why the bot isn't sure",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := inTriagePane(); err != nil {
				return err
			}
			s, _, err := triageStore(triageTmux())
			if err != nil {
				return err
			}
			b, err := s.Get(args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(b)
			}
			printBatch(cmd.OutOrStdout(), b)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the batch as JSON")
	return cmd
}

// printBatch prints b for the manager: a head line, then each card and, once answered, its verdict.
func printBatch(out io.Writer, b triage.Batch) {
	fmt.Fprintf(out, "%s from %s, %s, %d cards\n", b.ID, b.By, b.Status, len(b.Cards))
	for i, c := range b.Cards {
		fmt.Fprintf(out, "\n%s %s #%d: %s\n", c.Project, c.List, c.ID, oneLine(c.Title))
		fmt.Fprintf(out, "  made %s · due %s\n", c.CreatedAt, cmp.Or(c.Due, "none"))
		fmt.Fprintf(out, "  done when: %s\n", oneLine(cmp.Or(c.DoneWhen, "not said")))
		fmt.Fprintf(out, "  why unsure: %s\n", oneLine(c.WhyUncertain))
		if i < len(b.Verdicts) {
			v := b.Verdicts[i]
			line := "  verdict: " + v.Verdict
			if v.Note != "" {
				line += " · " + v.Note
			}
			fmt.Fprintln(out, line)
		}
	}
	if b.Status == triage.StatusPending {
		fmt.Fprintf(out, "\nverdicts: dev agent triage verdict %s --input <file|-> with a JSON array, one per card: "+
			`{"list": "<list>", "id": <n>, "verdict": "%s" or "%s", "note": "<optional>"}`+"\n", b.ID, triage.Stale, triage.Keep)
	}
}

func newAgentTriageVerdictCmd() *cobra.Command {
	var input string
	cmd := &cobra.Command{
		Use:   "verdict <batch-id> --input <file|->",
		Short: "Give the verdict on every card of a batch: nieaktualne or zostaje",
		Long: `Record the verdicts of --input, a JSON array with one object per card of the batch: list, id, verdict (nieaktualne or
zostaje) and an optional note (at most 300 characters). Every card needs one, none twice, no other card; the batch is
answered then, and the bot reads the verdicts with dev bot triage get. The same verdicts again change nothing.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := inTriagePane(); err != nil {
				return err
			}
			data, err := readInput(cmd, input)
			if err != nil {
				return err
			}
			verdicts, err := triage.ParseVerdicts(data)
			if err != nil {
				return err
			}
			s, _, err := triageStore(triageTmux())
			if err != nil {
				return err
			}
			b, err := s.Answer(args[0], verdicts, time.Now())
			if err != nil {
				return err
			}
			stale := 0
			for _, v := range b.Verdicts {
				if v.Verdict == triage.Stale {
					stale++
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s answered: %d %s, %d %s\n", b.ID, stale, triage.Stale, len(b.Verdicts)-stale, triage.Keep)
			return nil
		},
	}
	cmd.Flags().StringVar(&input, "input", "", "JSON array of verdicts, a file or - for stdin (required)")
	return cmd
}
