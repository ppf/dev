// Package selector picks a worker's agent, model and effort from one table for every project: the coordinator
// names the kind of work (dev agent start --kind), the project's agents entry in projects.toml limits the agents.
package selector

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// Table is the one table every project's workers start by. Every row has a Claude option, so every project has a pick.
var Table = []Row{
	{PeopleText, "text for people: analysis, review findings, comparison, report, mail, draft, a note for a client or a disputed one",
		[]Option{{"claude", "opus", "medium"}}},
	{Feature, "features, debugging, multi-PR work, anything unsure, flaky or integration tests",
		[]Option{{"claude", "opus", "medium"}, {"codex", "gpt-6.2-astra", "high"}, {"agy", "gemini-4-hydrogen-high", ""}}},
	{Hardest, "migrations, architecture, long unattended runs",
		[]Option{{"claude", "opus", "high"}, {"claude", "fable", "medium"}, {"codex", "gpt-6.2-astra", "xhigh"}}},
	// Codex first: the pilot (from December 2026) runs on every project that allows codex
	{ScopedCode, "a fix or tests against a clear spec, docs for existing code, release chores",
		[]Option{{"codex", "gpt-6.2-sol", "medium"}, {"claude", "sonnet", "medium"}, {"agy", "gemini-4-hydrogen-medium", ""}}},
	{Notes, "a call note for the team, a record of what a mail or record says",
		[]Option{{"claude", "sonnet", "medium"}, {"codex", "gpt-6.2-sol", "medium"}, {"agy", "gemini-4-hydrogen-medium", ""}}},
	{Easy, "find files, read logs, triage",
		[]Option{{"claude", "haiku", ""}, {"codex", "gpt-6-luna", "medium"}}},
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
// given ("" for one not given).
type Request struct {
	Kind                 string
	Agents               []string
	Agent, Model, Effort string
	Override             string
}

// Result is what a start of r's kind starts with.
type Result struct {
	Kind         string   `json:"kind"`
	Pick         Option   `json:"pick"`  // the table's pick for the project (a takeover's: the row's first Claude option)
	Start        Option   `json:"start"` // what starts: the pick, the option of the row chosen, or the override's
	Alternatives []Option `json:"alternatives,omitempty"`
	Allowed      []string `json:"allowed"`
	What         string   `json:"what"`
	Override     string   `json:"override,omitempty"`
}

// Resolve picks r's start: with no --agent, --model or --effort the row's first option r's project allows; else
// the first allowed option matching each one given (no --agent: the pick's agent; no --agent or --model: the pick's model). One outside the row needs an
// override's reason, and starts with the flags given, the rest from the row's first option of that agent (none in
// the row: --model is needed, but for grok, which takes none). A --model that is another agent's is refused, and so
// is an agent the project doesn't allow, override or not.
func Resolve(r Request) (Result, error) {
	i := slices.IndexFunc(Table, func(row Row) bool { return row.Kind == r.Kind })
	if i < 0 {
		return Result{}, fmt.Errorf("unknown --kind %q, want %s", r.Kind, strings.Join(Kinds(), ", "))
	}
	row := Table[i]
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
	res := Result{Kind: r.Kind, Pick: opts[0], Start: opts[0], Alternatives: opts[1:], Allowed: allowed, What: row.What}
	if r.Agent == "" && r.Model == "" && r.Effort == "" {
		if r.Override != "" {
			return Result{}, fmt.Errorf("--override goes with --agent, --model or --effort outside the %s row", r.Kind)
		}
		return res, nil
	}
	given := Option{Agent: cmp.Or(r.Agent, res.Pick.Agent), Model: r.Model, Effort: r.Effort}
	if other := modelAgent(r.Model); other != "" && other != given.Agent {
		return Result{}, fmt.Errorf("--model %s is %s's, not %s's: pass --agent %s", r.Model, other, given.Agent, other)
	}
	// --effort alone keeps the pick's model: never a model switch the flags don't name
	if r.Agent == "" && r.Model == "" {
		given.Model = res.Pick.Model
	}
	match := slices.IndexFunc(opts, func(o Option) bool {
		return o.Agent == given.Agent && (given.Model == "" || o.Model == given.Model) && (r.Effort == "" || o.Effort == r.Effort)
	})
	switch {
	case match >= 0 && r.Override != "":
		return Result{}, fmt.Errorf("%s is inside the %s row: drop --override", opts[match], r.Kind)
	case match >= 0:
		res.Start = opts[match]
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

// modelAgent is the agent whose table options name model, "" for none.
func modelAgent(model string) string {
	for _, row := range Table {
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
