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

// rulesCallerScope resolves the caller's project scope; tests may swap it to simulate manager vs boss sessions.
var rulesCallerScope = decisionsCallerScope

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
An answer the manager passed on adds nothing and resets nothing, rated or not.
Pass --refs <project:seq,...> to verify a manager-selected set of similar cases.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if days < 0 {
				return fmt.Errorf("--days %d: must be 0 or more", days)
			}
			c := todoTmux()
			canReadAll, ownProject, err := rulesCallerScope(c)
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

			projects := []string{rules.AllScope}
			if project != "" {
				projects = []string{project}
			}
			records, err := readEvidenceRecords(projects, days, cmd.ErrOrStderr())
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
			printStreak(out, rep)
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

func printStreak(out io.Writer, rep todo.StreakReport) {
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
}

// broadenStreak is the streak that broadening r needs.
func broadenStreak(r rules.Rule) todo.StreakOptions {
	return todo.StreakOptions{Projects: []string{r.Scope}, Type: r.Type}
}

// newKindStreak is the streak that a new custom kind over projects needs.
func newKindStreak(projects []string, pick string) todo.StreakOptions {
	return todo.StreakOptions{Projects: projects, OutsideExistingKinds: true, Pick: pick}
}

// requireCurrentEvidence refuses a proposal whose cited cases are no longer all in the current streak of opts, after
// printing that streak; discard is the dev rules command that drops the proposal. It takes list locks, which other
// writers hold while they read the rules: never call it under the approvals lock.
func requireCurrentEvidence(out, stderr io.Writer, ev *rules.EvidenceSummary, opts todo.StreakOptions, discard string) error {
	if ev == nil {
		return errors.New("not approved: the proposal cites no evidence")
	}
	records, err := readEvidenceRecords(opts.Projects, 0, stderr)
	if err != nil {
		return fmt.Errorf("not approved: cannot check the proposal's evidence: %w", err)
	}
	refs := make([]todo.DecisionRef, 0, len(ev.Refs))
	for _, raw := range ev.Refs {
		ref, err := todo.ParseBasisRef(raw)
		if err != nil || ref == nil {
			return fmt.Errorf("not approved: the proposal's evidence has a bad reference %q", raw)
		}
		refs = append(refs, *ref)
	}
	rep, err := todo.VerifyEvidenceRefs(records, refs, opts)
	if err == nil && !rep.Met {
		err = fmt.Errorf("it cites %s", rep.Breakdown())
	}
	if err == nil {
		return nil
	}
	fmt.Fprintln(out, "\n--- Current evidence ---")
	printStreak(out, todo.EvaluateStreak(records, opts))
	return fmt.Errorf("not approved: the proposal's evidence doesn't hold in this tmux server's journals now: %w (propose it again once the streak holds, or drop it: dev rules %s)", err, discard)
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
			c := todoTmux()
			canReadAll, ownProject, err := rulesCallerScope(c)
			if err != nil {
				return err
			}
			if !canReadAll {
				return fmt.Errorf("only the user or the manager may propose rule revisions (boss-%s is restricted to project %q)", ownProject, ownProject)
			}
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
					if r.Scope != rules.AllScope && ref.Project != r.Scope {
						return fmt.Errorf("--decision %s:%d is in project %q, outside rule #%d scope %q", ref.Project, ref.Seq, ref.Project, r.Number, r.Scope)
					}
					records, err := readJournalRecordsForProjects(ref.Project, []todo.DecisionRef{*ref}, 0, false, cmd.ErrOrStderr())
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
					isDisagree := found.Overrule != nil || (found.Rating.IsPersonal() && found.Rating.Verdict == "disagree")
					if !isDisagree {
						return fmt.Errorf("--decision %s:%d is not a disagree rating or overrule", ref.Project, ref.Seq)
					}
					if found.Rule == nil || found.Rule.ID != r.Number {
						return fmt.Errorf("--decision %s:%d was not settled under rule #%d", ref.Project, ref.Seq, r.Number)
					}
					prop.DecisionRef = fmt.Sprintf("%s:%d", ref.Project, ref.Seq)
					if prop.WhyNot == "" {
						if found.Rating.IsPersonal() && found.Rating.WhyNot != "" {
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
				opts := broadenStreak(r)
				records, err := readEvidenceRecords(opts.Projects, 0, cmd.ErrOrStderr())
				if err != nil {
					return err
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
			c := todoTmux()
			canReadAll, ownProject, err := rulesCallerScope(c)
			if err != nil {
				return err
			}
			if !canReadAll {
				return fmt.Errorf("only the user or the manager may propose rule revisions (boss-%s is restricted to project %q)", ownProject, ownProject)
			}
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
			scope := rulesFeedbackScope()
			for i := range list {
				list[i] = scope.kind(list[i])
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
				if k.Proposal != nil && k.Proposal.Evidence != nil {
					name += fmt.Sprintf(" [proposed: %s, rule #%d]", sanitizeTerminal(k.Proposal.Evidence.Breakdown()), k.Proposal.RuleNumber)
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
			k = rulesFeedbackScope().kind(k)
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
	if k.Proposal != nil {
		printKindProposalDetail(out, *k.Proposal)
	}
}

func printKindProposalDetail(out io.Writer, p rules.KindProposal) {
	fmt.Fprintf(out, "\n--- Proposed custom kind (inactive until approved) ---\n")
	fmt.Fprintf(out, "Proposed: %s (by %s)\n", p.ProposedAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(p.ProposedBy))
	if p.Evidence != nil {
		fmt.Fprintf(out, "Evidence: %s\n", sanitizeTerminal(p.Evidence.Breakdown()))
		if len(p.Evidence.Refs) > 0 {
			fmt.Fprintf(out, "Refs: %s\n", sanitizeTerminal(strings.Join(p.Evidence.Refs, ", ")))
		}
	}
	fmt.Fprintf(out, "First rule (requires separate approval): #%d (%s)\n", p.RuleNumber, sanitizeTerminal(p.RuleScope))
	if p.RuleText != "" {
		fmt.Fprintln(out, "\n--- Proposed first rule ---")
		writeBlock(out, sanitizeTerminal(p.RuleText))
	}
}

func newRulesProposeKindCmd() *cobra.Command {
	var kindFile, ruleFile, ruleScope, refsRaw, pick, proposedBy string
	var ruleNumber int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "propose-kind <kind>",
		Short: "Stage an evidence-backed proposal for a new custom question kind and its first rule",
		Long: `Stage an inactive proposal for a new custom question kind <kind> together with its first rule,
backed by at least 5 consecutive qualifying cases outside existing kinds (untyped or "other")
from the project decision journals.

Nothing takes effect until the user separately approves the kind (dev rules approve-kind <kind>)
and then its first rule (dev rules approve <rule-number>) in a terminal.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := todoTmux()
			canReadAll, ownProject, err := rulesCallerScope(c)
			if err != nil {
				return err
			}
			if !canReadAll {
				return fmt.Errorf("only the user or the manager may propose a custom kind (boss-%s is restricted to project %q)", ownProject, ownProject)
			}
			kindName := args[0]
			if err := rules.ValidateKindName(kindName); err != nil {
				return err
			}
			if strings.TrimSpace(kindFile) == "" {
				return errors.New("--kind-file <path> is required")
			}
			if strings.TrimSpace(ruleFile) == "" {
				return errors.New("--rule-file <path> is required")
			}
			if ruleNumber < 1 {
				return errors.New("--rule-number <n> must be 1 or more")
			}
			if strings.TrimSpace(refsRaw) == "" {
				return fmt.Errorf("--refs <project:seq,...> is required (%d qualifying cases outside existing kinds)", todo.RequiredStreak)
			}

			kindRaw, err := os.ReadFile(kindFile)
			if err != nil {
				return fmt.Errorf("read kind file: %w", err)
			}
			parsedKind, err := rules.ParseKind(kindRaw)
			if err != nil {
				return fmt.Errorf("invalid kind file: %w", err)
			}
			if parsedKind.Kind != kindName {
				return fmt.Errorf("kind file frontmatter %q does not match argument %q", parsedKind.Kind, kindName)
			}
			ruleRaw, err := os.ReadFile(ruleFile)
			if err != nil {
				return fmt.Errorf("read rule file: %w", err)
			}

			scope := strings.TrimSpace(ruleScope)
			if scope == "" {
				if len(parsedKind.Projects) == 1 {
					scope = parsedKind.Projects[0]
				} else {
					return errors.New("--rule-scope <project> is required when the custom kind covers multiple projects")
				}
			}

			var refs []todo.DecisionRef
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

			records, err := readEvidenceRecords(parsedKind.Projects, 0, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			opts := newKindStreak(parsedKind.Projects, strings.TrimSpace(pick))
			rep, err := todo.VerifyEvidenceRefs(records, refs, opts)
			if err != nil {
				return err
			}
			if !rep.Met {
				return fmt.Errorf("proposing custom kind %q requires %d qualifying cases in a row outside existing kinds (have %s)",
					kindName, todo.RequiredStreak, rep.Breakdown())
			}

			if strings.TrimSpace(proposedBy) == "" {
				if agent.InAgent() {
					proposedBy = "manager"
				} else {
					proposedBy = "cli"
				}
			}

			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			saved, err := store.ProposeKind(rules.KindProposal{
				Kind:       kindName,
				Projects:   parsedKind.Projects,
				KindText:   string(kindRaw),
				RuleScope:  scope,
				RuleNumber: ruleNumber,
				RuleText:   string(ruleRaw),
				Pick:       opts.Pick,
				ProposedBy: proposedBy,
				Evidence: &rules.EvidenceSummary{
					Total:        rep.Total,
					UserAnswers:  rep.UserAnswers,
					AgreeRatings: rep.AgreeRatings,
					Refs:         rep.Refs(),
				},
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, saved)
			}
			fmt.Fprintf(out, "Staged custom kind proposal %q (projects: %s, cap: %d/day) with first rule #%d (%s).\n",
				sanitizeTerminal(saved.Kind),
				sanitizeTerminal(strings.Join(saved.Projects, ", ")),
				rules.MaxDailyCustomKindDecisions,
				saved.RuleNumber,
				sanitizeTerminal(saved.RuleScope))
			printKindProposalDetail(out, saved)
			fmt.Fprintf(out, "\nInactive until separately approved by the user in a terminal:\n  1. dev rules approve-kind %s\n  2. dev rules approve %d\n",
				sanitizeTerminal(saved.Kind), saved.RuleNumber)
			return nil
		},
	}
	cmd.Flags().StringVar(&kindFile, "kind-file", "", "path to proposed custom kind markdown file")
	cmd.Flags().StringVar(&ruleFile, "rule-file", "", "path to proposed first rule markdown file")
	cmd.Flags().StringVar(&ruleScope, "rule-scope", "", "scope for the first rule (default: the kind's single project or _all)")
	cmd.Flags().IntVar(&ruleNumber, "rule-number", 0, "rule number for the first rule (>= 1)")
	cmd.Flags().StringVar(&refsRaw, "refs", "", "comma-separated <project>:<seq> evidence refs (5+ qualifying cases outside existing kinds)")
	cmd.Flags().StringVar(&pick, "pick", "", `target pick to match across evidence cases (default: "(Recommended)")`)
	cmd.Flags().StringVar(&proposedBy, "by", "", "who proposed the custom kind (default: manager in agent, cli otherwise)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newRulesDiscardKindCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "discard-kind <kind>",
		Short: "Discard a pending custom kind proposal without activating it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			if err := store.DiscardKindProposal(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Discarded pending custom kind proposal %q.\n", sanitizeTerminal(args[0]))
			return nil
		},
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
			if k.Proposal != nil && k.ApprovedAt == nil {
				if err := store.CheckNewKindFile(k.Kind, k.Proposal.KindSHA256); err != nil {
					return err
				}
			}
			if k.State == rules.StateInvalid {
				return fmt.Errorf("custom kind %q is invalid: %s", kindName, k.Reason)
			}
			out := cmd.OutOrStdout()
			if k.State == rules.StateActive {
				fmt.Fprintf(out, "Custom kind %q is already active.\n", sanitizeTerminal(k.Kind))
				return nil
			}
			if k.ApprovedAt == nil && k.Proposal == nil {
				return fmt.Errorf("custom kind %q has no staged evidence-backed proposal: propose it with 5 qualifying cases first (dev rules propose-kind %s)", k.Kind, k.Kind)
			}

			fmt.Fprintf(out, "Custom kind %q — %s (projects: %s, cap: %d/day)\n",
				sanitizeTerminal(k.Kind),
				sanitizeTerminal(k.Name),
				sanitizeTerminal(strings.Join(k.Projects, ", ")),
				cmp.Or(k.MaxPerDay, rules.MaxDailyCustomKindDecisions))
			if k.Proposal != nil {
				fmt.Fprintln(out)
				writeBlock(out, sanitizeTerminal(k.Proposal.KindText))
				printKindProposalDetail(out, *k.Proposal)
			} else if k.ApprovedText != "" && k.ApprovedText != k.Text {
				fmt.Fprintln(out, "\nChanges from last approved copy:")
				fmt.Fprint(out, sanitizeTerminal(rules.Diff(k.ApprovedText, k.Text)))
			} else {
				fmt.Fprintln(out)
				writeBlock(out, sanitizeTerminal(k.Text))
			}
			checkEvidence := func() error {
				if k.Proposal == nil {
					return nil
				}
				return requireCurrentEvidence(out, cmd.ErrOrStderr(), k.Proposal.Evidence, newKindStreak(k.Proposal.Projects, k.Proposal.Pick), "discard-kind "+k.Kind)
			}
			if err := checkEvidence(); err != nil {
				return err
			}
			fmt.Fprintf(out, "\nType \"yes\" to approve custom kind %q: ", sanitizeTerminal(k.Kind))

			line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if strings.ToLower(strings.TrimSpace(line)) != "yes" {
				return fmt.Errorf("not approved: custom kind %q stays %s", k.Kind, k.State)
			}
			expectedSHA := k.SHA256
			if k.Proposal != nil {
				expectedSHA = k.Proposal.KindSHA256
			}
			if err := checkEvidence(); err != nil {
				return err
			}
			if _, err := store.ApproveKind(k.Kind, expectedSHA, "cli"); err != nil {
				return err
			}
			fmt.Fprintf(out, "Approved custom kind %q.\n", sanitizeTerminal(k.Kind))
			if k.Proposal != nil {
				fmt.Fprintf(out, "First rule #%d (%s) is waiting for separate approval: dev rules approve %d\n",
					k.Proposal.RuleNumber, sanitizeTerminal(k.Proposal.RuleScope), k.Proposal.RuleNumber)
			}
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
			allDecisions, derr := readJournalRecordsForProjects("", nil, days, false, cmd.ErrOrStderr())
			if derr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not list recent decisions for %q: %v\n", kindName, derr)
			}
			var kindDecisions []todo.DecisionRecord
			for _, rec := range allDecisions {
				if rec.Kind == "decision" && rec.Type == kindName {
					kindDecisions = append(kindDecisions, rec)
				}
			}

			out := cmd.OutOrStdout()
			if asJSON {
				type disableResult struct {
					Kind                 string                `json:"kind"`
					DisabledAt           time.Time             `json:"disabled_at"`
					StoppedRules         []rules.Rule          `json:"stopped_rules"`
					RecentDecisions      []todo.DecisionRecord `json:"recent_decisions,omitempty"`
					RecentDecisionsError string                `json:"recent_decisions_error,omitempty"`
				}
				res := disableResult{
					Kind:         krec.Kind,
					DisabledAt:   krec.At,
					StoppedRules: stopped,
				}
				if derr != nil {
					res.RecentDecisionsError = derr.Error()
				} else {
					res.RecentDecisions = kindDecisions
					if res.RecentDecisions == nil {
						res.RecentDecisions = []todo.DecisionRecord{}
					}
				}
				return writeJSON(out, res)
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
			if derr != nil {
				fmt.Fprintf(out, "Recent decisions to review: unavailable (%s).\n", sanitizeTerminal(derr.Error()))
				return nil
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
					if rec.Rating.IsPersonal() {
						fmt.Fprintf(out, " [%s]", sanitizeTerminal(rec.Rating.Verdict))
					} else {
						fmt.Fprintf(out, " [%s, %s]", sanitizeTerminal(rec.Rating.Verdict), todo.ChatUnverifiedLabelPL)
					}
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
// When project != "", only that project is read; when project == "", all journal projects on the tmux server
// are read so full chronological streams (including intervening resets across projects) are always evaluated.
func readJournalRecordsForProjects(project string, refs []todo.DecisionRef, days int, includeAnswers bool, stderr io.Writer) ([]todo.DecisionRecord, error) {
	if project != "" {
		return readJournalRecordsForProjectList([]string{project}, days, includeAnswers, stderr)
	}
	return readJournalRecordsForProjectList(nil, days, includeAnswers, stderr)
}

// readEvidenceRecords reads the journals a streak over projects is evaluated on, and fails on one it can't tie to a
// tmux server; those of another server are named on stderr.
func readEvidenceRecords(projects []string, days int, stderr io.Writer) ([]todo.DecisionRecord, error) {
	var checked []string // none: every project
	if !slices.Contains(projects, rules.AllScope) {
		checked = projects
	}
	if err := todo.CheckJournalSources(checked...); err != nil {
		return nil, err
	}
	return readJournalRecordsForProjectList(projects, days, true, stderr)
}

func readJournalRecordsForProjectList(projects []string, days int, includeAnswers bool, stderr io.Writer) ([]todo.DecisionRecord, error) {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return nil, err
	}
	var targetProjects []string
	if len(projects) == 0 || slices.Contains(projects, rules.AllScope) {
		targetProjects, err = listJournalProjects(socket, stderr)
		if err != nil {
			return nil, err
		}
	} else {
		targetProjects = slices.Clone(projects)
		slices.Sort(targetProjects)
	}

	now := time.Now()
	opts := todo.DecisionReadOptions{
		Days:           days,
		IncludeAnswers: includeAnswers,
	}
	var records []todo.DecisionRecord
	for _, proj := range targetProjects {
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
