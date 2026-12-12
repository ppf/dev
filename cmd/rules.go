package cmd

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/rules"
)

const rulesLimitHelp = `Limit: everything runs under one user account. This stops mistakes and accidental edits,
not a program that modifies the approvals file or strips its agent markers on purpose.`

// sanitizeTerminal renders terminal/bidi control characters visibly so untrusted bytes
// can never overwrite lines or inject escape sequences in rule previews or listings.
func sanitizeTerminal(s string) string {
	var b strings.Builder
	changed := false
	for i, r := range s {
		if !rules.IsUnsafeControl(r) {
			if changed {
				b.WriteRune(r)
			}
			continue
		}
		if !changed {
			b.Grow(len(s) + 16)
			b.WriteString(s[:i])
			changed = true
		}
		switch {
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u%04X`, r)
		}
	}
	if !changed {
		return s
	}
	return b.String()
}

func newRulesCmd() *cobra.Command {
	var project string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "List, inspect, approve, and withdraw decision rules",
		Long: `List decision rules from ~/.config/dev/decisions/<scope>/<number>.md with each rule's
number, scope, name, type, computed state, and date of approval. With --project <p>, lists
that project's rules and _all. Agents may read rules; only the user may approve or withdraw.
The user's feedback reasons and decision references show only to the user, the manager and the
boss of the project they come from.

` + rulesLimitHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("project") && strings.TrimSpace(project) == "" {
				return errors.New("--project cannot be empty")
			}
			store, err := rules.DefaultStore()
			if err != nil {
				return err
			}
			list, err := store.List(project)
			if err != nil {
				return err
			}
			scope := rulesFeedbackScope()
			for i := range list {
				list[i] = scope.rule(list[i])
			}
			if asJSON {
				type listItem struct {
					Number       int                     `json:"number"`
					Scope        string                  `json:"scope"`
					Name         string                  `json:"name,omitempty"`
					Type         string                  `json:"type,omitempty"`
					State        rules.State             `json:"state"`
					ApprovedAt   *time.Time              `json:"approved_at,omitempty"`
					Reason       string                  `json:"reason,omitempty"`
					PausedReason string                  `json:"paused_reason,omitempty"`
					Proposal     *rules.RevisionProposal `json:"proposal,omitempty"`
				}
				items := make([]listItem, 0, len(list))
				for _, r := range list {
					items = append(items, listItem{
						Number:       r.Number,
						Scope:        r.Scope,
						Name:         r.Name,
						Type:         r.Type,
						State:        r.State,
						ApprovedAt:   r.ApprovedAt,
						Reason:       r.Reason,
						PausedReason: r.PausedReason,
						Proposal:     r.Proposal,
					})
				}
				return writeJSON(cmd.OutOrStdout(), items)
			}
			out := cmd.OutOrStdout()
			if len(list) == 0 {
				fmt.Fprintln(out, "No rules found.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "#\tSCOPE\tSTATE\tTYPE\tAPPROVED\tNAME")
			for _, r := range list {
				num := "-"
				if r.Number > 0 {
					num = fmt.Sprintf("%d", r.Number)
				}
				approved := "-"
				if r.ApprovedAt != nil {
					approved = r.ApprovedAt.Local().Format("2006-01-02 15:04")
				}
				name := sanitizeTerminal(cmp.Or(r.Name, filepath.Base(r.Path), "-"))
				if r.State == rules.StateInvalid && r.Reason != "" {
					name += " (" + sanitizeTerminal(r.Reason) + ")"
				} else if r.State == rules.StatePaused && r.PausedReason != "" {
					name += " (paused: " + sanitizeTerminal(r.PausedReason) + ")"
				}
				if r.Proposal != nil {
					name += fmt.Sprintf(" [proposed: %s]", sanitizeTerminal(r.Proposal.Direction))
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					num, sanitizeTerminal(cmp.Or(r.Scope, "-")), r.State, sanitizeTerminal(cmp.Or(r.Type, "-")), approved, name)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "show rules for this project and _all")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(
		newRulesShowCmd(),
		newRulesApproveCmd(),
		newRulesWithdrawCmd(),
		newRulesEvidenceCmd(),
		newRulesProposeCmd(),
		newRulesDiscardCmd(),
		newRulesKindsCmd(),
		newRulesShowKindCmd(),
		newRulesProposeKindCmd(),
		newRulesDiscardKindCmd(),
		newRulesApproveKindCmd(),
		newRulesDisableKindCmd(),
	)
	return cmd
}

func newRulesShowCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <number>",
		Short: "Show a rule's state, text, and diff when changed",
		Long: `Show the full text and computed state of rule <number>. For a changed rule, also shows
the difference from the last approved copy. Agents may run this command.

` + rulesLimitHelp,
		Args: cobra.ExactArgs(1),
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
			if len(matches) == 0 {
				return fmt.Errorf("rule #%d not found", num)
			}
			scope := rulesFeedbackScope()
			for i := range matches {
				matches[i] = scope.rule(matches[i])
			}
			if asJSON {
				type showItem struct {
					rules.Rule
					Diff         string `json:"diff,omitempty"`
					ProposalDiff string `json:"proposal_diff,omitempty"`
				}
				makeItem := func(r rules.Rule) showItem {
					d := ""
					if r.State == rules.StateChanged {
						d = rules.Diff(r.ApprovedText, r.Text)
					}
					pd := ""
					if r.Proposal != nil {
						base := cmp.Or(r.ApprovedText, r.Text)
						pd = rules.Diff(base, r.Proposal.ProposedText)
					}
					return showItem{Rule: r, Diff: d, ProposalDiff: pd}
				}
				if len(matches) == 1 {
					return writeJSON(cmd.OutOrStdout(), makeItem(matches[0]))
				}
				items := make([]showItem, 0, len(matches))
				for _, r := range matches {
					items = append(items, makeItem(r))
				}
				return writeJSON(cmd.OutOrStdout(), items)
			}
			out := cmd.OutOrStdout()
			for i, r := range matches {
				if i > 0 {
					fmt.Fprintln(out)
				}
				printRuleDetail(out, r)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func printRuleDetail(out io.Writer, r rules.Rule) {
	fmt.Fprintf(out, "Rule #%d (%s)\n", r.Number, sanitizeTerminal(cmp.Or(r.Scope, "-")))
	if r.State == rules.StateInvalid && r.Reason != "" {
		fmt.Fprintf(out, "State: %s (%s)\n", r.State, sanitizeTerminal(r.Reason))
	} else {
		fmt.Fprintf(out, "State: %s\n", r.State)
	}
	if r.Type != "" {
		fmt.Fprintf(out, "Type: %s\n", sanitizeTerminal(r.Type))
	}
	if r.ApprovedAt != nil {
		fmt.Fprintf(out, "Approved: %s (via %s)\n", r.ApprovedAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(r.ApprovedVia))
	}
	if r.WithdrawnAt != nil {
		fmt.Fprintf(out, "Withdrawn: %s (via %s)\n", r.WithdrawnAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(r.WithdrawnVia))
	}
	if r.PausedAt != nil {
		fmt.Fprintf(out, "Paused: %s (via %s)\n", r.PausedAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(r.PausedVia))
	}
	if r.PausedDecision != "" {
		fmt.Fprintf(out, "Paused decision: %s\n", sanitizeTerminal(r.PausedDecision))
	}
	if r.PausedReason != "" {
		fmt.Fprintf(out, "Paused reason: %s\n", sanitizeTerminal(r.PausedReason))
	}

	switch {
	case r.State == rules.StateChanged:
		fmt.Fprintln(out, "\n--- Diff from approved copy ---")
		fmt.Fprint(out, sanitizeTerminal(rules.Diff(r.ApprovedText, r.Text)))
		fmt.Fprintln(out, "\n--- Current text ---")
		writeBlock(out, sanitizeTerminal(r.Text))
	case r.State == rules.StateDeleted:
		fmt.Fprintln(out, "\n--- Last approved text (file deleted on disk) ---")
		writeBlock(out, sanitizeTerminal(r.ApprovedText))
	case r.Text != "":
		fmt.Fprintln(out)
		writeBlock(out, sanitizeTerminal(r.Text))
	}
	if r.Proposal != nil {
		printProposalDetail(out, r, *r.Proposal)
	}
}

func writeBlock(out io.Writer, text string) {
	fmt.Fprint(out, text)
	if text != "" && !strings.HasSuffix(text, "\n") {
		fmt.Fprintln(out)
	}
}

func newRulesApproveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "approve <number>",
		Short: "Review and approve a decision rule (user only, requires terminal)",
		Long: `Show rule <number> (full text, or the diff from its previously approved copy) and ask for
a typed "yes" on an interactive terminal. Approves the exact bytes shown: if the file changes
before confirmation completes, approval is refused. Refused inside an agent session and without
a terminal.

` + rulesLimitHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user approves a rule (in a terminal)")
			}
			if !hasTerminal() {
				return errors.New("refused without a terminal: approving a rule requires your typed yes on a terminal")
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
			var onDisk []rules.Rule
			var hasDeleted bool
			for _, m := range matches {
				if m.State == rules.StateDeleted {
					hasDeleted = true
					continue
				}
				onDisk = append(onDisk, m)
			}
			if len(onDisk) == 0 {
				if hasDeleted {
					return fmt.Errorf("rule #%d file is missing (deleted)", num)
				}
				return fmt.Errorf("rule #%d not found", num)
			}
			if len(onDisk) > 1 {
				return fmt.Errorf("rule #%d is invalid: %s", num, onDisk[0].Reason)
			}
			r := onDisk[0]
			if r.State == rules.StateInvalid {
				return fmt.Errorf("rule #%d (%s) is invalid: %s", r.Number, r.Scope, r.Reason)
			}
			out := cmd.OutOrStdout()
			if r.Proposal != nil {
				fmt.Fprintf(out, "Rule #%d (%s) — %s [%s]\n", r.Number, sanitizeTerminal(r.Scope), sanitizeTerminal(r.Name), sanitizeTerminal(r.Type))
				printProposalDetail(out, r, *r.Proposal)
				checkEvidence := func() error {
					if r.Proposal.Direction != rules.DirectionBroaden {
						return nil
					}
					return requireCurrentEvidence(out, cmd.ErrOrStderr(), r.Proposal.Evidence, broadenStreak(r), fmt.Sprintf("discard %d", r.Number))
				}
				if err := checkEvidence(); err != nil {
					return err
				}
				fmt.Fprintf(out, "\nType \"yes\" to approve proposed %s revision for rule #%d (%s): ", sanitizeTerminal(r.Proposal.Direction), r.Number, sanitizeTerminal(r.Scope))

				line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if err != nil && !errors.Is(err, io.EOF) {
					return err
				}
				if strings.ToLower(strings.TrimSpace(line)) != "yes" {
					return fmt.Errorf("not approved: rule #%d (%s) stays %s", r.Number, r.Scope, r.State)
				}
				// An answer given while the prompt was open counts too.
				if err := checkEvidence(); err != nil {
					return err
				}
				if _, err := store.ApproveProposal(r.Scope, r.Number, r.Proposal.ProposedSHA256, "cli"); err != nil {
					return err
				}
				fmt.Fprintf(out, "Approved proposed %s revision for rule #%d (%s).\n", sanitizeTerminal(r.Proposal.Direction), r.Number, sanitizeTerminal(r.Scope))
				return nil
			}
			if r.State == rules.StateActive {
				fmt.Fprintf(out, "Rule #%d (%s) is already active.\n", r.Number, sanitizeTerminal(r.Scope))
				return nil
			}

			fmt.Fprintf(out, "Rule #%d (%s) — %s [%s]\n", r.Number, sanitizeTerminal(r.Scope), sanitizeTerminal(r.Name), sanitizeTerminal(r.Type))
			if r.PausedDecision != "" {
				fmt.Fprintf(out, "Paused decision: %s\n", sanitizeTerminal(r.PausedDecision))
			}
			if r.PausedReason != "" {
				fmt.Fprintf(out, "Paused reason: %s\n", sanitizeTerminal(r.PausedReason))
			}
			if r.ApprovedText != "" && r.ApprovedText != r.Text {
				fmt.Fprintln(out, "\nChanges from last approved copy:")
				fmt.Fprint(out, sanitizeTerminal(rules.Diff(r.ApprovedText, r.Text)))
			} else {
				fmt.Fprintln(out)
				writeBlock(out, sanitizeTerminal(r.Text))
			}
			fmt.Fprintf(out, "\nType \"yes\" to approve rule #%d (%s): ", r.Number, sanitizeTerminal(r.Scope))

			line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if strings.ToLower(strings.TrimSpace(line)) != "yes" {
				return fmt.Errorf("not approved: rule #%d (%s) stays %s", r.Number, r.Scope, r.State)
			}

			if _, err := store.Approve(r.Scope, r.Number, r.SHA256, "cli"); err != nil {
				return err
			}
			fmt.Fprintf(out, "Approved rule #%d (%s).\n", r.Number, sanitizeTerminal(r.Scope))
			return nil
		},
	}
}

func newRulesWithdrawCmd() *cobra.Command {
	var scope string
	cmd := &cobra.Command{
		Use:   "withdraw <number>",
		Short: "Withdraw approval for a decision rule (user only)",
		Long: `Withdraw the user's approval for rule <number> without prompting. A withdrawn rule stays
inactive until approved again. Refused inside an agent session.

` + rulesLimitHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user withdraws a rule")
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
			if scope != "" {
				var filtered []rules.Rule
				for _, m := range matches {
					if m.Scope == scope {
						filtered = append(filtered, m)
					}
				}
				matches = filtered
			}
			if len(matches) == 0 {
				return fmt.Errorf("rule #%d not found", num)
			}

			var approved []rules.Rule
			for _, m := range matches {
				if m.ApprovedSHA256 != "" && m.State != rules.StateWithdrawn {
					approved = append(approved, m)
				}
			}
			var target rules.Rule
			switch {
			case len(approved) == 1:
				target = approved[0]
			case len(approved) > 1:
				scopes := make([]string, len(approved))
				for i, m := range approved {
					scopes[i] = m.Scope
				}
				return fmt.Errorf("rule #%d has approvals in multiple scopes (%s): pass --scope", num, strings.Join(scopes, ", "))
			case len(matches) == 1:
				target = matches[0]
			default:
				return fmt.Errorf("rule #%d is not approved", num)
			}

			if _, err := store.Withdraw(target.Scope, target.Number, target.ApprovedSHA256, "cli"); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Withdrew approval for rule #%d (%s).\n", target.Number, sanitizeTerminal(target.Scope))
			return nil
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "", "scope of the rule when multiple scopes share a number")
	return cmd
}
