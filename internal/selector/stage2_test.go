package selector

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func freshWin(pct float64, resetAt, at time.Time, source string) *Window {
	r := resetAt
	return &Window{RemainingPct: pct, ResetAt: &r, At: at, Source: source}
}

func TestStage2DifficultyTiers(t *testing.T) {
	allAgents := []string{"codex", "agy", "opencode"}

	// Simple: scales down all models (Sonnet/Haiku, gemini-helium-low, Astra low).
	res, err := Resolve(Request{Kind: Feature, Change: Simple, Agents: allAgents})
	if err != nil {
		t.Fatalf("feature simple: %v", err)
	}
	wantSimpleFeature := []Option{
		{"claude", "sonnet", "medium"},
		{"codex", "gpt-6.3-astra", "low"},
		{"agy", "gemini-helium-low", ""},
		{"opencode", "gemini-helium", ""},
	}
	if got := append([]Option{res.Pick}, res.Alternatives...); !slices.Equal(got, wantSimpleFeature) {
		t.Errorf("feature simple = %v, want %v", got, wantSimpleFeature)
	}

	res, err = Resolve(Request{Kind: ScopedCode, Change: Simple, Agents: allAgents})
	if err != nil {
		t.Fatalf("scoped-code simple: %v", err)
	}
	wantSimpleScoped := []Option{
		{"agy", "gemini-helium-low", ""},
		{"codex", "gpt-6.3-astra", "low"},
		{"claude", "sonnet", "low"},
		{"opencode", "gemini-helium", ""},
	}
	if got := append([]Option{res.Pick}, res.Alternatives...); !slices.Equal(got, wantSimpleScoped) {
		t.Errorf("scoped-code simple = %v, want %v", got, wantSimpleScoped)
	}

	// Hard: requires --reason, scales up to Opus high, Astra high, neon-high + carbon-medium fallback.
	if _, err := Resolve(Request{Kind: Feature, Change: Hard, Agents: allAgents}); err == nil || !strings.Contains(err.Error(), "needs --reason") {
		t.Errorf("feature hard without reason = %v, want --reason error", err)
	}
	res, err = Resolve(Request{Kind: Feature, Change: Hard, Reason: "distributed lock race", Agents: allAgents})
	if err != nil {
		t.Fatalf("feature hard: %v", err)
	}
	wantHardFeature := []Option{
		{"claude", "opus", "high"},
		{"codex", "gpt-6.3-astra", "high"},
		{"agy", "gemini-4-neon-high", ""},
		{"agy", "gemini-4-carbon-medium", ""},
		{"opencode", "gemini-4-carbon", ""},
	}
	if got := append([]Option{res.Pick}, res.Alternatives...); !slices.Equal(got, wantHardFeature) {
		t.Errorf("feature hard = %v, want %v", got, wantHardFeature)
	}

	// Carbon appears only in hardest and --change hard fallback (never in normal or simple rows).
	for _, row := range Table {
		if row.Kind == Hardest {
			if !slices.Contains(row.Options, Option{"agy", "gemini-4-carbon-medium", ""}) {
				t.Errorf("hardest row missing gemini-4-carbon-medium: %v", row.Options)
			}
			continue
		}
		for _, o := range row.Options {
			if strings.Contains(o.Model, "carbon") {
				t.Errorf("%s normal row must not include carbon: %v", row.Kind, o)
			}
		}
		for _, o := range applyChange(row.Kind, Simple, row.Options) {
			if strings.Contains(o.Model, "carbon") {
				t.Errorf("%s simple row must not include carbon: %v", row.Kind, o)
			}
		}
	}

	// agy-claude is absent from Table, ReviewOptions, and NextFallback.
	for _, row := range Table {
		for _, o := range row.Options {
			if Pool(o.Agent, o.Model) == "agy-claude" {
				t.Errorf("Table %s still contains agy-claude option %v", row.Kind, o)
			}
		}
	}
	for ch, opts := range ReviewOptions {
		for _, o := range opts {
			if Pool(o.Agent, o.Model) == "agy-claude" {
				t.Errorf("ReviewOptions[%s] still contains agy-claude option %v", ch, o)
			}
		}
	}
}

func TestStage2SensitiveAreaGuardrails(t *testing.T) {
	both := []string{"codex", "agy"}
	for _, area := range SensitiveAreas {
		// Refused on --change simple.
		if _, err := Resolve(Request{Kind: ScopedCode, Change: Simple, Area: area, Agents: both}); err == nil || !strings.Contains(err.Error(), "cannot run as --change simple") {
			t.Errorf("scoped-code simple area=%s: err=%v, want refusal", area, err)
		}
		// Refused on --kind easy (even with explicit --change normal).
		if _, err := Resolve(Request{Kind: Easy, Area: area, Agents: both}); err == nil || !strings.Contains(err.Error(), "cannot run as --kind easy") {
			t.Errorf("easy area=%s: err=%v, want refusal", area, err)
		}
		// Refused on cross-model review --change simple.
		if _, err := ResolveReviewer(ReviewRequest{Author: "claude", Change: Simple, Area: area, Agents: both}); err == nil || !strings.Contains(err.Error(), "cannot be reviewed as --change simple") {
			t.Errorf("review simple area=%s: err=%v, want refusal", area, err)
		}
		// Allowed on normal and hard.
		res, err := Resolve(Request{Kind: ScopedCode, Change: Normal, Area: area, Agents: both})
		if err != nil || res.Area != area || !strings.Contains(res.PickReason, "area="+area) {
			t.Errorf("scoped-code normal area=%s: res=%+v, err=%v", area, res, err)
		}
		resHard, err := Resolve(Request{Kind: Feature, Change: Hard, Reason: "auth change", Area: area, Agents: both})
		if err != nil || resHard.Area != area {
			t.Errorf("feature hard area=%s: res=%+v, err=%v", area, resHard, err)
		}
	}
	// Comma-separated areas normalize cleanly; unknown area is refused.
	res, err := Resolve(Request{Kind: Feature, Change: Normal, Area: " Secrets , Hooks , secrets ", Agents: both})
	if err != nil || res.Area != "secrets,hooks" {
		t.Errorf("comma area = %q, %v; want secrets,hooks", res.Area, err)
	}
	if _, err := Resolve(Request{Kind: Feature, Change: Normal, Area: "unknown-area", Agents: both}); err == nil || !strings.Contains(err.Error(), "unknown --area") {
		t.Errorf("unknown area = %v, want error", err)
	}
}

func TestStage2PaceBalancingAndSnapshots(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 45, 0, 0, time.UTC)
	both := []string{"codex", "agy"}

	// Replay of 2026-12-17 09:45 live snapshot from stage1-report.md:
	// claude: 8% weekly, resets in 9h15m (5.5% of 7d) -> headroom +2.5pp
	// codex: 12% weekly, resets in 52h50m (31.4% of 7d) -> headroom -19.4pp (5h unknown)
	// agy-gemini: 30% weekly, resets in 127h09m (75.7% of 7d) -> headroom -45.7pp; 5h 84% / 4h15m -> -1.0pp (tighter is -45.7pp)
	codexReset := now.Add(52*time.Hour + 50*time.Minute)
	gemWeekReset := now.Add(127*time.Hour + 9*time.Minute)
	gemFiveReset := now.Add(4*time.Hour + 15*time.Minute)
	claudeReset := now.Add(9*time.Hour + 15*time.Minute)

	snapDec17 := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude": {
				RemainingPct: 8, ResetAt: &claudeReset, Known: true, At: now.Add(-13 * time.Minute), Source: SourceStatusline,
				Week: freshWin(8, claudeReset, now.Add(-13*time.Minute), SourceStatusline),
			},
			"codex": {
				RemainingPct: 12, ResetAt: &codexReset, Known: true, At: now.Add(-3 * time.Minute), Source: SourceCodex,
				Week: freshWin(12, codexReset, now.Add(-3*time.Minute), SourceCodex),
			},
			"agy-gemini": {
				RemainingPct: 30, ResetAt: &gemWeekReset, Known: true, At: now.Add(-3 * time.Minute), Source: SourceAgy,
				FiveHour: freshWin(84, gemFiveReset, now.Add(-3*time.Minute), SourceAgy),
				Week:     freshWin(30, gemWeekReset, now.Add(-3*time.Minute), SourceAgy),
			},
		},
	}

	// The low claude (+2.5pp) wins near its reset, one effort step lower.
	res, err := Resolve(Request{Kind: ScopedCode, Agents: both, Quota: snapDec17, Now: now})
	if want := (Option{"claude", "sonnet", "low"}); err != nil || res.Pick != want || !strings.Contains(res.Rule, "pace: claude") {
		t.Errorf("dec17 scoped-code with claude at 8%% = %v, %v; want %v (rule=%q)", res.Pick, err, want, res.Rule)
	}

	// With claude out, codex (-19.4pp) beats agy-gemini (-45.7pp).
	snapDec17.Pools["claude"] = PoolQuota{ResetAt: &claudeReset, Known: true, At: now, Source: SourceStatusline}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: snapDec17, Now: now})
	if err != nil {
		t.Fatalf("dec17 scoped-code: %v", err)
	}
	if res.Pick != codexAstra {
		t.Errorf("dec17 scoped-code pick = %v, want %v (rule=%q)", res.Pick, codexAstra, res.Rule)
	}
	if !strings.Contains(res.Rule, "pace: codex") || !strings.Contains(res.Rule, "agy-gemini") {
		t.Errorf("dec17 scoped-code rule = %q, want pace comparison", res.Rule)
	}
	if len(res.Pools) != 3 {
		t.Errorf("dec17 scoped-code pools = %+v, want 3 pools logged", res.Pools)
	}
	if !strings.Contains(res.PickReason, "scoped-code (normal)") || !strings.Contains(res.PickReason, "pools:") {
		t.Errorf("dec17 PickReason = %q, want kind, difficulty, pools", res.PickReason)
	}

	// Tighter 5h window governs when 5h is tighter than weekly.
	tight5hReset := now.Add(4*time.Hour + 30*time.Minute) // 90% of 5h left
	looseWeekReset := now.Add(24 * time.Hour)             // 14.3% of 7d left
	snapTight5h := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"agy-gemini": {
				RemainingPct: 20, ResetAt: &tight5hReset, Known: true, At: now, Source: SourceAgy,
				FiveHour: freshWin(20, tight5hReset, now, SourceAgy),   // 20 - 90 = -70pp
				Week:     freshWin(80, looseWeekReset, now, SourceAgy), // 80 - 14.3 = +65.7pp
			},
			"codex": {
				RemainingPct: 50, ResetAt: &looseWeekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(50, looseWeekReset, now, SourceCodex), // 50 - 14.3 = +35.7pp
			},
		},
	}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: snapTight5h, Now: now})
	if err != nil || res.Pick != codexAstra {
		t.Errorf("tight 5h window: pick = %v, err = %v; want %v (rule=%q)", res.Pick, err, codexAstra, res.Rule)
	}
}

func TestStage2StaleAndUnknownMetersDoNotReorder(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	both := []string{"codex", "agy"}
	weekReset := now.Add(100 * time.Hour)

	// 1. Stale top pool (Claude 2h old, 80% remaining) must NOT reorder Feature away from Claude,
	//    and the deciding rule must state that the Claude meter is stale.
	snapStaleTop := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude": {
				RemainingPct: 80, ResetAt: &weekReset, Known: true, At: now.Add(-2 * time.Hour), Source: SourceStatusline,
				Week: freshWin(80, weekReset, now.Add(-2*time.Hour), SourceStatusline),
			},
			"codex": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(95, weekReset, now, SourceCodex),
			},
			"agy-gemini": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: now, Source: SourceAgy,
				Week: freshWin(95, weekReset, now, SourceAgy),
			},
		},
	}
	res, err := Resolve(Request{Kind: Feature, Agents: both, Quota: snapStaleTop, Now: now})
	if err != nil || res.Pick != opusMedium {
		t.Fatalf("stale top pool = %v, %v; want %v (table order preserved)", res.Pick, err, opusMedium)
	}
	if !strings.Contains(res.Rule, "table order") || !strings.Contains(res.Rule, "claude meter stale") {
		t.Errorf("stale top rule = %q, want table order (claude meter stale)", res.Rule)
	}

	// 2. Asymmetry: a stale secondary pool (Claude 2h old, 95% remaining) must NOT win pace over fresh pools.
	snapStaleSecondary := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"agy-gemini": {
				RemainingPct: 30, ResetAt: &weekReset, Known: true, At: now, Source: SourceAgy,
				Week: freshWin(30, weekReset, now, SourceAgy), // 30 - 59.5 = -29.5pp
			},
			"codex": {
				RemainingPct: 50, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(50, weekReset, now, SourceCodex), // 50 - 59.5 = -9.5pp
			},
			"claude": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: now.Add(-2 * time.Hour), Source: SourceStatusline,
				Week: freshWin(95, weekReset, now.Add(-2*time.Hour), SourceStatusline), // stale!
			},
		},
	}
	res, err = Resolve(Request{Kind: ScopedCode, Agents: both, Quota: snapStaleSecondary, Now: now})
	if err != nil || res.Pick != codexAstra {
		t.Fatalf("stale secondary pool = %v, %v; want %v (stale claude must not win pace)", res.Pick, err, codexAstra)
	}
	if !strings.Contains(res.Rule, "claude meter stale") {
		t.Errorf("stale secondary rule = %q, want note about claude meter stale", res.Rule)
	}

	// 3. A stale low Claude window (8% 2h ago, still before ResetAt) neither takes the pool out nor reorders.
	snapStaleLow := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude": {
				RemainingPct: 8, ResetAt: &weekReset, Known: true, At: now.Add(-2 * time.Hour), Source: SourceStatusline,
				Week: freshWin(8, weekReset, now.Add(-2*time.Hour), SourceStatusline),
			},
			"codex": {
				RemainingPct: 50, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(50, weekReset, now, SourceCodex),
			},
		},
	}
	res, err = Resolve(Request{Kind: Feature, Agents: both, Quota: snapStaleLow, Now: now})
	if err != nil || res.Pick != opusMedium || !strings.Contains(res.Rule, "claude meter stale") {
		t.Fatalf("stale low claude = %v, %v; want %v (rule=%q)", res.Pick, err, opusMedium, res.Rule)
	}
	// A stale reading of nothing left does: the window hasn't reset since.
	snapStaleLow.Pools["claude"] = PoolQuota{ResetAt: &weekReset, Known: true, At: now.Add(-2 * time.Hour), Source: SourceStatusline,
		Week: freshWin(0, weekReset, now.Add(-2*time.Hour), SourceStatusline)}
	res, err = Resolve(Request{Kind: Feature, Agents: both, Quota: snapStaleLow, Now: now})
	if err != nil || res.Pick != codexAstra {
		t.Fatalf("stale empty claude = %v, %v; want %v", res.Pick, err, codexAstra)
	}

	// 4. Unknown meter on top pool preserves table order and states why.
	snapUnknown := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"codex": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(95, weekReset, now, SourceCodex),
			},
		},
	}
	res, err = Resolve(Request{Kind: Feature, Agents: both, Quota: snapUnknown, Now: now})
	if err != nil || res.Pick != opusMedium || !strings.Contains(res.Rule, "claude meter unknown") {
		t.Errorf("unknown top pool = %v, rule=%q, err=%v; want claude opus medium + unknown rule", res.Pick, res.Rule, err)
	}
}

func TestStage2DeterminismAndLogFields(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	reset := now.Add(72 * time.Hour)
	snap := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"agy-gemini": {RemainingPct: 40, ResetAt: &reset, Known: true, At: now, Source: SourceAgy, Week: freshWin(40, reset, now, SourceAgy)},
			"codex":      {RemainingPct: 60, ResetAt: &reset, Known: true, At: now, Source: SourceCodex, Week: freshWin(60, reset, now, SourceCodex)},
			"claude":     {RemainingPct: 60, ResetAt: &reset, Known: true, At: now, Source: SourceStatusline, Week: freshWin(60, reset, now, SourceStatusline)},
		},
	}
	req := Request{Kind: ScopedCode, Change: Normal, Area: "hooks", Agents: []string{"codex", "agy"}, Quota: snap, Now: now}
	first, err := Resolve(req)
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	for i := range 50 {
		got, err := Resolve(req)
		if err != nil || !reflect.DeepEqual(got, first) {
			t.Fatalf("iteration %d diverged:\ngot  %+v (err=%v)\nwant %+v", i, got, err, first)
		}
	}

	// Verify selector.jsonl round-trips full pool states, rule, pick_reason, change, and area.
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	entry := Entry{
		Time:       now,
		Event:      "start",
		Session:    "dev-stage2",
		Project:    "dev",
		Kind:       first.Kind,
		Change:     first.Change,
		Area:       first.Area,
		Agent:      first.Start.Agent,
		Model:      first.Start.Model,
		Effort:     first.Start.Effort,
		Pick:       &first.Pick,
		Rule:       first.Rule,
		PickReason: first.PickReason,
		Pools:      first.Pools,
	}
	if err := Log(entry); err != nil {
		t.Fatalf("Log: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "dev", "selector.jsonl"))
	if err != nil {
		t.Fatalf("read selector.jsonl: %v", err)
	}
	var decoded Entry
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal selector.jsonl: %v", err)
	}
	if decoded.Change != Normal || decoded.Area != "hooks" || decoded.Rule != first.Rule || decoded.PickReason != first.PickReason || len(decoded.Pools) != len(first.Pools) {
		t.Errorf("decoded entry mismatch: got %+v", decoded)
	}
}

func TestStage2CustomHardestCodexEffortAndCap(t *testing.T) {
	tbl, err := ApplyOverrides(Table, map[string][]string{
		Hardest: {"codex:gpt-6.3-astra", "claude:opus:high"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	wantCodexHigh := Option{"codex", "gpt-6.3-astra", "high"}
	wantOpusHigh := Option{"claude", "opus", "high"}

	// Without saturated max_codex_high: configured Codex entry in hardest normalizes to high effort.
	res, err := Resolve(Request{
		Kind:     Hardest,
		Agents:   []string{"codex"},
		Table:    tbl,
		CodexCap: &CodexCap{MaxWorkers: 3, MaxHigh: 1},
	})
	if err != nil {
		t.Fatalf("custom hardest uncapped: %v", err)
	}
	if res.Pick != wantCodexHigh || res.Start != wantCodexHigh {
		t.Errorf("custom hardest uncapped = pick:%v start:%v, want %v", res.Pick, res.Start, wantCodexHigh)
	}

	// With saturated max_codex_high: normalized Codex entry hits high cap and falls back to Claude.
	res, err = Resolve(Request{
		Kind:     Hardest,
		Agents:   []string{"codex"},
		Table:    tbl,
		CodexCap: &CodexCap{MaxWorkers: 3, MaxHigh: 1, Workers: []string{"w1"}, HighWorkers: []string{"w1"}},
	})
	if err != nil {
		t.Fatalf("custom hardest capped fallback: %v", err)
	}
	if res.Pick != wantOpusHigh || res.Start != wantOpusHigh {
		t.Errorf("custom hardest capped = pick:%v start:%v, want %v", res.Pick, res.Start, wantOpusHigh)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "codex high cap 1/1 reached") {
		t.Errorf("custom hardest capped skipped = %+v, want codex high cap reason", res.Skipped)
	}

	// Single-option custom hardest row with saturated max_codex_high refuses cleanly.
	codexOnly, err := ApplyOverrides(Table, map[string][]string{
		Hardest: {"codex:gpt-6.3-astra"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides codexOnly: %v", err)
	}
	if _, err := Resolve(Request{
		Kind:     Hardest,
		Agents:   []string{"codex"},
		Table:    codexOnly,
		CodexCap: &CodexCap{MaxWorkers: 3, MaxHigh: 1, Workers: []string{"w1"}, HighWorkers: []string{"w1"}},
	}); err == nil || !strings.Contains(err.Error(), "codex high cap 1/1 reached") {
		t.Errorf("custom hardest codex-only capped err = %v, want codex high cap error", err)
	}
}

func TestStage2UnknownQuotaDisplayOnlyWindowsNeverWinPace(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	cachedAt := now.Add(-10 * time.Minute) // > quotaCacheTTL (5m) so live refresh runs, < paceFreshTTL (30m)
	weekReset := now.Add(84 * time.Hour)   // 50% of 7d left

	// 1. Failed agy live refresh with recent cached windows (95% remaining): agy-gemini is Unknown and must NOT win pace.
	stateDir := t.TempDir()
	if err := writeQuotaCache(filepath.Join(stateDir, quotaCacheFile), &QuotaSnapshot{
		FetchedAt: cachedAt,
		Pools: map[string]PoolQuota{
			"agy-gemini": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: cachedAt, Source: SourceAgy,
				Week: freshWin(95, weekReset, cachedAt, SourceAgy),
			},
		},
	}); err != nil {
		t.Fatalf("write agy cache: %v", err)
	}
	snapAgy, _ := ReadQuota(context.Background(), QuotaReader{
		StateDir: stateDir,
		Allowed:  []string{"agy"},
		Now:      now,
		RunAgy:   func(context.Context) ([]byte, error) { return nil, errors.New("agy unreachable") },
	})
	if st := snapAgy.PoolStateAt("agy-gemini", now); st.Fresh || !st.Unknown || st.HeadroomPP != nil {
		t.Fatalf("failed-refresh agy PoolStateAt = %+v, want Unknown=true Fresh=false HeadroomPP=nil", st)
	}
	snapAgy.Pools["claude"] = PoolQuota{
		RemainingPct: 40, ResetAt: &weekReset, Known: true, At: now, Source: SourceStatusline,
		Week: freshWin(40, weekReset, now, SourceStatusline), // -10pp
	}
	snapAgy.Pools["codex"] = PoolQuota{
		RemainingPct: 60, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
		Week: freshWin(60, weekReset, now, SourceCodex), // +10pp
	}
	res, err := Resolve(Request{Kind: Feature, Agents: []string{"codex", "agy"}, Quota: snapAgy, Now: now})
	if err != nil {
		t.Fatalf("resolve with failed-refresh agy: %v", err)
	}
	if res.Pick != codexAstra {
		t.Errorf("failed-refresh agy pick = %v, want %v (unknown agy must not win pace; rule=%q)", res.Pick, codexAstra, res.Rule)
	}
	if !strings.Contains(res.Rule, "agy-gemini meter unknown") {
		t.Errorf("failed-refresh agy rule = %q, want agy-gemini meter unknown note", res.Rule)
	}

	// 2. Failed Codex live refresh with recent cached windows (95% remaining): codex is Unknown and must NOT win pace.
	codexStateDir := t.TempDir()
	codexHome := t.TempDir()
	if err := writeQuotaCache(filepath.Join(codexStateDir, codexQuotaCacheFile), &QuotaSnapshot{
		FetchedAt: cachedAt,
		Pools: map[string]PoolQuota{
			"codex": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: cachedAt, Source: SourceCodex,
				Week: freshWin(95, weekReset, cachedAt, SourceCodex),
			},
		},
	}); err != nil {
		t.Fatalf("write codex cache: %v", err)
	}
	snapCodex, _ := ReadQuota(context.Background(), QuotaReader{
		StateDir:  codexStateDir,
		CodexHome: codexHome,
		Allowed:   []string{"codex"},
		Now:       now,
		RunCodex:  func(context.Context, string) ([]byte, error) { return nil, errors.New("codex unreachable") },
	})
	if st := snapCodex.PoolStateAt("codex", now); st.Fresh || !st.Unknown || st.HeadroomPP != nil {
		t.Fatalf("failed-refresh codex PoolStateAt = %+v, want Unknown=true Fresh=false HeadroomPP=nil", st)
	}
	snapCodex.Pools["claude"] = PoolQuota{
		RemainingPct: 40, ResetAt: &weekReset, Known: true, At: now, Source: SourceStatusline,
		Week: freshWin(40, weekReset, now, SourceStatusline), // -10pp
	}
	snapCodex.Pools["agy-gemini"] = PoolQuota{
		RemainingPct: 60, ResetAt: &weekReset, Known: true, At: now, Source: SourceAgy,
		Week: freshWin(60, weekReset, now, SourceAgy), // +10pp
	}
	res, err = Resolve(Request{Kind: Feature, Agents: []string{"codex", "agy"}, Quota: snapCodex, Now: now})
	if err != nil {
		t.Fatalf("resolve with failed-refresh codex: %v", err)
	}
	wantNeon := Option{"agy", "gemini-4-neon-medium", ""}
	if res.Pick != wantNeon {
		t.Errorf("failed-refresh codex pick = %v, want %v (unknown codex must not win pace; rule=%q)", res.Pick, wantNeon, res.Rule)
	}
	if !strings.Contains(res.Rule, "codex meter unknown") {
		t.Errorf("failed-refresh codex rule = %q, want codex meter unknown note", res.Rule)
	}
}

func TestStage2ConfiguredLegacyRowsEnforceEligibility(t *testing.T) {
	tbl, err := ApplyOverrides(Table, map[string][]string{
		Feature: {"agy:claude-opus-5-5-medium", "agy:gemini-4-carbon-medium", "claude:opus:medium", "agy:gemini-4-neon-medium"},
		Hardest: {"agy:claude-opus-5-5-medium", "claude:opus:high", "agy:gemini-4-carbon-medium"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides legacy: %v", err)
	}
	all := []string{"codex", "agy"}

	// Feature normal: strips both agy-claude and Carbon.
	res, err := Resolve(Request{Kind: Feature, Change: Normal, Agents: all, Table: tbl})
	if err != nil {
		t.Fatalf("legacy feature normal: %v", err)
	}
	wantNormal := []Option{{"claude", "opus", "medium"}, {"agy", "gemini-4-neon-medium", ""}}
	if got := append([]Option{res.Pick}, res.Alternatives...); !slices.Equal(got, wantNormal) {
		t.Errorf("legacy feature normal = %v, want %v", got, wantNormal)
	}

	// Feature simple: strips both agy-claude and Carbon.
	res, err = Resolve(Request{Kind: Feature, Change: Simple, Agents: all, Table: tbl})
	if err != nil {
		t.Fatalf("legacy feature simple: %v", err)
	}
	wantSimple := []Option{{"claude", "sonnet", "medium"}, {"agy", "gemini-helium-low", ""}}
	if got := append([]Option{res.Pick}, res.Alternatives...); !slices.Equal(got, wantSimple) {
		t.Errorf("legacy feature simple = %v, want %v", got, wantSimple)
	}

	// Feature hard: strips agy-claude, allows Carbon as fallback behind primary options.
	res, err = Resolve(Request{Kind: Feature, Change: Hard, Reason: "schema migration", Agents: all, Table: tbl})
	if err != nil {
		t.Fatalf("legacy feature hard: %v", err)
	}
	gotHard := append([]Option{res.Pick}, res.Alternatives...)
	for _, o := range gotHard {
		if Pool(o.Agent, o.Model) == "agy-claude" {
			t.Errorf("legacy feature hard still contains agy-claude: %v", gotHard)
		}
	}
	if !slices.Contains(gotHard, Option{"agy", "gemini-4-carbon-medium", ""}) {
		t.Errorf("legacy feature hard missing allowed carbon fallback: %v", gotHard)
	}

	// Hardest: strips agy-claude, keeps Carbon.
	res, err = Resolve(Request{Kind: Hardest, Agents: all, Table: tbl})
	if err != nil {
		t.Fatalf("legacy hardest: %v", err)
	}
	wantHardest := []Option{{"claude", "opus", "high"}, {"agy", "gemini-4-carbon-medium", ""}}
	if got := append([]Option{res.Pick}, res.Alternatives...); !slices.Equal(got, wantHardest) {
		t.Errorf("legacy hardest = %v, want %v", got, wantHardest)
	}

	// Row containing only removed agy-claude refuses cleanly.
	onlyRemoved, err := ApplyOverrides(Table, map[string][]string{
		Feature: {"agy:claude-opus-5-5-medium"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides onlyRemoved: %v", err)
	}
	if _, err := Resolve(Request{Kind: Feature, Agents: all, Table: onlyRemoved}); err == nil {
		t.Errorf("legacy row with only agy-claude succeeded, want error")
	}
}

func TestStage2CarbonStaysFallbackInHardestPaceBalancing(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	weekReset := now.Add(84 * time.Hour) // 50% of 7d left
	both := []string{"codex", "agy"}

	// 1. Primary candidates (Claude +10pp, Codex +20pp) are healthy, Carbon (agy-gemini) has +45pp:
	//    pace balancing picks Codex over Claude, while keeping Carbon behind both primaries.
	snapPrimaryHealthy := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude": {
				RemainingPct: 60, ResetAt: &weekReset, Known: true, At: now, Source: SourceStatusline,
				Week: freshWin(60, weekReset, now, SourceStatusline), // +10pp
			},
			"codex": {
				RemainingPct: 70, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(70, weekReset, now, SourceCodex), // +20pp
			},
			"agy-gemini": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: now, Source: SourceAgy,
				Week: freshWin(95, weekReset, now, SourceAgy), // +45pp
			},
		},
	}
	res, err := Resolve(Request{Kind: Hardest, Agents: both, Quota: snapPrimaryHealthy, Now: now})
	if err != nil {
		t.Fatalf("hardest primary healthy: %v", err)
	}
	wantAstraHigh := Option{"codex", "gpt-6.3-astra", "high"}
	wantCarbon := Option{"agy", "gemini-4-carbon-medium", ""}
	if res.Pick != wantAstraHigh {
		t.Errorf("hardest primary healthy pick = %v, want %v (rule=%q)", res.Pick, wantAstraHigh, res.Rule)
	}
	if len(res.Alternatives) == 0 || res.Alternatives[len(res.Alternatives)-1] != wantCarbon {
		t.Errorf("hardest alternatives = %v, want carbon last", res.Alternatives)
	}

	// 2. Only one primary (Claude +10pp) has headroom (Codex is low, -45pp), Carbon has +45pp:
	//    still picks Claude, NOT Carbon.
	snapOnePrimary := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude": {
				RemainingPct: 60, ResetAt: &weekReset, Known: true, At: now, Source: SourceStatusline,
				Week: freshWin(60, weekReset, now, SourceStatusline),
			},
			"codex": {
				RemainingPct: 5, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(5, weekReset, now, SourceCodex),
			},
			"agy-gemini": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: now, Source: SourceAgy,
				Week: freshWin(95, weekReset, now, SourceAgy),
			},
		},
	}
	res, err = Resolve(Request{Kind: Hardest, Agents: both, Quota: snapOnePrimary, Now: now})
	if err != nil {
		t.Fatalf("hardest one primary healthy: %v", err)
	}
	wantOpusHigh := Option{"claude", "opus", "high"}
	if res.Pick != wantOpusHigh {
		t.Errorf("hardest one primary pick = %v, want %v (rule=%q)", res.Pick, wantOpusHigh, res.Rule)
	}

	// 3. All primary candidates (Claude and Codex) used up: falls back to Carbon.
	snapPrimariesOut := &QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]PoolQuota{
			"claude": {
				RemainingPct: 0, ResetAt: &weekReset, Known: true, At: now, Source: SourceStatusline,
				Week: freshWin(0, weekReset, now, SourceStatusline),
			},
			"codex": {
				RemainingPct: 0, ResetAt: &weekReset, Known: true, At: now, Source: SourceCodex,
				Week: freshWin(0, weekReset, now, SourceCodex),
			},
			"agy-gemini": {
				RemainingPct: 95, ResetAt: &weekReset, Known: true, At: now, Source: SourceAgy,
				Week: freshWin(95, weekReset, now, SourceAgy),
			},
		},
	}
	res, err = Resolve(Request{Kind: Hardest, Agents: both, Quota: snapPrimariesOut, Now: now})
	if err != nil {
		t.Fatalf("hardest primaries exhausted: %v", err)
	}
	if res.Pick != wantCarbon {
		t.Errorf("hardest primaries exhausted pick = %v, want %v (rule=%q)", res.Pick, wantCarbon, res.Rule)
	}
}

func TestAgentWeeklyEffort(t *testing.T) {
	now := time.Unix(1800000000, 0)
	reset := now.Add(time.Hour)
	for _, tc := range []struct {
		agent, author string
		normal, low   Option
	}{
		{"codex", "claude", Option{"codex", "gpt-6.3-astra", "medium"}, Option{"codex", "gpt-6.3-astra", "low"}},
		{"claude", "codex", Option{"claude", "opus", "medium"}, Option{"claude", "opus", "low"}},
		{"agy", "claude", Option{"agy", "gemini-4-neon-medium", ""}, Option{"agy", "gemini-4-neon-low", ""}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			for _, c := range []struct {
				name       string
				pct        float64
				age        time.Duration
				lower, out bool
			}{
				{"nothing left", 0, 0, false, true},
				{"limit hit", 50, 0, false, true},
				{"one percent", 1, 0, true, false},
				{"below", 9, 0, true, false},
				{"boundary", 10, 30 * time.Minute, true, false},
				{"above", 11, 0, false, false},
				{"stale", 8, 31 * time.Minute, false, false},
				{"unknown", 9, 0, false, false},
			} {
				t.Run(c.name, func(t *testing.T) {
					pq := PoolQuota{Known: true, RemainingPct: c.pct, Week: freshWin(c.pct, reset, now.Add(-c.age), SourceCodex)}
					pool := Pool(tc.agent, tc.normal.Model)
					q := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"claude": {Known: true}}}
					agents := []string{tc.agent}
					switch c.name {
					case "unknown":
						pq = PoolQuota{}
					case "limit hit":
						pq.RemainingPct, pq.Source = 0, SourceLimitHit
					}
					if c.out {
						pq.ResetAt = &reset
						q.Pools = map[string]PoolQuota{pool: pq}
						kind := Request{Kind: Feature, Agents: []string{"codex", "agy"}, Agent: tc.agent, Quota: q, Now: now}
						res, err := Resolve(kind)
						if err != nil || res.Start.Agent == tc.agent || !strings.Contains(res.FallbackLine(), pool+" 0% left, resets ") {
							t.Fatalf("start %v, note %q, %v; want another agent", res.Start, res.FallbackLine(), err)
						}
						review := ReviewRequest{Author: tc.author, Agents: agents, Quota: q, Now: now}
						if res, err := ResolveReviewer(review); err == nil || !strings.Contains(err.Error(), "first reset: "+pool+" at ") {
							t.Fatalf("review = %v, %v; want a refusal with the reset", res.Start, err)
						}
						kind.Override = "manual"
						if res, err := Resolve(kind); err != nil || res.Start != tc.normal {
							t.Fatalf("override: %v %v", res.Start, err)
						}
						kind.Override, kind.Now, review.Now = "", reset.Add(time.Minute), reset.Add(time.Minute)
						if res, err := Resolve(kind); err != nil || res.Start != tc.normal {
							t.Fatalf("after the reset: %v %v", res.Start, err)
						}
						if res, err := ResolveReviewer(review); err != nil || res.Start != tc.normal {
							t.Fatalf("review after the reset: %v %v", res.Start, err)
						}
						return
					}
					q.Pools[pool] = pq
					want := tc.normal
					if c.lower {
						want = tc.low
					}
					check := func(res Result, err error) {
						t.Helper()
						if err != nil || res.Start != want || res.Pick != want || strings.Contains(res.PickReason, "effort reduced") != c.lower {
							t.Fatalf("pick %v start %v reason %q err %v, want %v", res.Pick, res.Start, res.PickReason, err, want)
						}
					}
					check(Resolve(Request{Kind: Feature, Agents: agents, Quota: q, Now: now}))
					check(ResolveReviewer(ReviewRequest{Author: tc.author, Agents: agents, Quota: q, Now: now}))
					// Full's flags name the same start again, as a failed takeover's retry does
					full := Request{Kind: Feature, Agents: agents, Quota: q, Now: now}
					first, _ := Resolve(full)
					if first.Full != tc.normal {
						t.Fatalf("full = %v, want %v", first.Full, tc.normal)
					}
					full.Agent, full.Model, full.Effort = first.Full.Agent, first.Full.Model, first.Full.Effort
					if res, err := Resolve(full); err != nil || res.Start != want {
						t.Fatalf("full's flags: %v %v, want %v", res.Start, err, want)
					}
					if c.name == "below" {
						for _, req := range []Request{
							{Kind: Feature, Agents: agents, Quota: q, Now: now, Agent: tc.agent, Override: "manual"},
							{Kind: Feature, Agents: agents, Quota: q, Now: now, Override: "manual"},
						} {
							res, err := Resolve(req)
							if err != nil || res.Start != tc.normal || res.Override != "manual" || !strings.Contains(res.Rule, "effort kept at 9% weekly remaining") {
								t.Fatalf("override (%q): %v, rule %q, err %v", req.Agent, res.Start, res.Rule, err)
							}
						}
						for _, rev := range []ReviewRequest{
							{Author: tc.author, Agents: agents, Quota: q, Now: now, Override: "manual"},
							{Author: tc.author, Agents: agents, Agent: tc.agent, Quota: q, Now: now, Override: "manual"},
						} {
							res, err := ResolveReviewer(rev)
							if err != nil || res.Start != tc.normal || res.Override != "manual" || !strings.Contains(res.Rule, "effort kept at 9% weekly remaining") {
								t.Fatalf("review override (%q): %v, rule %q, err %v", rev.Agent, res.Start, res.Rule, err)
							}
						}
					}
					if c.name == "above" {
						if _, err := Resolve(Request{Kind: Feature, Agents: agents, Quota: q, Now: now, Override: "manual"}); err == nil || !strings.Contains(err.Error(), "--override goes with --agent, --model or --effort") {
							t.Fatalf("bare override above LowPct: err = %v", err)
						}
					}
				})
			}
		})
	}
}

func TestAgentLowerEffort(t *testing.T) {
	for _, tc := range []struct{ before, after Option }{
		{Option{"claude", "opus", "max"}, Option{"claude", "opus", "xhigh"}},
		{Option{"codex", "gpt-6.3-astra", "xhigh"}, Option{"codex", "gpt-6.3-astra", "high"}},
		{Option{"codex", "gpt-6.3-astra", "high"}, Option{"codex", "gpt-6.3-astra", "medium"}},
		{Option{"claude", "sonnet", "low"}, Option{"claude", "sonnet", "low"}},
		{Option{"agy", "gemini-4-carbon-high", ""}, Option{"agy", "gemini-4-carbon-medium", ""}},
		{Option{"agy", "gemini-4-carbon-medium", ""}, Option{"agy", "gemini-4-carbon-low", ""}},
		{Option{"agy", "gemini-helium-low", ""}, Option{"agy", "gemini-helium-low", ""}},
		{Option{"agy", "gemini-helium-high", ""}, Option{"agy", "gemini-helium-medium", ""}},
		{Option{"agy", "gemini-helium-xhigh", ""}, Option{"agy", "gemini-helium-high", ""}},
		{Option{"agy", "gemini-4-hydrogen-medium", ""}, Option{"agy", "gemini-4-hydrogen-low", ""}},
		{Option{"agy", "gemini-custom-high", ""}, Option{"agy", "gemini-custom-high", ""}},
	} {
		if got := lowerEffort(tc.before, nil); got != tc.after {
			t.Errorf("%v became %v, want %v", tc.before, got, tc.after)
		}
	}
	pinned := Option{"agy", "gemini-4-neon-high", ""}
	if got := lowerEffort(pinned, map[string][]string{"agy": {pinned.Model}}); got != pinned {
		t.Errorf("pinned model became %v", got)
	}
}

func TestLowWeekOverrideIrreducible(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)
	lowWin := freshWin(9, reset, now, SourceCodex)
	q := &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{
		"claude":     {Known: true, RemainingPct: 9, Week: lowWin},
		"codex":      {Known: true, RemainingPct: 9, Week: lowWin},
		"agy-gemini": {Known: true, RemainingPct: 9, Week: lowWin},
	}}

	for _, tc := range []struct {
		name string
		req  Request
		want string
	}{
		{"claude haiku", Request{Kind: Easy, Agents: []string{"claude"}, Agent: "claude", Quota: q, Now: now, Override: "manual"}, "drop --override"},
		{"simple already low", Request{Kind: ScopedCode, Change: Simple, Agents: []string{"codex"}, Agent: "codex", Quota: q, Now: now, Override: "manual"}, "drop --override"},
		{"bare override on simple", Request{Kind: ScopedCode, Change: Simple, Agents: []string{"codex"}, Quota: q, Now: now, Override: "manual"}, "--override goes with --agent, --model or --effort"},
		{"blocked lower variant", Request{Kind: Feature, Agents: []string{"agy"}, Agent: "agy", Models: map[string][]string{"agy": {"gemini-4-neon-medium"}}, Quota: q, Now: now, Override: "manual"}, "drop --override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if res, err := Resolve(tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Resolve = (%v, %v); want error containing %q", res.Start, err, tc.want)
			}
		})
	}

	if res, err := ResolveReviewer(ReviewRequest{Author: "claude", Change: Simple, Agents: []string{"codex"}, Agent: "codex", Quota: q, Now: now, Override: "manual"}); err == nil || !strings.Contains(err.Error(), "drop --override") {
		t.Fatalf("ResolveReviewer with --agent on simple = (%v, %v); want drop --override", res.Start, err)
	}
	if res, err := ResolveReviewer(ReviewRequest{Author: "claude", Change: Simple, Agents: []string{"codex"}, Quota: q, Now: now, Override: "manual"}); err == nil || !strings.Contains(err.Error(), "--override goes with --agent, --model or --effort") {
		t.Fatalf("ResolveReviewer bare override on simple = (%v, %v); want --override goes with --agent, --model or --effort", res.Start, err)
	}
}

// TestGoogleMatrix is Google's options, in row order, for every kind and --change, and for a review of Claude's
// code: Helium in Hydrogen's place, no Flash model anywhere.
func TestGoogleMatrix(t *testing.T) {
	google := func(res Result) string {
		var out []string
		for _, o := range append([]Option{res.Pick}, res.Alternatives...) {
			if strings.Contains(strings.ToLower(o.Model), "flash") {
				t.Errorf("%s %s offers a Flash model: %v", res.Kind, res.Change, o)
			}
			if o.Agent == "agy" || o.Agent == "opencode" {
				out = append(out, o.String())
			}
		}
		return strings.Join(out, "; ")
	}
	agents := []string{"codex", "agy", "opencode"}
	for _, tt := range []struct{ kind, change, want string }{
		{Easy, Simple, "agy gemini-helium-low; opencode gemini-helium"},
		{Easy, "", "agy gemini-helium-low; opencode gemini-helium"},
		{Easy, Normal, "agy gemini-helium-low; opencode gemini-helium"},
		{Easy, Hard, "agy gemini-4-neon-high; agy gemini-4-carbon-medium; opencode gemini-4-neon"},
		{Notes, Simple, "agy gemini-helium-low; opencode gemini-helium"},
		{Notes, Normal, "agy gemini-4-neon-medium; agy gemini-helium-medium; opencode gemini-4-neon"},
		{Notes, Hard, "agy gemini-4-neon-high; opencode gemini-4-neon"},
		{ScopedCode, Simple, "agy gemini-helium-low; opencode gemini-helium"},
		{ScopedCode, Normal, "agy gemini-4-neon-medium; agy gemini-helium-medium; opencode gemini-helium"},
		{ScopedCode, Hard, "agy gemini-4-neon-high; agy gemini-4-carbon-medium; opencode gemini-4-neon"},
		{Feature, Simple, "agy gemini-helium-low; opencode gemini-helium"},
		{Feature, Normal, "agy gemini-4-neon-medium; agy gemini-helium-medium; opencode gemini-helium"},
		{Feature, Hard, "agy gemini-4-neon-high; agy gemini-4-carbon-medium; opencode gemini-4-carbon"},
		{Hardest, Simple, "agy gemini-4-carbon-medium"},
		{Hardest, Normal, "agy gemini-4-carbon-medium; opencode gemini-4-carbon"},
		{Hardest, Hard, "agy gemini-4-carbon-high; opencode gemini-4-carbon"},
		{PeopleText, Normal, ""},
		{SkillRun, Normal, ""},
	} {
		req := Request{Kind: tt.kind, Change: tt.change, Agents: agents}
		if tt.change == Hard {
			req.Reason = "a race"
		}
		res, err := Resolve(req)
		if got := google(res); err != nil || got != tt.want {
			t.Errorf("%s %q: Google's options = %q, %v; want %q", tt.kind, tt.change, got, err, tt.want)
		}
	}
	for change, want := range map[string]string{
		Simple: "agy gemini-helium-low; agy gemini-4-neon-low; opencode gemini-helium",
		Normal: "agy gemini-4-neon-medium; agy gemini-helium-medium; opencode gemini-helium",
		Hard:   "agy gemini-4-neon-high; agy gemini-4-carbon-medium; opencode gemini-helium",
	} {
		res, err := ResolveReviewer(ReviewRequest{Author: "claude", Change: change, Agents: agents})
		if got := google(res); err != nil || got != want {
			t.Errorf("review of claude, %s: Google's options = %q, %v; want %q", change, got, err, want)
		}
	}
	for _, row := range Table {
		for _, o := range row.Options {
			if strings.Contains(o.Model, "flash") || strings.Contains(o.Model, "hydrogen") {
				t.Errorf("the %s row holds %v", row.Kind, o)
			}
		}
	}
	// A local model and a plan model outside the four stay as a custom row names them
	custom := []Row{{Kind: ScopedCode, Options: []Option{{"opencode", "gemini-3.5-flash-lite", ""}, {"opencode", "gemini-4-neon", ""}, {"agy", "gemini-4-hydrogen-medium", ""}}}}
	for change, want := range map[string][]Option{
		Simple: {{"opencode", "gemini-3.5-flash-lite", ""}, {"opencode", "gemini-helium", ""}, {"agy", "gemini-helium-low", ""}},
		Hard:   {{"opencode", "gemini-3.5-flash-lite", ""}, {"opencode", "gemini-4-neon", ""}, {"agy", "gemini-4-neon-high", ""}, {"agy", "gemini-4-carbon-medium", ""}},
	} {
		if got := applyChange(ScopedCode, change, custom[0].Options); !slices.Equal(got, want) {
			t.Errorf("custom row, %s = %v, want %v", change, got, want)
		}
	}
	if got, want := applyChange(ScopedCode, Simple, []Option{{"opencode", "local/gemini-4-neon", ""}}), []Option{{"opencode", "local/gemini-4-neon", ""}}; !slices.Equal(got, want) {
		t.Errorf("local option, simple = %v, want %v", got, want)
	}
	// The live allowed list may still name Hydrogen: no "unknown model" warning for it
	if warns, err := ValidateModels(map[string][]string{"agy": {"gemini-4-hydrogen", "gemini-helium"}, "opencode": {"gemini-4-hydrogen", "gemini-helium", "gemini-4-carbon"}}, nil); err != nil || len(warns) != 0 {
		t.Errorf("ValidateModels(helium and hydrogen) = %v, %v; want no warnings or error", warns, err)
	}
}
