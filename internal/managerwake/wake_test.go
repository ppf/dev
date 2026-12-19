package managerwake

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/selector"
)

func testSnapshot(now time.Time, pools map[string]selector.PoolQuota) *selector.QuotaSnapshot {
	return &selector.QuotaSnapshot{FetchedAt: now, Pools: pools}
}

func win(pct float64, now time.Time) *selector.Window {
	reset := now.Add(3 * time.Hour)
	return &selector.Window{RemainingPct: pct, ResetAt: &reset, At: now, Source: selector.SourceStatusline}
}

func TestWakeConcurrentRaceSpawnsOnce(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	var running atomic.Bool
	var starts atomic.Int32
	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})

	makeWaker := func(waitForLock bool) *Waker {
		return &Waker{
			Dir:         dir,
			ServerKey:   "srv-race",
			Enabled:     true,
			WaitForLock: waitForLock,
			Now:         func() time.Time { return now },
			IsRunning:   func() (bool, error) { return running.Load(), nil },
			Pending:     func(time.Time) (PendingStatus, error) { return PendingStatus{Total: 1, Urgent: 1}, nil },
			Start: func(context.Context, string, string) error {
				if starts.Add(1) == 1 {
					close(startedCh)
					<-releaseCh
				}
				running.Store(true)
				return nil
			},
		}
	}

	// Non-blocking second caller gets OutcomeLocked; blocking third caller waits and sees OutcomeAlreadyRunning.
	var wg sync.WaitGroup
	var res1, res2, res3 Result
	var err1, err2, err3 error

	wg.Add(1)
	go func() {
		defer wg.Done()
		res1, err1 = makeWaker(false).Wake(context.Background(), false)
	}()

	<-startedCh // first caller holds the flock inside Start

	res2, err2 = makeWaker(false).Wake(context.Background(), false)
	wg.Add(1)
	go func() {
		defer wg.Done()
		res3, err3 = makeWaker(true).Wake(context.Background(), false)
	}()

	time.Sleep(30 * time.Millisecond)
	close(releaseCh)
	wg.Wait()

	if err1 != nil || res1.Outcome != OutcomeStarted || res1.Agent != agent.Claude {
		t.Fatalf("caller 1 = (%+v, %v), want started/claude", res1, err1)
	}
	if err2 != nil || res2.Outcome != OutcomeLocked {
		t.Fatalf("caller 2 = (%+v, %v), want locked", res2, err2)
	}
	if err3 != nil || res3.Outcome != OutcomeAlreadyRunning {
		t.Fatalf("caller 3 = (%+v, %v), want already_running", res3, err3)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("Start calls = %d, want 1", got)
	}
}

func TestWakeQuotaFallbackAndBothOut(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	var startedAgents []string
	var warnings []string

	// 1. Claude out (0% week) -> falls back to healthy agy
	w := &Waker{
		Dir:       dir,
		ServerKey: "srv-quota",
		Enabled:   true,
		Agents:    []string{agent.Claude, agent.Agy},
		Now:       func() time.Time { return now },
		IsRunning: func() (bool, error) { return false, nil },
		Pending:   func(time.Time) (PendingStatus, error) { return PendingStatus{Total: 2, Urgent: 1}, nil },
		ReadQuota: func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
			return testSnapshot(now, map[string]selector.PoolQuota{
				"claude":     {Known: true, RemainingPct: 0, FiveHour: win(40, now), Week: win(0, now)},
				"agy-gemini": {Known: true, RemainingPct: 75, FiveHour: win(75, now), Week: win(80, now)},
				"agy-claude": {Known: true, RemainingPct: 60, FiveHour: win(60, now), Week: win(70, now)},
			}), nil
		},
		AgyModelForPool: func(_ context.Context, pool string) (string, error) {
			if pool != "agy-gemini" {
				return "", errors.New("unexpected pool " + pool)
			}
			return "gemini-4-neon-medium", nil
		},
		Start: func(_ context.Context, a, _ string) error {
			startedAgents = append(startedAgents, a)
			return nil
		},
		Warn: func(s string) { warnings = append(warnings, s) },
	}

	res, err := w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeStarted || res.Agent != agent.Agy || res.Model != "gemini-4-neon-medium" {
		t.Fatalf("claude out fallback = (%+v, %v), want started/agy/gemini-4-neon-medium", res, err)
	}
	if len(startedAgents) != 1 || startedAgents[0] != agent.Agy {
		t.Fatalf("startedAgents = %v, want [agy]", startedAgents)
	}

	// 2. Both Claude and agy depleted -> OutcomeQuotaLow, no start, warns once per day.
	w.ReadQuota = func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
		return testSnapshot(now, map[string]selector.PoolQuota{
			"claude":     {Known: true, RemainingPct: 0, FiveHour: win(0, now), Week: win(8, now)},
			"agy-gemini": {Known: true, RemainingPct: 0, FiveHour: win(0, now), Week: win(50, now)},
			"agy-claude": {Known: true, RemainingPct: 9, FiveHour: win(30, now), Week: win(9, now)},
		}), nil
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeQuotaLow {
		t.Fatalf("both out #1 = (%+v, %v), want quota_low", res, err)
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeQuotaLow {
		t.Fatalf("both out #2 = (%+v, %v), want quota_low", res, err)
	}
	if len(startedAgents) != 1 {
		t.Fatalf("unexpected start when both pools out: %v", startedAgents)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "out of quota") {
		t.Fatalf("warnings = %v, want exactly 1 quota warning per day", warnings)
	}

	// 3. A low pool still starts, in the configured order.
	w.ReadQuota = func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
		return testSnapshot(now, map[string]selector.PoolQuota{
			"claude":     {Known: true, RemainingPct: 1, FiveHour: win(4, now), Week: win(1, now)},
			"agy-gemini": {Known: true, RemainingPct: 75, FiveHour: win(75, now), Week: win(80, now)},
		}), nil
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeStarted || res.Agent != agent.Claude {
		t.Fatalf("claude at 1%% = (%+v, %v), want started/claude", res, err)
	}

	// 4. Unknown quota does not block start.
	w.ReadQuota = func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
		return testSnapshot(now, map[string]selector.PoolQuota{}), nil
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeStarted || res.Agent != agent.Claude {
		t.Fatalf("unknown quota = (%+v, %v), want started/claude", res, err)
	}
}

func TestWakeCustomOrderAndUnsupportedCodex(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	var picked, pickedModel string
	w := &Waker{
		Dir:       dir,
		ServerKey: "srv-order",
		Enabled:   true,
		Agents:    []string{agent.Codex, agent.Agy, agent.Claude},
		Now:       func() time.Time { return now },
		IsRunning: func() (bool, error) { return false, nil },
		Pending:   func(time.Time) (PendingStatus, error) { return PendingStatus{Total: 1, Mature: 1}, nil },
		AgyModelForPool: func(_ context.Context, pool string) (string, error) {
			if pool != "agy-gemini" {
				return "", errors.New("unexpected pool " + pool)
			}
			return "gemini-4-neon-medium", nil
		},
		Start: func(_ context.Context, a, m string) error {
			picked, pickedModel = a, m
			return nil
		},
	}

	res, err := w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeStarted || picked != agent.Agy || pickedModel != "gemini-4-neon-medium" {
		t.Fatalf("codex->agy->claude = (%+v, %v, picked=%q/%q), want started/agy/gemini-4-neon-medium", res, err, picked, pickedModel)
	}
}

func TestWakeErrorCooldownAndBackoff(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	fail := true
	starts := 0
	var warnings []string
	w := &Waker{
		Dir:           dir,
		ServerKey:     "srv-cool",
		Enabled:       true,
		ErrorCooldown: 10 * time.Minute,
		Now:           func() time.Time { return now },
		IsRunning:     func() (bool, error) { return false, nil },
		Pending:       func(time.Time) (PendingStatus, error) { return PendingStatus{Total: 1, Urgent: 1}, nil },
		Start: func(context.Context, string, string) error {
			starts++
			if fail {
				return errors.New("network unreachable")
			}
			return nil
		},
		Warn: func(s string) { warnings = append(warnings, s) },
	}

	// Failure #1 -> enters 10m cooldown, warns once.
	res, err := w.Wake(context.Background(), false)
	if err == nil || res.Outcome != OutcomeFailed {
		t.Fatalf("fail #1 = (%+v, %v), want failed", res, err)
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings after fail #1 = %v", warnings)
	}

	// 5m later -> blocked by cooldown (no Start call).
	now = now.Add(5 * time.Minute)
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeCooldown || starts != 1 {
		t.Fatalf("during cooldown = (%+v, %v, starts=%d), want cooldown/1", res, err, starts)
	}

	// At 10m -> retries and fails #2 (cooldown doubles to 20m, no duplicate warning).
	now = now.Add(5 * time.Minute)
	res, err = w.Wake(context.Background(), false)
	if err == nil || res.Outcome != OutcomeFailed || starts != 2 {
		t.Fatalf("fail #2 = (%+v, %v, starts=%d), want failed/2", res, err, starts)
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings after fail #2 = %v, want still 1", warnings)
	}

	// 15m after fail #2 -> still in 20m cooldown.
	now = now.Add(15 * time.Minute)
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeCooldown || starts != 2 {
		t.Fatalf("during 20m cooldown = (%+v, %v, starts=%d), want cooldown/2", res, err, starts)
	}

	// 20m after fail #2 -> recovers and resets error streak.
	now = now.Add(5 * time.Minute)
	fail = false
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeStarted || starts != 3 {
		t.Fatalf("recovery = (%+v, %v, starts=%d), want started/3", res, err, starts)
	}
}

func TestWakeDailyCapAndOptOutAndPendingGating(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	starts := 0
	var warnings []string
	pending := PendingStatus{Total: 1, Urgent: 0, Mature: 0}
	w := &Waker{
		Dir:       dir,
		ServerKey: "srv-cap",
		Enabled:   false,
		DailyCap:  2,
		Now:       func() time.Time { return now },
		IsRunning: func() (bool, error) { return false, nil },
		Pending:   func(time.Time) (PendingStatus, error) { return pending, nil },
		Start: func(context.Context, string, string) error {
			starts++
			return nil
		},
		Warn: func(s string) { warnings = append(warnings, s) },
	}

	// Disabled -> always OutcomeDisabled even with force=true.
	if res, err := w.Wake(context.Background(), true); err != nil || res.Outcome != OutcomeDisabled || starts != 0 {
		t.Fatalf("disabled = (%+v, %v, starts=%d), want disabled/0", res, err, starts)
	}

	// Enabled, only immature non-urgent pending -> OutcomeNoPending unless force=true.
	w.Enabled = true
	if res, err := w.Wake(context.Background(), false); err != nil || res.Outcome != OutcomeNoPending || res.PendingCount != 1 || starts != 0 {
		t.Fatalf("immature pending = (%+v, %v, starts=%d), want no_pending/0", res, err, starts)
	}

	// Force wakes #1, urgent wakes #2, then #3 hits daily cap and warns once.
	if res, err := w.Wake(context.Background(), true); err != nil || res.Outcome != OutcomeStarted {
		t.Fatalf("wake #1 = (%+v, %v)", res, err)
	}
	pending = PendingStatus{Total: 1, Urgent: 1}
	if res, err := w.Wake(context.Background(), false); err != nil || res.Outcome != OutcomeStarted {
		t.Fatalf("wake #2 = (%+v, %v)", res, err)
	}
	if res, err := w.Wake(context.Background(), false); err != nil || res.Outcome != OutcomeDailyCap {
		t.Fatalf("wake #3 = (%+v, %v), want daily_cap", res, err)
	}
	if res, err := w.Wake(context.Background(), false); err != nil || res.Outcome != OutcomeDailyCap {
		t.Fatalf("wake #4 = (%+v, %v), want daily_cap", res, err)
	}
	if starts != 2 || len(warnings) != 1 {
		t.Fatalf("starts=%d warnings=%v, want 2 starts and 1 cap warning", starts, warnings)
	}

	// Next calendar day resets daily cap.
	now = now.Add(24 * time.Hour)
	if res, err := w.Wake(context.Background(), false); err != nil || res.Outcome != OutcomeStarted || starts != 3 {
		t.Fatalf("next day wake = (%+v, %v, starts=%d), want started/3", res, err, starts)
	}
}

// Regression for review-466-r1 finding #3: failed launches reserve the daily attempt before Start
// so repeated failures reach DailyCap, and cooldown is timestamped at failure completion.
func TestWakeFailedLaunchesCountTowardDailyCapAndTimestampAtCompletion(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	starts := 0
	w := &Waker{
		Dir:           dir,
		ServerKey:     "srv-fail-cap",
		Enabled:       true,
		DailyCap:      2,
		ErrorCooldown: 10 * time.Minute,
		Now:           func() time.Time { return now },
		IsRunning:     func() (bool, error) { return false, nil },
		Pending:       func(time.Time) (PendingStatus, error) { return PendingStatus{Total: 1, Urgent: 1}, nil },
		Start: func(context.Context, string, string) error {
			starts++
			// Simulate a 3-minute launch timeout before failing.
			now = now.Add(3 * time.Minute)
			return errors.New("readiness timeout")
		},
	}

	// Failure #1 (runs 09:00 -> 09:03): cooldown must run 10m from 09:03 (until 09:13), not 09:00 (09:10).
	if res, err := w.Wake(context.Background(), false); err == nil || res.Outcome != OutcomeFailed {
		t.Fatalf("fail #1 = (%+v, %v), want failed", res, err)
	}
	now = now.Add(9 * time.Minute) // 09:12: 12m after start, 9m after completion -> still in 10m cooldown!
	if res, err := w.Wake(context.Background(), false); err != nil || res.Outcome != OutcomeCooldown || starts != 1 {
		t.Fatalf("at +9m post-failure = (%+v, %v, starts=%d), want cooldown/1", res, err, starts)
	}

	// At 09:13 (10m after completion) -> failure #2 (runs 09:13 -> 09:16), reaches DailyCap=2.
	now = now.Add(1 * time.Minute)
	if res, err := w.Wake(context.Background(), false); err == nil || res.Outcome != OutcomeFailed || starts != 2 {
		t.Fatalf("fail #2 = (%+v, %v, starts=%d), want failed/2", res, err, starts)
	}

	// After 20m cooldown expires (09:36) -> must hit DailyCap, NOT retry a 3rd time!
	now = now.Add(25 * time.Minute)
	if res, err := w.Wake(context.Background(), false); err != nil || res.Outcome != OutcomeDailyCap || starts != 2 {
		t.Fatalf("after cap reached on failures = (%+v, %v, starts=%d), want daily_cap/2", res, err, starts)
	}
}

// Regression for Stage 2 (#1216) and mixed agy-gemini / agy-claude limits:
// agy must always be pinned to an available agy-gemini model (never launched unconstrained on a
// stored Claude default), refused if pinning fails or returns a non-Gemini model, and never fall
// back to agy-claude when agy-gemini is depleted.
func TestWakeAgyGeminiOnlyNoAgyClaudeFallback(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	var gotAgent, gotModel string
	w := &Waker{
		Dir:       dir,
		ServerKey: "srv-agy-gemini-only",
		Enabled:   true,
		Agents:    []string{agent.Claude, agent.Agy},
		Now:       func() time.Time { return now },
		IsRunning: func() (bool, error) { return false, nil },
		Pending:   func(time.Time) (PendingStatus, error) { return PendingStatus{Total: 1, Urgent: 1}, nil },
		ReadQuota: func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
			return testSnapshot(now, map[string]selector.PoolQuota{
				"claude":     {Known: true, RemainingPct: 0, FiveHour: win(0, now), Week: win(0, now)},
				"agy-claude": {Known: true, RemainingPct: 3, FiveHour: win(3, now), Week: win(50, now)},
				"agy-gemini": {Known: true, RemainingPct: 80, FiveHour: win(80, now), Week: win(85, now)},
			}), nil
		},
		Start: func(_ context.Context, a, m string) error {
			gotAgent, gotModel = a, m
			return nil
		},
	}

	// 1. Without AgyModelForPool (cannot pin agy-gemini): refuses rather than launching unconstrained.
	res, err := w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeQuotaLow || gotAgent != "" {
		t.Fatalf("unpinned agy-gemini = (%+v, %v, got=%s/%s), want quota_low and no start", res, err, gotAgent, gotModel)
	}

	// 2. Pinning returns an agy-claude model or errors: refuses agy.
	w.AgyModelForPool = func(_ context.Context, _ string) (string, error) {
		return "claude-opus-5-5-medium", nil
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeQuotaLow || gotAgent != "" {
		t.Fatalf("wrong-pool pin = (%+v, %v, got=%s/%s), want quota_low and no start", res, err, gotAgent, gotModel)
	}
	w.AgyModelForPool = func(_ context.Context, _ string) (string, error) {
		return "", errors.New("agy models failed")
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeQuotaLow || gotAgent != "" {
		t.Fatalf("errored pin = (%+v, %v, got=%s/%s), want quota_low and no start", res, err, gotAgent, gotModel)
	}

	// 3. With AgyModelForPool returning a Gemini model: launches agy pinned to that Gemini model.
	w.AgyModelForPool = func(_ context.Context, pool string) (string, error) {
		if pool != "agy-gemini" {
			return "", errors.New("unexpected pool " + pool)
		}
		return "gemini-4-neon-high", nil
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeStarted || gotAgent != agent.Agy || gotModel != "gemini-4-neon-high" || res.Model != "gemini-4-neon-high" {
		t.Fatalf("pinned agy-gemini = (%+v, %v, got=%s/%s), want started agy/gemini-4-neon-high", res, err, gotAgent, gotModel)
	}

	// 4. agy-gemini depleted, agy-claude healthy: refuses as quota_low (never falls back to agy-claude).
	gotAgent, gotModel = "", ""
	w.ReadQuota = func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
		return testSnapshot(now, map[string]selector.PoolQuota{
			"claude":     {Known: true, RemainingPct: 0, FiveHour: win(0, now), Week: win(0, now)},
			"agy-gemini": {Known: true, RemainingPct: 0, FiveHour: win(0, now), Week: win(40, now)},
			"agy-claude": {Known: true, RemainingPct: 75, FiveHour: win(75, now), Week: win(80, now)},
		}), nil
	}
	res, err = w.Wake(context.Background(), false)
	if err != nil || res.Outcome != OutcomeQuotaLow || gotAgent != "" {
		t.Fatalf("agy-gemini depleted = (%+v, %v, got=%s/%s), want quota_low and no start", res, err, gotAgent, gotModel)
	}
}
