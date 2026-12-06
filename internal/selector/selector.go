// Package selector picks a worker's agent, model and effort from one table for every project: the coordinator
// names the kind of work (dev agent start --kind), the project's agents entry in projects.toml limits the agents.
package selector

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Kinds of work, by what the work produces.
const (
	PeopleText = "people-text"
	Feature    = "feature"
	Hardest    = "hardest"
	ScopedCode = "scoped-code"
	Notes      = "notes"
	Easy       = "easy"
	SkillRun   = "skill-run"
)

// Option is one agent, model and effort a worker starts with; Effort "" leaves the agent's default (agy's effort
// is in its model slug).
type Option struct {
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
}

func (o Option) String() string {
	return strings.TrimSpace(fmt.Sprintf("%s %s %s", o.Agent, o.Model, o.Effort))
}

// Row is a kind of work and its options, best first: a project's pick is the first option its agents allow.
type Row struct {
	Kind    string
	What    string
	Options []Option
}

// Table is the default selector table every project's workers start by unless overridden via [selector.order] in projects.toml.
var Table = []Row{
	{PeopleText, "text for people: analysis, review findings, comparison, report, mail, draft, a note for a client or a disputed one",
		[]Option{{"claude", "opus", "medium"}, {"agy", "claude-opus-5-5-medium", ""}}},
	{Feature, "features, debugging, multi-PR work, anything unsure, flaky or integration tests",
		[]Option{{"claude", "opus", "medium"}, {"agy", "claude-opus-5-5-medium", ""}, {"codex", "gpt-6.2-astra", "high"}, {"agy", "gemini-4-neon-high", ""}, {"agy", "gemini-4-hydrogen-high", ""}}},
	{Hardest, "migrations, architecture, long unattended runs",
		[]Option{{"claude", "opus", "high"}, {"agy", "claude-opus-5-5-high", ""}, {"claude", "fable", "medium"}, {"codex", "gpt-6.2-astra", "xhigh"}}},
	{ScopedCode, "a fix or tests against a clear spec, docs for existing code, release chores",
		[]Option{{"agy", "gemini-4-neon-medium", ""}, {"codex", "gpt-6.2-sol", "medium"}, {"claude", "sonnet", "medium"}, {"agy", "gemini-4-hydrogen-medium", ""}, {"agy", "claude-opus-5-5-medium", ""}}},
	{Notes, "a call note for the team, a record of what a mail or record says",
		[]Option{{"agy", "gemini-4-neon-medium", ""}, {"claude", "sonnet", "medium"}, {"codex", "gpt-6.2-sol", "medium"}, {"agy", "gemini-4-hydrogen-medium", ""}}},
	{Easy, "find files, read logs, triage",
		[]Option{{"agy", "gemini-4-neon-low", ""}, {"claude", "haiku", ""}, {"codex", "gpt-6-luna", "medium"}, {"agy", "gemini-4-hydrogen-low", ""}}},
	// Claude only: the user's skills run only in Claude Code
	{SkillRun, "a routine on Claude skills (pr-care, triage); a review skill run on opus",
		[]Option{{"claude", "sonnet", "medium"}, {"claude", "opus", "medium"}}},
}

// known are the agents a project's agents entry may name; claude is always allowed.
var known = []string{"claude", "codex", "agy", "grok"}

// Kinds are the table's kinds, in its order.
func Kinds() []string {
	kinds := make([]string, len(Table))
	for i, row := range Table {
		kinds[i] = row.Kind
	}
	return kinds
}

// Allowed is the agents a project's agents entry allows: claude, plus each it names. An unknown agent is an error,
// and so is the drafts mode (codex:drafts), which needs read isolation dev doesn't have yet.
func Allowed(agents []string) ([]string, error) {
	allowed := []string{"claude"}
	for _, a := range agents {
		switch {
		case strings.HasSuffix(a, ":drafts"):
			return nil, fmt.Errorf("agents entry %q: drafts mode isn't in dev yet (it needs read isolation); leave %s out", a, strings.TrimSuffix(a, ":drafts"))
		case !slices.Contains(known, a):
			return nil, fmt.Errorf("unknown agent %q in the project's agents entry, want %s", a, strings.Join(known[1:], ", "))
		case !slices.Contains(allowed, a):
			allowed = append(allowed, a)
		}
	}
	return allowed, nil
}

// Request is a start's kind, its project's agents entry and the --agent, --model, --effort and --override it was
// given ("" for one not given), plus optional table overrides and quota filtering.
type Request struct {
	Kind                 string
	Agents               []string
	Agent, Model, Effort string
	Override             string
	Table                []Row          // nil uses default Table
	Quota                *QuotaSnapshot // nil skips quota filtering
	MinRemainingPct      float64        // 0 uses DefaultMinRemainingPct; < 0 disables quota filtering
	Now                  time.Time      // zero uses time.Now()
}

// SkippedOption records a row option skipped because its quota pool is below the threshold.
type SkippedOption struct {
	Option Option  `json:"option"`
	Pool   string  `json:"pool"`
	Pct    float64 `json:"remaining_pct"`
	Reason string  `json:"reason"`
}

// Result is what a start of r's kind starts with.
type Result struct {
	Kind         string          `json:"kind"`
	Pick         Option          `json:"pick"`  // the table's pick for the project after quota filtering
	Start        Option          `json:"start"` // what starts: the pick, the option of the row chosen, or the override's
	Alternatives []Option        `json:"alternatives,omitempty"`
	Skipped      []SkippedOption `json:"skipped,omitempty"`
	QuotaNote    string          `json:"quota_note,omitempty"`
	Allowed      []string        `json:"allowed"`
	What         string          `json:"what"`
	Override     string          `json:"override,omitempty"`
}

// ParseOption parses "agent:model", "agent:model:effort", or "grok" into an Option.
func ParseOption(spec string) (Option, error) {
	parts := strings.Split(strings.TrimSpace(spec), ":")
	if len(parts) < 1 || len(parts) > 3 || parts[0] == "" {
		return Option{}, fmt.Errorf("invalid selector option %q: want agent:model[:effort]", spec)
	}
	a := parts[0]
	if !slices.Contains(known, a) {
		return Option{}, fmt.Errorf("unknown agent %q in selector option %q", a, spec)
	}
	var model, effort string
	if len(parts) >= 2 {
		model = parts[1]
	}
	if len(parts) == 3 {
		effort = parts[2]
		if effort == "" {
			return Option{}, fmt.Errorf("invalid selector option %q: empty trailing effort", spec)
		}
	}
	if model == "" && a != "grok" {
		return Option{}, fmt.Errorf("invalid selector option %q: missing model", spec)
	}
	return Option{Agent: a, Model: model, Effort: effort}, nil
}

// ApplyOverrides clones base and replaces the option lists for any kinds present in order.
func ApplyOverrides(base []Row, order map[string][]string) ([]Row, error) {
	out := make([]Row, len(base))
	for i, row := range base {
		out[i] = Row{Kind: row.Kind, What: row.What, Options: slices.Clone(row.Options)}
	}
	for kind, specs := range order {
		idx := slices.IndexFunc(out, func(row Row) bool { return row.Kind == kind })
		if idx < 0 {
			return nil, fmt.Errorf("selector.order: unknown --kind %q, want %s", kind, strings.Join(Kinds(), ", "))
		}
		if len(specs) == 0 {
			return nil, fmt.Errorf("selector.order.%s: list cannot be empty", kind)
		}
		opts := make([]Option, len(specs))
		for i, s := range specs {
			o, err := ParseOption(s)
			if err != nil {
				return nil, fmt.Errorf("selector.order.%s: %w", kind, err)
			}
			opts[i] = o
		}
		out[idx].Options = opts
	}
	return out, nil
}

// ReviewOptions is the cross-model reviewer preference order across all 4 quota pools (claude, codex, agy-claude, agy-gemini).
var ReviewOptions = []Option{
	{"claude", "opus", "medium"},
	{"codex", "gpt-6.2-astra", "high"},
	{"agy", "claude-opus-5-5-medium", ""},
	{"agy", "gemini-4-neon-high", ""},
	{"codex", "gpt-6.2-sol", "medium"},
	{"agy", "gemini-4-hydrogen-high", ""},
}

// ReviewRequest selects a cross-model reviewer for code authored by Author, respecting allowed agents and quota pools.
type ReviewRequest struct {
	Author          string
	Agents          []string
	Options         []Option       // nil uses ReviewOptions
	Quota           *QuotaSnapshot // nil skips quota filtering
	MinRemainingPct float64        // 0 uses DefaultMinRemainingPct; < 0 disables quota filtering
	Now             time.Time      // zero uses time.Now()
}

// ModelFamily returns the underlying provider family of o ("anthropic", "openai", "google", "xai", etc.)
// so cross-model review never picks the same provider even when invoked via agy.
func ModelFamily(o Option) string {
	m := strings.ToLower(o.Model)
	switch o.Agent {
	case "claude":
		return "anthropic"
	case "codex":
		return "openai"
	case "grok":
		return "xai"
	case "agy":
		switch {
		case strings.Contains(m, "claude"):
			return "anthropic"
		case strings.Contains(m, "gpt"):
			return "openai"
		default:
			return "google"
		}
	default:
		return o.Agent
	}
}

// AuthorFamily normalizes --review-of (agent, provider alias, or agent:model) into a ModelFamily string.
// Bare "agy" is refused because Antigravity runs multiple provider families (Gemini, Claude, GPT); callers must pass agy:<model>.
func AuthorFamily(author string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(author))
	if strings.Contains(s, ":") {
		opt, err := ParseOption(s)
		if err != nil {
			return "", fmt.Errorf("--review-of %q: %w", author, err)
		}
		return ModelFamily(opt), nil
	}
	switch s {
	case "claude", "anthropic":
		return "anthropic", nil
	case "codex", "openai", "gpt":
		return "openai", nil
	case "google", "gemini":
		return "google", nil
	case "grok", "xai":
		return "xai", nil
	case "agy":
		return "", fmt.Errorf("--review-of %q: agy runs several model families; pass agy:<model> (or google/gemini)", author)
	default:
		return "", fmt.Errorf("unknown --review-of %q, want claude, codex, gemini, or agent:model", author)
	}
}

// ResolveReviewer picks the highest-ranked allowed reviewer whose ModelFamily differs from r.Author and whose quota pool
// meets r.MinRemainingPct (or the least-depleted pool when all candidate pools are below threshold).
func ResolveReviewer(r ReviewRequest) (Result, error) {
	authorFam, err := AuthorFamily(r.Author)
	if err != nil {
		return Result{}, err
	}
	allowed, err := Allowed(r.Agents)
	if err != nil {
		return Result{}, err
	}
	base := r.Options
	if base == nil {
		base = ReviewOptions
	}
	var opts []Option
	for _, o := range base {
		if slices.Contains(allowed, o.Agent) && ModelFamily(o) != authorFam {
			opts = append(opts, o)
		}
	}
	if len(opts) == 0 {
		return Result{}, fmt.Errorf("no allowed cross-model reviewer for %s (project allows %s; add another agent to projects.toml)",
			r.Author, strings.Join(allowed, ", "))
	}
	res := Result{
		Kind:    "review-of:" + authorFam,
		Allowed: allowed,
		What:    "cross-model review for " + authorFam + " code",
	}
	applyQuotaSelection(&res, opts, r.Quota, r.MinRemainingPct, r.Now)
	return res, nil
}

// Resolve picks r's start: with no --agent, --model or --effort the row's first option r's project allows (and above
// quota threshold when Quota is provided); else the first allowed option matching each one given (no --agent: the pick's
// agent; no --agent or --model: the pick's model). One outside the row needs an override's reason, and starts with the
// flags given, the rest from the row's first option of that agent (none in the row: --model is needed, but for grok,
// which takes none). A --model that is another agent's is refused, and so is an agent the project doesn't allow,
// override or not.
func Resolve(r Request) (Result, error) {
	table := r.Table
	if table == nil {
		table = Table
	}
	i := slices.IndexFunc(table, func(row Row) bool { return row.Kind == r.Kind })
	if i < 0 {
		return Result{}, fmt.Errorf("unknown --kind %q, want %s", r.Kind, strings.Join(Kinds(), ", "))
	}
	row := table[i]
	allowed, err := Allowed(r.Agents)
	if err != nil {
		return Result{}, err
	}
	if r.Agent != "" && !slices.Contains(allowed, r.Agent) {
		return Result{}, fmt.Errorf("the project doesn't allow %s (its agents entry in projects.toml allows %s): not even with --override", r.Agent, strings.Join(allowed, ", "))
	}
	if r.Override != "" && strings.TrimSpace(r.Override) == "" {
		return Result{}, errors.New("--override needs a reason")
	}
	var opts []Option
	for _, o := range row.Options {
		if slices.Contains(allowed, o.Agent) {
			opts = append(opts, o)
		}
	}
	if len(opts) == 0 {
		return Result{}, fmt.Errorf("the %s row has no option allowed by this project (%s)", r.Kind, strings.Join(allowed, ", "))
	}

	defaultPick := opts[0]
	res := Result{Kind: r.Kind, Allowed: allowed, What: row.What}
	skippedByIndex := applyQuotaSelection(&res, opts, r.Quota, r.MinRemainingPct, r.Now)

	if r.Agent == "" && r.Model == "" && r.Effort == "" {
		if r.Override != "" {
			return Result{}, fmt.Errorf("--override goes with --agent, --model or --effort outside the %s row", r.Kind)
		}
		return res, nil
	}
	// Resolve omitted --agent / --effort-only model against the unfiltered row default (defaultPick) so flag parsing
	// never flips meaning with transient quota.
	given := Option{Agent: cmp.Or(r.Agent, defaultPick.Agent), Model: r.Model, Effort: r.Effort}
	if other := modelAgent(table, r.Model); other != "" && other != given.Agent {
		return Result{}, fmt.Errorf("--model %s is %s's, not %s's: pass --agent %s", r.Model, other, given.Agent, other)
	}
	if r.Agent == "" && r.Model == "" {
		given.Model = defaultPick.Model
	}
	match := slices.IndexFunc(opts, func(o Option) bool {
		return o.Agent == given.Agent && (given.Model == "" || o.Model == given.Model) && (r.Effort == "" || o.Effort == r.Effort)
	})
	switch {
	case match >= 0 && r.Override != "":
		return Result{}, fmt.Errorf("%s is inside the %s row: drop --override", opts[match], r.Kind)
	case match >= 0:
		res.Start = opts[match]
		if sk, ok := skippedByIndex[match]; ok && res.QuotaNote == "" {
			res.QuotaNote = fmt.Sprintf("chosen option %s is below quota threshold (%s)", res.Start, sk.Reason)
		}
		return res, nil
	case r.Override == "":
		return Result{}, fmt.Errorf("%s is outside the %s row for this project (%s): pick one of them, or pass --override \"<why>\"",
			given, r.Kind, joinOptions(opts))
	}
	res.Start = given
	k := slices.IndexFunc(row.Options, func(o Option) bool { return o.Agent == given.Agent })
	// grok takes no --model: it starts on its own
	if k < 0 && r.Model == "" && given.Agent != "grok" {
		return Result{}, fmt.Errorf("the %s row has no %s option to take a model from: pass --model", r.Kind, given.Agent)
	}
	if k >= 0 {
		res.Start.Model = cmp.Or(r.Model, row.Options[k].Model)
		res.Start.Effort = cmp.Or(r.Effort, row.Options[k].Effort)
	}
	res.Override = r.Override
	return res, nil
}

func applyQuotaSelection(res *Result, opts []Option, quota *QuotaSnapshot, minRemainingPct float64, now time.Time) map[int]SkippedOption {
	if quota == nil || minRemainingPct < 0 {
		res.Pick = opts[0]
		res.Start = opts[0]
		res.Alternatives = opts[1:]
		return nil
	}
	minPct := minRemainingPct
	if minPct == 0 {
		minPct = DefaultMinRemainingPct
	}
	if now.IsZero() {
		now = time.Now()
	}
	var healthy []Option
	skippedByIndex := make(map[int]SkippedOption)
	for idx, o := range opts {
		pool := Pool(o.Agent, o.Model)
		if pct, known := quota.Remaining(pool, now); known && pct < minPct {
			sk := SkippedOption{
				Option: o,
				Pool:   pool,
				Pct:    pct,
				Reason: fmt.Sprintf("%s %.0f%% < %.0f%%", pool, pct, minPct),
			}
			res.Skipped = append(res.Skipped, sk)
			skippedByIndex[idx] = sk
			continue
		}
		healthy = append(healthy, o)
	}
	if len(healthy) > 0 {
		res.Pick = healthy[0]
		res.Start = healthy[0]
		res.Alternatives = healthy[1:]
		return skippedByIndex
	}
	// All allowed options are below threshold: pick the highest known remaining % (ties broken by row order).
	bestIdx := 0
	bestPct := skippedByIndex[0].Pct
	for idx := 1; idx < len(opts); idx++ {
		if pct := skippedByIndex[idx].Pct; pct > bestPct {
			bestPct = pct
			bestIdx = idx
		}
	}
	res.Pick = opts[bestIdx]
	res.Start = opts[bestIdx]
	for idx, o := range opts {
		if idx != bestIdx {
			res.Alternatives = append(res.Alternatives, o)
		}
	}
	res.QuotaNote = fmt.Sprintf("all allowed options below %.0f%% remaining quota; falling back to %s (%.0f%%)", minPct, res.Pick, bestPct)
	return skippedByIndex
}

// modelAgent is the agent whose table options name model, "" for none.
func modelAgent(table []Row, model string) string {
	for _, row := range table {
		if i := slices.IndexFunc(row.Options, func(o Option) bool { return o.Model == model }); i >= 0 {
			return row.Options[i].Agent
		}
	}
	return ""
}

func joinOptions(opts []Option) string {
	s := make([]string, len(opts))
	for i, o := range opts {
		s[i] = o.String()
	}
	return strings.Join(s, "; ")
}
