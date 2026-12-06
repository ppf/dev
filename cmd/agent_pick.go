package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/selector"
)

func newAgentPickCmd() *cobra.Command {
	var asJSON, noQuota bool
	var kind, reviewOf string
	cmd := &cobra.Command{
		Use:   "pick <project> (--kind <kind> | --review-of <author>)",
		Short: "Show the agent, model and effort a worker or cross-model reviewer starts with; starts nothing",
		Long: `Show what dev agent start <project> --kind <kind> starts, or with --review-of <claude|codex|gemini|agent:model> the best
allowed cross-model reviewer whose quota pool meets the threshold (unless --no-quota), skipping the author's own
model family and respecting Antigravity's separate Gemini and Claude pools (for agy authors, pass agy:<model>). Kinds: ` + kindList() + `.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if kind == "" && reviewOf == "" {
				return errors.New(`required flag(s) "kind" or "review-of" not set`)
			}
			var res selector.Result
			var err error
			if reviewOf != "" {
				res, err = resolveReviewer(cmd, args[0], reviewOf, !noQuota)
			} else {
				res, err = resolveKind(cmd, args[0], selector.Request{Kind: kind}, !noQuota)
			}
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
			for _, sk := range res.Skipped {
				fmt.Fprintf(out, "  skipped: %s (%s)\n", sk.Option, sk.Reason)
			}
			if res.QuotaNote != "" {
				fmt.Fprintf(out, "  quota: %s\n", res.QuotaNote)
			}
			fmt.Fprintf(out, "  %s allows %s\n", args[0], strings.Join(res.Allowed, ", "))
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON object")
	cmd.Flags().BoolVar(&noQuota, "no-quota", false, "ignore remaining quota pools and pick purely from table order")
	cmd.Flags().StringVar(&reviewOf, "review-of", "", "pick a cross-model reviewer for code by <claude|codex|gemini|agent:model>")
	addKindFlag(cmd, &kind)
	cmd.MarkFlagsMutuallyExclusive("kind", "review-of")
	return cmd
}

func addKindFlag(cmd *cobra.Command, kind *string) {
	cmd.Flags().StringVar(kind, "kind", "", "kind of work, which picks agent, model and effort: "+kindList())
}

func kindList() string { return strings.Join(selector.Kinds(), ", ") }

type selectorContext struct {
	project      config.Project
	projectsPath string
	cfg          config.SelectorConfig
	minPct       float64
	quota        *selector.QuotaSnapshot
}

func loadSelectorContext(cmd *cobra.Command, project string, useQuota bool) (selectorContext, error) {
	projects, path, err := loadProjects(cmd)
	if err != nil {
		return selectorContext{}, err
	}
	p, ok := config.Find(projects, project)
	if !ok {
		return selectorContext{}, fmt.Errorf("unknown project %q: not in %s", project, path)
	}
	cfg, err := config.Selector(path)
	if err != nil {
		return selectorContext{}, err
	}
	var minPct float64
	if cfg.MinRemainingPct != nil {
		if *cfg.MinRemainingPct == 0 {
			minPct = -1
		} else {
			minPct = *cfg.MinRemainingPct
		}
	}
	allowed, err := selector.Allowed(p.Agents)
	if err != nil {
		return selectorContext{}, fmt.Errorf("%s: %w", project, err)
	}
	var quota *selector.QuotaSnapshot
	if useQuota && minPct >= 0 {
		stateDir, _ := config.StateDir()
		quota, err = selector.ReadQuota(cmd.Context(), selector.QuotaReader{StateDir: stateDir, Allowed: allowed})
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ agy quota not fully read: %v\n", err)
		}
	}
	return selectorContext{
		project:      p,
		projectsPath: path,
		cfg:          cfg,
		minPct:       minPct,
		quota:        quota,
	}, nil
}

// resolveKind is selector.Resolve of r for project, with projects.toml's agents entry, [selector] overrides, and
// (when useQuota is true) the local 4-pool quota snapshot.
func resolveKind(cmd *cobra.Command, project string, r selector.Request, useQuota bool) (selector.Result, error) {
	ctx, err := loadSelectorContext(cmd, project, useQuota)
	if err != nil {
		return selector.Result{}, err
	}
	if len(ctx.cfg.Order) > 0 {
		tbl, err := selector.ApplyOverrides(selector.Table, ctx.cfg.Order)
		if err != nil {
			return selector.Result{}, fmt.Errorf("%s: %w", ctx.projectsPath, err)
		}
		r.Table = tbl
	}
	r.MinRemainingPct = ctx.minPct
	r.Quota = ctx.quota
	r.Agents = ctx.project.Agents
	res, err := selector.Resolve(r)
	if err != nil {
		return selector.Result{}, fmt.Errorf("%s: %w", project, err)
	}
	return res, nil
}

func resolveReviewer(cmd *cobra.Command, project, author string, useQuota bool) (selector.Result, error) {
	ctx, err := loadSelectorContext(cmd, project, useQuota)
	if err != nil {
		return selector.Result{}, err
	}
	req := selector.ReviewRequest{
		Author:          author,
		Agents:          ctx.project.Agents,
		MinRemainingPct: ctx.minPct,
		Quota:           ctx.quota,
	}
	res, err := selector.ResolveReviewer(req)
	if err != nil {
		return selector.Result{}, fmt.Errorf("%s: %w", project, err)
	}
	return res, nil
}

// checkProjectAllowed enforces project's agents entry in projects.toml for starts/takeovers without --kind.
func checkProjectAllowed(cmd *cobra.Command, project, agentCmd string) error {
	if agentCmd == "" || agentCmd == agent.Claude {
		return nil
	}
	projects, path, err := loadProjects(cmd)
	if err != nil {
		return err
	}
	p, ok := config.Find(projects, project)
	if !ok {
		return fmt.Errorf("unknown project %q: not in %s", project, path)
	}
	allowed, err := selector.Allowed(p.Agents)
	if err != nil {
		return fmt.Errorf("%s: %w", project, err)
	}
	if !slices.Contains(allowed, agentCmd) {
		return fmt.Errorf("%s: the project doesn't allow %s (its agents entry in projects.toml allows %s)", project, agentCmd, strings.Join(allowed, ", "))
	}
	return nil
}

// logStart writes a start's (or takeover's) line to the selector log; a failed write only warns, the start stands.
func logStart(cmd *cobra.Command, e selector.Entry, sel *selector.Result, agentCmd string, start agent.Start) {
	e.Kind, e.Agent, e.Model, e.Effort = "none", agentCmd, start.Model, start.Effort
	if sel != nil {
		e.Kind, e.Pick, e.Override, e.Skipped, e.QuotaNote = sel.Kind, &sel.Pick, sel.Override, sel.Skipped, sel.QuotaNote
	}
	logEntry(cmd, e)
}

// logEntry writes e to the selector log, warning on stderr when it can't.
func logEntry(cmd *cobra.Command, e selector.Entry) {
	if err := selector.Log(e); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "⚠ selector log: "+err.Error())
	}
}
