package selector

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseAgyUsage(t *testing.T) {
	raw := `Gemini Models	Weekly Limit Remaining	48%	2026-12-13T07:05:55Z
Gemini Models	Five Hour Limit Remaining	80%	2026-12-06T22:05:55Z
Claude and GPT models	Weekly Limit Remaining	50%	2026-12-13T11:34:00Z
Claude and GPT models	Five Hour Limit Remaining	100%	1970-01-01T00:00:00Z
`
	gem, cl, err := ParseAgyUsage(raw)
	if err != nil {
		t.Fatalf("ParseAgyUsage: %v", err)
	}
	if !gem.Known || gem.RemainingPct != 48 || gem.ResetAt == nil || gem.ResetAt.Format(time.RFC3339) != "2026-12-13T07:05:55Z" {
		t.Fatalf("gemini = %+v, want 48%% with weekly reset", gem)
	}
	if !cl.Known || cl.RemainingPct != 50 || cl.ResetAt == nil || cl.ResetAt.Format(time.RFC3339) != "2026-12-13T11:34:00Z" {
		t.Fatalf("claude = %+v, want 50%% with weekly reset", cl)
	}

	_, cl, err = ParseAgyUsage(strings.Replace(raw, "100%", "5%", 1))
	if err != nil || cl.RemainingPct != 5 || cl.ResetAt != nil {
		t.Fatalf("window not running: claude = %+v, err = %v; want agy's own 5%% with no reset", cl, err)
	}

	// agy usage emits an empty reset field (trailing tab) when a 5-hour window is untouched (100%).
	const fiveHour = "100%\t1970-01-01T00:00:00Z"
	_, cl, err = ParseAgyUsage(strings.Replace(raw, fiveHour, "100%\t", 1))
	if err != nil || !cl.Known || cl.RemainingPct != 50 || cl.FiveHour == nil || cl.FiveHour.RemainingPct != 100 || cl.FiveHour.ResetAt != nil {
		t.Errorf("empty reset at 100%%: claude = %+v, err = %v; want 50%% weekly and 100%% five-hour with no reset", cl, err)
	}
	_, cl, err = ParseAgyUsage(strings.Replace(raw, fiveHour, "5%\t", 1))
	if err != nil || !cl.Known || cl.RemainingPct != 5 || cl.ResetAt != nil {
		t.Errorf("empty reset tighter window: claude = %+v, err = %v; want 5%% with no reset", cl, err)
	}
	_, cl, err = ParseAgyUsage(strings.Replace(raw, fiveHour, "0%\t", 1))
	if err != nil || !cl.Known || cl.RemainingPct != 0 || cl.ResetAt != nil {
		t.Errorf("empty reset on a used-up window: claude = %+v, err = %v; want 0%% with no reset", cl, err)
	}
	_, cl, err = ParseAgyUsage(strings.Replace(raw, fiveHour, "disabled\t", 1))
	if err != nil || cl.RemainingPct != 50 || cl.FiveHour == nil || !cl.FiveHour.Disabled {
		t.Errorf("5 hours disabled: claude = %+v, err = %v; want the week's 50%%", cl, err)
	}
	_, cl, err = ParseAgyUsage(strings.Replace(raw, "50%\t2026-12-13T11:34:00Z", "disabled\t", 1))
	if err != nil || !cl.Known || cl.RemainingPct != 100 || cl.ResetAt != nil || !cl.Week.Disabled {
		t.Errorf("week disabled: claude = %+v, err = %v; want the 5 hours' 100%%", cl, err)
	}
	_, cl, err = ParseAgyUsage(strings.NewReplacer(fiveHour, "disabled\t", "50%\t2026-12-13T11:34:00Z", "disabled\t").Replace(raw))
	if err != nil || cl.Known || cl.Source != SourceAgy || cl.FiveHour == nil || !cl.FiveHour.Disabled || cl.Week == nil || !cl.Week.Disabled {
		t.Errorf("both disabled: claude = %+v, err = %v; want no error, Known=false, both windows disabled", cl, err)
	}

	for _, bad := range []struct{ old, new, pool string }{
		{fiveHour, "paused\t", "agy-claude"},
		{"80%", "80", "agy-gemini"},
		{"80%", "101%", "agy-gemini"},
		{"80%", "-1%", "agy-gemini"},
		{"80%", "NaN%", "agy-gemini"},
		{"2026-12-06T22:05:55Z", "tomorrow", "agy-gemini"},
		{"100%", "invalid", "agy-claude"},
	} {
		gem, cl, err = ParseAgyUsage(strings.Replace(raw, bad.old, bad.new, 1))
		if err == nil || !strings.Contains(err.Error(), bad.pool) || gem.RemainingPct != 48 || cl.RemainingPct != 50 {
			t.Errorf("%s for %s: gemini = %+v, claude = %+v, err = %v; want the weekly limits and an error on %s", bad.new, bad.old, gem, cl, err, bad.pool)
		}
	}
}

func TestParseCodexRollout(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour).Unix()
	past := now.Add(-1 * time.Hour).Unix()
	data := []byte(`{"timestamp":"2026-12-06T11:00:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":40.0,"window_minutes":300,"resets_at":` +
		itoa(future) + `},"secondary":{"used_percent":92.0,"window_minutes":10080,"resets_at":` + itoa(future) + `}}}}
`)
	q, err := ParseCodexRollout(data, now)
	if err != nil {
		t.Fatalf("ParseCodexRollout: %v", err)
	}
	if !q.Known || q.RemainingPct != 8 {
		t.Fatalf("got %+v, want 8%% remaining (100 - 92)", q)
	}

	expired := []byte(`{"type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":99.0,"resets_at":` +
		itoa(past) + `},"secondary":{"used_percent":12.0,"resets_at":` + itoa(future) + `}}}}`)
	q2, err := ParseCodexRollout(expired, now)
	if err != nil {
		t.Fatalf("expired window: %v", err)
	}
	if q2.RemainingPct != 88 {
		t.Fatalf("expired primary should yield 88%% from secondary, got %+v", q2)
	}
}

func TestReadQuotaCacheAndFailOpen(t *testing.T) {
	stateDir := t.TempDir()
	codexHome := t.TempDir()
	rolloutDir := filepath.Join(codexHome, "sessions", "2026", "12", "06")
	if err := os.MkdirAll(rolloutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	future := now.Add(3 * time.Hour).Unix()
	rollout := `{"type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":25.0,"resets_at":` + itoa(future) + `}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-1.jsonl"), []byte(rollout), 0o644); err != nil {
		t.Fatal(err)
	}

	// Recent rate_limit in selector.jsonl marks claude as 0%.
	t.Setenv("XDG_STATE_HOME", stateDir)
	if err := Log(Entry{Event: "rate_limit", Session: "dev-w", Time: now.Add(-2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	devStateDir := filepath.Join(stateDir, "dev")

	calls := 0
	usageOut := `Gemini Models	Weekly Limit Remaining	90%	2026-12-13T07:05:55Z
Gemini Models	Five Hour Limit Remaining	60%	2026-12-06T16:00:00Z
Claude and GPT models	Weekly Limit Remaining	100%	1970-01-01T00:00:00Z
Claude and GPT models	Five Hour Limit Remaining	100%	1970-01-01T00:00:00Z
`
	r := QuotaReader{
		StateDir:  devStateDir,
		CodexHome: codexHome,
		Now:       now,
		RunAgy: func(context.Context) ([]byte, error) {
			calls++
			return []byte(usageOut), nil
		},
	}
	snap1, err := ReadQuota(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("RunAgy calls = %d, want 1", calls)
	}
	if p, ok := snap1.Remaining("agy-gemini", now); !ok || p != 60 {
		t.Fatalf("agy-gemini = %v, %v; want 60, true", p, ok)
	}
	if q := snap1.Pools["agy-claude"]; !q.Known || q.RemainingPct != 100 || q.ResetAt != nil {
		t.Fatalf("agy-claude = %+v, want 100%% with no running window", q)
	}
	if p, ok := snap1.Remaining("codex", now); !ok || p != 75 {
		t.Fatalf("codex = %v, %v; want 75, true", p, ok)
	}
	if p, ok := snap1.Remaining("claude", now); !ok || p != 0 {
		t.Fatalf("claude = %v, %v; want 0, true", p, ok)
	}

	// Second call within TTL uses quota-cache.json without invoking RunAgy.
	r.Now = now.Add(2 * time.Minute)
	snap2, err := ReadQuota(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("cache miss: RunAgy calls = %d, want 1", calls)
	}
	if p, ok := snap2.Remaining("agy-gemini", r.Now); !ok || p != 60 {
		t.Fatalf("cached agy-gemini = %v, %v; want 60, true", p, ok)
	}

	// Reset time passes -> quota reports 100% remaining even with stale remaining %.
	afterReset := now.Add(5 * time.Hour)
	if p, ok := snap1.Remaining("agy-gemini", afterReset); !ok || p != 100 {
		t.Fatalf("after reset agy-gemini = %v, %v; want 100, true", p, ok)
	}

	// Erroring RunAgy after cache expiry fails open (agy pools unknown, not 0%).
	rFail := r
	rFail.Now = now.Add(10 * time.Minute)
	usageErr := errors.New("boom")
	rFail.RunAgy = func(context.Context) ([]byte, error) { return nil, usageErr }
	snap3, err := ReadQuota(context.Background(), rFail)
	if !errors.Is(err, usageErr) {
		t.Fatalf("failed agy usage error = %v, want %v", err, usageErr)
	}
	if _, ok := snap3.Remaining("agy-gemini", rFail.Now); ok {
		t.Fatal("failed agy usage should leave agy-gemini unknown, not known")
	}

	// An incomplete read isn't cached: the next pick reads, and says so, again.
	partialCalls := 0
	rPartial := r
	rPartial.StateDir = t.TempDir()
	rPartial.RunAgy = func(context.Context) ([]byte, error) {
		partialCalls++
		return []byte(strings.Replace(usageOut, "90%", "invalid", 1)), nil
	}
	for range 2 {
		snap, err := ReadQuota(context.Background(), rPartial)
		if p, ok := snap.Remaining("agy-gemini", rPartial.Now); err == nil || !ok || p != 60 {
			t.Fatalf("incomplete read: agy-gemini = %v, %v, err = %v; want 60, true and an error", p, ok, err)
		}
	}
	if partialCalls != 2 {
		t.Fatalf("RunAgy calls on incomplete reads = %d, want 2", partialCalls)
	}

	// Project allowing only Claude skips probing agy usage and codex rollouts altogether.
	callsOnlyClaude := 0
	snapClaudeOnly, err := ReadQuota(context.Background(), QuotaReader{
		StateDir:  devStateDir,
		CodexHome: codexHome,
		Allowed:   []string{"claude"},
		Now:       now.Add(10 * time.Minute),
		RunAgy: func(context.Context) ([]byte, error) {
			callsOnlyClaude++
			return []byte(usageOut), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if callsOnlyClaude != 0 {
		t.Fatalf("Claude-only Allowed called RunAgy %d times, want 0", callsOnlyClaude)
	}
	if _, ok := snapClaudeOnly.Remaining("codex", now); ok {
		t.Fatal("Claude-only Allowed should not probe codex")
	}

	// Once ResetAt passes inside cache TTL, fresh fails so secondary windows are rechecked.
	expiredReset := now.Add(-time.Minute)
	cachePath := filepath.Join(devStateDir, quotaCacheFile)
	if err := writeQuotaCache(cachePath, &QuotaSnapshot{
		FetchedAt: now.Add(-2 * time.Minute),
		Pools: map[string]PoolQuota{
			"agy-gemini": {RemainingPct: 0, ResetAt: &expiredReset, Source: "agy-usage", Known: true},
			"agy-claude": {RemainingPct: 100, Source: "agy-usage", Known: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if readQuotaCache(cachePath).fresh(now, false, "agy-gemini", "agy-claude") {
		t.Error("fresh kept stale snapshot past pool ResetAt")
	}
}

func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}

func TestParseCodexRateLimits(t *testing.T) {
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	future5h := now.Add(4*time.Hour + 29*time.Minute).Unix()
	futureWeek := now.Add(72 * time.Hour).Unix()

	raw := []byte(`{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"other","primary":{"usedPercent":10,"resetsAt":` + itoa(future5h) + `}},"rateLimitsByLimitId":{"codex":{"limitId":"codex","primary":{"usedPercent":95,"resetsAt":` + itoa(future5h) + `},"secondary":{"usedPercent":16,"resetsAt":` + itoa(futureWeek) + `}}}}`)
	q, err := ParseCodexRateLimits(raw, now)
	if err != nil {
		t.Fatalf("ParseCodexRateLimits: %v", err)
	}
	if !q.Known || q.RemainingPct != 5 || q.Source != "codex-live" || q.ResetAt == nil || q.ResetAt.Unix() != future5h {
		t.Fatalf("got %+v, want 5%% codex-live reset %d", q, future5h)
	}

	// ordinaryUsageAllowed=false reports 0% even when window percentages aren't 100%.
	blocked := []byte(`{"ordinaryUsageAllowed":false,"rateLimits":{"limitId":"codex","primary":{"usedPercent":20,"resetsAt":` + itoa(future5h) + `}}}`)
	q2, err := ParseCodexRateLimits(blocked, now)
	if err != nil {
		t.Fatalf("ordinaryUsageAllowed=false: %v", err)
	}
	if !q2.Known || q2.RemainingPct != 0 || q2.ResetAt == nil || q2.ResetAt.Unix() != future5h {
		t.Fatalf("blocked = %+v, want 0%% with reset %d", q2, future5h)
	}
}

func TestStaleCodexFigureAfterReset(t *testing.T) {
	stateDir := t.TempDir()
	codexHome := t.TempDir()
	rolloutDir := filepath.Join(codexHome, "sessions", "2026", "12", "06")
	if err := os.MkdirAll(rolloutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	oldReset := now.Add(4 * time.Hour)
	// Stale rollout file from before the user triggered Codex reset: 95% used, reset 4h away.
	staleRollout := `{"type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":95.0,"resets_at":` + itoa(oldReset.Unix()) + `}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-1.jsonl"), []byte(staleRollout), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stale rate_limit event in selector.jsonl from before the user triggered Codex reset.
	t.Setenv("XDG_STATE_HOME", stateDir)
	if err := Log(Entry{Event: "rate_limit", Session: "dev-w1", Agent: "codex", Time: now.Add(-5 * time.Minute), ResetAt: &oldReset}); err != nil {
		t.Fatal(err)
	}
	devStateDir := filepath.Join(stateDir, "dev")

	// Live account/rateLimits/read returns 0% used (100% remaining) after the user reset Codex.
	liveCalls := 0
	liveResp := []byte(`{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex","primary":{"usedPercent":0,"resetsAt":` + itoa(now.Add(5*time.Hour).Unix()) + `}}}`)
	snap, err := ReadQuota(context.Background(), QuotaReader{
		StateDir:  devStateDir,
		CodexHome: codexHome,
		Allowed:   []string{"claude", "codex"},
		Now:       now,
		RunCodex: func(context.Context, string) ([]byte, error) {
			liveCalls++
			return liveResp, nil
		},
	})
	if err != nil {
		t.Fatalf("ReadQuota: %v", err)
	}
	if liveCalls != 1 {
		t.Fatalf("RunCodex calls = %d, want 1", liveCalls)
	}
	if pct, ok := snap.Remaining("codex", now); !ok || pct != 100 {
		t.Fatalf("codex after reset = %v, %v; want 100, true (must ignore stale rollout and pre-reset rate_limit)", pct, ok)
	}
	// The live read failing: the logged limit counts, until a session file written since says otherwise
	offline := func(home string) float64 {
		q, _ := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, CodexHome: home, Allowed: []string{"codex"}, Now: now.Add(10 * time.Minute),
			RunCodex: func(context.Context, string) ([]byte, error) { return nil, errors.New("offline") }})
		pct, _ := q.Remaining("codex", now)
		return pct
	}
	fresh := filepath.Join(rolloutDir, "rollout-2.jsonl")
	for _, tt := range []struct {
		written time.Time
		want    float64
	}{{now.Add(-10 * time.Minute), 0}, {now, 90}} {
		// Its last line is newer than the logged limit either way: the figure's own time counts
		line := strings.Replace(strings.Replace(staleRollout, "95.0", "10.0", 1), "{", `{"timestamp":"`+tt.written.Format(time.RFC3339)+`",`, 1)
		if err := os.WriteFile(fresh, []byte(line+`{"type":"other"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(rolloutDir, "rollout-1.jsonl"), now, now); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(fresh, now.Add(time.Minute), now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if got := offline(codexHome); got != tt.want {
			t.Errorf("offline, figure of %v: %v left, want %v", tt.written, got, tt.want)
		}
	}
	// An older figure in a file written to since doesn't hide it
	older := strings.Replace(staleRollout, "{", `{"timestamp":"`+now.Add(-10*time.Minute).Format(time.RFC3339)+`",`, 1)
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-3.jsonl"), []byte(older), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(rolloutDir, "rollout-3.jsonl"), now.Add(2*time.Minute), now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := offline(codexHome); got != 90 {
		t.Errorf("offline, the newest file's figure older: %v left, want 90", got)
	}
	// Codex rate_limit must NOT poison Claude's quota.
	if _, ok := snap.Remaining("claude", now); ok {
		t.Fatalf("codex rate_limit poisoned claude pool: %+v", snap.Pools["claude"])
	}
}

func TestCodexDepletedReadAgainAndRateLimitInvalidatesCache(t *testing.T) {
	stateDir := t.TempDir()
	codexHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	devStateDir := filepath.Join(stateDir, "dev")
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	future := now.Add(4 * time.Hour)

	// 1. A cached depleted codex quota is never picked by, so a user reset is visible on the very next pick.
	calls := 0
	usedPct := 100
	runCodex := func(context.Context, string) ([]byte, error) {
		calls++
		return []byte(`{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex","primary":{"usedPercent":` + strconv.Itoa(usedPct) + `,"resetsAt":` + itoa(future.Unix()) + `}}}`), nil
	}
	snap1, err := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, CodexHome: codexHome, Allowed: []string{"codex"}, Now: now, RunCodex: runCodex})
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := snap1.Remaining("codex", now); !ok || p != 0 {
		t.Fatalf("depleted codex = %v, %v; want 0, true", p, ok)
	}
	// User resets Codex 1 minute later: must re-probe live (not serve cached 0%).
	usedPct = 0
	snap2, err := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, CodexHome: codexHome, Allowed: []string{"codex"}, Now: now.Add(time.Minute), RunCodex: runCodex})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("RunCodex calls after depleted = %d, want 2 (a depleted figure is read again)", calls)
	}
	if p, ok := snap2.Remaining("codex", now.Add(time.Minute)); !ok || p != 100 {
		t.Fatalf("post-reset codex = %v, %v; want 100, true", p, ok)
	}

	// 2. Healthy live codex quota IS cached within TTL...
	snap3, err := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, CodexHome: codexHome, Allowed: []string{"codex"}, Now: now.Add(2 * time.Minute), RunCodex: runCodex})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("healthy cache miss: calls = %d, want 2", calls)
	}
	if p, ok := snap3.Remaining("codex", now.Add(2*time.Minute)); !ok || p != 100 {
		t.Fatalf("cached healthy codex = %v, %v; want 100, true", p, ok)
	}

	// 3. ...until a Codex worker logs a newer rate_limit event, which bypasses the cache AND marks codex 0% if live probe fails.
	hitTime := now.Add(3 * time.Minute)
	if err := Log(Entry{Event: "rate_limit", Session: "dev-w2", Agent: "codex", Time: hitTime, ResetAt: &future}); err != nil {
		t.Fatal(err)
	}
	snap4, err := ReadQuota(context.Background(), QuotaReader{
		StateDir:  devStateDir,
		CodexHome: codexHome,
		Allowed:   []string{"codex"},
		Now:       now.Add(4 * time.Minute),
		RunCodex:  func(context.Context, string) ([]byte, error) { return nil, errors.New("offline") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := snap4.Remaining("codex", now.Add(4*time.Minute)); !ok || p != 0 {
		t.Fatalf("codex after worker rate_limit + offline live probe = %v, %v; want 0, true", p, ok)
	}
}

func TestAgyRateLimitInvalidatesAgyCache(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	devStateDir := filepath.Join(stateDir, "dev")
	now := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)

	calls := 0
	usageOut := `Gemini Models	Weekly Limit Remaining	80%	2026-12-13T07:05:55Z
Gemini Models	Five Hour Limit Remaining	80%	2026-12-07T02:00:00Z
Claude and GPT models	Weekly Limit Remaining	90%	2026-12-13T11:34:00Z
Claude and GPT models	Five Hour Limit Remaining	100%	1970-01-01T00:00:00Z
`
	runAgy := func(context.Context) ([]byte, error) {
		calls++
		return []byte(usageOut), nil
	}
	if _, err := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, Allowed: []string{"agy"}, Now: now, RunAgy: runAgy}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	// Agy worker logs a rate_limit 1m later: cache must be bypassed on next pick.
	if err := Log(Entry{Event: "rate_limit", Session: "dev-a1", Agent: "agy", Model: "gemini-4-neon-medium", Time: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	usageOut = strings.ReplaceAll(usageOut, "80%", "0%")
	snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, Allowed: []string{"agy"}, Now: now.Add(2 * time.Minute), RunAgy: runAgy})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls after agy rate_limit = %d, want 2", calls)
	}
	if p, ok := snap.Remaining("agy-gemini", now.Add(2*time.Minute)); !ok || p != 0 {
		t.Fatalf("agy-gemini = %v, %v; want 0, true", p, ok)
	}
	// agy usage failing: the logged limit counts for its pool only
	snap, err = ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, Allowed: []string{"agy"}, Now: now.Add(10 * time.Minute),
		RunAgy: func(context.Context) ([]byte, error) { return nil, errors.New("offline") }})
	if p, ok := snap.Remaining("agy-gemini", now.Add(10*time.Minute)); err == nil || !ok || p != 0 {
		t.Errorf("offline agy-gemini = %v, %v, %v; want 0 and an error", p, ok, err)
	}
	if _, ok := snap.Remaining("agy-claude", now.Add(10*time.Minute)); ok {
		t.Error("offline agy-claude known")
	}
	// A later limit of the other pool doesn't hide it
	if err := Log(Entry{Event: "rate_limit", Session: "dev-a2", Agent: "agy", Model: "claude-opus-5-5-medium", Time: now.Add(5 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	snap, _ = ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, Allowed: []string{"agy"}, Now: now.Add(10 * time.Minute),
		RunAgy: func(context.Context) ([]byte, error) { return nil, errors.New("offline") }})
	for _, pool := range []string{"agy-gemini", "agy-claude"} {
		if p, ok := snap.Remaining(pool, now.Add(10*time.Minute)); !ok || p != 0 {
			t.Errorf("offline %s = %v, %v; want 0", pool, p, ok)
		}
	}
}

// The live read of Codex's limits against a stub codex: bounded by ctx even with a child holding stdout, its group
// killed, its writes in a throwaway home that is removed, the user's home left as it was.
func TestRunCodexRateLimits(t *testing.T) {
	for name, tt := range map[string]struct {
		script, want, err string
	}{
		"answers":       {`echo db > "$CODEX_HOME/state.sqlite"; cat "$CODEX_HOME/auth.json" > "$OUT/auth"; echo '{"id":1,"result":{}}'; echo '{"id":2,"result":{"a":1}}'; sleep 60`, `{"a":1}`, ""},
		"logged out":    {`echo '{"id":2,"error":{"message":"not logged in"}}'; sleep 60`, "", "not logged in"},
		"exits":         {`exit 1`, "", "exited without response"},
		"hangs":         {`sleep 60`, "", "deadline exceeded"},
		"a child hangs": {`sleep 60 & sleep 60`, "", "deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			bin, home, out, tmp := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			script := "#!/bin/sh\necho $$ > \"$OUT/pid\"\necho \"$CODEX_HOME\" > \"$OUT/home\"\n" + tt.script + "\n"
			if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"k":"secret"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("OUT", out)
			t.Setenv("TMPDIR", tmp)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			began := time.Now()
			got, err := defaultRunCodexRateLimits(ctx, home)
			if string(got) != tt.want || (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) && !(name == "exits" && strings.Contains(err.Error(), "pipe")) {
				t.Errorf("got %q, %v; want %q, %q", got, err, tt.want, tt.err)
			}
			if took := time.Since(began); took > 10*time.Second {
				t.Errorf("took %v", took)
			}
			raw, err := os.ReadFile(filepath.Join(out, "pid"))
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			// A killed child stays a zombie until launchd or init reaps it
			for range 100 {
				if err = syscall.Kill(-pid, 0); err != nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err == nil {
				t.Error("its process group still runs")
			}
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("left %v in the temp dir", left)
			}
			if files, _ := os.ReadDir(home); len(files) != 1 {
				t.Errorf("user's home now holds %v", files)
			}
			if auth, _ := os.ReadFile(filepath.Join(out, "auth")); name == "answers" && string(auth) != `{"k":"secret"}` {
				t.Errorf("codex read auth %q", auth)
			}
		})
	}
	if _, err := defaultRunCodexRateLimits(context.Background(), t.TempDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no auth.json: %v", err)
	}
	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, "auth.json"), []byte(`{"last_refresh":"`+time.Now().Add(-8*24*time.Hour).Format(time.RFC3339)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := defaultRunCodexRateLimits(context.Background(), old); err == nil || !strings.Contains(err.Error(), "due for a refresh") {
		t.Errorf("an old login: %v", err)
	}
}

// A cached Codex figure below the configured threshold is read again, so a reset counts at once.
func TestCodexCacheThreshold(t *testing.T) {
	now, dir, used := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC), t.TempDir(), 80
	read := func() float64 {
		q, _ := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"codex"}, MinRemainingPct: 30, Now: now,
			RunCodex: func(context.Context, string) ([]byte, error) {
				return []byte(`{"rateLimits":{"primary":{"usedPercent":` + strconv.Itoa(used) + `}}}`), nil
			}})
		pct, _ := q.Remaining("codex", now)
		return pct
	}
	first := read()
	used = 0
	if second := read(); first != 20 || second != 100 {
		t.Errorf("%v, then %v after the reset; want 20, 100", first, second)
	}
}

// OpenCode's pool is blind: never counted out without a limit hit, out for an hour after one.
func TestOpenCodePool(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	devStateDir := filepath.Join(stateDir, "dev")
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	read := func(at time.Time) PoolQuota {
		t.Helper()
		snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, Allowed: []string{"opencode"}, Now: at})
		if err != nil {
			t.Fatal(err)
		}
		return snap.Pools["opencode"]
	}
	if q := read(now); q.Known || q.Error != openCodeBlind {
		t.Fatalf("no hit: %+v, want unknown and blind", q)
	}
	if err := Log(Entry{Event: "rate_limit", Session: "dev-o", Agent: "opencode", Model: "gemini-4-hydrogen", Time: now}); err != nil {
		t.Fatal(err)
	}
	snap, _ := ReadQuota(context.Background(), QuotaReader{StateDir: devStateDir, Allowed: []string{"opencode"}, Now: now.Add(59 * time.Minute)})
	if p, ok := snap.Remaining("opencode", now.Add(59*time.Minute)); !ok || p != 0 || snap.Pools["opencode"].Error != openCodeBlind {
		t.Errorf("after a hit = %v, %v, %+v; want out and blind", p, ok, snap.Pools["opencode"])
	}
	if q := read(now.Add(time.Hour)); q.Known {
		t.Errorf("an hour after the hit: %+v, want unknown", q)
	}
	if Pool("opencode", "gemini-4-neon") != "opencode" || ModelFamily(Option{Agent: "opencode", Model: "gemini-4-hydrogen"}) != "google" {
		t.Error("opencode is its own pool, of Google's family")
	}
	if f, err := AuthorFamily("opencode"); err != nil || f != "google" {
		t.Errorf("AuthorFamily(opencode) = %q, %v", f, err)
	}
}
