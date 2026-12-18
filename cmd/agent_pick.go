package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
)

func newAgentPickCmd() *cobra.Command {
	var asJSON, noQuota bool
	var kind, reviewOf, change, reason, area string
	cmd := &cobra.Command{
		Use:   "pick <project> (--kind <kind> [--reason \"<why>\"] | --review-of <author>) [--change <level>] [--area <area>]",
		Short: "Show the agent, model and effort a worker or cross-model reviewer starts with; starts nothing",
		Long: `Show what dev agent start <project> --kind <kind> starts, or with --review-of <claude|codex|gemini|agent:model> the best
allowed cross-model reviewer with quota above the minimum pool floor (unless --no-quota), honoring [selector.models]
(and per-project [project.models]) and the Codex worker cap. Among healthy options sufficient for the
requested difficulty, dev balances fresh pools by pace headroom (remaining % vs time to reset); stale or unknown meters
keep table order and the pick reason says why. For --review-of, the author's own model family is always excluded (for
agy authors, pass agy:<model>); when no cross-model pool has enough quota, dev refuses and reports when the first pool
resets. --change says how hard the task or reviewed change is (simple, normal, hard); --area marks sensitive areas
(` + strings.Join(selector.SensitiveAreas, ", ") + `) that never downgrade to simple. ` + kindEffortHelp + ` Kinds: ` + kindList() + `.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if kind == "" && reviewOf == "" {
				return errors.New(`required flag(s) "kind" or "review-of" not set`)
			}

			var res selector.Result
			var err error
			if reviewOf != "" {
				res, err = resolveReviewer(cmd, args[0], selector.ReviewRequest{Author: reviewOf, Change: change, Area: area}, !noQuota, tmux.New(), "")
			} else {
				res, err = resolveKind(cmd, args[0], selector.Request{Kind: kind, Change: change, Reason: reason, Area: area}, !noQuota, tmux.New(), "")
			}
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return printJSON(out, res)
			}
			header := res.Kind
			if res.Change != "" {
				header += " (" + res.Change
				if res.Area != "" {
					header += ", area=" + res.Area
				}
				header += ")"
			}
			fmt.Fprintf(out, "%s: %s (%s)\n", header, res.Pick, res.What)
			if res.Rule != "" {
				fmt.Fprintf(out, "  rule: %s\n", res.Rule)
			}
			if res.Fable != "" {
				fmt.Fprintf(out, "  fable: %s\n", res.Fable)
			}
			if len(res.Pools) > 0 {
				fmt.Fprintf(out, "  pools: %s\n", selector.FormatPoolStates(res.Pools))
			}
			for _, o := range res.Alternatives {
				fmt.Fprintf(out, "  alternative: %s\n", o)
			}
			for _, sk := range res.Skipped {
				fmt.Fprintf(out, "  skipped: %s (%s)\n", sk.Option, sk.Reason)
			}
			if res.QuotaNote != "" {
				fmt.Fprintf(out, "  quota: %s\n", res.QuotaNote)
			}
			if res.Note != "" {
				fmt.Fprintf(out, "  note: %s\n", res.Note)
			}
			fmt.Fprintf(out, "  %s allows %s\n", args[0], strings.Join(res.Allowed, ", "))
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON object")
	cmd.Flags().BoolVar(&noQuota, "no-quota", false, "ignore remaining quota pools and pick purely from table order")
	cmd.Flags().StringVar(&reviewOf, "review-of", "", "pick a cross-model reviewer for code by <claude|codex|gemini|agent:model>")
	addChangeFlags(cmd, &change, &reason, &area)
	addKindFlag(cmd, &kind)
	cmd.MarkFlagsMutuallyExclusive("kind", "review-of")
	return cmd
}

const kindEffortHelp = `With --kind, --change scales all models by difficulty: simple (Sonnet/Haiku, gemini-helium-low, Astra low),
normal (default table), or hard (Opus high, Astra high, gemini-4-neon-high, with a gemini-4-carbon-medium fallback
on feature, scoped-code and easy).
OpenCode, with no effort of its own, moves between plan models instead: gemini-helium for simple, gemini-4-neon
(gemini-4-carbon on feature) for hard. The easy row defaults to simple. The hardest row stays at its tier, but for
gemini-4-carbon-high on hard and no OpenCode option on simple. For --change hard give --reason "<why>" (logged on start).`

func addChangeFlags(cmd *cobra.Command, change, reason, area *string) {
	cmd.Flags().StringVar(reason, "reason", "", "short reason for --kind with --change hard (logged on start)")
	cmd.MarkFlagsMutuallyExclusive("reason", "review-of")
	cmd.Flags().StringVar(change, "change", "", "with --kind or --review-of, how hard the task/change is: "+strings.Join(selector.Changes, ", "))
	cmd.Flags().StringVar(area, "area", "", "sensitive work area(s) that cannot run as --change simple: "+strings.Join(selector.SensitiveAreas, ", "))
}

func addKindFlag(cmd *cobra.Command, kind *string) {
	cmd.Flags().StringVar(kind, "kind", "", "kind of work, which picks agent, model and effort: "+kindList())
}

func kindList() string { return strings.Join(selector.Kinds(), ", ") }

type selectorContext struct {
	project      config.Project
	projectsPath string
	cfg          config.SelectorConfig
	table        []selector.Row
	models       map[string][]string
	minPct       float64
	quota        *selector.QuotaSnapshot
	fable        *selector.Fable
}

// listRunningAgents lists the live tmux agents; tests replace it.
var listRunningAgents = func(c *tmux.Client) ([]control.Agent, error) {
	return control.List(c)
}

// readCodexCap is cfg's caps with the Codex workers open on the live tmux server, but for excludeSession's.
func readCodexCap(c *tmux.Client, cfg config.SelectorConfig, excludeSession string) (*selector.CodexCap, error) {
	maxWorkers, maxHigh := cfg.EffectiveCodexCaps()
	if maxWorkers == 0 && maxHigh == 0 {
		return nil, nil
	}
	cap := &selector.CodexCap{MaxWorkers: maxWorkers, MaxHigh: maxHigh}
	agents, err := listRunningAgents(c)
	if tmux.IsNoServer(err) || tmux.IsNoSession(err) {
		return cap, nil
	}
	if err != nil {
		return nil, fmt.Errorf("counting the Codex workers: %w", err)
	}
	for _, a := range agents {
		if a.Boss || a.Label != "Codex" || a.Session == excludeSession {
			continue
		}
		cap.Workers = append(cap.Workers, a.Session)
		if selector.IsCodexHigh(selector.Option{Agent: agent.Codex, Model: a.Model, Effort: a.Effort}) {
			cap.HighWorkers = append(cap.HighWorkers, a.Session)
		}
	}
	return cap, nil
}

func reserveLocal(cmd *cobra.Command, c *tmux.Client, exclude, model string) (func(), error) {
	unlock, err := opencode.LockLocalStart(cmd.Context())
	if err != nil {
		return nil, err
	}
	agents, err := listRunningAgents(c)
	if err != nil && !tmux.IsNoServer(err) && !tmux.IsNoSession(err) {
		unlock()
		return nil, fmt.Errorf("checking the local worker slot: %w", err)
	}
	for _, a := range agents {
		if a.Session != exclude && a.Label == "OpenCode" && selector.Pool(agent.OpenCode, a.Model) == "local" {
			unlock()
			return nil, fmt.Errorf("local worker slot in use by %s: close it before starting another", a.Session)
		}
	}
	if err := opencode.CheckLocal(cmd.Context(), model); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// checkCodexCap refuses a new Codex worker without --kind (so with no row to fall back in) over the cap.
func checkCodexCap(c *tmux.Client, cfg config.SelectorConfig, project, session string, start agent.Start) error {
	cap, err := readCodexCap(c, cfg, session)
	if err != nil {
		return err
	}
	if reason := cap.Exceeded(selector.Option{Agent: agent.Codex, Model: start.Model, Effort: start.Effort}); reason != "" {
		return fmt.Errorf("%s: %s (wait for one to finish or pass --kind to fall back automatically)", project, reason)
	}
	return nil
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
	table, models, err := tableAndModels(cmd, path, cfg, p)
	if err != nil {
		return selectorContext{}, err
	}
	minPct := cfg.QuotaThreshold()
	allowed, err := selector.Allowed(p.Agents)
	if err != nil {
		return selectorContext{}, fmt.Errorf("%s: %w", project, err)
	}
	var quota *selector.QuotaSnapshot
	if useQuota && minPct >= 0 {
		stateDir, _ := config.StateDir()
		quota, err = selector.ReadQuota(cmd.Context(), selector.QuotaReader{StateDir: stateDir, Allowed: allowed, MinRemainingPct: minPct})
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ agy quota not fully read: %v\n", err)
		}
	}
	fable, err := selector.ConfiguredFable(cmd.Context(), cfg, time.Now(), true)
	if err != nil {
		return selectorContext{}, err
	}
	return selectorContext{
		fable:        fable,
		project:      p,
		projectsPath: path,
		cfg:          cfg,
		table:        table,
		models:       models,
		minPct:       minPct,
		quota:        quota,
	}, nil
}

// tableAndModels is the table with cfg's order (nil: the default one) and p's allowed models, warning of unknown ones.
func tableAndModels(cmd *cobra.Command, path string, cfg config.SelectorConfig, p config.Project) (table []selector.Row, models map[string][]string, err error) {
	if len(cfg.Order) > 0 {
		if table, err = selector.ApplyOverrides(selector.Table, cfg.Order); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	models = config.MergeModels(cfg.Models, p.Models)
	warns, err := selector.ValidateModels(models, table)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, w := range warns {
		fmt.Fprintf(cmd.ErrOrStderr(), "⚠ %s: %s\n", path, w)
	}
	return table, models, nil
}

// resolveKind is selector.Resolve of r with project's config; session's own worker doesn't count against the Codex cap, and nil c means no cap.
func resolveKind(cmd *cobra.Command, project string, r selector.Request, useQuota bool, c *tmux.Client, session string) (selector.Result, error) {
	ctx, err := loadSelectorContext(cmd, project, useQuota)
	if err != nil {
		return selector.Result{}, err
	}
	// With no --agent the first check took Codex's levels, which a project without codex can't use
	if r.Agent == "" && r.Effort != "" && !slices.Contains(agent.Efforts, r.Effort) {
		allowed, err := selector.Allowed(ctx.project.Agents)
		if err != nil {
			return selector.Result{}, fmt.Errorf("%s: %w", project, err)
		}
		if !slices.Contains(allowed, agent.Codex) {
			return selector.Result{}, fmt.Errorf("unknown --effort %q, want %s", r.Effort, strings.Join(agent.Efforts, ", "))
		}
	}
	r.Table = ctx.table
	r.Models = ctx.models
	r.ModelsSource = ctx.projectsPath
	if c != nil {
		if r.CodexCap, err = readCodexCap(c, ctx.cfg, session); err != nil {
			return selector.Result{}, err
		}
	}
	r.MinRemainingPct = ctx.minPct
	r.Quota = ctx.quota
	r.Fable = ctx.fable
	r.Agents = ctx.project.Agents
	res, err := selector.Resolve(r)
	if err != nil {
		return selector.Result{}, fmt.Errorf("%s: %w", project, err)
	}
	return res, nil
}

// resolveReviewer is selector.ResolveReviewer of r with project's config; c and session as for resolveKind.
func resolveReviewer(cmd *cobra.Command, project string, r selector.ReviewRequest, useQuota bool, c *tmux.Client, session string) (selector.Result, error) {
	ctx, err := loadSelectorContext(cmd, project, useQuota)
	if err != nil {
		return selector.Result{}, err
	}
	if c != nil {
		if r.CodexCap, err = readCodexCap(c, ctx.cfg, session); err != nil {
			return selector.Result{}, err
		}
	}
	r.Agents, r.Models, r.ModelsSource = ctx.project.Agents, ctx.models, ctx.projectsPath
	r.MinRemainingPct, r.Quota, r.Fable = ctx.minPct, ctx.quota, ctx.fable
	res, err := selector.ResolveReviewer(r)
	if err != nil {
		return selector.Result{}, fmt.Errorf("%s: %w", project, err)
	}
	return res, nil
}

// startPick is what a start lets dev's table pick by: --kind or --review-of, with --change and --area; agent is "" without --agent.
type startPick struct {
	kind, reviewOf, change, reason, area, agent, override string
	noQuota                                               bool
}

func (p startPick) given() bool { return p.kind != "" || p.reviewOf != "" }

// resolve is the pick for start's flags, printing the pick reason and any notes on stderr.
func (p startPick) resolve(cmd *cobra.Command, project string, start agent.Start, useQuota bool, c *tmux.Client, session string) (*selector.Result, error) {
	var res selector.Result
	var err error
	if p.reviewOf != "" {
		res, err = resolveReviewer(cmd, project, selector.ReviewRequest{Author: p.reviewOf, Change: p.change, Area: p.area,
			Agent: p.agent, Model: start.Model, Effort: start.Effort, Override: p.override}, useQuota, c, session)
	} else {
		res, err = resolveKind(cmd, project, selector.Request{Kind: p.kind, Change: p.change, Reason: p.reason, Area: p.area,
			Agent: p.agent, Model: start.Model, Effort: start.Effort, Override: p.override}, useQuota, c, session)
	}
	if err != nil {
		return nil, err
	}
	if res.PickReason != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "ℹ  %s\n", res.PickReason)
	} else if line := res.FallbackLine(); line != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "ℹ  %s\n", line)
	}
	for _, line := range []string{res.QuotaNote, res.Note} {
		if line != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "ℹ  %s\n", line)
		}
	}
	if res.Start.Agent == agent.OpenCode && res.Start.Effort != "" {
		return nil, errors.New("--effort: OpenCode workers run the plan model's own level; leave it out, or name another --agent")
	}
	if e := res.Start.Effort; e != "" && !slices.Contains(effortsOf(res.Start.Agent), e) {
		return nil, fmt.Errorf("unknown --effort %q, want %s", e, strings.Join(effortsOf(res.Start.Agent), ", "))
	}
	return &res, nil
}

// checkProjectAllowed fills a new plain start's sole allowed model and returns the config for the cap check.
func checkProjectAllowed(cmd *cobra.Command, project, agentCmd string, start *agent.Start, running bool) (config.SelectorConfig, error) {
	projects, path, err := loadProjects(cmd)
	if err != nil {
		// Plain Claude starts without a projects.toml still let openProject report missing config as before.
		if agentCmd == "" || agentCmd == agent.Claude {
			return config.SelectorConfig{}, nil
		}
		return config.SelectorConfig{}, err
	}
	p, ok := config.Find(projects, project)
	if !ok {
		if agentCmd == "" || agentCmd == agent.Claude {
			return config.SelectorConfig{}, nil
		}
		return config.SelectorConfig{}, fmt.Errorf("unknown project %q: not in %s", project, path)
	}
	cfg, err := config.Selector(path)
	if err != nil {
		return config.SelectorConfig{}, err
	}
	if agentCmd != "" && agentCmd != agent.Claude {
		allowed, err := selector.Allowed(p.Agents)
		if err != nil {
			return config.SelectorConfig{}, fmt.Errorf("%s: %w", project, err)
		}
		if !slices.Contains(allowed, agentCmd) {
			subject := project + ": the project"
			if cmd.Name() == "boss" {
				subject = "project " + project
			}
			return config.SelectorConfig{}, fmt.Errorf("%s doesn't allow %s (its agents entry in projects.toml allows %s)", subject, agentCmd, strings.Join(allowed, ", "))
		}
	}
	_, models, err := tableAndModels(cmd, path, cfg, p)
	if err != nil {
		return config.SelectorConfig{}, err
	}
	if start.Model == "" {
		if running {
			return cfg, nil
		}
		if list := models[agentCmd]; len(list) == 1 {
			if selector.Pool(agentCmd, list[0]) == "local" {
				return config.SelectorConfig{}, fmt.Errorf("local workers require --model %s", list[0])
			}
			start.Model = list[0]
			if err := checkModelName(start.Model); err != nil {
				return config.SelectorConfig{}, fmt.Errorf("%s: %w", project, err)
			}
		}
	}
	if err := selector.CheckModelAllowed(models, agentCmd, start.Model, path); err != nil {
		return config.SelectorConfig{}, fmt.Errorf("%s: %w", project, err)
	}
	return cfg, nil
}

// bossOnFable puts a new Claude boss on Fable under claude_on_fable when start names no model, models allow it and
// Fable isn't out; says which on stderr.
func bossOnFable(cmd *cobra.Command, cfg config.SelectorConfig, models map[string][]string, kind string, start agent.Start) (agent.Start, error) {
	notClaude := kind != "" && kind != agent.Claude
	if notClaude || start.Model != "" || !cfg.ClaudeOnFable {
		return start, nil
	}
	if !selector.ModelAllowed(models, agent.Claude, selector.FableModel) {
		fmt.Fprintln(cmd.ErrOrStderr(), "ℹ  fable is not on the allowed models list: the boss starts on its own model")
		return start, nil
	}
	fable, err := selector.ConfiguredFable(cmd.Context(), cfg, time.Now(), true)
	if err != nil {
		return start, err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "ℹ  %s\n", fable.Note)
	if !fable.Out {
		start.Model = selector.FableModel
	}
	return start, nil
}

// workerSubagent is the model a new Claude worker's subagents run under path's claude_on_fable, "" for sonnet. It
// asks claude nothing: a pick just did, and a start without one goes by the figure dev last kept.
func workerSubagent(cmd *cobra.Command, path, agentCmd string, start agent.Start) (string, error) {
	if agentCmd != "" && agentCmd != agent.Claude {
		return "", nil
	}
	cfg, err := config.Selector(path)
	if err != nil {
		return "", err
	}
	fable, err := selector.ConfiguredFable(cmd.Context(), cfg, time.Now(), false)
	return fable.Subagent(start.Model), err
}

// logStart writes a start's (or takeover's) line to the selector log; a failed write only warns, the start stands.
func logStart(cmd *cobra.Command, e selector.Entry, sel *selector.Result, agentCmd string, start agent.Start) {
	e.Kind, e.Agent, e.Model, e.Effort = "none", agentCmd, start.Model, start.Effort
	if sel != nil {
		e.Kind = sel.Kind
		// A reused session used no pick
		if !e.Reused {
			e.Change, e.Area = sel.Change, sel.Area
			e.Rule, e.PickReason, e.Pools = sel.Rule, sel.PickReason, sel.Pools
			e.Reason = sel.Reason
			e.Pick, e.Override, e.Skipped, e.QuotaNote = &sel.Pick, sel.Override, sel.Skipped, sel.QuotaNote
		}
	}
	logEntry(cmd, e)
}

// logEntry writes e to the selector log, warning on stderr when it can't.
func logEntry(cmd *cobra.Command, e selector.Entry) {
	if err := selector.Log(e); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "⚠ selector log: "+err.Error())
	}
}
