package selector

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
)

var (
	opusMedium   = Option{"claude", "opus", "medium"}
	opusHigh     = Option{"claude", "opus", "high"}
	sonnetMedium = Option{"claude", "sonnet", "medium"}
	haiku        = Option{"claude", "haiku", ""}
	codexSol     = Option{"codex", "gpt-6.2-sol", "medium"}
	codexAstra   = Option{"codex", "gpt-6.2-astra", "high"}
	agyNeonMed   = Option{"agy", "gemini-4-neon-medium", ""}
	agyNeonLow   = Option{"agy", "gemini-4-neon-low", ""}
	agyHydMed    = Option{"agy", "gemini-4-hydrogen-medium", ""}
)

// TestResolvePick is each kind's pick on a project with no agents entry (Claude only) and on one allowing codex and agy.
func TestResolvePick(t *testing.T) {
	both := []string{"codex", "agy"}
	tests := []struct {
		kind   string
		agents []string
		want   Option
	}{
		{PeopleText, nil, opusMedium},
		{PeopleText, both, opusMedium},
		{Feature, nil, opusMedium},
		{Feature, both, opusMedium},
		{Hardest, nil, opusHigh},
		{Hardest, both, opusHigh},
		{ScopedCode, nil, sonnetMedium},
		{ScopedCode, both, agyNeonMed},
		{ScopedCode, []string{"codex"}, codexSol},
		{ScopedCode, []string{"agy"}, agyNeonMed},
		{Notes, nil, sonnetMedium},
		{Notes, both, agyNeonMed},
		{Notes, []string{"codex"}, sonnetMedium},
		{Easy, nil, haiku},
		{Easy, both, agyNeonLow},
		{Easy, []string{"codex"}, haiku},
		{SkillRun, nil, sonnetMedium},
		{SkillRun, both, sonnetMedium},
	}
	for _, tt := range tests {
		got, err := Resolve(Request{Kind: tt.kind, Agents: tt.agents})
		if err != nil {
			t.Errorf("%s with %v: %v", tt.kind, tt.agents, err)
			continue
		}
		if got.Pick != tt.want || got.Start != tt.want {
			t.Errorf("%s with %v: pick %v, start %v; want %v", tt.kind, tt.agents, got.Pick, got.Start, tt.want)
		}
		for _, alt := range got.Alternatives {
			if alt.Agent != "claude" && !slices.Contains(tt.agents, alt.Agent) {
				t.Errorf("%s with %v: alternative %v not allowed", tt.kind, tt.agents, alt)
			}
		}
	}
}

func TestResolveChoice(t *testing.T) {
	both := []string{"codex", "agy"}
	tests := []struct {
		name     string
		req      Request
		want     Option
		override bool
		wantErr  string
	}{
		{name: "codex alternative inside the row", req: Request{Kind: Feature, Agents: both, Agent: "codex"}, want: codexAstra},
		{name: "agy alternative inside the row (hydrogen)", req: Request{Kind: ScopedCode, Agents: both, Agent: "agy", Model: "gemini-4-hydrogen-medium"}, want: agyHydMed},
		{name: "agy alternative inside the row defaults to row first agy", req: Request{Kind: ScopedCode, Agents: both, Agent: "agy"}, want: agyNeonMed},
		{name: "claude alternative to the agy pick", req: Request{Kind: ScopedCode, Agents: both, Agent: "claude"}, want: sonnetMedium},
		{name: "effort alone keeps the pick's agent", req: Request{Kind: Feature, Agents: both, Effort: "high"}, wantErr: "outside the feature row"},
		{name: "effort alone with override stays claude", req: Request{Kind: Feature, Agents: both, Effort: "high", Override: "fell short"},
			want: Option{"claude", "opus", "high"}, override: true},
		{name: "effort alone keeps the pick's model", req: Request{Kind: Hardest, Effort: "medium"}, wantErr: "claude opus medium is outside the hardest row"},
		{name: "agent and effort reach another model of the row", req: Request{Kind: Hardest, Agent: "claude", Effort: "medium"}, want: Option{"claude", "fable", "medium"}},
		{name: "model inside the row", req: Request{Kind: SkillRun, Model: "opus"}, want: opusMedium},
		{name: "disallowed agent", req: Request{Kind: ScopedCode, Agent: "codex"}, wantErr: "doesn't allow codex"},
		{name: "disallowed agent with override", req: Request{Kind: ScopedCode, Agent: "codex", Override: "user asked"}, wantErr: "doesn't allow codex"},
		{name: "override inside the allow-list", req: Request{Kind: Notes, Agents: both, Agent: "codex", Model: "gpt-6.2-astra", Effort: "xhigh", Override: "user asked"},
			want: Option{"codex", "gpt-6.2-astra", "xhigh"}, override: true},
		{name: "override fills the agent's row model", req: Request{Kind: ScopedCode, Agent: "claude", Effort: "high", Override: "fell short"},
			want: Option{"claude", "sonnet", "high"}, override: true},
		{name: "override with an agent the row lacks needs a model", req: Request{Kind: SkillRun, Agents: both, Agent: "agy", Override: "user asked"}, wantErr: "the skill-run row has no agy option"},
		{name: "override with an agent the row lacks and a model", req: Request{Kind: SkillRun, Agents: both, Agent: "agy", Model: "gemini-4-hydrogen-high", Override: "user asked"},
			want: Option{"agy", "gemini-4-hydrogen-high", ""}, override: true},
		{name: "grok override starts on grok's own model", req: Request{Kind: Feature, Agents: []string{"grok"}, Agent: "grok", Override: "user asked"},
			want: Option{"grok", "", ""}, override: true},
		{name: "another agent's model without --agent", req: Request{Kind: Feature, Model: "gpt-6.2-astra", Override: "try it"}, wantErr: "--model gpt-6.2-astra is codex's, not claude's: pass --agent codex"},
		{name: "another agent's model with --agent", req: Request{Kind: Feature, Agent: "claude", Model: "gpt-6.2-sol", Override: "try it"}, wantErr: "--model gpt-6.2-sol is codex's, not claude's"},
		{name: "override for a choice inside the row", req: Request{Kind: Feature, Agent: "claude", Model: "opus", Override: "why"}, wantErr: "inside the feature row"},
		{name: "blank override", req: Request{Kind: Feature, Model: "fable", Override: "  "}, wantErr: "--override needs a reason"},
		{name: "unknown kind", req: Request{Kind: "chores"}, wantErr: `unknown --kind "chores"`},
		{name: "unknown agent in entry", req: Request{Kind: Feature, Agents: []string{"codx"}}, wantErr: `unknown agent "codx"`},
		{name: "drafts refused", req: Request{Kind: Feature, Agents: []string{"codex:drafts"}}, wantErr: "drafts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Resolve(tt.req)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Start != tt.want || (got.Override != "") != tt.override {
				t.Fatalf("start %v, override %q; want %v, override %v", got.Start, got.Override, tt.want, tt.override)
			}
		})
	}
}

// TestTable checks every row starts on Claude (the pick wherever no other agent is allowed) and takes only
// known agents and efforts.
func TestTable(t *testing.T) {
	if len(Table) != len(Kinds()) {
		t.Fatalf("Kinds %v for %d rows", Kinds(), len(Table))
	}
	for _, row := range Table {
		if !slices.ContainsFunc(row.Options, func(o Option) bool { return o.Agent == "claude" }) {
			t.Errorf("%s: no Claude option", row.Kind)
		}
		for _, o := range row.Options {
			if !slices.Contains(known, o.Agent) || o.Model == "" {
				t.Errorf("%s: option %v", row.Kind, o)
			}
			if o.Agent == "agy" && o.Effort != "" {
				t.Errorf("%s: agy's effort is in its model slug, not %q", row.Kind, o.Effort)
			}
			efforts := agent.Efforts
			if o.Agent == agent.Codex {
				efforts = agent.CodexEfforts
			}
			if o.Effort != "" && !slices.Contains(efforts, o.Effort) {
				t.Errorf("%s: option %v: effort not in %v", row.Kind, o, efforts)
			}
		}
	}
}

func TestLog(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	delivered := true
	for _, e := range []Entry{
		{Event: "start", Session: "dev-a", Kind: "none", Agent: "claude"},
		{Event: "close", Session: "dev-a", Delivered: &delivered},
	} {
		if err := Log(e); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "selector.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("log = %q, want 2 lines", raw)
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines[1]), &e); err != nil || e.Event != "close" || e.Delivered == nil || !*e.Delivered || e.Time.IsZero() {
		t.Fatalf("line 2 = %s (%v)", lines[1], err)
	}
}

func TestResolveWithOverridesAndQuota(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	both := []string{"codex", "agy"}

	// Overrides reorder a row and update modelAgent checks.
	tbl, err := ApplyOverrides(Table, map[string][]string{
		ScopedCode: {"codex:gpt-6.2-sol:medium", "agy:gemini-4-neon-medium", "claude:sonnet:medium"},
		Feature:    {"agy:gemini-4-custom-pro", "claude:opus:medium"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	res, err := Resolve(Request{Kind: ScopedCode, Agents: both, Table: tbl})
	if err != nil || res.Pick != codexSol {
		t.Fatalf("override pick = %v, %v; want %v", res.Pick, err, codexSol)
	}
	if _, err := Resolve(Request{Kind: Feature, Agents: both, Agent: "claude", Model: "gemini-4-custom-pro", Override: "try", Table: tbl}); err == nil || !strings.Contains(err.Error(), "not claude's") {
		t.Fatalf("modelAgent on overridden table = %v", err)
	}

	// Quota skips agy-gemini below threshold, leaving codex, while agy-claude remains separate.
	q := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"agy-gemini": {RemainingPct: 5, Known: true},
			"agy-claude": {RemainingPct: 95, Known: true},
			"codex":      {RemainingPct: 50, Known: true},
		},
	}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: q, Now: now})
	if err != nil {
		t.Fatalf("Resolve quota: %v", err)
	}
	if res.Pick != codexSol || res.Start != codexSol {
		t.Fatalf("quota fallback pick = %v; want %v", res.Pick, codexSol)
	}
	if len(res.Skipped) != 2 || res.Skipped[0].Pool != "agy-gemini" || res.Skipped[1].Pool != "agy-gemini" {
		t.Fatalf("Skipped = %+v, want both agy-gemini entries skipped", res.Skipped)
	}

	// PeopleText uses claude first and agy-claude second (not affected by low agy-gemini).
	qClaudeLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 0, Known: true},
			"agy-gemini": {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 90, Known: true},
		},
	}
	res, err = Resolve(Request{Kind: PeopleText, Agents: []string{"agy"}, Quota: qClaudeLow, Now: now})
	if err != nil {
		t.Fatalf("PeopleText agy-claude backup: %v", err)
	}
	wantAgyClaude := Option{"agy", "claude-opus-5-5-medium", ""}
	if res.Pick != wantAgyClaude {
		t.Fatalf("PeopleText backup = %v, want %v", res.Pick, wantAgyClaude)
	}

	// All allowed options low -> pick highest remaining with QuotaNote.
	qAllLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"agy-gemini": {RemainingPct: 2, Known: true},
			"agy-claude": {RemainingPct: 1, Known: true},
			"codex":      {RemainingPct: 7, Known: true},
			"claude":     {RemainingPct: 0, Known: true},
		},
	}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: qAllLow, Now: now})
	if err != nil {
		t.Fatalf("all low: %v", err)
	}
	if res.Pick != codexSol || res.QuotaNote == "" {
		t.Fatalf("all low pick = %v, note=%q; want %v", res.Pick, res.QuotaNote, codexSol)
	}

	// Explicit --model or --effort without --agent still resolves against unfiltered row default even when that pool is low.
	res, err = Resolve(Request{Kind: Feature, Agents: both, Model: "opus", Quota: qClaudeLow, Now: now})
	if err != nil || res.Start != opusMedium || res.QuotaNote == "" {
		t.Fatalf("explicit --model opus with low claude = %+v, err=%v; want start=%v with QuotaNote", res, err, opusMedium)
	}
	res, err = Resolve(Request{Kind: Hardest, Agents: both, Effort: "medium", Quota: qClaudeLow, Now: now})
	if err == nil || !strings.Contains(err.Error(), "claude opus medium is outside the hardest row") {
		t.Fatalf("explicit --effort medium alone should stay against unfiltered claude opus: got %v, %v", res, err)
	}
}

func TestResolveReviewer(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	both := []string{"codex", "agy"}

	// Claude author never receives Claude CLI or agy:claude-opus-5-5-medium; defaults to codex with no quota snapshot
	res, err := ResolveReviewer(ReviewRequest{Author: "claude", Agents: both})
	if err != nil || res.Pick != (Option{"codex", "gpt-6.2-astra", "high"}) {
		t.Fatalf("review-of claude = %+v, %v", res, err)
	}
	for _, alt := range append([]Option{res.Pick}, res.Alternatives...) {
		if ModelFamily(alt) == "anthropic" {
			t.Errorf("review-of claude offered anthropic option %v", alt)
		}
	}

	// Codex exhausted -> Claude author skips agy-claude too and falls back to agy Gemini
	qCodexLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex":      {RemainingPct: 3, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
			"agy-gemini": {RemainingPct: 80, Known: true},
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "claude", Agents: both, Quota: qCodexLow, Now: now})
	if err != nil || res.Pick != (Option{"agy", "gemini-4-neon-high", ""}) {
		t.Fatalf("review-of claude low codex = %+v, %v", res, err)
	}

	// Codex author with Claude CLI low -> falls back from claude CLI to Antigravity's separate 100% agy-claude pool
	qClaudeLowGeminiLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 2, Known: true},
			"agy-gemini": {RemainingPct: 9, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "codex", Agents: both, Quota: qClaudeLowGeminiLow, Now: now})
	if err != nil || res.Pick != (Option{"agy", "claude-opus-5-5-medium", ""}) {
		t.Fatalf("review-of codex fallback to agy-claude = %+v, %v", res, err)
	}

	// agy:gemini author with Claude CLI + Codex exhausted -> utilizes agy-claude separate 100% pool even while agy-gemini is 9%!
	qClaudeCodexLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 2, Known: true},
			"codex":      {RemainingPct: 4, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
			"agy-gemini": {RemainingPct: 9, Known: true},
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "agy:gemini-4-neon-medium", Agents: both, Quota: qClaudeCodexLow, Now: now})
	if err != nil || res.Pick != (Option{"agy", "claude-opus-5-5-medium", ""}) {
		t.Fatalf("review-of agy:gemini fallback to agy-claude = %+v, %v", res, err)
	}

	// Bare "agy" is refused because agy spans Google, Anthropic and OpenAI families.
	if _, err := ResolveReviewer(ReviewRequest{Author: "agy", Agents: both}); err == nil || !strings.Contains(err.Error(), "pass agy:<model>") {
		t.Fatalf("bare agy err = %v; want error asking for agy:<model>", err)
	}

	// Unknown pool counts as healthy and wins over known-low higher-ranked pools.
	qUnknownWins := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 0, Known: true},
			"codex":      {RemainingPct: 3, Known: true},
			"agy-claude": {RemainingPct: 0, Known: false}, // unknown -> treated as healthy
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "gemini", Agents: both, Quota: qUnknownWins, Now: now})
	if err != nil || res.Pick != (Option{"agy", "claude-opus-5-5-medium", ""}) {
		t.Fatalf("unknown pool wins = %+v, %v; want agy claude-opus-5-5-medium", res, err)
	}

	// Every candidate pool below threshold picks highest remaining %, breaking ties by ReviewOptions order, and sets QuotaNote.
	qAllRevLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex":      {RemainingPct: 4, Known: true},
			"agy-gemini": {RemainingPct: 8, Known: true},
			"claude":     {RemainingPct: 2, Known: true},
			"agy-claude": {RemainingPct: 1, Known: true},
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "claude", Agents: both, Quota: qAllRevLow, Now: now})
	if err != nil || res.Pick != (Option{"agy", "gemini-4-neon-high", ""}) || res.QuotaNote == "" {
		t.Fatalf("all reviewer pools low = %+v, %v; want agy gemini-4-neon-high with QuotaNote", res, err)
	}
	// Tie on remaining % keeps the earlier option in ReviewOptions.
	qTieLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 5, Known: true},
			"agy-claude": {RemainingPct: 5, Known: true},
			"agy-gemini": {RemainingPct: 5, Known: true},
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "codex", Agents: both, Quota: qTieLow, Now: now})
	if err != nil || res.Pick != (Option{"claude", "opus", "medium"}) {
		t.Fatalf("tie on remaining pct = %+v, %v; want earliest option claude opus medium", res, err)
	}

	// Author specified as agy:claude-opus-5-5-medium (even mixed-case) is treated as anthropic, never picking Claude CLI or agy-claude
	for _, author := range []string{"agy:claude-opus-5-5-medium", "AGY:Claude-Opus-5-5-Medium"} {
		res, err = ResolveReviewer(ReviewRequest{Author: author, Agents: both})
		if err != nil || res.Kind != "review-of:anthropic" || ModelFamily(res.Pick) != "openai" {
			t.Fatalf("review-of %s = %+v, %v; want review-of:anthropic with openai", author, res, err)
		}
		for _, alt := range append([]Option{res.Pick}, res.Alternatives...) {
			if ModelFamily(alt) == "anthropic" {
				t.Errorf("review-of %s offered anthropic option %v", author, alt)
			}
		}
	}

	// Claude-only project cannot cross-review Claude code
	if _, err := ResolveReviewer(ReviewRequest{Author: "claude"}); err == nil || !strings.Contains(err.Error(), "no allowed cross-model reviewer") {
		t.Fatalf("claude-only review-of claude err = %v", err)
	}
}
