package selector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
)

func claudeStatus(fiveUsed float64, fiveReset time.Time, weekUsed float64, weekReset time.Time) agent.Status {
	var st agent.Status
	if !fiveReset.IsZero() {
		st.FiveHour = agent.RateLimit{UsedPct: fiveUsed, ResetsAt: fiveReset.Unix()}
	}
	if !weekReset.IsZero() {
		st.SevenDay = agent.RateLimit{UsedPct: weekUsed, ResetsAt: weekReset.Unix()}
	}
	return st
}

func cachedLimits(t *testing.T, dir string, now time.Time) map[string]PoolLimits {
	t.Helper()
	snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, CacheOnly: true, Now: now,
		RunAgy:   func(context.Context) ([]byte, error) { t.Error("asked agy"); return nil, errors.New("asked") },
		RunCodex: func(context.Context, string) ([]byte, error) { t.Error("asked Codex"); return nil, errors.New("asked") }})
	if err != nil {
		t.Fatal(err)
	}
	byPool := map[string]PoolLimits{}
	for _, l := range snap.Limits(now) {
		byPool[l.Pool] = l
	}
	return byPool
}

func wantLimit(t *testing.T, what string, l Limit, state string, left float64, at time.Time) {
	t.Helper()
	got := -1.0
	if l.RemainingPct != nil {
		got = *l.RemainingPct
	}
	if l.State != state || got != left || !at.IsZero() && (l.At == nil || !l.At.Equal(at)) {
		t.Errorf("%s = %s, %v left, at %v; want %s, %v, %v", what, l.State, got, l.At, state, left, at)
	}
}

func TestRecordClaudeLimits(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	fiveReset, weekReset := now.Add(2*time.Hour), now.Add(80*time.Hour)
	record := func(at time.Time, st agent.Status) {
		t.Helper()
		if err := RecordClaudeLimits(dir, st, at); err != nil {
			t.Fatal(err)
		}
	}
	claude := func(at time.Time) PoolLimits { t.Helper(); return cachedLimits(t, dir, at)["claude"] }

	wantLimit(t, "before any", claude(now).Week, LimitUnknown, -1, time.Time{})
	record(now, agent.Status{})
	if _, err := os.Stat(filepath.Join(dir, claudeLimitsFile)); err == nil {
		t.Error("absent fields wrote a file")
	}

	record(now, claudeStatus(40, fiveReset, 54, weekReset))
	// An idle session gives its old figures after: they neither lower the use nor make it look newer
	record(now.Add(time.Minute), claudeStatus(10, fiveReset, 50, weekReset))
	record(now.Add(2*time.Minute), claudeStatus(40, fiveReset, 54, weekReset))
	wantLimit(t, "5h beside an idle session", claude(now).FiveHour, LimitOK, 60, now)
	wantLimit(t, "week beside an idle session", claude(now).Week, LimitOK, 46, now)

	// A window missing in one input stays, the other goes on
	busy := now.Add(3 * time.Minute)
	record(busy, claudeStatus(0, time.Time{}, 95, weekReset))
	wantLimit(t, "5h, absent", claude(busy).FiveHour, LimitOK, 60, now)
	wantLimit(t, "week, busy session", claude(busy).Week, LimitLow, 5, busy)

	// Past its reset it is no figure, and not reported once Claude gives the week alone
	record(fiveReset.Add(time.Second), claudeStatus(0, time.Time{}, 95.5, weekReset))
	wantLimit(t, "5h, the week alone since its reset", claude(fiveReset.Add(time.Minute)).FiveHour, LimitNotReported, -1, time.Time{})
	if err := os.Remove(filepath.Join(dir, claudeLimitsFile)); err != nil {
		t.Fatal(err)
	}
	record(now, claudeStatus(0, time.Time{}, 54, weekReset))
	wantLimit(t, "5h, the week alone ever", claude(now).FiveHour, LimitNotReported, -1, time.Time{})
	record(now, claudeStatus(40, fiveReset, 54, weekReset))
	wantLimit(t, "5h, given again", claude(now).FiveHour, LimitOK, 60, now)
	record(busy, claudeStatus(0, time.Time{}, 95, weekReset))

	// With nothing since, it says when it reset, and an idle session doesn't bring the old window back
	after := fiveReset.Add(time.Minute)
	wantLimit(t, "5h past its reset", claude(after).FiveHour, LimitReset, -1, time.Time{})
	record(after, claudeStatus(3, fiveReset.Add(5*time.Hour), 95, weekReset))
	record(after.Add(time.Minute), claudeStatus(40, fiveReset, 54, weekReset))
	wantLimit(t, "5h, the next window", claude(after).FiveHour, LimitOK, 97, after)

	// A reset too far ahead would never be replaced
	record(after, claudeStatus(1, after.Add(24*time.Hour), 1, after.Add(30*24*time.Hour)))
	wantLimit(t, "5h, an impossible reset", claude(after).FiveHour, LimitOK, 97, after)
	wantLimit(t, "week, an impossible reset", claude(after).Week, LimitLow, 5, busy)

	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "work"))
	wantLimit(t, "another account", claude(after).Week, LimitUnknown, -1, time.Time{})
	record(after, claudeStatus(0, time.Time{}, 100, weekReset.Add(time.Hour)))
	wantLimit(t, "another account, recorded", claude(after).Week, LimitOut, 0, after)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	wantLimit(t, "the first account", claude(after).Week, LimitLow, 5, busy)
}

func TestRecordClaudeLimitsTogether(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for used := range 30 {
		wg.Go(func() {
			// One that waits too long for the others says so, and its next run records it
			err := error(syscall.EWOULDBLOCK)
			for errors.Is(err, syscall.EWOULDBLOCK) {
				err = RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, float64(used), now.Add(time.Hour)), now)
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	wantLimit(t, "week", cachedLimits(t, dir, now)["claude"].Week, LimitOK, 71, now)
}

func TestRecordClaudeLimitsBrokenFile(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	for _, broken := range []string{"{", "[]", `{"":{"week":{"reset_at":"soon"}}}`} {
		if err := os.WriteFile(filepath.Join(dir, claudeLimitsFile), []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		if l := cachedLimits(t, dir, now)["claude"]; l.Week.State != LimitUnknown || l.Error == "" {
			t.Errorf("broken file: %+v; want unknown and why", l)
		}
		if err := RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, 54, now.Add(time.Hour)), now); err != nil {
			t.Fatal(err)
		}
		wantLimit(t, "written anew after "+broken, cachedLimits(t, dir, now)["claude"].Week, LimitOK, 46, now)
	}
}

// Picks go by the active Claude windows from claude-limits.json, however old: a low one is used, an empty one is out.
func TestClaudeWindowsInPicks(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	agents := []string{"codex", "agy"}
	read := func(dir string) *QuotaSnapshot {
		snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Now: now,
			RunAgy: func(context.Context) ([]byte, error) {
				return []byte("Gemini Models\tWeekly Limit Remaining\t50%\t2026-12-13T07:05:55Z\nGemini Models\tFive Hour Limit Remaining\t96%\t2026-12-07T13:05:55Z\n" +
					"Claude and GPT models\tWeekly Limit Remaining\t50%\t2026-12-13T11:34:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z\n"), nil
			},
			RunCodex: func(context.Context, string) ([]byte, error) {
				return []byte(`{"rateLimits":{"primary":{"usedPercent":40,"windowDurationMins":10080,"resetsAt":` + itoa(now.Add(100*time.Hour).Unix()) + `}}}`), nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	dir := t.TempDir()
	// Claude at 8% weekly remaining, 2 hours stale
	if err := RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, 92, now.Add(10*time.Hour)), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	wantLimit(t, "Claude's week", cachedLimits(t, dir, now)["claude"].Week, LimitLow, 8, now.Add(-2*time.Hour))
	snap := read(dir)
	res, err := Resolve(Request{Kind: Feature, Agents: agents, Quota: snap, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pick != opusMedium || len(res.Skipped) != 0 {
		t.Fatalf("feature at 8%% = %v, skipped %+v; want %v", res.Pick, res.Skipped, opusMedium)
	}
	if err := RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, 100, now.Add(10*time.Hour)), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if res, err = Resolve(Request{Kind: Feature, Agents: agents, Quota: read(dir), Now: now}); err != nil || res.Pick.Agent == "claude" {
		t.Fatalf("feature at 0%% = %v, %v; want fallback", res.Pick, err)
	}
	if !slices.ContainsFunc(res.Skipped, func(sk SkippedOption) bool { return sk.Pool == "claude" }) {
		t.Fatalf("expected claude to be skipped, got skipped=%+v", res.Skipped)
	}
}

func TestCodexLimitsShown(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "dev")
	now := time.Date(2026, 12, 7, 8, 3, 0, 0, time.UTC)
	fiveReset, weekReset := now.Add(4*time.Hour+28*time.Minute+36*time.Second), now.Add(150*time.Hour)
	used, live := "76", true
	read := func(at time.Time) PoolLimits {
		t.Helper()
		snap, _ := ReadQuota(context.Background(), QuotaReader{StateDir: dir, CodexHome: t.TempDir(), Allowed: []string{"codex"}, Now: at,
			RunCodex: func(context.Context, string) ([]byte, error) {
				if !live {
					return nil, errors.New("secret of the account")
				}
				// The week first: the length says which is which
				return []byte(`{"rateLimits":{"primary":{"usedPercent":46,"windowDurationMins":10080,"resetsAt":` + itoa(weekReset.Unix()) +
					`},"secondary":{"usedPercent":` + used + `,"windowDurationMins":300,"resetsAt":` + itoa(fiveReset.Unix()) + `}}}`), nil
			}})
		return snap.Limits(at)[1]
	}
	l := read(now)
	wantLimit(t, "5h", l.FiveHour, LimitOK, 24, now)
	wantLimit(t, "week", l.Week, LimitOK, 54, now)

	// A session hit the limit with 24% in the cache
	hit, later := now.Add(12*time.Minute), now.Add(13*time.Minute)
	reset := fiveReset.Truncate(time.Minute)
	if err := Log(Entry{Event: "rate_limit", Session: "w", Agent: "codex", Time: hit, ResetAt: &reset}); err != nil {
		t.Fatal(err)
	}
	live = false
	for what, l := range map[string]PoolLimits{"command, Codex not answering": read(later), "page": cachedLimits(t, dir, later)["codex"]} {
		wantLimit(t, what+": 5h", l.FiveHour, LimitOut, 0, hit)
		wantLimit(t, what+": week", l.Week, LimitOK, 54, now)
		if !l.Out || l.OutSource != SourceLimitHit || !l.OutAt.Equal(hit) || l.OutUntil == nil || !l.OutUntil.Equal(fiveReset) {
			t.Errorf("%s: %+v; want out until %v, hit at %v", what, l, fiveReset, hit)
		}
	}
	if got := read(later).Error; got != codexFailed {
		t.Errorf("Error = %q, want %q: the page shows it", got, codexFailed)
	}

	// Codex's own low figure is kept for the page
	live, used = true, "100"
	read(later)
	wantLimit(t, "page, out by Codex's own figure", cachedLimits(t, dir, later)["codex"].FiveHour, LimitOut, 0, later)
	// After the reset nobody has read a figure
	l = cachedLimits(t, dir, fiveReset.Add(time.Minute))["codex"]
	wantLimit(t, "page, past the reset", l.FiveHour, LimitReset, -1, later)
	if l.Out {
		t.Error("out past the reset")
	}
}

// Without an answer of Codex its session file's figure shows, at the time Codex wrote it, on the page too.
func TestCodexLimitsFromSessionFile(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	wrote := now.Add(-3 * time.Minute)
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"timestamp":"` + wrote.Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":99,"window_minutes":299,"resets_at":` +
		itoa(now.Add(-time.Minute).Unix()) + `},"secondary":{"used_percent":37,"window_minutes":10080,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(home, "sessions", "rollout-1.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	for range 2 {
		snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, CodexHome: home, Allowed: []string{"codex"}, Now: now,
			RunCodex: func(context.Context, string) ([]byte, error) { calls++; return nil, errCodexLogin }})
		if err != nil {
			t.Fatal(err)
		}
		l := snap.Limits(now)[1]
		wantLimit(t, "5h past its reset", l.FiveHour, LimitReset, -1, wrote)
		wantLimit(t, "week", l.Week, LimitOK, 63, wrote)
		if l.Error != errCodexLogin.Error() {
			t.Errorf("Error = %q", l.Error)
		}
		// Picks take the reset window as full
		if left, known := snap.Remaining("codex", now); !known || left != 63 {
			t.Errorf("pick's figure = %v, %v; want 63", left, known)
		}
	}
	if calls != 2 {
		t.Errorf("Codex asked %d times, want 2: a session file's figure is no fresh one", calls)
	}
	wantLimit(t, "page: week", cachedLimits(t, dir, now)["codex"].Week, LimitOK, 63, wrote)

	// Another dev is answered while this ask fails: its newer figure stays in the cache
	other, later := t.TempDir(), now.Add(time.Minute)
	_, _ = ReadQuota(context.Background(), QuotaReader{StateDir: other, CodexHome: home, Allowed: []string{"codex"}, Now: later,
		RunCodex: func(context.Context, string) ([]byte, error) {
			live := PoolQuota{Known: true, RemainingPct: 40, At: now, Week: &Window{RemainingPct: 40, At: now}}
			if err := writeQuotaCache(filepath.Join(other, codexQuotaCacheFile), &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"codex": live}}); err != nil {
				t.Error(err)
			}
			return nil, errCodexLogin
		}})
	wantLimit(t, "week another dev read meanwhile", cachedLimits(t, other, later)["codex"].Week, LimitOK, 40, now)
}

func TestAgyLimitsShown(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	out := "Gemini Models\tWeekly Limit Remaining\t3%\t2026-12-13T07:05:55Z\nGemini Models\tFive Hour Limit Remaining\t96%\t2026-12-07T13:05:55Z\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t50%\t2026-12-13T11:34:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z\n"
	var agyErr error
	read := func(at time.Time) (*QuotaSnapshot, error) {
		return ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: at,
			RunAgy: func(context.Context) ([]byte, error) { return []byte(out), agyErr }})
	}
	snap, err := read(now)
	if err != nil {
		t.Fatal(err)
	}
	gemini := snap.Limits(now)[2]
	wantLimit(t, "Gemini 5h", gemini.FiveHour, LimitOK, 96, now)
	wantLimit(t, "Gemini week", gemini.Week, LimitLow, 3, now)
	if five := snap.Limits(now)[3].FiveHour; five.State != LimitOK || *five.RemainingPct != 100 || five.ResetAt != nil {
		t.Errorf("a window not running = %+v; want agy's own 100%% without a reset", five)
	}

	// agy failing: the old figures with their age, why, and none of it for picks
	agyErr = errors.New("boom")
	later := now.Add(time.Hour)
	snap, err = read(later)
	if !errors.Is(err, agyErr) {
		t.Errorf("err = %v, want %v", err, agyErr)
	}
	gemini = snap.Limits(later)[2]
	wantLimit(t, "Gemini 5h, agy failing", gemini.FiveHour, LimitOK, 96, now)
	if gemini.Error != agyFailed {
		t.Errorf("Error = %q, want %q", gemini.Error, agyFailed)
	}
	if left, known := snap.Remaining("agy-gemini", later); known {
		t.Errorf("a pick's figure with agy failing = %v, want none", left)
	}
	wantLimit(t, "page: Gemini week", cachedLimits(t, dir, later)["agy-gemini"].Week, LimitLow, 3, now)
}

// A cache a dev before the windows wrote is fresh for a pick, read again for the limits.
func TestCacheWithoutWindows(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if err := os.WriteFile(filepath.Join(dir, codexQuotaCacheFile), []byte(`{"fetched_at":"2026-12-07T08:59:00Z","pools":{"codex":{"remaining_pct":24,"source":"codex-live","known":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, windows := range []bool{false, true} {
		if _, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"codex"}, Now: now, Windows: windows,
			RunCodex: func(context.Context, string) ([]byte, error) {
				calls++
				return []byte(`{"rateLimits":{"primary":{"usedPercent":76,"windowDurationMins":300}}}`), nil
			}}); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 0, true: 1}[windows]; calls != want {
			t.Errorf("windows %v: Codex asked %d times, want %d", windows, calls, want)
		}
	}
}

// A stopped session holding the lock must not hang every status line.
func TestRecordClaudeLimitsLockHeld(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	lock, err := os.Create(filepath.Join(dir, claudeLimitsFile+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, 54, now.Add(time.Hour)), now) }()
	select {
	case err := <-done:
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("err = %v, want %v", err, syscall.EWOULDBLOCK)
		}
	case <-time.After(5 * time.Second):
		t.Error("still waiting for the lock")
	}
}

func TestClaudeDefaultAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for dir, want := range map[string]string{"": "", filepath.Join(home, ".claude") + "/": "", "/work/": "/work"} {
		t.Setenv("CLAUDE_CONFIG_DIR", dir)
		if got := ClaudeAccount(); got != want {
			t.Errorf("ClaudeAccount with %q = %q, want %q", dir, got, want)
		}
	}
}

// Of a limit hit without a reset time, how long picks skip the pool is no reset.
func TestLimitHitWithoutReset(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir, now := filepath.Join(state, "dev"), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if err := Log(Entry{Event: "rate_limit", Session: "w", Time: now}); err != nil {
		t.Fatal(err)
	}
	l := cachedLimits(t, dir, now.Add(time.Minute))["claude"]
	if !l.Out || l.OutUntil != nil || !l.OutAt.Equal(now) || l.OutSource != SourceLimitHit {
		t.Errorf("Claude after a hit = %+v; want out since %v with no reset", l, now)
	}
	// Its own window at 0% says when it is back
	five := now.Add(2 * time.Hour)
	if err := RecordClaudeLimits(dir, claudeStatus(100, five, 54, now.Add(80*time.Hour)), now); err != nil {
		t.Fatal(err)
	}
	if l := cachedLimits(t, dir, now.Add(time.Minute))["claude"]; l.OutUntil == nil || !l.OutUntil.Equal(five) || l.OutSource != SourceLimitHit {
		t.Errorf("Claude after a hit, its 5 hours used up = %+v; want out by the hit until %v", l, five)
	}
}

// A low figure cached for show is none for a pick once Codex stops answering; nor is a session file's, which an older
// dev would take for a live one.
func TestCodexShownFiguresLeavePicks(t *testing.T) {
	dir, home, now := t.TempDir(), t.TempDir(), time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	read := func(at time.Time, answer string) *QuotaSnapshot {
		snap, _ := ReadQuota(context.Background(), QuotaReader{StateDir: dir, CodexHome: home, Allowed: []string{"codex"}, Now: at,
			RunCodex: func(context.Context, string) ([]byte, error) {
				if answer == "" {
					return nil, errors.New("offline")
				}
				return []byte(answer), nil
			}})
		return snap
	}
	read(now, `{"rateLimits":{"primary":{"usedPercent":97,"windowDurationMins":300,"resetsAt":`+itoa(now.Add(time.Hour).Unix())+`},"secondary":{"usedPercent":20,"windowDurationMins":10080,"resetsAt":`+itoa(now.Add(50*time.Hour).Unix())+`}}}`)
	snap := read(now.Add(time.Minute), "")
	if left, known := snap.Remaining("codex", now); known {
		t.Errorf("a pick's figure = %v, want none", left)
	}
	wantLimit(t, "5h", snap.Limits(now)[1].FiveHour, LimitLow, 3, now)

	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	session := func(wrote time.Time) {
		line := `{"timestamp":"` + wrote.Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":40,"window_minutes":300,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}}}`
		if err := os.WriteFile(filepath.Join(home, "sessions", "rollout-1.jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// One older than Codex's last answer is shown after it
	session(now.Add(-time.Minute))
	snap = read(now.Add(2*time.Minute), "")
	if left, known := snap.Remaining("codex", now); !known || left != 60 {
		t.Errorf("a pick's figure = %v, %v; want the session file's 60", left, known)
	}
	wantLimit(t, "5h beside an older session file", snap.Limits(now)[1].FiveHour, LimitLow, 3, now)
	session(now.Add(2 * time.Minute))
	// Its week missing, the last one stays
	wantLimit(t, "week", read(now.Add(3*time.Minute), "").Limits(now)[1].Week, LimitOK, 80, now)
	if q := readQuotaCache(filepath.Join(dir, codexQuotaCacheFile)).Pools["codex"]; q.Known || q.FiveHour == nil || q.FiveHour.RemainingPct != 60 {
		t.Errorf("cached of the session file: %+v; want its window, not known", q)
	}

	// A cache without windows doesn't hide the session file's
	if err := os.WriteFile(filepath.Join(dir, codexQuotaCacheFile), []byte(`{"fetched_at":"2026-12-07T12:04:00Z","pools":{"codex":{"remaining_pct":5,"source":"codex-live","known":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	wantLimit(t, "5h beside a cache without windows", read(now.Add(5*time.Minute), "").Limits(now)[1].FiveHour, LimitOK, 60, now.Add(2*time.Minute))
}

func TestAgyHitSinceCache(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir, now := filepath.Join(state, "dev"), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	read := func(at time.Time) {
		t.Helper()
		if _, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: at, RunAgy: func(context.Context) ([]byte, error) {
			return []byte("Gemini Models\tWeekly Limit Remaining\t80%\t2026-12-13T07:05:55Z\nGemini Models\tFive Hour Limit Remaining\t96%\t2026-12-07T13:05:55Z\n" +
				"Claude and GPT models\tWeekly Limit Remaining\t50%\t2026-12-13T11:34:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z\n"), nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	read(now)
	for _, model := range []string{"gemini-4-neon-medium", "claude-opus-5-5-medium"} {
		if err := Log(Entry{Event: "rate_limit", Session: "w", Agent: "agy", Model: model, Time: now.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	for i, out := range []bool{true, false} {
		at := now.Add(time.Duration(2+i) * time.Minute)
		for _, pool := range []string{"agy-gemini", "agy-claude"} {
			if l := cachedLimits(t, dir, at)[pool]; l.Out != out {
				t.Errorf("%s, read since the hit %v: %+v", pool, !out, l)
			}
		}
		read(at)
	}
	// agy's 100% of a window not running says nothing once that long has passed
	wantLimit(t, "a 5h figure of yesterday", cachedLimits(t, dir, now.Add(24*time.Hour))["agy-claude"].FiveHour, LimitUnknown, -1, time.Time{})
}

func TestAgyPartlyRead(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	const gemini5h, rest = "Gemini Models\tFive Hour Limit Remaining\t96%\t2026-12-07T13:05:55Z\n",
		"Claude and GPT models\tWeekly Limit Remaining\t50%\t2026-12-13T11:34:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z\n"
	read := func(at time.Time, week string) (*QuotaSnapshot, error) {
		return ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: at,
			RunAgy: func(context.Context) ([]byte, error) {
				return []byte("Gemini Models\tWeekly Limit Remaining\t" + week + "\t2026-12-13T07:05:55Z\n" + gemini5h + rest), nil
			}})
	}
	if _, err := read(now, "40%"); err != nil {
		t.Fatal(err)
	}
	later := now.Add(10 * time.Minute)
	snap, err := read(later, "?")
	if err == nil {
		t.Error("no error")
	}
	limits := snap.Limits(later)
	wantLimit(t, "Gemini 5h", limits[2].FiveHour, LimitOK, 96, later)
	wantLimit(t, "Gemini week, not read", limits[2].Week, LimitOK, 40, now)
	if limits[2].Error != agyPartly || limits[3].Error != "" {
		t.Errorf("errors %q, %q; want %q on Gemini only", limits[2].Error, limits[3].Error, agyPartly)
	}
	if left, _ := snap.Remaining("agy-gemini", later); left != 96 {
		t.Errorf("a pick's figure = %v, want the one read, 96", left)
	}

	if got := cachedLimits(t, dir, later)["agy-gemini"].Error; got != agyPartly {
		t.Errorf("page: Error = %q, want %q", got, agyPartly)
	}

	// What was read stays when agy then fails, and is no figure for a pick
	asked := false
	last := later.Add(time.Minute)
	snap, _ = ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: last,
		RunAgy: func(context.Context) ([]byte, error) { asked = true; return nil, errors.New("offline") }})
	limits = snap.Limits(last)
	wantLimit(t, "Gemini 5h, agy then failing", limits[2].FiveHour, LimitOK, 96, later)
	wantLimit(t, "Gemini week, agy then failing", limits[2].Week, LimitOK, 40, now)
	wantLimit(t, "Claude/GPT week, agy then failing", limits[3].Week, LimitOK, 50, later)
	if _, known := snap.Remaining("agy-claude", last); known || !asked {
		t.Errorf("asked %v, known %v; want agy asked again and no figure for a pick", asked, known)
	}
}

// A window agy has disabled has no figure or error, and display reads can reuse it along with the week.
func TestAgyDisabledWindow(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 13, 0, 0, time.UTC)
	const gemini = "Gemini Models\tWeekly Limit Remaining\t0%\t2026-12-13T07:05:55Z\nGemini Models\tFive Hour Limit Remaining\t100%\t2026-12-08T15:13:06Z\n"
	for _, week := range []float64{0, 50} {
		dir, asked := t.TempDir(), 0
		read := func(at time.Time, fiveHour string) *QuotaSnapshot {
			t.Helper()
			snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: at, Windows: true,
				RunAgy: func(context.Context) ([]byte, error) {
					asked++
					return []byte(fmt.Sprintf("%sClaude and GPT models\tWeekly Limit Remaining\t%.0f%%\t2026-12-13T11:34:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t%s\n", gemini, week, fiveHour)), nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			return snap
		}
		read(now.Add(-10*time.Minute), "70%\t2026-12-08T12:00:00Z")
		read(now, "disabled\t")
		later := now.Add(time.Minute)
		if left, known := read(later, "").Remaining("agy-claude", later); !known || left != week || asked != 2 {
			t.Errorf("remaining = %v, %v, agy asked %d times; want the week's %v from the display cache", left, known, asked, week)
		}
		l := cachedLimits(t, dir, later)["agy-claude"]
		wantLimit(t, "5h", l.FiveHour, LimitDisabled, -1, now)
		if l.Error != "" || l.Out != (week == 0) {
			t.Errorf("week %v: %+v; want no error, out only by the week", week, l)
		}
		wantLimit(t, "5h, long ago", cachedLimits(t, dir, now.Add(6*time.Hour))["agy-claude"].FiveHour, LimitUnknown, -1, now)
	}
}

// Both windows disabled on an agy pool is a valid read with Known=false, no error, and no stale percentages.
func TestAgyBothWindowsDisabled(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 13, 0, 0, time.UTC)
	const gemini = "Gemini Models\tWeekly Limit Remaining\t80%\t2026-12-13T07:05:55Z\nGemini Models\tFive Hour Limit Remaining\t90%\t2026-12-08T15:13:06Z\n"
	const claudeBothDisabled = "Claude and GPT models\tWeekly Limit Remaining\tdisabled\t\nClaude and GPT models\tFive Hour Limit Remaining\tdisabled\t\n"
	const geminiBothDisabled = "Gemini Models\tWeekly Limit Remaining\tdisabled\t\nGemini Models\tFive Hour Limit Remaining\tdisabled\t\n"

	dir, asked := t.TempDir(), 0
	read := func(at time.Time, windows bool, out string) *QuotaSnapshot {
		t.Helper()
		snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: at, Windows: windows,
			RunAgy: func(context.Context) ([]byte, error) {
				asked++
				return []byte(out), nil
			}})
		if err != nil {
			t.Fatalf("ReadQuota: %v", err)
		}
		return snap
	}

	read(now.Add(-10*time.Minute), true, gemini+"Claude and GPT models\tWeekly Limit Remaining\t50%\t2026-12-13T11:34:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t70%\t2026-12-08T12:00:00Z\n")
	snap := read(now, true, gemini+claudeBothDisabled)
	if _, known := snap.Remaining("agy-claude", now); known {
		t.Fatal("both windows disabled should leave agy-claude Known=false")
	}
	l := snap.Limits(now)[3]
	wantLimit(t, "5h", l.FiveHour, LimitDisabled, -1, now)
	wantLimit(t, "week", l.Week, LimitDisabled, -1, now)
	if l.Error != "" || l.Out {
		t.Errorf("agy-claude limits = %+v; want no error and not out", l)
	}

	// Display read within TTL reuses cached disabled state without calling agy again.
	later := now.Add(time.Minute)
	read(later, true, "")
	if asked != 2 {
		t.Fatalf("display read asked %d times, want 2 (reused cache)", asked)
	}
	clCached := cachedLimits(t, dir, later)["agy-claude"]
	wantLimit(t, "cached 5h", clCached.FiveHour, LimitDisabled, -1, now)
	wantLimit(t, "cached week", clCached.Week, LimitDisabled, -1, now)
	if clCached.Error != "" {
		t.Errorf("cached error = %q, want empty", clCached.Error)
	}

	// Pick read (Windows=false) re-queries agy instead of reusing disabled windows.
	read(later, false, gemini+claudeBothDisabled)
	if asked != 3 {
		t.Fatalf("pick read asked %d times, want 3", asked)
	}

	// Both pools completely disabled still updates display cache cleanly.
	read(now.Add(10*time.Minute), true, geminiBothDisabled+claudeBothDisabled)
	allCached := cachedLimits(t, dir, now.Add(11*time.Minute))
	for _, pool := range []string{"agy-gemini", "agy-claude"} {
		if allCached[pool].FiveHour.State != LimitDisabled || allCached[pool].Week.State != LimitDisabled || allCached[pool].Error != "" {
			t.Errorf("%s = %+v; want both windows disabled without error", pool, allCached[pool])
		}
	}

	// An unreadable pool after a both-disabled cache entry must not be treated as fresh on the next display read.
	atErr := now.Add(20 * time.Minute)
	if _, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: atErr, Windows: true,
		RunAgy: func(context.Context) ([]byte, error) {
			asked++
			return []byte(claudeBothDisabled), nil
		}}); err == nil {
		t.Fatal("missing agy-gemini should return an error")
	}
	read(atErr.Add(time.Minute), true, geminiBothDisabled+claudeBothDisabled)
	if asked != 6 {
		t.Fatalf("asked = %d, want 6 (error cache entry must not be reused as fresh)", asked)
	}
}

// A read without one pool keeps that pool's older figures, and a limit hit since those.
func TestAgyPoolMissing(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir, now := filepath.Join(state, "dev"), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	const gemini, claude = "Gemini Models\tWeekly Limit Remaining\t80%\t2026-12-13T07:05:55Z\nGemini Models\tFive Hour Limit Remaining\t96%\t2026-12-07T13:05:55Z\n",
		"Claude and GPT models\tWeekly Limit Remaining\t50%\t2026-12-13T11:34:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z\n"
	read := func(at time.Time, out string) {
		_, _ = ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: at,
			RunAgy: func(context.Context) ([]byte, error) { return []byte(out), nil }})
	}
	if err := Log(Entry{Event: "rate_limit", Session: "w", Agent: "agy", Model: "claude-opus-5-5-medium", Time: now.Add(-2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	read(now.Add(-time.Minute), gemini)
	if l := cachedLimits(t, dir, now)["agy-claude"]; !l.Out {
		t.Errorf("Claude/GPT, never read = %+v; want the hit to count", l)
	}

	read(now, gemini+claude)
	if err := Log(Entry{Event: "rate_limit", Session: "w", Agent: "agy", Model: "claude-opus-5-5-medium", Time: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	later := now.Add(10 * time.Minute)
	read(later, gemini)
	read(later.Add(time.Second), "a new format")
	l := cachedLimits(t, dir, later)
	wantLimit(t, "Gemini week", l["agy-gemini"].Week, LimitOK, 80, later)
	wantLimit(t, "Claude/GPT week, not read", l["agy-claude"].Week, LimitOK, 50, now)
	if !l["agy-claude"].Out || l["agy-gemini"].Out {
		t.Errorf("out: Claude/GPT %v, Gemini %v; want the hit to count", l["agy-claude"].Out, l["agy-gemini"].Out)
	}
	snap, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: later,
		RunAgy: func(context.Context) ([]byte, error) { return []byte("a new format"), nil }})
	for _, pool := range []string{"agy-gemini", "agy-claude"} {
		if got := snap.Pools[pool].Error; err == nil || got != agyUnread {
			t.Errorf("%s: Error = %q, %v; want %q", pool, got, err, agyUnread)
		}
	}
}

// Another dev gets figures for both windows while this one is reading: picks keep the complete figures.
func TestAgyPartlyReadBesideFull(t *testing.T) {
	const gemini = "Gemini Models\tWeekly Limit Remaining\t80%\t2026-12-13T07:05:55Z\n"
	const disabled = "Gemini Models\tFive Hour Limit Remaining\tdisabled\t\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t70%\t2026-12-13T07:05:55Z\n" +
		"Claude and GPT models\tFive Hour Limit Remaining\t90%\t2026-12-07T12:05:55Z\n"
	for _, tc := range []struct {
		name, usage string
		wantErr     bool
	}{
		{"missing window", gemini, true},
		{"disabled window", gemini + disabled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
			path := filepath.Join(dir, quotaCacheFile)
			full := PoolQuota{Known: true, RemainingPct: 5, At: now}
			_, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"agy"}, Now: now, RunAgy: func(context.Context) ([]byte, error) {
				if err := writeQuotaCache(path, &QuotaSnapshot{FetchedAt: now, Pools: map[string]PoolQuota{"agy-gemini": full, "agy-claude": full}}); err != nil {
					t.Fatal(err)
				}
				return []byte(tc.usage), nil
			}})
			if left, known := readQuotaCache(path).Remaining("agy-gemini", now); (err != nil) != tc.wantErr || !known || left != 5 {
				t.Errorf("cached = %v, %v (err %v, want error %v); want the full answer's 5", left, known, err, tc.wantErr)
			}
		})
	}
}

// Codex refusing all use with quota left in its windows names no reset.
func TestCodexBlocked(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if _, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"codex"}, Now: now, RunCodex: func(context.Context, string) ([]byte, error) {
		return []byte(`{"ordinaryUsageAllowed":false,"rateLimits":{"primary":{"usedPercent":60,"windowDurationMins":300,"resetsAt":` + itoa(now.Add(time.Hour).Unix()) + `}}}`), nil
	}}); err != nil {
		t.Fatal(err)
	}
	l := cachedLimits(t, dir, now)["codex"]
	if !l.Out || l.OutUntil != nil || l.FiveHour.State != LimitOK {
		t.Errorf("Codex = %+v; want out with no reset, its 5h window ok", l)
	}

	// With both windows used up it is back at the later reset
	later := now.Add(10 * time.Minute)
	if _, err := ReadQuota(context.Background(), QuotaReader{StateDir: dir, Allowed: []string{"codex"}, Now: later, RunCodex: func(context.Context, string) ([]byte, error) {
		return []byte(`{"rateLimits":{"primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":` + itoa(now.Add(time.Hour).Unix()) +
			`},"secondary":{"usedPercent":100,"windowDurationMins":10080,"resetsAt":` + itoa(now.Add(50*time.Hour).Unix()) + `}}}`), nil
	}}); err != nil {
		t.Fatal(err)
	}
	if l := cachedLimits(t, dir, later)["codex"]; !l.Out || l.OutUntil == nil || !l.OutUntil.Equal(now.Add(50*time.Hour)) {
		t.Errorf("Codex with both windows out = %+v; want out until the week's reset", l)
	}
	// Picks take the pool as full once the 5 hours reset; the week is still out
	if l := cachedLimits(t, dir, now.Add(2*time.Hour))["codex"]; !l.Out || l.OutUntil == nil || !l.OutUntil.Equal(now.Add(50*time.Hour)) || !l.OutAt.Equal(later) || l.OutSource != SourceCodex {
		t.Errorf("Codex with the week out = %+v; want out until its reset", l)
	}
}

// A file that can't be read isn't written over: it may hold other accounts' figures.
func TestRecordClaudeLimitsUnreadable(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if err := os.Mkdir(filepath.Join(dir, claudeLimitsFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, 54, now.Add(time.Hour)), now); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("err = %v, want the read's", err)
	}
}

// Why a source failed is told by fixed texts: the error itself may hold account data.
func TestFailedText(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	for _, tt := range []struct {
		err  error
		want string
	}{
		{&exec.Error{Name: "x", Err: exec.ErrNotFound}, ": not found on PATH"},
		{context.DeadlineExceeded, ": no answer in time"},
		{errors.New("me@example.com: logged out"), ""},
	} {
		snap, _ := ReadQuota(context.Background(), QuotaReader{StateDir: dir, CodexHome: dir, Now: now,
			RunAgy:   func(context.Context) ([]byte, error) { return nil, tt.err },
			RunCodex: func(context.Context, string) ([]byte, error) { return nil, tt.err }})
		for pool, want := range map[string]string{"agy-gemini": agyFailed, "agy-claude": agyFailed, "codex": codexFailed} {
			if got := snap.Pools[pool].Error; got != want+tt.want {
				t.Errorf("%v: %s's Error = %q, want %q", tt.err, pool, got, want+tt.want)
			}
		}
	}
}

func TestLimitLowBoundary(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)

	if err := RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, 90, reset), now); err != nil {
		t.Fatal(err)
	}
	wantLimit(t, "10% left", cachedLimits(t, dir, now)["claude"].Week, LimitLow, 10, now)

	later := now.Add(time.Minute)
	if err := RecordClaudeLimits(dir, claudeStatus(0, time.Time{}, 89, reset.Add(time.Hour)), later); err != nil {
		t.Fatal(err)
	}
	wantLimit(t, "11% left", cachedLimits(t, dir, later)["claude"].Week, LimitOK, 11, later)
}

func TestRecordClaudeLimitsActiveSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	fiveReset, weekReset := now.Add(2*time.Hour), now.Add(80*time.Hour)
	record := func(at time.Time, id string, cost, five, week float64) {
		t.Helper()
		st := claudeStatus(five, fiveReset, week, weekReset)
		st.SessionID, st.Cost, st.CostOK = id, cost, true
		if err := RecordClaudeLimits(dir, st, at); err != nil {
			t.Fatal(err)
		}
	}
	claude := func(at time.Time) PoolLimits { t.Helper(); return cachedLimits(t, dir, at)["claude"] }

	// Active session s1 and idle session s2 both see initial 80% week use
	record(now, "s1", 1.0, 40, 80)
	record(now.Add(time.Minute), "s2", 0.5, 40, 80)
	wantLimit(t, "initial week", claude(now).Week, LimitOK, 20, now)

	// After a manual reset at the same ResetAt, an active turn (higher cost) lowers use
	resetAt := now.Add(5 * time.Minute)
	record(resetAt, "s1", 1.5, 5, 10)
	wantLimit(t, "5h after manual reset", claude(resetAt).FiveHour, LimitOK, 95, resetAt)
	wantLimit(t, "week after manual reset", claude(resetAt).Week, LimitOK, 90, resetAt)

	// An idle session sending its frozen old figures does not overwrite the reset or refresh At
	record(resetAt.Add(time.Minute), "s2", 0.5, 40, 80)
	wantLimit(t, "5h after idle s2", claude(resetAt.Add(time.Minute)).FiveHour, LimitOK, 95, resetAt)
	wantLimit(t, "week after idle s2", claude(resetAt.Add(time.Minute)).Week, LimitOK, 90, resetAt)

	// Another active turn with unchanged UsedPct refreshes At so the window doesn't go stale after 30m
	refreshed := resetAt.Add(35 * time.Minute)
	record(refreshed, "s1", 2.0, 5, 10)
	wantLimit(t, "week refreshed At", claude(refreshed).Week, LimitOK, 90, refreshed)
	q := readClaudePool(dir, refreshed)
	if !q.Known || !q.At.Equal(refreshed) {
		t.Errorf("readClaudePool = %+v; want Known=true, At=%v", q, refreshed)
	}

	// Unseen session after manual reset does not revert it
	record(refreshed.Add(time.Minute), "s3-unseen", 0.5, 40, 80)
	wantLimit(t, "5h after unseen s3", claude(refreshed.Add(time.Minute)).FiveHour, LimitOK, 95, refreshed)
	wantLimit(t, "week after unseen s3", claude(refreshed.Add(time.Minute)).Week, LimitOK, 90, refreshed)

	// Stale reading from a second active session (costUp, lower UsedPct) does not overwrite higher usage
	record(refreshed.Add(2*time.Minute), "s3-unseen", 0.8, 30, 30)
	wantLimit(t, "week raised by s3", claude(refreshed.Add(2*time.Minute)).Week, LimitOK, 70, refreshed.Add(2*time.Minute))
	record(refreshed.Add(3*time.Minute), "s1", 2.5, 5, 10)
	wantLimit(t, "week not lowered by stale active s1", claude(refreshed.Add(3*time.Minute)).Week, LimitOK, 70, refreshed.Add(2*time.Minute))

	// Activity solely from UsedPct change (without cost increase) updates and can drop on reset
	record(refreshed.Add(4*time.Minute), "s1", 2.5, 35, 10)
	wantLimit(t, "5h raised without cost increase", claude(refreshed.Add(4*time.Minute)).FiveHour, LimitOK, 65, refreshed.Add(4*time.Minute))
	record(refreshed.Add(5*time.Minute), "s3-unseen", 0.8, 30, 5)
	wantLimit(t, "week lowered on reset without cost increase", claude(refreshed.Add(5*time.Minute)).Week, LimitOK, 95, refreshed.Add(5*time.Minute))

	// Cost restarting from a lower value records the new baseline and becomes active on the next increase
	record(refreshed.Add(6*time.Minute), "s1", 0.1, 35, 5)
	laterCost := refreshed.Add(40 * time.Minute)
	record(laterCost, "s1", 0.3, 35, 5)
	wantLimit(t, "5h refreshed after cost restart", claude(laterCost).FiveHour, LimitOK, 65, laterCost)
}

func TestRecordClaudeLimitsEdgeCases(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	t.Run("nil to value at unchanged cost", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
		fiveReset, weekReset := now.Add(2*time.Hour), now.Add(80*time.Hour)

		// First report has cost only, no rate limits
		if err := RecordClaudeLimits(dir, agent.Status{SessionID: "s1", Cost: 0.5, CostOK: true}, now); err != nil {
			t.Fatal(err)
		}
		// Second report at the exact same cost brings rate limits for the first time
		st := claudeStatus(15, fiveReset, 20, weekReset)
		st.SessionID, st.Cost, st.CostOK = "s1", 0.5, true
		if err := RecordClaudeLimits(dir, st, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		l := cachedLimits(t, dir, now.Add(time.Minute))["claude"]
		wantLimit(t, "5h nil->value", l.FiveHour, LimitOK, 85, now.Add(time.Minute))
		wantLimit(t, "week nil->value", l.Week, LimitOK, 80, now.Add(time.Minute))
	})

	t.Run("new ResetsAt at unchanged cost and pct", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
		fiveReset1 := now.Add(2 * time.Hour)
		st := claudeStatus(0, fiveReset1, 0, time.Time{})
		st.SessionID, st.Cost, st.CostOK = "s1", 1.0, true
		if err := RecordClaudeLimits(dir, st, now); err != nil {
			t.Fatal(err)
		}

		later := now.Add(3 * time.Hour)
		fiveReset2 := later.Add(5 * time.Hour)
		st2 := claudeStatus(0, fiveReset2, 0, time.Time{})
		st2.SessionID, st2.Cost, st2.CostOK = "s1", 1.0, true
		if err := RecordClaudeLimits(dir, st2, later); err != nil {
			t.Fatal(err)
		}
		l := cachedLimits(t, dir, later)["claude"].FiveHour
		wantLimit(t, "5h new reset", l, LimitOK, 100, later)
		if l.ResetAt == nil || !l.ResetAt.Equal(fiveReset2) {
			t.Errorf("ResetAt = %v, want %v", l.ResetAt, fiveReset2)
		}
	})

	t.Run("At refresh does not hide rate_limit hit", func(t *testing.T) {
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		dir := filepath.Join(state, "dev")
		now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
		fiveReset := now.Add(2 * time.Hour)

		st := claudeStatus(95, fiveReset, 0, time.Time{})
		st.SessionID, st.Cost, st.CostOK = "s1", 1.0, true
		if err := RecordClaudeLimits(dir, st, now); err != nil {
			t.Fatal(err)
		}
		hitAt := now.Add(time.Minute)
		resetMin := fiveReset.Truncate(time.Minute)
		if err := Log(Entry{Event: "rate_limit", Session: "w", Agent: "claude", Time: hitAt, ResetAt: &resetMin}); err != nil {
			t.Fatal(err)
		}

		// Active turn with unchanged UsedPct refreshes At after the hit
		st.Cost = 1.5
		if err := RecordClaudeLimits(dir, st, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		l := cachedLimits(t, dir, now.Add(2*time.Minute))["claude"]
		wantLimit(t, "5h hit still shown", l.FiveHour, LimitOut, 0, hitAt)
		if !l.Out {
			t.Errorf("expected pool to remain out after unchanged UsedPct refresh, got %+v", l)
		}
	})

	t.Run("one-week session pruning", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
		st1 := claudeStatus(10, now.Add(2*time.Hour), 0, time.Time{})
		st1.SessionID, st1.Cost, st1.CostOK = "old-session", 1.0, true
		if err := RecordClaudeLimits(dir, st1, now); err != nil {
			t.Fatal(err)
		}

		afterWeek := now.Add(8 * 24 * time.Hour)
		st2 := claudeStatus(20, afterWeek.Add(2*time.Hour), 0, time.Time{})
		st2.SessionID, st2.Cost, st2.CostOK = "new-session", 0.5, true
		if err := RecordClaudeLimits(dir, st2, afterWeek); err != nil {
			t.Fatal(err)
		}

		all, err := readClaudeLimits(filepath.Join(dir, claudeLimitsFile))
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := all[""].Sessions["old-session"]; exists {
			t.Errorf("old-session should have been pruned after 1 week: %+v", all[""].Sessions)
		}
		if _, exists := all[""].Sessions["new-session"]; !exists {
			t.Errorf("new-session should be present: %+v", all[""].Sessions)
		}
	})
}

func TestRecordClaudeLimitsManualReset(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	fiveReset, weekReset := now.Add(2*time.Hour), now.Add(80*time.Hour)
	type report struct {
		id         string
		cost       float64 // < 0: none
		five, week float64 // < 0: no limits
	}
	for _, tt := range []struct {
		name       string
		reports    []report // a minute apart
		five, week float64  // left
	}{
		{"new session's second reading", []report{{"a", 1, 80, 70}, {"b", 0.1, 10, 20}, {"b", 0.2, 11, 21}}, 89, 79},
		{"one window's change proves the other's figure", []report{{"a", 1, 80, 70}, {"b", 0.1, 10, 20}, {"b", 0.2, 11, 20}}, 89, 80},
		{"the same without a cost", []report{{"a", 1, 80, 70}, {"b", -1, 10, 20}, {"b", -1, 11, 20}}, 89, 80},
		{"new session seen before its first answer", []report{{"a", 1, 80, 70}, {"b", 0, -1, -1}, {"b", 0.1, 10, 20}}, 90, 80},
		{"new session's one reading", []report{{"a", 1, 80, 70}, {"b", 0.1, 10, 20}, {"b", 0.1, 10, 20}}, 20, 30},
		{"cost alone", []report{{"a", 1, 80, 70}, {"b", 0.1, 10, 20}, {"b", 0.2, 10, 20}, {"b", 0.3, 10, 20}}, 20, 30},
		{"a reading that may be older than the account's", []report{{"b", 0.1, 10, 20}, {"a", 1, 79, 69}, {"a", 2, 80, 70}, {"b", 0.2, 11, 21}}, 20, 30},
		{"the one after it", []report{{"b", 0.1, 10, 20}, {"a", 1, 79, 69}, {"a", 2, 80, 70}, {"b", 0.2, 11, 21}, {"b", 0.3, 12, 22}}, 88, 78},
		{"idle session without its cost once", []report{{"a", 1, 80, 70}, {"b", 1, 80, 70}, {"b", 2, 10, 20}, {"a", -1, 80, 70}, {"a", 1, 80, 70}}, 90, 80},
		{"idle session whose cost comes late", []report{{"b", 1, 80, 70}, {"a", -1, 80, 70}, {"b", 2, 10, 20}, {"a", 1, 80, 70}}, 90, 80},
		{"idle session whose limits come late", []report{{"b", 1, 80, 70}, {"a", 1, -1, -1}, {"b", 2, 10, 20}, {"a", 1, 80, 70}}, 90, 80},
		{"idle session's limits below, come late", []report{{"b", 1, 80, 70}, {"a", 1, -1, -1}, {"a", 1, 10, 20}}, 20, 30},
		{"cost goes on after a gap", []report{{"a", 1, 10, 20}, {"b", 1, 30, 40}, {"b", -1, 30, 40}, {"b", 2, 35, 45}}, 65, 55},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for i, r := range tt.reports {
				st := agent.Status{}
				if r.five >= 0 {
					st = claudeStatus(r.five, fiveReset, r.week, weekReset)
				}
				st.SessionID = r.id
				if r.cost >= 0 {
					st.Cost, st.CostOK = r.cost, true
				}
				if err := RecordClaudeLimits(dir, st, now.Add(time.Duration(i)*time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			l := cachedLimits(t, dir, now.Add(time.Hour))["claude"]
			if *l.FiveHour.RemainingPct != tt.five || *l.Week.RemainingPct != tt.week {
				t.Errorf("left %v%% and %v%%, want %v%% and %v%%", *l.FiveHour.RemainingPct, *l.Week.RemainingPct, tt.five, tt.week)
			}
		})
	}
}

// A five-hour figure whose reset has passed is no sign that the week's beside it is new, nor is the one it had before.
func TestRecordClaudeLimitsPastWindow(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	weekReset := now.Add(80 * time.Hour)
	for i, r := range []struct {
		id    string
		five  float64
		reset time.Time
		week  float64
	}{{"a", 50, now.Add(time.Hour), 80}, {"b", 10, now.Add(time.Hour), 20}, {"b", 11, now.Add(-time.Hour), 20}, {"b", 10, now.Add(time.Hour), 20}} {
		st := claudeStatus(r.five, r.reset, r.week, weekReset)
		st.SessionID = r.id
		if err := RecordClaudeLimits(dir, st, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	wantLimit(t, "week", cachedLimits(t, dir, now.Add(10*time.Minute))["claude"].Week, LimitOK, 20, now)
	wantLimit(t, "5h", cachedLimits(t, dir, now.Add(10*time.Minute))["claude"].FiveHour, LimitOK, 50, now)
}
