package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/ratingbatch"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newTodoDecisionsCmd(boss *string) *cobra.Command {
	var all, unrated, answers, asJSON bool
	var days int
	cmd := &cobra.Command{
		Use:   "decisions [<project>]",
		Short: "Read decision history (settled asks, reasons, overrules, and ratings)",
		Long: `Read recorded decisions from project journals, newest first by timestamp.
Shows each decision's seq, question, options, pick, who decided, the four reason fields (knew, why, basis, unless),
optional basis_ref, type, overrule, and last rating (an overrule counts as a disagreement).
An answer the manager passed on for the user (dev todo answer --via manager) is listed and rated too, until its ask is opened again.
A journal that can't be read here, such as one of another tmux server, is named on stderr when every project is read.
--answers adds the other answers: the user's own, OpenBot's and those taken back. --unrated shows only rows still to rate.
--days <n> limits output to the last n days. --json prints a JSON array including live overrulable status.
The user and the manager may read every project; a boss may read only its own project.
Works with the bot off and the boss closed, and creates no journal.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case *boss != "":
				return errors.New("the project is decisions's argument: leave out --boss")
			case all && len(args) > 0:
				return errors.New("--all reads every project: leave out <project>")
			case days < 0:
				return fmt.Errorf("--days %d: must be 0 or more", days)
			}
			c := todoTmux()
			canReadAll, ownProject, err := decisionsCallerScope(c)
			if err != nil {
				return err
			}
			socket, err := tmuxEnvSocket()
			if err != nil {
				return err
			}
			var projects []string
			switch {
			case all:
				if !canReadAll {
					return errors.New("a boss may read only its own project's decisions")
				}
				projects, err = listJournalProjects(socket, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
			case len(args) == 1:
				project := args[0]
				if !openbot.ValidProjectName(project) {
					return fmt.Errorf("invalid project name %q", project)
				}
				if !canReadAll && project != ownProject {
					return fmt.Errorf("boss-%s may read only project %q, not %q", ownProject, ownProject, project)
				}
				projects = []string{project}
			default:
				if !canReadAll {
					projects = []string{ownProject}
				} else {
					projects, err = listJournalProjects(socket, cmd.ErrOrStderr())
					if err != nil {
						return err
					}
				}
			}

			now := time.Now()
			opts := todo.DecisionReadOptions{
				Days:           days,
				Unrated:        unrated,
				IncludeAnswers: answers,
				BossRunning:    bossRunningCheck(c),
			}
			records := make([]todo.DecisionRecord, 0)
			for _, project := range projects {
				s, err := todo.DecisionStore(project, socket)
				if err != nil {
					return err
				}
				recs, err := s.ReadDecisions(opts, now)
				if err != nil {
					return err
				}
				records = append(records, recs...)
			}
			slices.SortFunc(records, func(a, b todo.DecisionRecord) int {
				return cmp.Or(
					b.At.Compare(a.At),
					cmp.Compare(b.Seq, a.Seq),
					strings.Compare(a.Project, b.Project),
				)
			})
			out := cmd.OutOrStdout()
			if asJSON {
				return printJSON(out, records)
			}
			for i, rec := range records {
				if i > 0 {
					fmt.Fprintln(out)
				}
				printDecisionRecord(out, rec)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "read decisions across all projects on this tmux server")
	cmd.Flags().IntVar(&days, "days", 0, "only include decisions from the last n days (0 = all)")
	cmd.Flags().BoolVar(&unrated, "unrated", false, "only include decisions and passed on answers without a rating or overrule")
	cmd.Flags().BoolVar(&answers, "answers", false, "also include the user's own answers, OpenBot's and those taken back")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print decisions as a JSON array (including live overrulable status)")
	cmd.AddCommand(newTodoDecisionsImportCmd(boss), newTodoDecisionsUndoCmd(boss), newTodoDecisionsBatchCmd(boss))
	return cmd
}

func newTodoDecisionsUndoCmd(boss *string) *cobra.Command {
	var reason string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "undo <batch-id>",
		Short: "Revert all unverified chat ratings from a rating batch, preserving history (user only)",
		Long: `Revert every unverified OpenBot chat rating recorded by <batch-id> in one command.
Appends user "cleared" rows so full history stays intact and items return to unrated, while leaving any
newer personal rating or overrule untouched. Never expires with the batch TTL and safe to repeat.
Refused in agent and bot sessions.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user may undo a rating batch")
			case *boss != "":
				return errors.New("undo takes <batch-id>: leave out --boss")
			}
			batchID, err := ratingbatch.ParseBatchID(args[0])
			if err != nil {
				return err
			}
			st, err := openRatingBatchStore()
			if err != nil {
				return err
			}
			out, err := st.Undo(batchID, reason, time.Now())
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if asJSON {
				return printJSON(w, out)
			}
			fmt.Fprintf(w, "Cofnięto paczkę %s (projekt %s):\n", out.BatchID, out.Project)
			if len(out.Items) == 0 {
				fmt.Fprintln(w, "  (brak zapisanych ocen z czatu dla tej paczki)")
				return nil
			}
			for _, it := range out.Items {
				switch it.Status {
				case todo.ChatUndoUndone:
					fmt.Fprintf(w, "  - %s: cofnięto ocenę z czatu → znów do oceny (historia zachowana)\n", it.Ref)
				case todo.ChatUndoKeptPersonal:
					fmt.Fprintf(w, "  - %s: bez zmian — masz już nowszą ocenę osobistą (osobista wygrywa)\n", it.Ref)
				case todo.ChatUndoAlreadyUndone:
					fmt.Fprintf(w, "  - %s: już cofnięto wcześniej\n", it.Ref)
				default:
					fmt.Fprintf(w, "  - %s: %s\n", it.Ref, cmp.Or(it.Reason, it.Status))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "optional reason stored on the undo rows (<=500 chars)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the undo report as JSON")
	return cmd
}

func newTodoDecisionsBatchCmd(boss *string) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "batch <batch-id>",
		Short: "Inspect a rating batch reconciled against live history (user only)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user inspects rating batches here")
			case *boss != "":
				return errors.New("batch takes <batch-id>: leave out --boss")
			}
			batchID, err := ratingbatch.ParseBatchID(args[0])
			if err != nil {
				return err
			}
			st, err := openRatingBatchStore()
			if err != nil {
				return err
			}
			out, err := st.Status(batchID, "", false, nil, time.Now())
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if asJSON {
				return printJSON(w, out)
			}
			fmt.Fprintf(w, "Batch %s (project %s, by %s, status %s)\n", out.BatchID, out.Project, ratingbatch.SanitizeDisplayLine(out.By), out.Status)
			fmt.Fprintf(w, "  hash: %s\n", out.BatchHash)
			fmt.Fprintf(w, "  created: %s  expires: %s\n", out.CreatedAt.Local().Format("2006-01-02 15:04"), out.ExpiresAt.Local().Format("2006-01-02 15:04"))
			if out.UserReply != "" {
				fmt.Fprintf(w, "  user reply: %q (confirm: %q)\n", out.UserReply, out.ConfirmReply)
			}
			if out.UndoneAt != nil {
				fmt.Fprintf(w, "  undone: %s", out.UndoneAt.Local().Format("2006-01-02 15:04"))
				if out.UndoReason != "" {
					fmt.Fprintf(w, " — %q", out.UndoReason)
				}
				fmt.Fprintln(w)
			}
			for _, it := range out.Items {
				state := "not applied"
				switch {
				case it.Undone:
					state = "undone"
				case it.SupersededByPersonal:
					state = "superseded by personal (" + it.CurrentEffectiveRating + ")"
				case it.InHistory:
					state = "applied (" + cmp.Or(it.CurrentEffectiveRating, it.ProposedVerdict) + ")"
				case it.ApplyStatus != "":
					state = it.ApplyStatus
				}
				fmt.Fprintf(w, "  - %s [%s/%s] %s\n", it.Ref, it.SourceKind, it.Group, state)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the batch status as JSON")
	return cmd
}

// listJournalProjects is todo.ListJournalProjects naming on stderr each journal it leaves out.
func listJournalProjects(socket string, stderr io.Writer) ([]string, error) {
	projects, hidden, err := todo.ListJournalProjects(socket)
	for _, h := range hidden {
		fmt.Fprintf(stderr, "⚠ dev: %s\n", h)
	}
	return projects, err
}

func newTodoDecisionsImportCmd(boss *string) *cobra.Command {
	return &cobra.Command{
		Use:   "import <folder>",
		Short: "Import historical todo copies into this tmux server's decision journals (user only)",
		Long: `Import ticked asks (settled decisions and user answers) from timestamped history copies
(YYYYMMDD-HHMM and YYYYMMDD-HHMMSS subdirectories) into the current tmux server's decision journals.
Skips *.part folders, non-copy files, foreign tmux servers, desktop/t3 lists, and broken files (reported and skipped).
Safe to repeat: deduplicates by identity against existing journal rows and between copies.
Refused in an agent's session.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user imports history copies")
			case *boss != "":
				return errors.New("import reads every project for this tmux server: leave out --boss")
			}
			socket, err := tmuxEnvSocket()
			if err != nil {
				return err
			}
			report, err := todo.ImportHistoryCopies(args[0], socket)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "scanned %d copies: imported %d rows across %d projects (%d already in journal, %d superseded, %d skipped)\n",
				report.CopiesScanned, report.TotalImported(), len(report.Projects), report.TotalDuplicate(), report.TotalSuperseded(), len(report.Skipped))
			for _, p := range report.Projects {
				fmt.Fprintf(out, "  %s: +%d imported", p.Project, p.Imported)
				if p.Superseded > 0 {
					fmt.Fprintf(out, " (%d superseded)", p.Superseded)
				}
				if p.Duplicate > 0 {
					fmt.Fprintf(out, ", %d duplicate", p.Duplicate)
				}
				fmt.Fprintln(out)
			}
			for _, s := range report.Skipped {
				fmt.Fprintf(out, "  skipped %s: %s\n", s.Path, s.Reason)
			}
			return nil
		},
	}
}

func newTodoRateCmd(boss *string) *cobra.Command {
	var whyNot, pick string
	cmd := &cobra.Command{
		Use:   "rate <project> <seq> agree|disagree",
		Short: "Rate a settled decision, or an answer the manager passed on, in a project's journal (user only)",
		Long: `Record a user rating (agree or disagree) for settled decision or passed on answer <seq> in <project>'s journal.
--why-not (at most 500 characters) and --pick (the option you would have chosen) are allowed only with disagree.
The last rating counts; earlier rating rows stay in the journal. Rating changes no item and undoes nothing.
Works after the item left the list, after 24 hours, and with the boss closed. Refused in an agent's session.`,
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user rates decisions")
			case *boss != "":
				return errors.New("the project is rate's first argument: leave out --boss")
			}
			project := args[0]
			if !openbot.ValidProjectName(project) {
				return fmt.Errorf("invalid project name %q", project)
			}
			seq, err := strconv.ParseUint(args[1], 10, 64)
			if err != nil || seq == 0 {
				return fmt.Errorf("decision seq %q: must be a positive integer", args[1])
			}
			verdict := args[2]
			if _, _, err := todo.CheckRating(verdict, whyNot, pick); err != nil {
				return err
			}
			socket, err := tmuxEnvSocket()
			if err != nil {
				return err
			}
			s, err := todo.DecisionStore(project, socket)
			if err != nil {
				return err
			}
			ev, err := s.Rate(seq, verdict, whyNot, pick, "cli", nil, time.Now())
			if errors.As(err, new(todo.StillDone)) {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev todo: %v\n", err)
			} else if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "rated %s:%d %s (seq %d)\n", project, seq, verdict, ev.Seq)
			return err
		},
	}
	cmd.Flags().StringVar(&whyNot, "why-not", "", "with disagree: why you disagreed, one line (<=500 chars)")
	cmd.Flags().StringVar(&pick, "pick", "", "with disagree: the option you would have taken (its label)")
	return cmd
}

func decisionsCallerScope(c *tmux.Client) (canReadAll bool, ownProject string, err error) {
	if !agent.InAgent() {
		return true, "", nil
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return false, "", errors.New("only the user, the manager, or a project's own boss may read decision history")
	}
	self, ok, err := inbox.Coordinator(c, pane)
	if err != nil {
		return false, "", err
	}
	if !ok {
		return false, "", errors.New("only the user, the manager, or a project's own boss may read decision history")
	}
	if self.Name == inbox.Manager {
		return true, "", nil
	}
	if proj, ok := strings.CutPrefix(self.Name, "boss-"); ok && proj != "" {
		return false, proj, nil
	}
	return false, "", errors.New("only the user, the manager, or a project's own boss may read decision history")
}

func bossRunningCheck(c *tmux.Client) func(project string) bool {
	cache := make(map[string]bool)
	return func(project string) bool {
		if v, ok := cache[project]; ok {
			return v
		}
		name := "boss-" + project
		if project == sidebar.Manager {
			name = sidebar.Manager
		}
		v := running(c, name)
		cache[project] = v
		return v
	}
}

func printDecisionRecord(out io.Writer, rec todo.DecisionRecord) {
	meta := rec.Kind
	if rec.Type != "" {
		meta += "/" + rec.Type
	}
	if rec.Superseded {
		meta += ", superseded"
	} else if rec.TakenBack {
		meta += ", taken back"
	}
	who := rec.Who
	if rec.Agent != "" {
		if rec.Model != "" {
			who += fmt.Sprintf(" (%s/%s)", rec.Agent, rec.Model)
		} else {
			who += fmt.Sprintf(" (%s)", rec.Agent)
		}
	}
	if rec.Kind == "answer" && rec.OnBehalfOf != "" {
		who += " for the user"
	}
	itemPart := ""
	if rec.Item != 0 {
		itemPart = fmt.Sprintf(" #%d", rec.Item)
	}
	fmt.Fprintf(out, "%s:%d  %s  [%s]  by %s%s\n", rec.Project, rec.Seq, rec.At.Local().Format("2006-01-02 15:04"), meta, who, itemPart)
	fmt.Fprintf(out, "  Q: %s\n", rec.Question)
	if len(rec.Options) > 0 {
		labels := make([]string, len(rec.Options))
		for i, o := range rec.Options {
			labels[i] = o.Label
			if o.Recommended {
				labels[i] += " (Recommended)"
			}
		}
		fmt.Fprintf(out, "  options: %s\n", strings.Join(labels, " | "))
	}
	fmt.Fprintf(out, "  pick: %s\n", rec.Pick)
	if rec.Knew != "" {
		fmt.Fprintf(out, "  knew: %s\n", rec.Knew)
	}
	if rec.Why != "" {
		fmt.Fprintf(out, "  why: %s\n", rec.Why)
	}
	if rec.Quote != "" {
		fmt.Fprintf(out, "  quote: %s\n", rec.Quote)
	}
	if rec.Basis != "" || rec.BasisRef != nil {
		line := rec.Basis
		if rec.BasisRef != nil {
			ref := fmt.Sprintf("%s:%d", rec.BasisRef.Project, rec.BasisRef.Seq)
			if line != "" {
				line += " (ref: " + ref + ")"
			} else {
				line = "ref: " + ref
			}
		}
		fmt.Fprintf(out, "  basis: %s\n", line)
	}
	if rec.Unless != "" {
		fmt.Fprintf(out, "  unless: %s\n", rec.Unless)
	}
	if rec.Rule != nil {
		fmt.Fprintf(out, "  rule: #%d\n", rec.Rule.ID)
	}
	if rec.Overrule != nil {
		extra := ""
		if rec.Overrule.Reason != "" {
			extra = " — " + rec.Overrule.Reason
		}
		fmt.Fprintf(out, "  overruled: %s%s\n", rec.Overrule.Pick, extra)
	}
	if rec.Rating != nil {
		parts := []string{rec.Rating.Verdict}
		if rec.Rating.Derived {
			parts = append(parts, "(from overrule)")
		}
		if rec.Rating.Unverified {
			parts = append(parts, "("+todo.ChatUnverifiedLabelPL+")")
			if rec.Rating.BatchID != "" {
				parts = append(parts, "batch: "+ratingbatch.SanitizeDisplayLine(rec.Rating.BatchID))
			}
		}
		if rec.Rating.Pick != "" {
			parts = append(parts, "pick: "+ratingbatch.SanitizeDisplayLine(rec.Rating.Pick))
		}
		if rec.Rating.WhyNot != "" {
			parts = append(parts, "why not: "+ratingbatch.SanitizeDisplayLine(rec.Rating.WhyNot))
		}
		fmt.Fprintf(out, "  rating: %s\n", strings.Join(parts, " · "))
	}
}
