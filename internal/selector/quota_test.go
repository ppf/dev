package selector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestParseAgyUsage(t *testing.T) {
	raw := `Gemini Models Quota:
  Weekly Limit Remaining:    97% (resets at 2026-12-10 08:23 CET)
  Five Hour Limit Remaining: 87% (resets at 2026-12-06 10:15 CET)
Claude and GPT models Quota:
  Weekly Limit Remaining:    100% (resets at 1970-01-01 01:00 CET)
  Five Hour Limit Remaining: 100% (resets at 1970-01-01 01:00 CET)
`
	loc := time.FixedZone("CET", 3600)
	gem, cl, err := ParseAgyUsage(raw, loc)
	if err != nil {
		t.Fatalf("ParseAgyUsage: %v", err)
	}
	if !gem.Known || gem.RemainingPct != 87 || gem.ResetAt == nil {
		t.Fatalf("gemini = %+v, want 87%% with non-nil reset", gem)
	}
	if !cl.Known || cl.RemainingPct != 100 || cl.ResetAt != nil {
		t.Fatalf("claude = %+v, want 100%% with nil 1970 reset", cl)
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
	usageOut := "Gemini Models Quota:\n  Five Hour Limit Remaining: 60% (resets at 2026-12-06 16:00 UTC)\nClaude and GPT models Quota:\n  Five Hour Limit Remaining: 95% (resets at 1970-01-01 01:00 UTC)\n"
	r := QuotaReader{
		StateDir:  devStateDir,
		CodexHome: codexHome,
		Now:       now,
		Loc:       time.UTC,
		RunAgy: func(context.Context) ([]byte, error) {
			calls++
			return []byte(usageOut), nil
		},
	}
	snap1 := ReadQuota(context.Background(), r)
	if calls != 1 {
		t.Fatalf("RunAgy calls = %d, want 1", calls)
	}
	if p, ok := snap1.Remaining("agy-gemini", now); !ok || p != 60 {
		t.Fatalf("agy-gemini = %v, %v; want 60, true", p, ok)
	}
	if p, ok := snap1.Remaining("codex", now); !ok || p != 75 {
		t.Fatalf("codex = %v, %v; want 75, true", p, ok)
	}
	if p, ok := snap1.Remaining("claude", now); !ok || p != 0 {
		t.Fatalf("claude = %v, %v; want 0, true", p, ok)
	}

	// Second call within TTL uses quota-cache.json without invoking RunAgy.
	r.Now = now.Add(2 * time.Minute)
	snap2 := ReadQuota(context.Background(), r)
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
	rFail.RunAgy = func(context.Context) ([]byte, error) { return nil, errors.New("boom") }
	snap3 := ReadQuota(context.Background(), rFail)
	if _, ok := snap3.Remaining("agy-gemini", rFail.Now); ok {
		t.Fatal("failed agy usage should leave agy-gemini unknown, not known")
	}

	// Project allowing only Claude skips probing agy usage and codex rollouts altogether.
	callsOnlyClaude := 0
	snapClaudeOnly := ReadQuota(context.Background(), QuotaReader{
		StateDir:  devStateDir,
		CodexHome: codexHome,
		Allowed:   []string{"claude"},
		Now:       now.Add(10 * time.Minute),
		Loc:       time.UTC,
		RunAgy: func(context.Context) ([]byte, error) {
			callsOnlyClaude++
			return []byte(usageOut), nil
		},
	})
	if callsOnlyClaude != 0 {
		t.Fatalf("Claude-only Allowed called RunAgy %d times, want 0", callsOnlyClaude)
	}
	if _, ok := snapClaudeOnly.Remaining("codex", now); ok {
		t.Fatal("Claude-only Allowed should not probe codex")
	}

	// Once ResetAt passes inside cache TTL, loadQuotaCache invalidates so secondary windows are rechecked.
	expiredReset := now.Add(-time.Minute)
	cachePath := filepath.Join(devStateDir, quotaCacheFile)
	if err := writeQuotaCache(cachePath, &QuotaSnapshot{
		FetchedAt: now.Add(-2 * time.Minute),
		Pools: map[string]PoolQuota{
			"agy-gemini": {RemainingPct: 0, ResetAt: &expiredReset, Source: "agy-usage", Known: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadQuotaCache(cachePath, now); ok {
		t.Error("loadQuotaCache kept stale snapshot past pool ResetAt")
	}
}

func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}
