package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/selector"
)

func newAgentPickCmd() *cobra.Command {
	var asJSON bool
	var kind string
	cmd := &cobra.Command{
		Use:   "pick <project> --kind <kind>",
		Short: "Show the agent, model and effort a worker of this kind of work starts with in project; starts nothing",
		Long: `Show what dev agent start <project> --kind <kind> starts: the first option of the kind's row in dev's one table that
the project allows (projects.toml's agents entry for it: the agents besides Claude its workers may run; none, Claude
only), the row's other allowed options (in order: a start may name one with --agent, --model, --effort), and what the
kind covers. Kinds: ` + kindList() + `.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := resolveKind(cmd, args[0], selector.Request{Kind: kind})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return printJSON(out, res)
			}
			fmt.Fprintf(out, "%s: %s (%s)\n", res.Kind, res.Pick, res.What)
			for _, o := range res.Alternatives {
				fmt.Fprintf(out, "  alternative: %s\n", o)
			}
			fmt.Fprintf(out, "  %s allows %s\n", args[0], strings.Join(res.Allowed, ", "))
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON object")
	addKindFlag(cmd, &kind)
	_ = cmd.MarkFlagRequired("kind")
	return cmd
}

func addKindFlag(cmd *cobra.Command, kind *string) {
	cmd.Flags().StringVar(kind, "kind", "", "kind of work, which picks agent, model and effort: "+kindList())
}

func kindList() string { return strings.Join(selector.Kinds(), ", ") }

// resolveKind is selector.Resolve of r for project, with the project's agents entry.
func resolveKind(cmd *cobra.Command, project string, r selector.Request) (selector.Result, error) {
	projects, path, err := loadProjects(cmd)
	if err != nil {
		return selector.Result{}, err
	}
	p, ok := config.Find(projects, project)
	if !ok {
		return selector.Result{}, fmt.Errorf("unknown project %q: not in %s", project, path)
	}
	r.Agents = p.Agents
	res, err := selector.Resolve(r)
	if err != nil {
		return selector.Result{}, fmt.Errorf("%s: %w", project, err)
	}
	return res, nil
}

// logStart writes a start's (or takeover's) line to the selector log: its kind ("none" without --kind), what
// started, the table's pick and override with one; a failed write is only a warning, the start stands.
func logStart(cmd *cobra.Command, e selector.Entry, sel *selector.Result, agentCmd string, start agent.Start) {
	e.Kind, e.Agent, e.Model, e.Effort = "none", agentCmd, start.Model, start.Effort
	if sel != nil {
		e.Kind, e.Pick, e.Override = sel.Kind, &sel.Pick, sel.Override
	}
	logEntry(cmd, e)
}

// logEntry writes e to the selector log, warning on stderr when it can't.
func logEntry(cmd *cobra.Command, e selector.Entry) {
	if err := selector.Log(e); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "⚠ selector log: "+err.Error())
	}
}
