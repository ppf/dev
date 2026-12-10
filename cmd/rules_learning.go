package cmd

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/todo"
)

func printProposalDetail(out io.Writer, r rules.Rule, p rules.RevisionProposal) {
	fmt.Fprintf(out, "\n--- Proposed revision (%s, inactive until approved) ---\n", sanitizeTerminal(p.Direction))
	fmt.Fprintf(out, "Proposed: %s (by %s)\n", p.ProposedAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(p.ProposedBy))
	if p.DecisionRef != "" {
		fmt.Fprintf(out, "Disagree decision: %s\n", sanitizeTerminal(p.DecisionRef))
	}
	if p.WhyNot != "" {
		fmt.Fprintf(out, "User reason: %s\n", sanitizeTerminal(p.WhyNot))
	}
	if p.Evidence != nil {
		fmt.Fprintf(out, "Evidence: %s\n", sanitizeTerminal(p.Evidence.Breakdown()))
		if len(p.Evidence.Refs) > 0 {
			fmt.Fprintf(out, "Refs: %s\n", sanitizeTerminal(strings.Join(p.Evidence.Refs, ", ")))
		}
	}
	base := cmp.Or(r.ApprovedText, r.Text)
	if diff := rules.Diff(base, p.ProposedText); diff != "" {
		fmt.Fprintln(out, "\n--- Diff ---")
		fmt.Fprint(out, sanitizeTerminal(diff))
	}
}

func newRulesEvidenceCmd() *cobra.Command {
	var project, kind, pick, refsRaw string
	var days int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "evidence",
		Short: "Check 5-in-a-row evidence streak (user answers + 'agree' ratings)",
		Long: `Compute the current unbroken 5-in-a-row evidence streak across project decision journals.
User answers and decisions rated "agree" by the user both count, with a clear breakdown of each.
Unrated decisions do not count; a different pick, overrule, or "disagree" rating resets the streak.
Pass --refs <project:seq,...> to verify a manager-selected set of similar cases.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if days < 0 {
				return fmt.Errorf("--days %d: must be 0 or more", days)
			}
			c := todoTmux()
			canReadAll, ownProject, err := decisionsCallerScope(c)
			if err != nil {
				return err
			}
			if project != "" {
				if !openbot.ValidProjectName(project) {
					return fmt.Errorf("invalid project name %q", project)
				}
				if !canReadAll && project != ownProject {
					return fmt.Errorf("boss-%s may read only project %q, not %q", ownProject, ownProject, project)
				}
			} else if !canReadAll {
				project = ownProject
			}

			var refs []todo.DecisionRef
			if strings.TrimSpace(refsRaw) != "" {
				for _, part := range strings.Split(refsRaw, ",") {
					part = strings.TrimSpace(part)
					if part == "" {
						continue
					}
					ref, err := todo.ParseBasisRef(part)
					if err != nil {
						return fmt.Errorf("--refs: %w", err)
					}
					if !canReadAll && ref.Project != ownProject {
						return fmt.Errorf("--refs: boss-%s may reference only project %q, not %q", ownProject, ownProject, ref.Project)
					}
					refs = append(refs, *ref)
				}
			}

			records, err := readJournalRecordsForProjects(project, refs, days, true)
			if err != nil {
				return err
			}

			opts := todo.StreakOptions{
				Project: project,
				Type:    strings.TrimSpace(kind),
				Pick:    strings.TrimSpace(pick),
			}
			var rep todo.StreakReport
			if len(refs) > 0 {
				rep, err = todo.VerifyEvidenceRefs(records, refs, opts)
				if err != nil {
					return err
				}
			} else {
				rep = todo.EvaluateStreak(records, opts)
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, rep)
			}
			status := fmt.Sprintf("need %d more", max(0, rep.Required-rep.Total))
			if rep.Met {
				status = "MET"
			}
			fmt.Fprintf(out, "Streak: %s [%s]\n", rep.Breakdown(), status)
			if rep.SkippedUnrated > 0 {
				fmt.Fprintf(out, "Skipped unrated decisions: %d\n", rep.SkippedUnrated)
			}
			if rep.LastReset != nil {
				fmt.Fprintf(out, "Last reset: %s:%d (%s at %s)\n",
					sanitizeTerminal(rep.LastReset.Project),
					rep.LastReset.Seq,
					sanitizeTerminal(rep.LastReset.Reason),
					rep.LastReset.At.Local().Format("2006-01-02 15:04"))
			}
			for _, it := range rep.Items {
				fmt.Fprintf(out, "  %s:%d  [%s]  %s  Q: %s -> %s\n",
					sanitizeTerminal(it.Project),
					it.Seq,
					sanitizeTerminal(it.Source),
					it.At.Local().Format("2006-01-02 15:04"),
					sanitizeTerminal(it.Question),
					sanitizeTerminal(it.Pick))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "limit to one project")
	cmd.Flags().StringVar(&kind, "type", "", "limit to one decision type")
	cmd.Flags().StringVar(&pick, "pick", "", `target pick to match (default: the ask's "(Recommended)" option)`)
	cmd.Flags().StringVar(&refsRaw, "refs", "", "comma-separated <project>:<seq> references to verify")
	cmd.Flags().IntVar(&days, "days", 0, "only consider the last n days (0 = all)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newRulesProposeCmd() *cobra.Command {
	var direction, filePath, decisionRaw, whyNot, refsRaw, proposedBy string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "propose <number>",
		Short: "Stage a proposed rule revision (narrowing or broadening) awaiting user approval",
		Long: `Stage an inactive revision proposal for rule <number>. Nothing takes effect until the user
explicitly approves it in a terminal with "dev rules approve <number>".

- --direction narrow: allowed after 1 "disagree" rating or overrule (--decision <project>:<seq>,
  or automatically inferred from a paused rule's disagree decision).
- --direction broaden: requires 5 qualifying cases in a row (user answers + "agree" ratings),
  verified from project journals (--refs <p:seq,...> or journal streak).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			num, err := rules.ParseNumberString(args[0])
			if err != nil {
				return err
			}
			if direction != rules.DirectionNarrow && direction != rules.DirectionBroaden {
				return fmt.Errorf("--direction must be %q or %q", rules.DirectionNarrow, rules.DirectionBroaden)
			}
			if strings.TrimSpace(filePath) == "" {
				return errors.New("--file <path|-> is required")
			}
			var raw []byte
			if filePath == "-" {
				raw, err = io.ReadAll(cmd.InOrStdin())
			} else {
				raw, err = os.ReadFile(filePath)
			}
			if err != nil {
				return fmt.Errorf("read proposed rule file: %w", err)
			}

			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			matches, err := store.Find(num)
			if err != nil {
				return err
			}
			var onDisk []rules.Rule
			for _, m := range matches {
				if m.State != rules.StateDeleted {
					onDisk = append(onDisk, m)
				}
			}
			if len(onDisk) == 0 {
				return fmt.Errorf("rule #%d not found", num)
			}
			if len(onDisk) > 1 {
				return fmt.Errorf("rule #%d is duplicated across scopes", num)
			}
			r := onDisk[0]
			if r.State == rules.StateInvalid {
				return fmt.Errorf("rule #%d (%s) is invalid: %s", r.Number, r.Scope, r.Reason)
			}

			if strings.TrimSpace(proposedBy) == "" {
				if agent.InAgent() {
					proposedBy = "manager"
				} else {
					proposedBy = "cli"
				}
			}

			prop := rules.RevisionProposal{
				Scope:        r.Scope,
				Number:       r.Number,
				Direction:    direction,
				ProposedText: string(raw),
				ProposedBy:   proposedBy,
				WhyNot:       strings.TrimSpace(whyNot),
			}

			switch direction {
			case rules.DirectionNarrow:
				if strings.TrimSpace(decisionRaw) != "" {
					ref, err := todo.ParseBasisRef(decisionRaw)
					if err != nil {
						return fmt.Errorf("--decision: %w", err)
					}
					records, err := readJournalRecordsForProjects(ref.Project, []todo.DecisionRef{*ref}, 0, false)
					if err != nil {
						return err
					}
					var found *todo.DecisionRecord
					for i := range records {
						if records[i].Project == ref.Project && records[i].Seq == ref.Seq {
							found = &records[i]
							break
						}
					}
					if found == nil {
						return fmt.Errorf("--decision %s:%d not found in journal", ref.Project, ref.Seq)
					}
					isDisagree := found.Overrule != nil || (found.Rating != nil && found.Rating.Verdict == "disagree")
					if !isDisagree {
						return fmt.Errorf("--decision %s:%d is not a disagree rating or overrule", ref.Project, ref.Seq)
					}
					if found.Rule != nil && found.Rule.ID != r.Number {
						return fmt.Errorf("--decision %s:%d was settled under rule #%d, not rule #%d", ref.Project, ref.Seq, found.Rule.ID, r.Number)
					}
					prop.DecisionRef = fmt.Sprintf("%s:%d", ref.Project, ref.Seq)
					if prop.WhyNot == "" {
						if found.Rating != nil && found.Rating.WhyNot != "" {
							prop.WhyNot = found.Rating.WhyNot
						} else if found.Overrule != nil && found.Overrule.Reason != "" {
							prop.WhyNot = found.Overrule.Reason
						}
					}
				} else if r.PausedDecision != "" {
					prop.DecisionRef = r.PausedDecision
					if prop.WhyNot == "" {
						prop.WhyNot = r.PausedReason
					}
				} else {
					return errors.New("narrowing requires --decision <project>:<seq> referencing a disagree rating/overrule (or a paused rule)")
				}

			case rules.DirectionBroaden:
				var refs []todo.DecisionRef
				if strings.TrimSpace(refsRaw) != "" {
					for _, part := range strings.Split(refsRaw, ",") {
						part = strings.TrimSpace(part)
						if part == "" {
							continue
						}
						ref, err := todo.ParseBasisRef(part)
						if err != nil {
							return fmt.Errorf("--refs: %w", err)
						}
						refs = append(refs, *ref)
					}
				}
				projFilter := ""
				if r.Scope != rules.AllScope {
					projFilter = r.Scope
				}
				records, err := readJournalRecordsForProjects(projFilter, refs, 0, true)
				if err != nil {
					return err
				}
				opts := todo.StreakOptions{
					Project: projFilter,
					Type:    r.Type,
				}
				var rep todo.StreakReport
				if len(refs) > 0 {
					rep, err = todo.VerifyEvidenceRefs(records, refs, opts)
					if err != nil {
						return err
					}
				} else {
					rep = todo.EvaluateStreak(records, opts)
				}
				if !rep.Met {
					return fmt.Errorf("broadening rule #%d requires %d qualifying cases in a row (have %s)", r.Number, todo.RequiredStreak, rep.Breakdown())
				}
				prop.Evidence = &rules.EvidenceSummary{
					Total:        rep.Total,
					UserAnswers:  rep.UserAnswers,
					AgreeRatings: rep.AgreeRatings,
					Refs:         rep.Refs(),
				}
			}

			saved, err := store.ProposeRevision(prop)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, saved)
			}
			fmt.Fprintf(out, "Staged %s revision proposal for rule #%d (%s).\n", sanitizeTerminal(saved.Direction), saved.Number, sanitizeTerminal(saved.Scope))
			printProposalDetail(out, r, saved)
			fmt.Fprintf(out, "\nInactive until approved by the user in a terminal: dev rules approve %d\n", saved.Number)
			return nil
		},
	}
	cmd.Flags().StringVar(&direction, "direction", "", "revision direction: narrow (1 disagree) or broaden (5 cases)")
	cmd.Flags().StringVar(&filePath, "file", "", "path to proposed rule markdown file (or - for stdin)")
	cmd.Flags().StringVar(&decisionRaw, "decision", "", "for narrow: disagree/overrule decision ref (<project>:<seq>)")
	cmd.Flags().StringVar(&whyNot, "why-not", "", "optional user disagree reason when journal reason is empty")
	cmd.Flags().StringVar(&refsRaw, "refs", "", "for broaden: comma-separated <project>:<seq> evidence refs")
	cmd.Flags().StringVar(&proposedBy, "by", "", "who proposed the revision (default: manager in agent, cli otherwise)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newRulesDiscardCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "discard <number>",
		Short: "Discard a pending revision proposal without activating it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			num, err := rules.ParseNumberString(args[0])
			if err != nil {
				return err
			}
			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			matches, err := store.Find(num)
			if err != nil {
				return err
			}
			var withProp []rules.Rule
			for _, m := range matches {
				if m.Proposal != nil {
					withProp = append(withProp, m)
				}
			}
			if len(withProp) == 0 {
				return fmt.Errorf("no pending proposal for rule #%d", num)
			}
			if len(withProp) > 1 {
				return fmt.Errorf("rule #%d has proposals in multiple scopes", num)
			}
			if err := store.DiscardProposal(withProp[0].Scope, withProp[0].Number); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Discarded pending proposal for rule #%d (%s).\n", withProp[0].Number, sanitizeTerminal(withProp[0].Scope))
			return nil
		},
	}
}

func newRulesKindsCmd() *cobra.Command {
	var project string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "kinds",
		Short: "List custom question kinds and their approval state",
		Long: `List custom question kind definitions from ~/.config/dev/decisions/_kinds/<kind>.md
with each kind's projects, daily cap (5/day), approval state, and name. Agents may read this.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("project") && strings.TrimSpace(project) == "" {
				return errors.New("--project cannot be empty")
			}
			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			list, err := store.ListKinds(project)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, list)
			}
			if len(list) == 0 {
				fmt.Fprintln(out, "No custom kinds found.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "KIND\tSTATE\tPROJECTS\tCAP\tAPPROVED\tNAME")
			for _, k := range list {
				approved := "-"
				if k.ApprovedAt != nil {
					approved = k.ApprovedAt.Local().Format("2006-01-02 15:04")
				}
				projs := strings.Join(k.Projects, ",")
				if projs == "" {
					projs = "-"
				}
				name := sanitizeTerminal(cmp.Or(k.Name, filepath.Base(k.Path), "-"))
				if k.State == rules.StateInvalid && k.Reason != "" {
					name += " (" + sanitizeTerminal(k.Reason) + ")"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d/day\t%s\t%s\n",
					sanitizeTerminal(k.Kind),
					k.State,
					sanitizeTerminal(projs),
					k.MaxPerDay,
					approved,
					name)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "show custom kinds covering this project")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newRulesShowKindCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show-kind <kind>",
		Short: "Show a custom question kind's state, projects, daily cap, text, and diff when changed",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			k, found, err := store.FindKind(args[0])
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("custom kind %q not found", args[0])
			}
			out := cmd.OutOrStdout()
			if asJSON {
				type showKindItem struct {
					rules.Kind
					Diff string `json:"diff,omitempty"`
				}
				d := ""
				if k.State == rules.StateChanged {
					d = rules.Diff(k.ApprovedText, k.Text)
				}
				return writeJSON(out, showKindItem{Kind: k, Diff: d})
			}
			printKindDetail(out, k)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func printKindDetail(out io.Writer, k rules.Kind) {
	fmt.Fprintf(out, "Custom kind: %s\n", sanitizeTerminal(k.Kind))
	if k.State == rules.StateInvalid && k.Reason != "" {
		fmt.Fprintf(out, "State: %s (%s)\n", k.State, sanitizeTerminal(k.Reason))
	} else {
		fmt.Fprintf(out, "State: %s\n", k.State)
	}
	if len(k.Projects) > 0 {
		fmt.Fprintf(out, "Projects: %s\n", sanitizeTerminal(strings.Join(k.Projects, ", ")))
	}
	fmt.Fprintf(out, "Daily cap: %d decisions/day\n", cmp.Or(k.MaxPerDay, rules.MaxDailyCustomKindDecisions))
	if k.ApprovedAt != nil {
		fmt.Fprintf(out, "Approved: %s (via %s)\n", k.ApprovedAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(k.ApprovedVia))
	}
	if k.DisabledAt != nil {
		fmt.Fprintf(out, "Disabled: %s (via %s)\n", k.DisabledAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(k.DisabledVia))
	}
	switch {
	case k.State == rules.StateChanged:
		fmt.Fprintln(out, "\n--- Diff from approved copy ---")
		fmt.Fprint(out, sanitizeTerminal(rules.Diff(k.ApprovedText, k.Text)))
		fmt.Fprintln(out, "\n--- Current text ---")
		writeBlock(out, sanitizeTerminal(k.Text))
	case k.State == rules.StateDeleted:
		fmt.Fprintln(out, "\n--- Last approved text (file deleted on disk) ---")
		writeBlock(out, sanitizeTerminal(k.ApprovedText))
	case k.Text != "":
		fmt.Fprintln(out)
		writeBlock(out, sanitizeTerminal(k.Text))
	}
}

func newRulesApproveKindCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "approve-kind <kind>",
		Short: "Review and approve a custom question kind (user only, requires terminal)",
		Long: `Show custom kind <kind> (full text, or diff from its last approved copy) and ask for
a typed "yes" on an interactive terminal. Approves the exact bytes shown; refuses inside an agent
session and without a terminal.

` + rulesLimitHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user approves a custom kind (in a terminal)")
			}
			if !hasTerminal() {
				return errors.New("refused without a terminal: approving a custom kind requires your typed yes on a terminal")
			}
			kindName := args[0]
			if err := rules.ValidateKindName(kindName); err != nil {
				return err
			}
			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			k, found, err := store.FindKind(kindName)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("custom kind %q not found", kindName)
			}
			if k.State == rules.StateDeleted {
				return fmt.Errorf("custom kind %q file is missing (deleted)", kindName)
			}
			if k.State == rules.StateInvalid {
				return fmt.Errorf("custom kind %q is invalid: %s", kindName, k.Reason)
			}
			out := cmd.OutOrStdout()
			if k.State == rules.StateActive {
				fmt.Fprintf(out, "Custom kind %q is already active.\n", sanitizeTerminal(k.Kind))
				return nil
			}

			fmt.Fprintf(out, "Custom kind %q — %s (projects: %s, cap: %d/day)\n",
				sanitizeTerminal(k.Kind),
				sanitizeTerminal(k.Name),
				sanitizeTerminal(strings.Join(k.Projects, ", ")),
				cmp.Or(k.MaxPerDay, rules.MaxDailyCustomKindDecisions))
			if k.ApprovedText != "" && k.ApprovedText != k.Text {
				fmt.Fprintln(out, "\nChanges from last approved copy:")
				fmt.Fprint(out, sanitizeTerminal(rules.Diff(k.ApprovedText, k.Text)))
			} else {
				fmt.Fprintln(out)
				writeBlock(out, sanitizeTerminal(k.Text))
			}
			fmt.Fprintf(out, "\nType \"yes\" to approve custom kind %q: ", sanitizeTerminal(k.Kind))

			line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if strings.ToLower(strings.TrimSpace(line)) != "yes" {
				return fmt.Errorf("not approved: custom kind %q stays %s", k.Kind, k.State)
			}
			if _, err := store.ApproveKind(k.Kind, k.SHA256, "cli"); err != nil {
				return err
			}
			fmt.Fprintf(out, "Approved custom kind %q.\n", sanitizeTerminal(k.Kind))
			return nil
		},
	}
}

func newRulesDisableKindCmd() *cobra.Command {
	var days int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "disable-kind <kind>",
		Short: "Disable a custom kind, stop all its rules, and list its recent decisions (user only)",
		Long: `Disable custom kind <kind> without prompting. Immediately pauses all active rules of that
kind and lists recent decisions made under it for user review. Completed work is not undone;
re-enabling requires fresh user approval in a terminal. Refused inside an agent session.

` + rulesLimitHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user disables a custom kind")
			}
			if days < 0 {
				return fmt.Errorf("--days %d: must be 0 or more", days)
			}
			kindName := args[0]
			if err := rules.ValidateKindName(kindName); err != nil {
				return err
			}
			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			krec, stopped, err := store.DisableKind(kindName, "cli")
			if err != nil {
				return err
			}

			// List recent decisions made under this custom kind across project journals for review.
			allDecisions, derr := readJournalRecordsForProjects("", nil, days, false)
			if derr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not list recent decisions for %q: %v\n", kindName, derr)
			}
			var kindDecisions []todo.DecisionRecord
			for _, rec := range allDecisions {
				if rec.Type == kindName {
					kindDecisions = append(kindDecisions, rec)
				}
			}

			out := cmd.OutOrStdout()
			if asJSON {
				type disableResult struct {
					Kind            string                `json:"kind"`
					DisabledAt      time.Time             `json:"disabled_at"`
					StoppedRules    []rules.Rule          `json:"stopped_rules"`
					RecentDecisions []todo.DecisionRecord `json:"recent_decisions"`
				}
				return writeJSON(out, disableResult{
					Kind:            krec.Kind,
					DisabledAt:      krec.At,
					StoppedRules:    stopped,
					RecentDecisions: kindDecisions,
				})
			}

			fmt.Fprintf(out, "Disabled custom kind %q. Re-enabling requires fresh approval (dev rules approve-kind %s).\n",
				sanitizeTerminal(kindName), sanitizeTerminal(kindName))
			if len(stopped) == 0 {
				fmt.Fprintln(out, "Stopped rules: none (no active rules of this kind).")
			} else {
				labels := make([]string, len(stopped))
				for i, r := range stopped {
					labels[i] = fmt.Sprintf("#%d (%s)", r.Number, sanitizeTerminal(r.Scope))
				}
				fmt.Fprintf(out, "Stopped rules (%d): %s\n", len(stopped), strings.Join(labels, ", "))
			}
			if len(kindDecisions) == 0 {
				fmt.Fprintln(out, "Recent decisions to review: none.")
				return nil
			}
			fmt.Fprintf(out, "Recent decisions to review (%d):\n", len(kindDecisions))
			for _, rec := range kindDecisions {
				fmt.Fprintf(out, "  %s:%d  %s  Q: %s -> %s",
					sanitizeTerminal(rec.Project),
					rec.Seq,
					rec.At.Local().Format("2006-01-02 15:04"),
					sanitizeTerminal(rec.Question),
					sanitizeTerminal(rec.Pick))
				if rec.Rule != nil {
					fmt.Fprintf(out, " (rule #%d)", rec.Rule.ID)
				}
				if rec.Rating != nil {
					fmt.Fprintf(out, " [%s]", sanitizeTerminal(rec.Rating.Verdict))
				}
				fmt.Fprintln(out)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&days, "days", 30, "list decisions from the last n days (0 = all)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// readJournalRecordsForProjects loads DecisionRecords from project journals without creating any journal.
func readJournalRecordsForProjects(project string, refs []todo.DecisionRef, days int, includeAnswers bool) ([]todo.DecisionRecord, error) {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return nil, err
	}
	var projects []string
	switch {
	case len(refs) > 0:
		seen := make(map[string]bool, len(refs))
		for _, ref := range refs {
			if !seen[ref.Project] {
				seen[ref.Project] = true
				projects = append(projects, ref.Project)
			}
		}
		slices.Sort(projects)
	case project != "":
		projects = []string{project}
	default:
		projects, err = todo.ListJournalProjects(socket)
		if err != nil {
			return nil, err
		}
	}

	now := time.Now()
	opts := todo.DecisionReadOptions{
		Days:           days,
		IncludeAnswers: includeAnswers,
	}
	var records []todo.DecisionRecord
	for _, proj := range projects {
		s, err := todo.DecisionStore(proj, socket)
		if err != nil {
			return nil, err
		}
		recs, err := s.ReadDecisions(opts, now)
		if err != nil {
			return nil, err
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
	return records, nil
}
