package selector

import (
	"cmp"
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
	opusMedium     = Option{"claude", "opus", "medium"}
	opusHigh       = Option{"claude", "opus", "high"}
	sonnetMedium   = Option{"claude", "sonnet", "medium"}
	haiku          = Option{"claude", "haiku", ""}
	codexAstra     = Option{"codex", "gpt-6.3-astra", "medium"}
	codexAstraHigh = Option{"codex", "gpt-6.3-astra", "high"}
	codexAstraLow  = Option{"codex", "gpt-6.3-astra", "low"}
	agyNeonMed     = Option{"agy", "gemini-4-neon-medium", ""}
	agyHelMed      = Option{"agy", "gemini-helium-medium", ""}
	agyHelLow      = Option{"agy", "gemini-helium-low", ""}
	agyCarbonMed   = Option{"agy", "gemini-4-carbon-medium", ""}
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
		{ScopedCode, []string{"codex"}, codexAstra},
		{ScopedCode, []string{"agy"}, agyNeonMed},
		{Notes, nil, sonnetMedium},
		{Notes, both, agyNeonMed},
		{Notes, []string{"codex"}, sonnetMedium},
		{Easy, nil, haiku},
		{Easy, both, agyHelLow},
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

func TestKindChange(t *testing.T) {
	for _, tt := range []struct{ change, reason string }{
		{"", ""}, {Simple, ""}, {Normal, ""}, {Hard, "session race"},
	} {
		for _, row := range Table {
			effChange := tt.change
			if row.Kind == Easy && effChange == "" {
				effChange = Simple
			}
			effChange = cmp.Or(effChange, Normal)
			want := applyChange(row.Kind, effChange, row.Options)
			got, err := Resolve(Request{Kind: row.Kind, Agents: []string{"codex", "agy", "opencode"}, Change: tt.change, Reason: tt.reason})
			if err != nil || !slices.Equal(append([]Option{got.Pick}, got.Alternatives...), want) || got.Reason != tt.reason || got.Override != "" {
				t.Errorf("%s change %q: %+v, %v, want %v", row.Kind, tt.change, got, err, want)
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
		{name: "blank reason", req: Request{Kind: Feature, Change: Hard, Reason: "  "}, wantErr: "needs --reason"},
		{name: "reason without hard", req: Request{Kind: Feature, Reason: "race"}, wantErr: "--reason goes with"},
		{name: "unknown change", req: Request{Kind: Feature, Change: "easy"}, wantErr: "unknown --change"},
		{name: "high needs hard", req: Request{Kind: Feature, Agents: both, Agent: "codex", Effort: "high"}, wantErr: "--change hard --reason"},
		{name: "medium conflicts with hard", req: Request{Kind: Feature, Agents: both, Agent: "codex", Effort: "medium", Change: Hard, Reason: "race"}, wantErr: "--change normal"},
		{name: "Codex outside row", req: Request{Kind: PeopleText, Agents: both, Agent: "codex", Model: codexAstra.Model, Override: "requested"}, want: codexAstra, override: true},
		{name: "hard Codex outside row", req: Request{Kind: PeopleText, Agents: both, Agent: "codex", Model: codexAstra.Model, Change: Hard, Reason: "race", Override: "requested"}, want: codexAstraHigh, override: true},
		{name: "codex alternative inside the row", req: Request{Kind: Feature, Agents: both, Agent: "codex"}, want: codexAstra},
		{name: "codex alternative in hardest is astra high", req: Request{Kind: Hardest, Agents: both, Agent: "codex"}, want: codexAstraHigh},
		{name: "codex alternative in easy is low for simple", req: Request{Kind: Easy, Change: Simple, Agents: both, Agent: "codex"}, want: codexAstraLow},
		{name: "agy alternative inside the row (helium)", req: Request{Kind: ScopedCode, Agents: both, Agent: "agy", Model: "gemini-helium-medium"}, want: agyHelMed},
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
		{name: "override inside the allow-list", req: Request{Kind: Notes, Agents: both, Agent: "codex", Model: "gpt-6.3-astra", Effort: "xhigh", Override: "user asked"},
			want: Option{"codex", "gpt-6.3-astra", "xhigh"}, override: true},
		{name: "override fills the agent's row model", req: Request{Kind: ScopedCode, Agent: "claude", Effort: "high", Override: "fell short"},
			want: Option{"claude", "sonnet", "high"}, override: true},
		{name: "override with an agent the row lacks needs a model", req: Request{Kind: SkillRun, Agents: both, Agent: "agy", Override: "user asked"}, wantErr: "the skill-run row has no agy option"},
		{name: "override with an agent the row lacks and a model", req: Request{Kind: SkillRun, Agents: both, Agent: "agy", Model: "gemini-helium-high", Override: "user asked"},
			want: Option{"agy", "gemini-helium-high", ""}, override: true},
		{name: "another agent's model without --agent", req: Request{Kind: Feature, Model: "gpt-6.3-astra", Override: "try it"}, wantErr: "--model gpt-6.3-astra is codex's, not claude's: pass --agent codex"},
		{name: "another agent's model with --agent", req: Request{Kind: Feature, Agent: "claude", Model: "gpt-6.3-astra", Override: "try it"}, wantErr: "--model gpt-6.3-astra is codex's, not claude's"},
		{name: "an extra known model without --agent", req: Request{Kind: Feature, Model: "gpt-6.2-sol", Override: "try it"}, wantErr: "--model gpt-6.2-sol is codex's, not claude's: pass --agent codex"},
		{name: "another agent's extra known model with --agent", req: Request{Kind: Feature, Agent: "claude", Model: "gemini-4-carbon-low", Override: "try it"}, wantErr: "--model gemini-4-carbon-low is agy's, not claude's"},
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
			if (o.Agent == "agy" || o.Agent == "opencode") && o.Effort != "" {
				t.Errorf("%s: %s takes no effort (agy's is in its model slug), not %q", row.Kind, o.Agent, o.Effort)
			}
			efforts := agent.Efforts
			if o.Agent == agent.Codex {
				efforts = agent.CodexEfforts
			}
			if o.Effort != "" && !slices.Contains(efforts, o.Effort) {
				t.Errorf("%s: option %v: effort not in %v", row.Kind, o, efforts)
			}
			if o.Model == "gpt-6.2-astra" || o.Model == "gpt-6-luna" {
				t.Errorf("%s: banned model %s in Table", row.Kind, o.Model)
			}
		}
	}
	for change, opts := range ReviewOptions {
		for _, o := range opts {
			if o.Model == "gpt-6.2-astra" || o.Model == "gpt-6-luna" {
				t.Errorf("ReviewOptions[%s]: banned model %s", change, o.Model)
			}
		}
	}
}

func TestRemovedReviewAuthor(t *testing.T) {
	for _, author := range []string{"grok", "xai", "grok:grok-4.7"} {
		if family, err := AuthorFamily(author); err == nil {
			t.Errorf("AuthorFamily(%q) = %q, want an error", author, family)
		}
	}
}

func TestLogReadsOldAgent(t *testing.T) {
	const line = `{"time":"2026-12-06T12:00:00Z","event":"start","session":"dev-a","agent":"grok","pick":{"agent":"grok","model":""}}`
	var entry Entry
	if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Agent != "grok" || entry.Pick == nil || entry.Pick.Agent != "grok" {
		t.Errorf("old selector entry = %+v, %v, want both agent fields preserved", entry, err)
	}
}

func TestLog(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	delivered, cost := true, 1.5
	for _, e := range []Entry{
		{Event: "start", Session: "dev-a", Kind: "none", Agent: "claude"},
		{Event: "close", Session: "dev-a", Delivered: &delivered, Cost: &cost},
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
	if strings.Contains(lines[0], `"cost_usd"`) || !strings.Contains(lines[1], `"cost_usd":1.5`) {
		t.Fatalf("unexpected cost fields in %s", raw)
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines[1]), &e); err != nil || e.Event != "close" || e.Delivered == nil || !*e.Delivered || e.Cost == nil || *e.Cost != 1.5 || e.Time.IsZero() {
		t.Fatalf("line 2 = %s (%v)", lines[1], err)
	}
}

func TestResolveWithOverridesAndQuota(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	both := []string{"codex", "agy"}

	if _, err := ApplyOverrides(Table, map[string][]string{Feature: {"codex:gpt-6.3-astra:high"}}); err == nil || !strings.Contains(err.Error(), "--change") {
		t.Errorf("configured Codex effort: %v, want refusal naming --change", err)
	}

	// Overrides reorder a row and update modelAgent checks.
	tbl, err := ApplyOverrides(Table, map[string][]string{
		ScopedCode: {"codex:gpt-6.3-astra", "agy:gemini-4-neon-medium", "claude:sonnet:medium"},
		Feature:    {"agy:gemini-4-custom-pro", "claude:opus:medium"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	res, err := Resolve(Request{Kind: ScopedCode, Agents: both, Table: tbl})
	if err != nil || res.Pick != codexAstra {
		t.Fatalf("override pick = %v, %v; want %v", res.Pick, err, codexAstra)
	}
	if _, err := Resolve(Request{Kind: Feature, Agents: both, Agent: "claude", Model: "gemini-4-custom-pro", Override: "try", Table: tbl}); err == nil || !strings.Contains(err.Error(), "not claude's") {
		t.Fatalf("modelAgent on overridden table = %v", err)
	}

	// Quota skips a used-up agy-gemini, leaving codex, while agy-claude remains separate.
	q := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"agy-gemini": {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 95, Known: true},
			"codex":      {RemainingPct: 50, Known: true},
		},
	}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: q, Now: now})
	if err != nil {
		t.Fatalf("Resolve quota: %v", err)
	}
	if res.Pick != codexAstra || res.Start != codexAstra {
		t.Fatalf("quota fallback pick = %v; want %v", res.Pick, codexAstra)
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
	// PeopleText is Claude-only (agy-claude removed): when Claude is low, falls back to Claude with QuotaNote.
	res, err = Resolve(Request{Kind: PeopleText, Agents: []string{"agy"}, Quota: qClaudeLow, Now: now})
	if err != nil {
		t.Fatalf("PeopleText claude-only fallback: %v", err)
	}
	if res.Pick != opusMedium || res.QuotaNote == "" {
		t.Fatalf("PeopleText backup = %v (note=%q), want %v with QuotaNote", res.Pick, res.QuotaNote, opusMedium)
	}

	// A low claude is the one pool with anything left.
	qAllLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"agy-gemini": {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 1, Known: true},
			"codex":      {RemainingPct: 0, Known: true},
			"claude":     {RemainingPct: 7, Known: true},
		},
	}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: qAllLow, Now: now})
	if err != nil {
		t.Fatalf("all low: %v", err)
	}
	if res.Pick != sonnetMedium || !strings.Contains(res.FallbackLine(), "agy-gemini 0% left") {
		t.Fatalf("all low pick = %v, note=%q; want %v", res.Pick, res.FallbackLine(), sonnetMedium)
	}
	// Nothing left anywhere: the row's first option with a note.
	qAllLow.Pools["claude"] = PoolQuota{Known: true}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: qAllLow, Now: now})
	if err != nil || res.Pick != agyNeonMed || !strings.Contains(res.QuotaNote, "all allowed options skipped") {
		t.Fatalf("all out pick = %v, note=%q, %v; want %v", res.Pick, res.QuotaNote, err, agyNeonMed)
	}

	// Explicit --model without --agent falls back when its pool is out, unless --override is passed;
	// --effort alone still resolves against unfiltered row default for row validation.
	res, err = Resolve(Request{Kind: Feature, Agents: both, Model: "opus", Quota: qClaudeLow, Now: now})
	if err != nil || res.Start != codexAstra || res.QuotaNote == "" {
		t.Fatalf("explicit --model opus with low claude = %+v, err=%v; want fallback start=%v with QuotaNote", res, err, codexAstra)
	}
	res, err = Resolve(Request{Kind: Feature, Agents: both, Model: "opus", Override: "keep claude cli", Quota: qClaudeLow, Now: now})
	if err != nil || res.Start != opusMedium || res.Override != "keep claude cli" {
		t.Fatalf("explicit --model opus with --override = %+v, err=%v; want start=%v with override", res, err, opusMedium)
	}
	res, err = Resolve(Request{Kind: Hardest, Agents: both, Effort: "medium", Quota: qClaudeLow, Now: now})
	if err == nil || !strings.Contains(err.Error(), "claude opus medium is outside the hardest row") {
		t.Fatalf("explicit --effort medium alone should stay against unfiltered claude opus: got %v, %v", res, err)
	}
}

func TestCodexQuotaEligibility(t *testing.T) {
	now := time.Now()
	agents := []string{"codex", "claude"}
	for _, tt := range []struct {
		pct  float64
		want Option
	}{
		{0, sonnetMedium},
		{0.01, codexAstra},
		{9, codexAstra},
		{10, codexAstra},
		{12, codexAstra},
	} {
		q := &QuotaSnapshot{Pools: map[string]PoolQuota{"codex": {RemainingPct: tt.pct, Known: true}}}
		res, err := Resolve(Request{Kind: ScopedCode, Agents: agents, Agent: "codex", Quota: q, Now: now})
		if err != nil || res.Pick != tt.want || res.Start != tt.want {
			t.Errorf("remaining %g: pick/start = %v/%v, %v; want %v", tt.pct, res.Pick, res.Start, err, tt.want)
		}
		review, err := ResolveReviewer(ReviewRequest{Author: "claude", Agents: agents, Quota: q, Now: now})
		if tt.want != codexAstra {
			if err == nil || !strings.Contains(err.Error(), "no cross-model reviewer") {
				t.Errorf("exhausted Codex: want reviewer refusal, got %v, %v", review.Start, err)
			}
		} else if err != nil || review.Start != codexAstra {
			t.Errorf("remaining %g: reviewer = %v, %v", tt.pct, review.Start, err)
		}
		if got := NextFallback("agy-gemini", agents, nil, q, now); got != tt.want.Agent {
			t.Errorf("remaining %g: fallback = %s, want %s", tt.pct, got, tt.want.Agent)
		}
	}
}

func TestSelectorFallbackOrder(t *testing.T) {
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	codexReset := time.Date(2026, 12, 7, 2, 29, 0, 0, time.UTC)
	geminiReset := time.Date(2026, 12, 7, 7, 5, 0, 0, time.UTC)
	both := []string{"codex", "agy"}

	// Claude listed before agy-gemini: the fallback from codex must still choose Google first.
	codexFirstTbl, err := ApplyOverrides(Table, map[string][]string{
		ScopedCode: {"codex:gpt-6.3-astra", "claude:sonnet:medium", "agy:gemini-4-neon-medium"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}

	qAllLeft := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex":      {RemainingPct: 80, Known: true},
			"agy-gemini": {RemainingPct: 70, Known: true},
			"claude":     {RemainingPct: 90, Known: true},
			"agy-claude": {RemainingPct: 95, Known: true},
		},
	}
	qCodexOut := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex":      {RemainingPct: 0, ResetAt: &codexReset, Known: true},
			"agy-gemini": {RemainingPct: 70, Known: true},
			"claude":     {RemainingPct: 90, Known: true},
			"agy-claude": {RemainingPct: 95, Known: true},
		},
	}
	qCodexAndGeminiOut := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex":      {RemainingPct: 0, ResetAt: &codexReset, Known: true},
			"agy-gemini": {RemainingPct: 0, ResetAt: &geminiReset, Known: true},
			"claude":     {RemainingPct: 90, Known: true},
			"agy-claude": {RemainingPct: 95, Known: true},
		},
	}

	tests := []struct {
		name      string
		req       Request
		wantStart Option
		wantNote  []string
		wantSkip  string // substring expected in FallbackLine when non-empty
	}{
		{
			name:      "all left keeps default table pick for scoped-code",
			req:       Request{Kind: ScopedCode, Agents: both, Quota: qAllLeft, Now: now},
			wantStart: agyNeonMed,
		},
		{
			name:      "all left keeps overridden codex first pick",
			req:       Request{Kind: ScopedCode, Agents: both, Table: codexFirstTbl, Quota: qAllLeft, Now: now},
			wantStart: codexAstra,
		},
		{
			name:      "codex first table: codex out falls back to gemini before claude",
			req:       Request{Kind: ScopedCode, Agents: both, Table: codexFirstTbl, Quota: qCodexOut, Now: now},
			wantStart: agyNeonMed,
			wantSkip:  "codex 0% left",
		},
		{
			name:      "codex first table: codex and gemini out falls back to claude",
			req:       Request{Kind: ScopedCode, Agents: both, Table: codexFirstTbl, Quota: qCodexAndGeminiOut, Now: now},
			wantStart: sonnetMedium,
			wantSkip:  "agy-gemini",
		},
		{
			name:      "default scoped-code: codex and gemini out falls back to claude",
			req:       Request{Kind: ScopedCode, Agents: both, Quota: qCodexAndGeminiOut, Now: now},
			wantStart: sonnetMedium,
			wantSkip:  "agy-gemini",
		},
		{
			name:      "default notes: codex and gemini out falls back to claude",
			req:       Request{Kind: Notes, Agents: both, Quota: qCodexAndGeminiOut, Now: now},
			wantStart: sonnetMedium,
			wantSkip:  "agy-gemini",
		},
		{
			name:      "default easy: codex and gemini out falls back to claude",
			req:       Request{Kind: Easy, Agents: both, Quota: qCodexAndGeminiOut, Now: now},
			wantStart: haiku,
			wantSkip:  "agy-gemini",
		},
		{
			name:      "named codex on feature when codex out falls back to gemini (not claude)",
			req:       Request{Kind: Feature, Agents: both, Agent: "codex", Quota: qCodexOut, Now: now},
			wantStart: agyNeonMed,
			wantNote:  []string{"codex", "0%", "Dec 7 02:29"},
			wantSkip:  "codex",
		},
		{
			name:      "named codex on feature when codex and gemini out falls back to claude",
			req:       Request{Kind: Feature, Agents: both, Agent: "codex", Quota: qCodexAndGeminiOut, Now: now},
			wantStart: opusMedium,
			wantNote:  []string{"codex", "agy-gemini"},
			wantSkip:  "agy-gemini",
		},
		{
			name:      "named codex on scoped-code when codex out falls back to gemini",
			req:       Request{Kind: ScopedCode, Agents: both, Agent: "codex", Quota: qCodexOut, Now: now},
			wantStart: agyNeonMed,
			wantNote:  []string{"codex"},
			wantSkip:  "codex",
		},
		{
			name:      "named codex on scoped-code when codex and gemini out falls back to claude",
			req:       Request{Kind: ScopedCode, Agents: both, Agent: "codex", Quota: qCodexAndGeminiOut, Now: now},
			wantStart: sonnetMedium,
			wantNote:  []string{"codex", "agy-gemini"},
			wantSkip:  "codex",
		},
		{
			name:      "named codex on feature, codex and gemini out, opencode allowed: claude before the blind OpenCode",
			req:       Request{Kind: Feature, Agents: []string{"codex", "agy", "opencode"}, Agent: "codex", Quota: qCodexAndGeminiOut, Now: now},
			wantStart: opusMedium,
			wantNote:  []string{"codex", "agy-gemini"},
			wantSkip:  "agy-gemini",
		},
		{
			name:      "named codex on codex-only project (no agy allowed) falls back to claude",
			req:       Request{Kind: ScopedCode, Agents: []string{"codex"}, Agent: "codex", Quota: qCodexOut, Now: now},
			wantStart: sonnetMedium,
			wantNote:  []string{"codex"},
			wantSkip:  "codex",
		},
		{
			name:      "named codex with --no-quota (Quota nil) stays codex",
			req:       Request{Kind: ScopedCode, Agents: both, Agent: "codex"},
			wantStart: codexAstra,
		},
		{
			name:      "named codex with --override stays codex even when out",
			req:       Request{Kind: ScopedCode, Agents: both, Agent: "codex", Override: "user wants codex", Quota: qCodexOut, Now: now},
			wantStart: codexAstra,
			wantNote:  []string{"override", "codex"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Resolve(tt.req)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if res.Start != tt.wantStart {
				t.Fatalf("Start = %v, want %v (pick=%v, note=%q, skipped=%+v)", res.Start, tt.wantStart, res.Pick, res.QuotaNote, res.Skipped)
			}
			for _, sub := range tt.wantNote {
				if !strings.Contains(res.QuotaNote, sub) {
					t.Errorf("QuotaNote = %q, want substring %q", res.QuotaNote, sub)
				}
			}
			if tt.wantSkip != "" {
				line := res.FallbackLine()
				if !strings.Contains(line, tt.wantSkip) || strings.Contains(line, "\n") {
					t.Errorf("FallbackLine() = %q, want one-line containing %q", line, tt.wantSkip)
				}
			}
		})
	}
}

func TestResolveReviewer(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	both := []string{"codex", "agy"}

	// Claude author never receives Claude CLI or agy:claude-opus-5-5-medium; defaults to codex gpt-6.3-astra medium with no quota snapshot
	res, err := ResolveReviewer(ReviewRequest{Author: "claude", Agents: both})
	if err != nil || res.Pick != codexAstra {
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
			"codex":      {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
			"agy-gemini": {RemainingPct: 80, Known: true},
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "claude", Agents: both, Quota: qCodexLow, Now: now})
	if err != nil || res.Pick != agyNeonMed {
		t.Fatalf("review-of claude low codex = %+v, %v", res, err)
	}

	// Codex author with Claude CLI and agy-gemini out -> refuses (agy-claude removed).
	qClaudeLowGeminiLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 0, Known: true},
			"agy-gemini": {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
		},
	}
	if _, err = ResolveReviewer(ReviewRequest{Author: "codex", Agents: both, Quota: qClaudeLowGeminiLow, Now: now}); err == nil || !strings.Contains(err.Error(), "no cross-model reviewer") {
		t.Fatalf("review-of codex with claude+gemini low = %v; want refusal (agy-claude removed)", err)
	}

	// agy:gemini author with Claude CLI + Codex exhausted -> refuses (agy-claude removed).
	qClaudeCodexLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 0, Known: true},
			"codex":      {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
			"agy-gemini": {RemainingPct: 0, Known: true},
		},
	}
	if _, err = ResolveReviewer(ReviewRequest{Author: "agy:gemini-4-neon-medium", Agents: both, Quota: qClaudeCodexLow, Now: now}); err == nil || !strings.Contains(err.Error(), "no cross-model reviewer") {
		t.Fatalf("review-of agy:gemini with claude+codex low = %v; want refusal (agy-claude removed)", err)
	}

	// Bare "agy" is refused because agy spans Google, Anthropic and OpenAI families.
	if _, err := ResolveReviewer(ReviewRequest{Author: "agy", Agents: both}); err == nil || !strings.Contains(err.Error(), "pass agy:<model>") {
		t.Fatalf("bare agy err = %v; want error asking for agy:<model>", err)
	}

	// Unknown pool counts as healthy and wins over known-low higher-ranked pools.
	qUnknownWins := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude": {RemainingPct: 0, Known: true},
			"codex":  {RemainingPct: 0, Known: false}, // unknown -> treated as healthy
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "gemini", Agents: both, Quota: qUnknownWins, Now: now})
	if err != nil || res.Pick != codexAstra {
		t.Fatalf("unknown pool wins = %+v, %v; want %v", res, err, codexAstra)
	}

	// Claude code with both codex and agy-gemini out gets no Claude reviewer: returns error saying so and when the first pool resets.
	codexReset := now.Add(2*time.Hour + 29*time.Minute) // 14:29
	gemReset := now.Add(5*time.Hour + 5*time.Minute)    // 17:05
	qAllRevLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex":      {RemainingPct: 0, ResetAt: &codexReset, Known: true},
			"agy-gemini": {RemainingPct: 0, ResetAt: &gemReset, Known: true},
			"claude":     {RemainingPct: 100, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
		},
	}
	res, err = ResolveReviewer(ReviewRequest{Author: "claude", Agents: both, Quota: qAllRevLow, Now: now})
	if err == nil {
		t.Fatalf("claude code with codex+gemini out picked %+v, want error", res)
	}
	for _, want := range []string{"no cross-model reviewer", "anthropic", "first reset: codex at 14:29"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want substring %q", err.Error(), want)
		}
	}

	// Earliest reset wins when agy-gemini resets before codex.
	earlyGem := now.Add(75 * time.Minute) // 13:15
	qEarlyGem := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex":      {RemainingPct: 0, ResetAt: &codexReset, Known: true},
			"agy-gemini": {RemainingPct: 0, ResetAt: &earlyGem, Known: true},
			"claude":     {RemainingPct: 100, Known: true},
		},
	}
	if _, err := ResolveReviewer(ReviewRequest{Author: "claude", Agents: both, Quota: qEarlyGem, Now: now}); err == nil || !strings.Contains(err.Error(), "first reset: agy-gemini at 13:15") {
		t.Fatalf("early gemini reset err = %v, want first reset: agy-gemini at 13:15", err)
	}

	// All candidate pools out without known reset times reports reset time unknown.
	qTieLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 0, Known: true},
			"agy-gemini": {RemainingPct: 0, Known: true},
		},
	}
	if _, err := ResolveReviewer(ReviewRequest{Author: "codex", Agents: both, Quota: qTieLow, Now: now}); err == nil || !strings.Contains(err.Error(), "reset time unknown") {
		t.Fatalf("all low without reset times err = %v, want reset time unknown", err)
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

// TestReviewChange is the reviewer at each level for an author of each family.
func TestReviewChange(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	out := func(pool string) *QuotaSnapshot {
		q := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{}}
		for _, p := range []string{"claude", "codex", "agy-claude", "agy-gemini"} {
			q.Pools[p] = PoolQuota{RemainingPct: 90, Known: true}
		}
		q.Pools[pool] = PoolQuota{RemainingPct: 0, Known: true}
		return q
	}
	for change, effort := range map[string]string{"": "medium", Simple: "low", Normal: "medium", Hard: "high"} {
		codexEffort := strings.Replace(effort, "high", "medium", 1)
		claude, codex := Option{"claude", "opus", effort}, Option{"codex", "gpt-6.3-astra", codexEffort}
		neon, helium := Option{"agy", "gemini-4-neon-" + effort, ""}, Option{"agy", "gemini-helium-" + effort, ""}
		// Google's first: Helium on a simple change, Neon above; a hard one has no Helium on agy
		google, heliumOnly := neon, helium
		switch change {
		case Simple:
			google = helium
		case Hard:
			heliumOnly = neon
		}
		solOnly := map[string][]string{"codex": {"gpt-6.2-sol"}}
		for _, tt := range []struct {
			name, author string
			quota        *QuotaSnapshot
			models       map[string][]string
			want         Option
		}{
			{"all full", "claude", out(""), nil, codex},
			{"all full", "codex", out(""), nil, claude},
			{"all full", "gemini", out(""), nil, claude},
			{"codex out", "claude", out("codex"), nil, google},
			{"codex out", "codex", out("codex"), nil, claude},
			{"codex out", "gemini", out("codex"), nil, claude},
			{"gemini out", "claude", out("agy-gemini"), nil, codex},
			{"gemini out", "codex", out("agy-gemini"), nil, claude},
			{"gemini out", "gemini", out("agy-gemini"), nil, claude},
			{"claude out", "codex", out("claude"), nil, google},
			{"claude out", "gemini", out("claude"), nil, codex},
			{"only sol on the list", "claude", out(""), solOnly, google},
			{"only astra on the list", "claude", out(""), map[string][]string{"codex": {"gpt-6.3-astra"}}, codex},
			{"only helium and neon-high on the list", "claude", out("codex"), map[string][]string{"agy": {"gemini-helium", "gemini-4-neon-high"}}, heliumOnly},
			{"opus off the list", "codex", out(""), map[string][]string{"claude": {"haiku"}, "agy": {"gemini-4-neon"}}, neon},
		} {
			res, err := ResolveReviewer(ReviewRequest{Author: tt.author, Change: change, Agents: []string{"codex", "agy", "opencode"}, Quota: tt.quota, Models: tt.models, Now: now})
			if err != nil || res.Pick != tt.want || res.Note != "" {
				t.Errorf("%q change by %s, %s = %+v, %v; want %v", change, tt.author, tt.name, res, err, tt.want)
			}
			for _, o := range append([]Option{res.Pick}, res.Alternatives...) {
				if o != codex && o != agyCarbonMed && o.Agent != "opencode" && o.Effort != effort && !strings.HasSuffix(o.Model, "-"+effort) {
					t.Errorf("%q change by %s, %s offers %v, not on %s", change, tt.author, tt.name, o, effort)
				}
			}
		}

		res, err := ResolveReviewer(ReviewRequest{Author: "claude", Change: change, Agents: []string{"opencode"}})
		level := cmp.Or(change, Normal)
		if err != nil || res.Pick.Agent != "opencode" || res.Change != level || !strings.Contains(res.Note, "OpenCode has no effort setting: it reviews a "+level+" change") {
			t.Errorf("%q change with only OpenCode left = %+v, %v; want it with a note", change, res, err)
		}
	}
	if _, err := ResolveReviewer(ReviewRequest{Author: "claude", Change: "easy", Agents: []string{"codex"}}); err == nil || !strings.Contains(err.Error(), `unknown --change "easy", want simple, normal, hard`) {
		t.Errorf("unknown change err = %v", err)
	}
}

// TestReviewStart is a review started with flags: high on Codex needs a reason, the author's family stays out.
func TestReviewStart(t *testing.T) {
	full := &CodexCap{MaxWorkers: 1, Workers: []string{"dev-w1"}}
	codexOut := &QuotaSnapshot{Pools: map[string]PoolQuota{"codex": {RemainingPct: 0, Known: true}, "agy-gemini": {RemainingPct: 0, Known: true}}}
	astra := func(effort string) Option { return Option{"codex", "gpt-6.3-astra", effort} }
	const limit = "a Codex review runs on medium at most"
	for _, tt := range []struct {
		name    string
		r       ReviewRequest
		want    Option
		wantErr string
	}{
		{"hard", ReviewRequest{Author: "claude", Change: Hard}, astra("medium"), ""},
		{"simple", ReviewRequest{Author: "claude", Change: Simple}, astra("low"), ""},
		{"codex named for gemini's code", ReviewRequest{Author: "gemini", Change: Hard, Agent: "codex"}, astra("medium"), ""},
		{"model alone", ReviewRequest{Author: "claude", Change: Hard, Agent: "codex", Model: "gpt-6.3-astra"}, astra("medium"), ""},
		{"high", ReviewRequest{Author: "claude", Change: Hard, Agent: "codex", Effort: "high"}, Option{}, limit},
		{"high on the pick", ReviewRequest{Author: "claude", Change: Hard, Effort: "high"}, Option{}, limit},
		{"xhigh by model", ReviewRequest{Author: "gemini", Model: "gpt-6.3-astra", Effort: "xhigh"}, Option{}, limit},
		{"high with a reason", ReviewRequest{Author: "claude", Change: Hard, Agent: "codex", Effort: "high", Override: "access rights"}, astra("high"), ""},
		{"sol with a reason keeps medium", ReviewRequest{Author: "claude", Change: Hard, Agent: "codex", Model: "gpt-6.2-sol", Override: "compare"}, Option{"codex", "gpt-6.2-sol", "medium"}, ""},
		{"claude high", ReviewRequest{Author: "codex", Change: Hard, Effort: "high"}, opusHigh, ""},
		{"author's family", ReviewRequest{Author: "claude", Agent: "claude", Model: "opus", Override: "why"}, Option{}, "the author's own model family"},
		{"author's model without its agent", ReviewRequest{Author: "codex", Model: "gpt-6.3-astra", Override: "why"}, Option{}, "--model gpt-6.3-astra is codex's, not claude's: pass --agent codex"},
		{"agy's model of another level", ReviewRequest{Author: "gemini", Change: Hard, Model: "gemini-4-neon-low", Override: "why"}, Option{}, "pass --agent agy"},
		{"another agent's model without it", ReviewRequest{Author: "claude", Model: "gemini-4-neon-high", Override: "why"}, Option{}, "pass --agent agy"},
		{"over the cap", ReviewRequest{Author: "claude", Change: Hard, CodexCap: full}, Option{"agy", "gemini-4-neon-high", ""}, ""},
		{"all out, agent named", ReviewRequest{Author: "claude", Agent: "codex", Quota: codexOut}, Option{}, "no cross-model reviewer"},
	} {
		tt.r.Agents = []string{"codex", "agy"}
		res, err := ResolveReviewer(tt.r)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%s = %v, %v; want error %q", tt.name, res.Start, err, tt.wantErr)
			}
			continue
		}
		if err != nil || res.Start != tt.want || res.Override != tt.r.Override {
			t.Errorf("%s = %v, override %q, %v; want %v", tt.name, res.Start, res.Override, err, tt.want)
		}
	}
}

func TestCodexOnlyAstra(t *testing.T) {
	rows := slices.Clone(Table)
	for change, opts := range ReviewOptions {
		rows = append(rows, Row{Kind: "review " + change, Options: opts})
	}
	for _, row := range rows {
		for _, o := range row.Options {
			if o.Agent == "codex" && o.Model != "gpt-6.3-astra" {
				t.Errorf("%s picks %v", row.Kind, o)
			}
		}
	}
}

func TestAllowedModelsAndCaps(t *testing.T) {
	both := []string{"codex", "agy"}
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	models := map[string][]string{
		"codex": {"gpt-6.3-astra"},
		"agy":   {"gemini-4-neon", "gemini-helium"},
	}

	// Effort-suffix matching: gemini-4-neon covers -low to -xhigh, nothing else.
	for _, tt := range []struct {
		agent, model string
		want         bool
	}{
		{"codex", "gpt-6.3-astra", true},
		{"codex", "gpt-6.2-astra", false},
		{"codex", "gpt-6-luna", false},
		{"codex", "", false},
		{"agy", "gemini-4-neon", true},
		{"agy", "gemini-4-neon-low", true},
		{"agy", "gemini-4-neon-medium", true},
		{"agy", "gemini-4-neon-high", true},
		{"agy", "gemini-4-neon-xhigh", true},
		{"agy", "gemini-4-neon-something", false},
		{"agy", "gemini-4-neon-max", false},
		{"agy", "gemini-helium-medium", true},
		{"agy", "claude-opus-5-5-medium", false},
		{"claude", "opus", true}, // not in models: open
		{"claude", "fable", true},
		{"claude", "", true},
	} {
		if got := ModelAllowed(models, tt.agent, tt.model); got != tt.want {
			t.Errorf("ModelAllowed(%s, %q) = %v, want %v", tt.agent, tt.model, got, tt.want)
		}
	}

	// ValidateModels: empty list or unknown agent is an error; unknown model is a warning, not an error.
	if warns, err := ValidateModels(models, Table); err != nil || len(warns) != 0 {
		t.Fatalf("ValidateModels(valid) = warns %v, err %v; want none", warns, err)
	}
	if _, err := ValidateModels(map[string][]string{"codex": {}}, Table); err == nil {
		t.Error("ValidateModels(empty list): expected error")
	}
	if _, err := ValidateModels(map[string][]string{"bogus": {"x"}}, Table); err == nil {
		t.Error("ValidateModels(unknown agent): expected error")
	}
	warns, err := ValidateModels(map[string][]string{"codex": {"gpt-6.3-astra", "gpt-99-unknown"}}, Table)
	if err != nil || len(warns) != 1 || !strings.Contains(warns[0], "gpt-99-unknown") {
		t.Fatalf("ValidateModels(unknown model) = warns %v, err %v; want 1 warning, nil error", warns, err)
	}
	// Real models outside Table/ReviewOptions are known without being added to any kind's row.
	extra := map[string][]string{
		"agy":   {"gemini-4-carbon", "gemini-4-carbon-low", "gemini-4-carbon-medium", "gemini-4-carbon-high"},
		"codex": {"gpt-6.3-astra", "gpt-6.2-sol"},
	}
	if warns, err := ValidateModels(extra, Table); err != nil || len(warns) != 0 {
		t.Fatalf("ValidateModels(extra known models) = warns %v, err %v; want none", warns, err)
	}
	if warns, err := ValidateModels(map[string][]string{"agy": {"gemini-4-carbon-xhigh"}}, Table); err != nil || len(warns) != 1 {
		t.Fatalf("ValidateModels(unoffered effort slug) = warns %v, err %v; want 1 warning", warns, err)
	}
	for _, row := range Table {
		for _, o := range row.Options {
			if strings.HasPrefix(o.Model, "claude-opus-5-5") || strings.HasPrefix(o.Model, "claude-sonnet-5-5") || o.Model == "gpt-6.2-sol" {
				t.Errorf("%s: disallowed or extra model %s should not be in Table", row.Kind, o.Model)
			}
		}
	}

	// Off-list model is refused with message naming list and file, even with --override.
	_, err = Resolve(Request{
		Kind: Feature, Agents: both, Agent: "codex", Model: "gpt-6.2-astra", Override: "force",
		Models: models, ModelsSource: "/etc/projects.toml",
	})
	if err == nil || !strings.Contains(err.Error(), "gpt-6.3-astra") || !strings.Contains(err.Error(), "/etc/projects.toml") {
		t.Fatalf("off-list override err = %v; want list and file path", err)
	}
	_, err = Resolve(Request{
		Kind: Feature, Agents: both, Agent: "agy", Model: "claude-opus-5-5-medium", Override: "force",
		Models: models, ModelsSource: "/etc/projects.toml",
	})
	if err == nil || !strings.Contains(err.Error(), "gemini-4-neon") || !strings.Contains(err.Error(), "/etc/projects.toml") {
		t.Fatalf("off-list agy claude override err = %v; want list and file path", err)
	}

	// Options off the model list are skipped as if not in the row (pick, fallback, and review).
	heliumOnly := map[string][]string{"agy": {"gemini-helium"}, "codex": {"gpt-6.3-astra"}}
	res, err := Resolve(Request{Kind: ScopedCode, Agents: both, Models: heliumOnly, ModelsSource: "/p.toml"})
	if err != nil || res.Pick != codexAstra {
		t.Fatalf("ScopedCode without neon = %+v, %v; want codex gpt-6.3-astra medium", res, err)
	}
	// Kind with no option left after filtering returns an error that says so.
	if _, err := Resolve(Request{
		Kind: SkillRun, Agents: both,
		Models: map[string][]string{"claude": {"haiku"}}, ModelsSource: "/p.toml",
	}); err == nil || !strings.Contains(err.Error(), "no option") || !strings.Contains(err.Error(), "/p.toml") {
		t.Fatalf("kind with no option left err = %v; want error naming no option and file", err)
	}
	// Fallback never picks an off-list model (agy claude-opus-5-5-medium filtered out by agy=[neon, helium]).
	qClaudeOut := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"claude": {RemainingPct: 0, Known: true}}}
	res, err = Resolve(Request{Kind: Feature, Agents: both, Models: models, Quota: qClaudeOut, Now: now})
	if err != nil || res.Pick != codexAstra {
		t.Fatalf("Feature with claude out and agy-claude off list = %+v, %v; want codex gpt-6.3-astra medium", res, err)
	}
	// Review filters out off-list agy claude-opus-5-5-medium and falls back to agy gemini-4-neon-medium.
	res, err = ResolveReviewer(ReviewRequest{Author: "codex", Agents: both, Models: models, Quota: qClaudeOut, Now: now})
	if err != nil || res.Pick != agyNeonMed {
		t.Fatalf("review-of codex with claude out and agy-claude off list = %+v, %v; want agy gemini-4-neon-medium", res, err)
	}
	// Review with no allowed models left returns error.
	if _, err := ResolveReviewer(ReviewRequest{
		Author: "claude", Agents: both,
		Models: map[string][]string{"codex": {"gpt-other"}, "agy": {"gemini-other"}}, ModelsSource: "/p.toml",
	}); err == nil || !strings.Contains(err.Error(), "no allowed cross-model reviewer for claude, normal change") {
		t.Fatalf("review with no allowed models left = %v", err)
	}

	// Codex cap: 3 workers at once, 1 on Sol high.
	capFull := &CodexCap{MaxWorkers: 3, MaxHigh: 1, Workers: []string{"dev-w1", "dev-w2", "dev-w3"}}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Agent: "codex", Models: models, CodexCap: capFull})
	if err != nil || res.Start != agyNeonMed || !strings.Contains(res.FallbackLine(), "dev-w1, dev-w2, dev-w3") {
		t.Fatalf("codex total cap fallback = %+v, %v; want agy gemini-4-neon-medium naming running workers", res, err)
	}
	// Total cap + Gemini out -> falls back to Claude.
	qGemOut := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"agy-gemini": {RemainingPct: 0, Known: true}}}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Agent: "codex", Models: models, Quota: qGemOut, Now: now, CodexCap: capFull})
	if err != nil || res.Start != sonnetMedium || !strings.Contains(res.FallbackLine(), "dev-w1, dev-w2, dev-w3") {
		t.Fatalf("codex total cap + gemini out = %+v, %v; want claude sonnet medium naming running workers", res, err)
	}
	// High cap (1/1 high running, 1/3 total): hard feature/hardest fall back, scoped-code/easy still pick Codex.
	capHigh := &CodexCap{MaxWorkers: 3, MaxHigh: 1, Workers: []string{"dev-feat"}, HighWorkers: []string{"dev-feat"}}
	res, err = Resolve(Request{Kind: Feature, Change: Hard, Reason: "race", Agents: both, Agent: "codex", Models: models, CodexCap: capHigh})
	if err != nil || res.Start != (Option{"agy", "gemini-4-neon-high", ""}) || !strings.Contains(res.FallbackLine(), "dev-feat") {
		t.Fatalf("codex high cap on feature = %+v, %v; want agy gemini-4-neon-high naming dev-feat", res, err)
	}
	res, err = Resolve(Request{Kind: Hardest, Agents: both, Agent: "codex", Models: models, CodexCap: capHigh})
	if err != nil || res.Start != opusHigh || !strings.Contains(res.FallbackLine(), "dev-feat") {
		t.Fatalf("codex high cap on hardest = %+v, %v; want claude opus high naming dev-feat", res, err)
	}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Agent: "codex", Models: models, CodexCap: capHigh})
	if err != nil || res.Start != codexAstra {
		t.Fatalf("codex medium under total cap with 1 high running = %+v, %v; want codex gpt-6.3-astra medium", res, err)
	}
	res, err = Resolve(Request{Kind: Easy, Change: Simple, Agents: both, Agent: "codex", Models: models, CodexCap: capHigh})
	if err != nil || res.Start != codexAstraLow {
		t.Fatalf("codex low under total cap with 1 high running = %+v, %v; want codex gpt-6.3-astra low", res, err)
	}
	// Explicit --override still wins over cap when model is on the allowed list.
	res, err = Resolve(Request{Kind: Feature, Change: Hard, Reason: "race", Agents: both, Agent: "codex", Override: "urgent", Models: models, CodexCap: capHigh})
	if err != nil || res.Start != codexAstraHigh || res.Override != "urgent" {
		t.Fatalf("override over cap = %+v, %v; want codex gpt-6.3-astra high with override", res, err)
	}

	// NextFallback never falls back to agy-claude (removed in Stage 2).
	qBothOut := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{
		"codex":      {RemainingPct: 0, Known: true},
		"agy-gemini": {RemainingPct: 0, Known: true},
		"claude":     {RemainingPct: 0, Known: true},
		"agy-claude": {RemainingPct: 80, Known: true},
	}}
	if got := NextFallback("codex", []string{"claude", "codex", "agy"}, models, qBothOut, now); got != "none (all allowed pools are out)" {
		t.Errorf("NextFallback with agy restricted to gemini = %q, want none (all allowed pools are out)", got)
	}
	if got := NextFallback("codex", []string{"claude", "codex", "agy"}, nil, qBothOut, now); got != "none (all allowed pools are out)" {
		t.Errorf("NextFallback with open agy models = %q, want none (all allowed pools are out)", got)
	}
}

// Over the Codex cap with everything else out: never Codex past its cap, and an override's own line.
func TestCapWithNothingLeft(t *testing.T) {
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	full := &CodexCap{MaxWorkers: 1, Workers: []string{"a"}}
	out := &QuotaSnapshot{Pools: map[string]PoolQuota{"claude": {Known: true}}}
	got, err := Resolve(Request{Kind: ScopedCode, Agents: []string{"codex"}, CodexCap: full, Quota: out, Now: now})
	if err != nil || got.Start.Agent != "claude" {
		t.Errorf("claude out, codex capped = %v, %v; want claude", got.Start, err)
	}
	only := []Row{{Kind: ScopedCode, Options: []Option{{"codex", "gpt-6.3-astra", "medium"}}}}
	if got, err := Resolve(Request{Kind: ScopedCode, Table: only, Agents: []string{"codex"}, CodexCap: full, Now: now}); err == nil || !strings.Contains(err.Error(), "codex cap 1/1 reached (a)") {
		t.Errorf("only codex, capped = %v, %v; want refused", got.Start, err)
	}
	// Wrong flags are named before the cap
	for want, r := range map[string]Request{
		"outside the scoped-code row":          {Effort: "low"},
		"--model opus is claude's":             {Model: "opus", Agent: "codex"},
		"--override goes with":                 {Override: "why"},
		"codex cap 1/1 reached (a); wait for ": {Effort: "medium"},
	} {
		r.Kind, r.Table, r.Agents, r.CodexCap, r.Now = ScopedCode, append(slices.Clone(only), Row{Kind: Feature, Options: []Option{{"claude", "opus", "medium"}}}), []string{"codex"}, full, now
		if got, err := Resolve(r); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("capped, %q %q %q = %v, %v; want %q", r.Agent, r.Model, r.Effort, got.Start, err, want)
		}
	}
	got, err = Resolve(Request{Kind: Feature, Model: "haiku", Override: "why", Quota: out, Now: now})
	if err != nil || got.Start.Model != "haiku" || got.FallbackLine() != "" {
		t.Errorf("override outside the row = %v, %q, %v; want haiku without a fallback line", got.Start, got.FallbackLine(), err)
	}
}

// An override that names no model takes the row's, which the list binds too.
func TestOverrideRowModelOffTheList(t *testing.T) {
	models := map[string][]string{"agy": {"gemini-helium"}}
	got, err := Resolve(Request{Kind: Feature, Agents: []string{"agy"}, Agent: "agy", Override: "why", Models: models, ModelsSource: "/p.toml"})
	if err == nil || !strings.Contains(err.Error(), "inside the feature row") {
		t.Errorf("= %v, %v; want inside-row refusal", got.Start, err)
	}
	got, err = Resolve(Request{Kind: Hardest, Agents: []string{"agy"}, Agent: "agy", Override: "why", Models: models, ModelsSource: "/p.toml"})
	if err == nil || !strings.Contains(err.Error(), "(gemini-helium in /p.toml)") {
		t.Errorf("= %v, %v; want refused by the list", got.Start, err)
	}
}

// A named agent whose pool is out falls back cleanly to a healthy pool in the row.
func TestNamedAgentsOtherOption(t *testing.T) {
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	out := &QuotaSnapshot{Pools: map[string]PoolQuota{"codex": {Known: true}}}
	got, err := Resolve(Request{Kind: Feature, Agents: []string{"codex", "agy"}, Agent: "codex", Quota: out, Now: now})
	if err != nil || got.Start.Model != "gemini-4-neon-medium" || !strings.Contains(got.FallbackLine(), "codex 0%") {
		t.Errorf("= %v, %q, %v; want agy gemini-4-neon-medium", got.Start, got.FallbackLine(), err)
	}
}

// Feature defaults agy Gemini options to medium; neon-high and helium-high stay reasoned overrides and hard review picks.
func TestFeatureGeminiMediumDefaultAndHighOverride(t *testing.T) {
	idx := slices.IndexFunc(Table, func(r Row) bool { return r.Kind == Feature })
	if idx < 0 {
		t.Fatal("missing feature row")
	}
	wantOpts := []Option{
		{"claude", "opus", "medium"},
		{"codex", "gpt-6.3-astra", "medium"},
		{"agy", "gemini-4-neon-medium", ""},
		{"agy", "gemini-helium-medium", ""},
		{"opencode", "gemini-helium", ""},
	}
	if !slices.Equal(Table[idx].Options, wantOpts) {
		t.Fatalf("feature row = %v, want %v", Table[idx].Options, wantOpts)
	}

	// A project allowing only gemini-helium picks medium for a feature start.
	gotHel, err := Resolve(Request{
		Kind: Feature, Agents: []string{"codex", "agy"}, Agent: "agy",
		Models: map[string][]string{"agy": {"gemini-helium"}},
	})
	if err != nil || gotHel.Start != agyHelMed {
		t.Fatalf("feature helium-only = %+v, %v; want %v", gotHel, err, agyHelMed)
	}

	if _, err := Resolve(Request{Kind: Feature, Agents: []string{"agy"}, Agent: "agy", Model: "gemini-4-neon-high"}); err == nil || !strings.Contains(err.Error(), "outside the feature row") {
		t.Errorf("feature neon-high without override = %v, want outside-row error", err)
	}
	if _, err := Resolve(Request{Kind: Feature, Agents: []string{"agy"}, Agent: "agy", Model: "gemini-helium-high"}); err == nil || !strings.Contains(err.Error(), "outside the feature row") {
		t.Errorf("feature helium-high without override = %v, want outside-row error", err)
	}
	neonHigh := Option{"agy", "gemini-4-neon-high", ""}
	got, err := Resolve(Request{
		Kind: Feature, Agents: []string{"agy"}, Agent: "agy", Model: "gemini-4-neon-high", Override: "hard bug",
		Models: map[string][]string{"agy": {"gemini-4-neon"}},
	})
	if err != nil || got.Start != neonHigh || got.Override != "hard bug" {
		t.Fatalf("feature neon-high with override = %+v, %v; want %v with override", got, err, neonHigh)
	}
	helHigh := Option{"agy", "gemini-helium-high", ""}
	got, err = Resolve(Request{
		Kind: Feature, Agents: []string{"agy"}, Agent: "agy", Model: "gemini-helium-high", Override: "hard bug",
		Models: map[string][]string{"agy": {"gemini-helium"}},
	})
	if err != nil || got.Start != helHigh || got.Override != "hard bug" {
		t.Fatalf("feature helium-high with override = %+v, %v; want %v with override", got, err, helHigh)
	}
	if _, err := Resolve(Request{
		Kind: Feature, Agents: []string{"agy"}, Agent: "agy", Model: "gemini-4-neon-high", Override: "hard bug",
		Models: map[string][]string{"agy": {"gemini-helium"}},
	}); err == nil || !strings.Contains(err.Error(), "not on the allowed models list") {
		t.Errorf("feature neon-high off allowed models = %v, want allowed-models error", err)
	}
	if warns, err := ValidateModels(map[string][]string{"agy": {"gemini-4-neon-high", "gemini-helium-high"}}, nil); err != nil || len(warns) != 0 {
		t.Errorf("ValidateModels(gemini high models) = %v, %v; want no warnings or error", warns, err)
	}
	now := time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC)
	codexOut := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"codex": {RemainingPct: 0, Known: true}}}
	rev, err := ResolveReviewer(ReviewRequest{Author: "claude", Change: Hard, Agents: []string{"codex", "agy"}, Quota: codexOut, Now: now})
	if err != nil || rev.Start != neonHigh {
		t.Errorf("hard review fallback = %+v, %v; want %v", rev.Start, err, neonHigh)
	}
	// A hard review has no Helium: with Neon off the list, Carbon is Google's reviewer
	revCarbon, err := ResolveReviewer(ReviewRequest{
		Author: "claude", Change: Hard, Agents: []string{"codex", "agy"}, Quota: codexOut, Now: now,
		Models: map[string][]string{"agy": {"gemini-helium", "gemini-4-carbon"}},
	})
	if err != nil || revCarbon.Start != agyCarbonMed {
		t.Errorf("hard review without neon = %+v, %v; want %v", revCarbon.Start, err, agyCarbonMed)
	}
}

func TestNextFallbackOpenCode(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	q := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"agy-gemini": {RemainingPct: 0, Known: true}, "claude": {RemainingPct: 3, Known: true}}}
	if got := NextFallback("opencode", []string{"claude", "codex"}, nil, q, now); got != "codex" {
		t.Errorf("NextFallback(opencode) = %q, want codex", got)
	}
}

// dev picks OpenCode by itself only as the last option, whichever pools are out and whoever wrote the code.
func TestOpenCodeLast(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	agents := []string{"claude", "codex", "agy", "opencode"}
	out := func(pools ...string) *QuotaSnapshot {
		q := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{}}
		for _, p := range pools {
			q.Pools[p] = PoolQuota{Known: true}
		}
		return q
	}
	for _, tt := range []struct {
		name string
		out  []string
		next string // NextFallback for out[0] with Claude's CLI out too
	}{
		{"codex out", []string{"codex"}, "agy (gemini)"},
		{"gemini out", []string{"agy-gemini"}, "codex"},
		{"both out, from codex", []string{"codex", "agy-gemini"}, "opencode"},
		{"both out, from gemini", []string{"agy-gemini", "codex"}, "opencode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			quota := out(tt.out...)
			checkLast := func(what string, res Result, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("%s: %v", what, err)
					return
				}
				order := append([]Option{res.Pick}, res.Alternatives...)
				if slices.ContainsFunc(order[:len(order)-1], func(o Option) bool { return o.Agent == "opencode" }) {
					t.Errorf("%s: order %v, want OpenCode last", what, order)
				}
			}
			for _, row := range Table {
				res, err := Resolve(Request{Kind: row.Kind, Agents: agents, Quota: quota, Now: now})
				checkLast(row.Kind, res, err)
			}
			for _, author := range []string{"claude", "codex", "gemini", "opencode"} {
				res, err := ResolveReviewer(ReviewRequest{Author: author, Agents: agents, Quota: quota, Now: now})
				checkLast("review of "+author, res, err)
			}
			if got := NextFallback(tt.out[0], agents, nil, out(append(tt.out, "claude")...), now); got != tt.next {
				t.Errorf("NextFallback(%s) = %q, want %q", tt.out[0], got, tt.next)
			}
		})
	}
	pools := []string{"claude", "codex", "agy-gemini"}
	for _, from := range pools {
		if got := NextFallback(from, agents, nil, out(pools...), now); got != "opencode" {
			t.Errorf("NextFallback(%s) with every other pool out = %q, want opencode", from, got)
		}
		for _, left := range pools {
			if left == from {
				continue
			}
			rest := slices.DeleteFunc(slices.Clone(pools), func(p string) bool { return p == left })
			if got := NextFallback(from, agents, nil, out(rest...), now); got == "opencode" {
				t.Errorf("NextFallback(%s) with %s left = opencode, want it last", from, left)
			}
		}
	}
	res, err := Resolve(Request{Kind: Feature, Agents: agents, Agent: "codex", Quota: out("codex", "agy-gemini", "claude"), Now: now})
	if err != nil || res.Start != (Option{"opencode", "gemini-helium", ""}) {
		t.Errorf("named codex, only opencode left = %v, %v; want opencode gemini-helium", res.Start, err)
	}
}

// gemini-4-neon names OpenCode's model and agy's family: with --agent agy it stays agy's; without --agent it is
// OpenCode's, named in the refusal.
func TestSharedModelName(t *testing.T) {
	res, err := Resolve(Request{Kind: Notes, Agents: []string{"agy", "opencode"}, Agent: "agy", Model: "gemini-4-neon", Override: "family"})
	if err != nil || res.Start != (Option{"agy", "gemini-4-neon", ""}) {
		t.Fatalf("--agent agy --model gemini-4-neon = %+v, %v", res.Start, err)
	}
	if _, err := Resolve(Request{Kind: Notes, Agents: []string{"agy", "opencode"}, Model: "gemini-4-neon"}); err == nil || !strings.Contains(err.Error(), "pass --agent opencode") {
		t.Fatalf("--model gemini-4-neon = %v, want the --agent opencode hint", err)
	}
}

func TestOpenCodeOptionNoEffort(t *testing.T) {
	if _, err := ParseOption("opencode:gemini-helium:high"); err == nil {
		t.Error("opencode with an effort taken")
	}
	if o, err := ParseOption("opencode:gemini-helium"); err != nil || o.Agent != "opencode" {
		t.Errorf("ParseOption = %v, %v", o, err)
	}
}

// A project allowing OpenCode reviews Claude's code on it when Codex and agy's Gemini are out.
func TestReviewerOpenCode(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	q := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"codex": {RemainingPct: 0, Known: true}, "agy-gemini": {RemainingPct: 0, Known: true}}}
	res, err := ResolveReviewer(ReviewRequest{Author: "claude", Agents: []string{"codex", "agy", "opencode"}, Quota: q, Now: now})
	if err != nil || res.Start.Agent != "opencode" || res.Note == "" {
		t.Fatalf("reviewer = %+v, %v; want OpenCode with a note", res, err)
	}
}

// Local author (opencode:local/<id>) never gets an OpenCode reviewer unless explicitly named.
func TestOpenCodeExcludedForLocalAuthor(t *testing.T) {
	res, err := ResolveReviewer(ReviewRequest{Author: "opencode:local/test-id", Agents: []string{"claude", "opencode"}})
	if err != nil || res.Start.Agent != "claude" {
		t.Fatalf("reviewer for local author = %+v, %v; want claude", res, err)
	}
	for _, alt := range append([]Option{res.Pick}, res.Alternatives...) {
		if alt.Agent == "opencode" {
			t.Errorf("local-author reviewer offered opencode option %v", alt)
		}
	}
}

// Regression for item #1298: dev never picks the agy-claude pool for normal picks, review fallback, or NextFallback.
func TestNeverPicksAgyClaude(t *testing.T) {
	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	agents := []string{"claude", "codex", "agy"}
	q := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude":     {RemainingPct: 0, Known: true},
			"codex":      {RemainingPct: 0, Known: true},
			"agy-gemini": {RemainingPct: 0, Known: true},
			"agy-claude": {RemainingPct: 100, Known: true},
		},
	}

	for _, row := range Table {
		for _, ch := range []string{Simple, Normal, Hard} {
			reason := ""
			if ch == Hard {
				reason = "test"
			}
			res, err := Resolve(Request{Kind: row.Kind, Change: ch, Reason: reason, Agents: agents, Quota: q, Now: now})
			if err != nil {
				t.Fatalf("Resolve(%s, %s): %v", row.Kind, ch, err)
			}
			for _, o := range append([]Option{res.Pick, res.Start}, res.Alternatives...) {
				if Pool(o.Agent, o.Model) == "agy-claude" {
					t.Errorf("Resolve(%s, %s) returned agy-claude option %v", row.Kind, ch, o)
				}
			}
		}
	}
	legacy := []Row{{Kind: Feature, Options: []Option{
		{Agent: "agy", Model: "claude-opus-5-5-medium"},
		{Agent: "agy", Model: "gpt-6.3-astra"},
		{Agent: "codex", Model: "gpt-6.3-astra", Effort: "medium"},
	}}}
	res, err := Resolve(Request{Kind: Feature, Table: legacy, Agents: agents, Quota: q, Now: now})
	if err != nil {
		t.Fatalf("Resolve(legacy): %v", err)
	}
	for _, o := range append([]Option{res.Pick, res.Start}, res.Alternatives...) {
		if Pool(o.Agent, o.Model) == "agy-claude" {
			t.Errorf("Resolve(legacy) returned agy-claude option %v", o)
		}
	}

	for _, author := range []string{"claude", "codex", "agy:gemini-4-neon-medium"} {
		for _, ch := range []string{Simple, Normal, Hard} {
			rev, err := ResolveReviewer(ReviewRequest{Author: author, Change: ch, Agents: agents, Quota: q, Now: now})
			if err == nil || !strings.Contains(err.Error(), "no cross-model reviewer") {
				t.Errorf("ResolveReviewer(%s, %s) = (%+v, %v); want no cross-model reviewer refusal when only agy-claude has quota", author, ch, rev, err)
			}
		}
	}
	if rev, err := ResolveReviewer(ReviewRequest{Author: "claude", Agents: append(slices.Clone(agents), "opencode"), Quota: q, Now: now}); err != nil || rev.Start.Agent != "opencode" {
		t.Errorf("ResolveReviewer(claude, with opencode) = (%+v, %v); want opencode fallback, not agy-claude", rev, err)
	}

	for _, from := range []string{"claude", "codex", "agy-gemini"} {
		if got := NextFallback(from, agents, nil, q, now); got != "none (all allowed pools are out)" {
			t.Errorf("NextFallback(%s) = %q; want none (all allowed pools are out)", from, got)
		}
		if got := NextFallback(from, append(slices.Clone(agents), "opencode"), nil, q, now); got != "opencode" {
			t.Errorf("NextFallback(%s, with opencode) = %q; want opencode", from, got)
		}
	}
}

func TestLocalExplicitOnly(t *testing.T) {
	local := Option{"opencode", "local/test", ""}
	if Pool(local.Agent, local.Model) != "local" || ModelFamily(local) != "local" {
		t.Fatal(local)
	}
	for _, kind := range []string{Easy, ScopedCode} {
		r := Request{Kind: kind, Agents: []string{"opencode"}, Agent: local.Agent, Model: local.Model, Models: map[string][]string{"opencode": {local.Model}}}
		got, err := Resolve(r)
		if err != nil || got.Start != local {
			t.Fatal(got, err)
		}
		r.Agent, r.Model = "", ""
		r.Table = []Row{{Kind: kind, Options: []Option{local, {"opencode", "gemini-4-neon", ""}, {"claude", "opus", "medium"}}}}
		got, err = Resolve(r)
		if err != nil || got.Start.Agent != "claude" {
			t.Fatal(got, err)
		}
	}
	for _, agent := range []string{"claude", "codex", "agy"} {
		got, err := ResolveReviewer(ReviewRequest{Author: "opencode:local/test", Agents: []string{"codex", "agy", "opencode"}, Agent: agent})
		if err != nil || got.Start.Agent != agent {
			t.Fatal(got, err)
		}
	}
}

// poolAllowedByModels must check opencode the same way it checks agy: a project whose only OpenCode model is local
// must not be offered the opencode pool as fallback in rate-limit notes.
func TestPoolAllowedByModelsOpenCode(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	// Case 1: project with opencode = ["local/<id>"] is not offered pool "opencode"
	modelsLocalOnly := map[string][]string{"opencode": {"local/any-id"}}
	qOpencodeOut := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{
		"codex":      {RemainingPct: 0, Known: true},
		"agy-gemini": {RemainingPct: 0, Known: true},
		"claude":     {RemainingPct: 0, Known: true},
	}}
	if got := NextFallback("codex", []string{"claude", "codex", "agy", "opencode"}, modelsLocalOnly, qOpencodeOut, now); got != "none (all allowed pools are out)" {
		t.Errorf("NextFallback with opencode restricted to local = %q, want none (all allowed pools are out)", got)
	}

	// Case 2: one with a Google model in the list still is offered pool "opencode"
	modelsWithGoogle := map[string][]string{"opencode": {"gemini-helium", "local/any-id"}}
	if got := NextFallback("codex", []string{"claude", "codex", "agy", "opencode"}, modelsWithGoogle, qOpencodeOut, now); got != "opencode" {
		t.Errorf("NextFallback with opencode allowed gemini = %q, want opencode", got)
	}

	// Case 3: one without a models entry still is offered pool "opencode"
	if got := NextFallback("codex", []string{"claude", "codex", "agy", "opencode"}, nil, qOpencodeOut, now); got != "opencode" {
		t.Errorf("NextFallback with no models restriction = %q, want opencode", got)
	}
}
