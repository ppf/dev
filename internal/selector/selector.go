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

	"github.com/ppf/dev/internal/wait"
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
		[]Option{{"claude", "opus", "medium"}, {"agy", "claude-opus-5-5-medium", ""}, {"codex", "gpt-6.3-astra", "medium"}, {"agy", "gemini-4-neon-medium", ""}, {"agy", "gemini-4-hydrogen-medium", ""}, {"opencode", "gemini-4-hydrogen", ""}}},
	{Hardest, "migrations, architecture, long unattended runs",
		[]Option{{"claude", "opus", "high"}, {"agy", "claude-opus-5-5-high", ""}, {"claude", "fable", "medium"}, {"codex", "gpt-6.3-astra", "high"}}},
	{ScopedCode, "a fix or tests against a clear spec, docs for existing code, release chores",
		[]Option{{"agy", "gemini-4-neon-medium", ""}, {"codex", "gpt-6.3-astra", "medium"}, {"claude", "sonnet", "medium"}, {"agy", "gemini-4-hydrogen-medium", ""}, {"agy", "claude-opus-5-5-medium", ""}, {"opencode", "gemini-4-hydrogen", ""}}},
	{Notes, "a call note for the team, a record of what a mail or record says",
		[]Option{{"agy", "gemini-4-neon-medium", ""}, {"claude", "sonnet", "medium"}, {"codex", "gpt-6.3-astra", "medium"}, {"agy", "gemini-4-hydrogen-medium", ""}, {"opencode", "gemini-4-neon", ""}}},
	{Easy, "find files, read logs, triage",
		[]Option{{"agy", "gemini-4-neon-low", ""}, {"claude", "haiku", ""}, {"codex", "gpt-6.3-astra", "low"}, {"agy", "gemini-4-hydrogen-low", ""}, {"opencode", "gemini-3.5-flash-lite", ""}}},
	// Claude only: the user's skills run only in Claude Code
	{SkillRun, "a routine on Claude skills (pr-care, triage); a review skill run on opus",
		[]Option{{"claude", "sonnet", "medium"}, {"claude", "opus", "medium"}}},
}

// known are the agents a project's agents entry may name; claude is always allowed.
var known = []string{"claude", "codex", "agy", "opencode"}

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
			return nil, fmt.Errorf("unknown agent %q in the project's agents entry in projects.toml, want %s", a, strings.Join(known[1:], ", "))
		case !slices.Contains(allowed, a):
			allowed = append(allowed, a)
		}
	}
	return allowed, nil
}

// modelEffortSuffixes are the effort suffixes a model family name in [selector.models] covers (e.g. gemini-4-neon -> -low to -xhigh).
var modelEffortSuffixes = []string{"-low", "-medium", "-high", "-xhigh"}

func modelMatches(entry, model string) bool {
	if model == entry {
		return true
	}
	if rest, ok := strings.CutPrefix(model, entry); ok {
		return slices.Contains(modelEffortSuffixes, rest)
	}
	return false
}

// ModelAllowed reports whether model is permitted for agentName under models (nil or an agent absent from models is open).
func ModelAllowed(models map[string][]string, agentName, model string) bool {
	if len(models) == 0 {
		return true
	}
	list, restricted := models[agentName]
	if !restricted {
		return true
	}
	if model == "" {
		return false
	}
	return slices.ContainsFunc(list, func(entry string) bool { return modelMatches(entry, model) })
}

// CheckModelAllowed returns an error naming the allowed list and config file when model is disallowed for agentName.
func CheckModelAllowed(models map[string][]string, agentName, model, source string) error {
	if ModelAllowed(models, agentName, model) {
		return nil
	}
	src := cmp.Or(source, "projects.toml")
	list := strings.Join(models[agentName], ", ")
	if model == "" {
		return fmt.Errorf("%s requires --model from the allowed models list (%s in %s)", agentName, list, src)
	}
	return fmt.Errorf("model %q for %s is not on the allowed models list (%s in %s)", model, agentName, list, src)
}

// ValidateModels checks models for unknown agents or empty lists (errors) and unknown model entries (warnings, not errors).
func ValidateModels(models map[string][]string, table []Row) (warnings []string, err error) {
	if len(models) == 0 {
		return nil, nil
	}
	if table == nil {
		table = Table
	}
	keys := make([]string, 0, len(models))
	for k := range models {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, a := range keys {
		if !slices.Contains(known, a) {
			return nil, fmt.Errorf("unknown agent %q in allowed models, want %s", a, strings.Join(known, ", "))
		}
		list := models[a]
		if len(list) == 0 {
			return nil, fmt.Errorf("allowed models for %s cannot be empty", a)
		}
		for _, entry := range list {
			if strings.TrimSpace(entry) == "" {
				return nil, fmt.Errorf("allowed models for %s contains an empty model name", a)
			}
			if !isKnownModel(table, a, entry) {
				warnings = append(warnings, fmt.Sprintf("unknown model %q for %s in allowed models (not in dev's table; kept on the list)", entry, a))
			}
		}
	}
	return warnings, nil
}

// knownExtraModels are real models an agent offers outside Table and ReviewOptions, so [selector.models]
// can allow them without ValidateModels warning "unknown model" and without adding them to any kind's row.
var knownExtraModels = []Option{
	{Agent: "agy", Model: "claude-sonnet-5-5-low"},
	{Agent: "agy", Model: "claude-sonnet-5-5-medium"},
	{Agent: "agy", Model: "claude-sonnet-5-5-high"},
	{Agent: "codex", Model: "gpt-6.2-sol"},
}

func isKnownModel(table []Row, agentName, entry string) bool {
	for _, row := range table {
		for _, o := range row.Options {
			if o.Agent == agentName && modelMatches(entry, o.Model) {
				return true
			}
		}
	}
	for _, opts := range ReviewOptions {
		for _, o := range opts {
			if o.Agent == agentName && modelMatches(entry, o.Model) {
				return true
			}
		}
	}
	for _, o := range knownExtraModels {
		if o.Agent == agentName && modelMatches(entry, o.Model) {
			return true
		}
	}
	return false
}

// CodexCap is the live Codex worker concurrency state checked when starting a new worker.
type CodexCap struct {
	MaxWorkers  int      // 0 disables total cap
	MaxHigh     int      // 0 disables high-effort cap
	Workers     []string // running non-boss Codex worker sessions
	HighWorkers []string // subset of Workers running at high effort (or above)
}

// IsCodexHigh reports whether o runs Codex at high effort or above.
func IsCodexHigh(o Option) bool {
	if o.Agent != "codex" {
		return false
	}
	switch strings.ToLower(o.Effort) {
	case "high", "xhigh", "max", "ultra":
		return true
	}
	return false
}

// Exceeded returns the cap reason if starting o would exceed c, or "" if allowed.
func (c *CodexCap) Exceeded(o Option) string {
	if c == nil || o.Agent != "codex" {
		return ""
	}
	if c.MaxWorkers > 0 && len(c.Workers) >= c.MaxWorkers {
		return fmt.Sprintf("codex cap %d/%d reached (%s)", len(c.Workers), c.MaxWorkers, strings.Join(c.Workers, ", "))
	}
	if c.MaxHigh > 0 && IsCodexHigh(o) && len(c.HighWorkers) >= c.MaxHigh {
		return fmt.Sprintf("codex high cap %d/%d reached (%s)", len(c.HighWorkers), c.MaxHigh, strings.Join(c.HighWorkers, ", "))
	}
	return ""
}

// Request is a start's kind, its project's agents entry and the --agent, --model, --effort and --override it was
// given ("" for one not given), plus optional table overrides, allowed model lists, Codex concurrency cap and quota filtering.
type Request struct {
	Kind                 string
	Change, Reason       string
	Agents               []string
	Agent, Model, Effort string
	Override             string
	Table                []Row               // nil uses default Table
	Models               map[string][]string // nil leaves all models allowed
	ModelsSource         string              // config path shown in refusal messages
	CodexCap             *CodexCap           // nil skips Codex worker concurrency cap
	Quota                *QuotaSnapshot      // nil skips quota filtering
	MinRemainingPct      float64             // 0 uses DefaultMinRemainingPct; < 0 disables quota filtering
	Now                  time.Time           // zero uses time.Now()
}

// SkippedOption records a row option skipped because its quota pool is below the threshold.
type SkippedOption struct {
	Option  Option     `json:"option"`
	Pool    string     `json:"pool"`
	Pct     float64    `json:"remaining_pct"`
	ResetAt *time.Time `json:"reset_at,omitempty"`
	Reason  string     `json:"reason"`
}

// Result is what a start of r's kind starts with.
type Result struct {
	Kind         string          `json:"kind"`
	Pick         Option          `json:"pick"`  // the table's pick for the project after quota filtering
	Start        Option          `json:"start"` // what starts: the pick, the option of the row chosen, or the override's
	Alternatives []Option        `json:"alternatives,omitempty"`
	Skipped      []SkippedOption `json:"skipped,omitempty"`
	QuotaNote    string          `json:"quota_note,omitempty"`
	Change       string          `json:"change,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	Note         string          `json:"note,omitempty"`
	Allowed      []string        `json:"allowed"`
	What         string          `json:"what"`
	Override     string          `json:"override,omitempty"`
	fellBack     bool
}

// FallbackLine says on one line what was skipped for the pick, "" when the first choice was taken.
func (r Result) FallbackLine() string {
	if r.QuotaNote != "" {
		return r.QuotaNote
	}
	if !r.fellBack || len(r.Skipped) == 0 {
		return ""
	}
	return fmt.Sprintf("picked %s (skipped %s)", r.Start, formatSkippedPools(r.Skipped))
}

// ParseOption parses "agent:model" or "agent:model:effort" into an Option.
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
		if a == "opencode" {
			return Option{}, fmt.Errorf("invalid selector option %q: OpenCode runs the plan model's own level, give no effort", spec)
		}
	}
	if model == "" {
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
			if o.Agent == "codex" && o.Effort != "" {
				return nil, fmt.Errorf("selector.order.%s: omit the Codex effort in %q and use --change instead", kind, s)
			}
			opts[i] = o
		}
		out[idx].Options = opts
	}
	return out, nil
}

// How hard a task or reviewed change is.
const (
	Simple = "simple"
	Normal = "normal"
	Hard   = "hard"
)

// Changes are the levels --change takes, easiest first.
var Changes = []string{Simple, Normal, Hard}

var changeEffort = map[string]string{Simple: "low", Normal: "medium", Hard: "high"}

// ReviewOptions is the cross-model reviewer preference order for each of Changes, so a fallback keeps the level.
var ReviewOptions = map[string][]Option{
	Simple: reviewers(changeEffort[Simple], "low"),
	Normal: reviewers(changeEffort[Normal], "medium"),
	Hard:   reviewers(changeEffort[Hard], "medium"),
}

// Codex has an effort of its own: medium is enough for a review on gpt-6.3-astra.
func reviewers(effort, codexEffort string) []Option {
	return []Option{
		{"claude", "opus", effort},
		{"codex", "gpt-6.3-astra", codexEffort},
		{"agy", "claude-opus-5-5-" + effort, ""},
		{"agy", "gemini-4-neon-" + effort, ""},
		{"agy", "gemini-4-hydrogen-" + effort, ""},
		{"opencode", "gemini-4-hydrogen", ""},
	}
}

// ReviewRequest selects a cross-model reviewer for code authored by Author, respecting allowed agents, allowed models and quota pools.
type ReviewRequest struct {
	Author string
	Change string // one of Changes, "" is Normal
	Agents []string
	// A start's flags, "" for one not given; Override is the reason to leave the level's options
	Agent, Model, Effort string
	Override             string
	CodexCap             *CodexCap           // nil skips Codex worker concurrency cap
	Models               map[string][]string // nil leaves all models allowed
	ModelsSource         string              // config path shown in refusal messages
	Quota                *QuotaSnapshot      // nil skips quota filtering
	MinRemainingPct      float64             // 0 uses DefaultMinRemainingPct; < 0 disables quota filtering
	Now                  time.Time           // zero uses time.Now()
}

// ModelFamily returns the underlying provider family of o ("anthropic", "openai", "google")
// so cross-model review never picks the same provider even when invoked via agy.
func ModelFamily(o Option) string {
	m := strings.ToLower(o.Model)
	switch o.Agent {
	case "claude":
		return "anthropic"
	case "codex":
		return "openai"
	case "opencode":
		return "google"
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
	case "google", "gemini", "opencode":
		return "google", nil
	case "agy":
		return "", fmt.Errorf("--review-of %q: agy runs several model families; pass agy:<model> (or google/gemini)", author)
	default:
		return "", fmt.Errorf("unknown --review-of %q, want claude, codex, gemini, opencode, or agent:model", author)
	}
}

// ResolveReviewer picks the highest-ranked allowed reviewer outside the author's family with sufficient quota.
// If none qualify, it refuses and reports the first known reset.
func ResolveReviewer(r ReviewRequest) (Result, error) {
	authorFam, err := AuthorFamily(r.Author)
	if err != nil {
		return Result{}, err
	}
	allowed, err := Allowed(r.Agents)
	if err != nil {
		return Result{}, err
	}
	change := cmp.Or(r.Change, Normal)
	base, ok := ReviewOptions[change]
	if !ok {
		return Result{}, fmt.Errorf("unknown --change %q, want %s", r.Change, strings.Join(Changes, ", "))
	}
	var opts []Option
	for _, o := range base {
		if slices.Contains(allowed, o.Agent) && ModelFamily(o) != authorFam && ModelAllowed(r.Models, o.Agent, o.Model) {
			opts = append(opts, o)
		}
	}
	if len(opts) == 0 {
		if len(r.Models) > 0 {
			return Result{}, fmt.Errorf("no allowed cross-model reviewer for %s, %s change (project allows %s, restricted by allowed models in %s)",
				r.Author, change, strings.Join(allowed, ", "), cmp.Or(r.ModelsSource, "projects.toml"))
		}
		return Result{}, fmt.Errorf("no allowed cross-model reviewer for %s (project allows %s; add another agent to projects.toml)",
			r.Author, strings.Join(allowed, ", "))
	}
	row := Row{Kind: "review-of:" + authorFam, What: "cross-model review for " + authorFam + " code, " + change + " change", Options: opts}
	agentName := cmp.Or(r.Agent, modelAgent([]Row{row}, r.Model), opts[0].Agent)
	if r.Override == "" && IsCodexHigh(Option{Agent: agentName, Effort: r.Effort}) {
		return Result{}, fmt.Errorf("a Codex review runs on medium at most, whatever the change: for --effort %s pass --override \"<why>\" (access, secrets, data loss)", r.Effort)
	}
	now := r.Now
	if now.IsZero() {
		now = time.Now()
	}
	res, err := resolve(Request{Kind: row.Kind, Table: []Row{row}, Agents: r.Agents, Agent: r.Agent, Model: r.Model, Effort: r.Effort, Override: r.Override,
		Models: r.Models, ModelsSource: r.ModelsSource, CodexCap: r.CodexCap, Quota: r.Quota, MinRemainingPct: r.MinRemainingPct, Now: now}, "")
	if err != nil {
		return Result{}, err
	}
	if ModelFamily(res.Start) == authorFam {
		return Result{}, fmt.Errorf("%s is the author's own model family (%s): not even with --override", res.Start, authorFam)
	}
	res.Change = change
	if res.Override == "" && slices.ContainsFunc(res.Skipped, func(sk SkippedOption) bool { return sk.Option == res.Start }) {
		resetInfo := "reset time unknown"
		if pool, at, ok := earliestReset(res.Skipped, now); ok {
			resetInfo = fmt.Sprintf("first reset: %s at %s", pool, wait.Clock(at, now))
		}
		return Result{}, fmt.Errorf("no cross-model reviewer for %s code has quota left (%s; %s excluded as author's family; %s); pass --no-quota to pick anyway",
			authorFam, formatSkippedPools(res.Skipped), authorFam, resetInfo)
	}
	if res.Start.Agent == "opencode" {
		res.Note = "OpenCode has no effort setting: it reviews a " + change + " change at the model's own level"
	}
	return res, nil
}

// Resolve picks r's start. Quota filtering accepts any positive Codex balance and uses the minimum for other pools.
// With no --agent, --model or --effort it picks the row's first eligible option. Otherwise it matches
// the given flags (no --agent: the pick's
// agent; no --agent or --model: the pick's model). One outside the row needs an override's reason, and starts with the
// flags given, the rest from the row's first option of that agent (when none, --model is needed). A --model
// that is another agent's is refused, and so is an agent the project doesn't allow, override or not.
func Resolve(r Request) (Result, error) {
	if r.Kind == Easy && r.Change == "" {
		r.Change = Simple
	}
	r.Change = cmp.Or(r.Change, Normal)
	effort, ok := changeEffort[r.Change]
	if !ok {
		return Result{}, fmt.Errorf("unknown --change %q, want %s", r.Change, strings.Join(Changes, ", "))
	}
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Change == Hard && r.Reason == "" {
		return Result{}, errors.New(`--change hard needs --reason "<why>" with --kind`)
	}
	if r.Change != Hard && r.Reason != "" {
		return Result{}, errors.New("--reason goes with --kind and --change hard")
	}
	if r.Kind == Hardest {
		effort = "high"
	}
	return resolve(r, effort)
}

// Review rows already have their own Codex effort.
func resolve(r Request, codexEffort string) (Result, error) {
	table := r.Table
	if table == nil {
		table = Table
	}
	i := slices.IndexFunc(table, func(row Row) bool { return row.Kind == r.Kind })
	if i < 0 {
		return Result{}, fmt.Errorf("unknown --kind %q, want %s", r.Kind, strings.Join(Kinds(), ", "))
	}
	row := table[i]
	if codexEffort != "" {
		row.Options = slices.Clone(row.Options)
		for i, o := range row.Options {
			if o.Agent == "codex" {
				row.Options[i].Effort = codexEffort
			}
		}
	}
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
	if _, err := ValidateModels(r.Models, table); err != nil {
		return Result{}, err
	}
	var opts []Option
	for _, o := range row.Options {
		if slices.Contains(allowed, o.Agent) && ModelAllowed(r.Models, o.Agent, o.Model) {
			opts = append(opts, o)
		}
	}
	if len(opts) == 0 {
		if len(r.Models) > 0 {
			return Result{}, fmt.Errorf("the %s row has no option left for this project (%s) after allowed models in %s",
				r.Kind, strings.Join(allowed, ", "), cmp.Or(r.ModelsSource, "projects.toml"))
		}
		return Result{}, fmt.Errorf("the %s row has no option allowed by this project (%s)", r.Kind, strings.Join(allowed, ", "))
	}

	defaultPick := opts[0]
	res := Result{Kind: r.Kind, Change: r.Change, Reason: r.Reason, Allowed: allowed, What: row.What}
	skippedByIndex, healthy := applyQuotaSelection(&res, opts, r.Quota, r.MinRemainingPct, r.CodexCap, r.Now)
	// Returned only once the flags are known to be right
	var full error
	if reason := r.CodexCap.Exceeded(res.Pick); reason != "" {
		full = fmt.Errorf("the %s row has nothing left to fall back to: %s; wait for one to finish", r.Kind, reason)
	}

	if r.Agent == "" && r.Model == "" && r.Effort == "" {
		if r.Override != "" {
			return Result{}, fmt.Errorf("--override goes with --agent, --model or --effort outside the %s row", r.Kind)
		}
		return res, full
	}
	// Resolve omitted --agent / --effort-only model against the unfiltered row default (defaultPick) so flag parsing
	// never flips meaning with transient quota.
	given := Option{Agent: cmp.Or(r.Agent, defaultPick.Agent), Model: r.Model, Effort: r.Effort}
	// A name both run (gemini-4-neon: OpenCode's model, agy's family) is the agent's --agent names
	if other := modelAgent(table, r.Model); other != "" && other != given.Agent && (r.Agent == "" || !isKnownModel(table, r.Agent, r.Model)) {
		return Result{}, fmt.Errorf("--model %s is %s's, not %s's: pass --agent %s", r.Model, other, given.Agent, other)
	}
	if r.Agent == "" && r.Model == "" {
		given.Model = defaultPick.Model
	}
	if given.Model != "" {
		if err := CheckModelAllowed(r.Models, given.Agent, given.Model, r.ModelsSource); err != nil {
			return Result{}, err
		}
	}
	matchesModel := func(o Option) bool {
		return o.Agent == given.Agent && (given.Model == "" || o.Model == given.Model)
	}
	matches := func(o Option) bool {
		return matchesModel(o) && (r.Effort == "" || o.Effort == r.Effort)
	}
	match := slices.IndexFunc(opts, matches)
	if _, out := skippedByIndex[match]; out && r.Override == "" {
		// Another option as asked for comes before the fallback to another agent
		if i := slices.IndexFunc(healthy, matches); i >= 0 {
			res.Start, res.fellBack = healthy[i], true
			return res, nil
		}
	}
	switch {
	case match >= 0:
		sk, out := skippedByIndex[match]
		switch {
		case !out && r.Override != "":
			return Result{}, fmt.Errorf("%s is inside the %s row: drop --override", opts[match], r.Kind)
		case !out:
			res.Start = opts[match]
			res.fellBack = false
			return res, nil
		case r.Override != "":
			res.Start = opts[match]
			res.Override = r.Override
			res.fellBack = false
			res.QuotaNote = fmt.Sprintf("override keeps %s despite skip (%s)", res.Start, sk.Reason)
			return res, nil
		case len(healthy) > 0:
			ordered := orderFallback(opts[match], healthy)
			res.Start = ordered[0]
			res.fellBack = true
			res.QuotaNote = fmt.Sprintf("picked %s (skipped %s)", res.Start, formatSkippedPools(skippedForFallback(opts[match], res.Skipped)))
			return res, nil
		default:
			// All options in the row are skipped: keep applyQuotaSelection's fallback pick and note.
			res.Start = res.Pick
			res.fellBack = true
			return res, full
		}
	case r.Override == "":
		if codexEffort != "" && r.Kind != Hardest && given.Agent == "codex" && slices.ContainsFunc(opts, matchesModel) {
			for level, effort := range changeEffort {
				if effort != given.Effort {
					continue
				}
				flags := "--change " + level
				if level == Hard {
					flags += ` --reason "<why>"`
				} else if r.Reason != "" {
					flags += " without --reason"
				}
				return Result{}, fmt.Errorf("--effort %s is outside the %s row for Codex: use %s", effort, r.Kind, flags)
			}
		}
		return Result{}, fmt.Errorf("%s is outside the %s row for this project (%s): pick one of them, or pass --override \"<why>\"",
			given, r.Kind, joinOptions(opts))
	}
	res.Start = given
	k := slices.IndexFunc(row.Options, func(o Option) bool { return o.Agent == given.Agent })
	if k < 0 && r.Model == "" {
		return Result{}, fmt.Errorf("the %s row has no %s option to take a model from: pass --model", r.Kind, given.Agent)
	}
	if k >= 0 {
		res.Start.Model = cmp.Or(r.Model, row.Options[k].Model)
		res.Start.Effort = cmp.Or(r.Effort, row.Options[k].Effort)
	}
	if res.Start.Agent == "codex" && res.Start.Effort == "" {
		res.Start.Effort = codexEffort
	}
	if err := CheckModelAllowed(r.Models, res.Start.Agent, res.Start.Model, r.ModelsSource); err != nil {
		return Result{}, err
	}
	res.Override = r.Override
	// The row's skips didn't choose it
	res.fellBack, res.QuotaNote = false, ""
	return res, nil
}

func quotaLow(pool string, pct, minPct float64) bool {
	if pool == "codex" {
		return pct <= 0
	}
	return pct < minPct
}

func applyQuotaSelection(res *Result, opts []Option, quota *QuotaSnapshot, minRemainingPct float64, cap *CodexCap, now time.Time) (map[int]SkippedOption, []Option) {
	useQuota := quota != nil && minRemainingPct >= 0
	if !useQuota && cap == nil {
		res.Pick = opts[0]
		res.Start = opts[0]
		res.Alternatives = opts[1:]
		return nil, opts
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
		if useQuota {
			if pct, known := quota.Remaining(pool, now); known && quotaLow(pool, pct, minPct) {
				reason := fmt.Sprintf("%s %.0f%% < %.0f%%", pool, pct, minPct)
				if pool == "codex" {
					reason = "codex 0% remaining"
				}
				var resetAt *time.Time
				if pq, ok := quota.Pools[pool]; ok && pq.ResetAt != nil && !pq.ResetAt.IsZero() && pq.ResetAt.After(now) {
					resetAt = pq.ResetAt
					reason += ", resets " + wait.Clock(*resetAt, now)
				}
				sk := SkippedOption{
					Option:  o,
					Pool:    pool,
					Pct:     pct,
					ResetAt: resetAt,
					Reason:  reason,
				}
				res.Skipped = append(res.Skipped, sk)
				skippedByIndex[idx] = sk
				continue
			}
		}
		// After the quota, whose reason says when it ends
		if reason := cap.Exceeded(o); reason != "" {
			sk := SkippedOption{Option: o, Pool: pool, Reason: reason}
			res.Skipped = append(res.Skipped, sk)
			skippedByIndex[idx] = sk
			continue
		}
		healthy = append(healthy, o)
	}
	if len(healthy) > 0 {
		if _, firstOut := skippedByIndex[0]; firstOut {
			healthy = orderFallback(opts[0], healthy)
			res.fellBack = true
		}
		res.Pick = healthy[0]
		res.Start = healthy[0]
		res.Alternatives = healthy[1:]
		return skippedByIndex, healthy
	}
	// All allowed options are skipped: pick the highest remaining % (ties broken by row order), one over the Codex cap last.
	bestIdx, bestPct := 0, -1.0
	for idx, o := range opts {
		if pct := skippedByIndex[idx].Pct; pct > bestPct && cap.Exceeded(o) == "" {
			bestIdx, bestPct = idx, pct
		}
	}
	bestPct = max(bestPct, 0)
	res.Pick = opts[bestIdx]
	res.Start = opts[bestIdx]
	res.fellBack = true
	for idx, o := range opts {
		if idx != bestIdx {
			res.Alternatives = append(res.Alternatives, o)
		}
	}
	if pool, at, ok := earliestReset(res.Skipped, now); ok {
		res.QuotaNote = fmt.Sprintf("all allowed options skipped (%s; first reset: %s at %s); falling back to %s (%.0f%%)", formatSkippedPools(res.Skipped), pool, wait.Clock(at, now), res.Pick, bestPct)
	} else {
		res.QuotaNote = fmt.Sprintf("all allowed options skipped (%s); falling back to %s (%.0f%%)", formatSkippedPools(res.Skipped), res.Pick, bestPct)
	}
	return skippedByIndex, nil
}

// orderFallback orders healthy alternatives when from is out of quota: falling back from Codex prefers Google
// (agy-gemini) before Claude (claude, then agy-claude), OpenCode last, preserving row order within each pool.
func orderFallback(from Option, healthy []Option) []Option {
	if Pool(from.Agent, from.Model) != "codex" {
		return healthy
	}
	out := slices.Clone(healthy)
	slices.SortStableFunc(out, func(a, b Option) int {
		return cmp.Compare(codexFallbackRank(Pool(a.Agent, a.Model)), codexFallbackRank(Pool(b.Agent, b.Model)))
	})
	return out
}

func codexFallbackRank(pool string) int {
	switch pool {
	case "agy-gemini":
		return 0
	case "claude":
		return 1
	case "agy-claude":
		return 2
	case "opencode":
		// Blind: a used-up month shows only as a fresh limit hit each hour
		return 4
	default:
		return 3
	}
}

// skippedForFallback puts from's skipped pool first so fallback notes lead with what was requested.
func skippedForFallback(from Option, skipped []SkippedOption) []SkippedOption {
	fromPool := Pool(from.Agent, from.Model)
	out := slices.Clone(skipped)
	rank := func(pool string) int {
		switch fromPool {
		case pool:
			return -1
		case "codex":
			return codexFallbackRank(pool)
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b SkippedOption) int { return cmp.Compare(rank(a.Pool), rank(b.Pool)) })
	return out
}

// formatSkippedPools renders skipped options deduplicated by pool on one line.
func formatSkippedPools(skipped []SkippedOption) string {
	seen := make(map[string]bool, len(skipped))
	var parts []string
	for _, sk := range skipped {
		if seen[sk.Pool] {
			continue
		}
		seen[sk.Pool] = true
		parts = append(parts, sk.Reason)
	}
	return strings.Join(parts, "; ")
}

func earliestReset(skipped []SkippedOption, now time.Time) (pool string, at time.Time, ok bool) {
	for _, sk := range skipped {
		if sk.ResetAt == nil || sk.ResetAt.IsZero() || !sk.ResetAt.After(now) {
			continue
		}
		if !ok || sk.ResetAt.Before(at) {
			pool, at, ok = sk.Pool, *sk.ResetAt, true
		}
	}
	return pool, at, ok
}

// NextFallback names the next allowed agent with quota left once exhaustedPool hits its limit.
func NextFallback(exhaustedPool string, allowed []string, models map[string][]string, quota *QuotaSnapshot, minRemainingPct float64, now time.Time) string {
	minPct := minRemainingPct
	if minPct == 0 {
		minPct = DefaultMinRemainingPct
	}
	if now.IsZero() {
		now = time.Now()
	}
	var order []string
	switch exhaustedPool {
	case "codex":
		order = []string{"agy-gemini", "claude", "agy-claude", "opencode"}
	case "agy-gemini":
		order = []string{"codex", "claude", "agy-claude", "opencode"}
	case "agy-claude":
		order = []string{"claude", "codex", "agy-gemini", "opencode"}
	case "opencode":
		order = []string{"codex", "agy-gemini", "claude", "agy-claude"}
	default:
		order = []string{"agy-claude", "codex", "agy-gemini", "opencode"}
	}
	for _, pool := range order {
		agentName, family, shared := strings.Cut(pool, "-")
		if !slices.Contains(allowed, agentName) || !poolAllowedByModels(models, agentName, pool) {
			continue
		}
		if pct, known := quota.Remaining(pool, now); known && minPct > 0 && quotaLow(pool, pct, minPct) {
			continue
		}
		if shared {
			return fmt.Sprintf("%s (%s)", agentName, family)
		}
		return agentName
	}
	return "none (all allowed pools low)"
}

func poolAllowedByModels(models map[string][]string, agentName, pool string) bool {
	if len(models) == 0 {
		return true
	}
	list, restricted := models[agentName]
	if !restricted {
		return true
	}
	if len(list) == 0 {
		return false
	}
	if agentName != "agy" {
		return true
	}
	return slices.ContainsFunc(list, func(entry string) bool {
		return Pool(agentName, entry) == pool
	})
}

// modelAgent is the agent whose table or known models name model, "" for none. Table comes after table, which may
// leave a model out (a review's has no author's family).
func modelAgent(table []Row, model string) string {
	rows := slices.Concat(table, Table)
	for change, opts := range ReviewOptions {
		rows = append(rows, Row{Kind: change, Options: opts})
	}
	for _, row := range rows {
		if i := slices.IndexFunc(row.Options, func(o Option) bool { return o.Model == model }); i >= 0 {
			return row.Options[i].Agent
		}
	}
	for _, o := range knownExtraModels {
		if o.Model == model {
			return o.Agent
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
