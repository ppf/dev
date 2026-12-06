package selector

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultMinRemainingPct is the default minimum remaining quota percentage required to pick a pool before
// falling back to another allowed option.
const DefaultMinRemainingPct = 10

const (
	quotaCacheFile    = "quota-cache.json"
	quotaCacheTTL     = 5 * time.Minute
	claudeRateWindow  = 15 * time.Minute
	agyUsageTimeout   = 5 * time.Second
	maxRolloutReadEnd = 256 * 1024
)

// PoolQuota records the tightest remaining quota window known for one agent pool.
type PoolQuota struct {
	RemainingPct float64    `json:"remaining_pct"`
	Source       string     `json:"source,omitempty"`
	ResetAt      *time.Time `json:"reset_at,omitempty"`
	Known        bool       `json:"known"`
}

// QuotaSnapshot holds per-pool remaining quota data at FetchedAt.
type QuotaSnapshot struct {
	FetchedAt time.Time            `json:"fetched_at"`
	Pools     map[string]PoolQuota `json:"pools"`
}

// Pool returns the quota pool ID for an option: "claude", "codex", "agy-claude", "agy-gemini", or "" if untracked.
func Pool(agent, model string) string {
	switch agent {
	case "claude":
		return "claude"
	case "codex":
		return "codex"
	case "agy":
		if strings.HasPrefix(model, "claude-") || strings.HasPrefix(model, "gpt-") {
			return "agy-claude"
		}
		return "agy-gemini"
	default:
		return ""
	}
}

// Remaining returns the known remaining percentage for pool at now; expired ResetAt windows reset to 100%.
func (q *QuotaSnapshot) Remaining(pool string, now time.Time) (float64, bool) {
	if q == nil || pool == "" || len(q.Pools) == 0 {
		return 0, false
	}
	pq, ok := q.Pools[pool]
	if !ok || !pq.Known {
		return 0, false
	}
	if pq.ResetAt != nil && !pq.ResetAt.IsZero() && now.After(*pq.ResetAt) {
		return 100, true
	}
	return pq.RemainingPct, true
}

// QuotaReader customizes how ReadQuota fetches local/CLI quota sources (primarily for tests).
type QuotaReader struct {
	StateDir  string
	CodexHome string
	Allowed   []string // non-empty restricts probing to pools allowed for the project
	Now       time.Time
	RunAgy    func(context.Context) ([]byte, error)
}

// ReadQuota gathers the 4-pool quota snapshot ("claude", "codex", "agy-gemini", "agy-claude").
// When Allowed is non-empty, only pools for allowed agents are probed so Claude-only projects never invoke agy usage
// or scan Codex session logs. On an agy read error, the available quotas are still returned.
func ReadQuota(ctx context.Context, r QuotaReader) (*QuotaSnapshot, error) {
	now := r.Now
	if now.IsZero() {
		now = time.Now()
	}
	snap := &QuotaSnapshot{
		FetchedAt: now,
		Pools:     make(map[string]PoolQuota, 4),
	}

	probe := func(a string) bool {
		return len(r.Allowed) == 0 || slices.Contains(r.Allowed, a)
	}
	if probe("codex") {
		if codexQ := readCodexQuota(r.CodexHome, now); codexQ.Known {
			snap.Pools["codex"] = codexQ
		}
	}
	if r.StateDir != "" && probe("claude") {
		if claudeQ := ClaudeQuota(r.StateDir, now); claudeQ.Known {
			snap.Pools["claude"] = claudeQ
		}
	}
	if probe("agy") {
		return snap, readAgyPools(ctx, r, now, snap)
	}
	return snap, nil
}

func readAgyPools(ctx context.Context, r QuotaReader, now time.Time, snap *QuotaSnapshot) error {
	var cachePath string
	if r.StateDir != "" {
		cachePath = filepath.Join(r.StateDir, quotaCacheFile)
		if cached, ok := loadQuotaCache(cachePath, now); ok {
			for _, pool := range []string{"agy-gemini", "agy-claude"} {
				snap.Pools[pool] = cached.Pools[pool]
			}
			return nil
		}
	}

	run := r.RunAgy
	if run == nil {
		run = defaultRunAgyUsage
	}
	cctx, cancel := context.WithTimeout(ctx, agyUsageTimeout)
	defer cancel()
	out, err := run(cctx)
	if err != nil {
		if cctx.Err() != nil {
			err = cctx.Err()
		} else if e, ok := errors.AsType[*exec.ExitError](err); ok && len(e.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(e.Stderr))
		}
		return fmt.Errorf("agy usage: %w", err)
	}
	gem, cl, err := ParseAgyUsage(string(out))
	if gem.Known {
		snap.Pools["agy-gemini"] = gem
	}
	if cl.Known {
		snap.Pools["agy-claude"] = cl
	}
	if err == nil && cachePath != "" {
		_ = writeQuotaCache(cachePath, &QuotaSnapshot{
			FetchedAt: now,
			Pools: map[string]PoolQuota{
				"agy-gemini": gem,
				"agy-claude": cl,
			},
		})
	}
	return err
}

func defaultRunAgyUsage(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, "agy", "usage").Output()
}

func loadQuotaCache(path string, now time.Time) (*QuotaSnapshot, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var snap QuotaSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, false
	}
	if snap.FetchedAt.IsZero() || now.Sub(snap.FetchedAt) > quotaCacheTTL || now.Before(snap.FetchedAt.Add(-time.Minute)) {
		return nil, false
	}
	for _, pool := range []string{"agy-gemini", "agy-claude"} {
		q := snap.Pools[pool]
		if !q.Known {
			return nil, false
		}
		if q.ResetAt != nil && !now.Before(*q.ResetAt) {
			// The tightest window has reset: read again, as the pool's other window may now be the limit.
			return nil, false
		}
	}
	return &snap, true
}

func writeQuotaCache(path string, snap *QuotaSnapshot) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".quota-cache-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ParseAgyUsage reads the tightest of the weekly and five-hour windows for each pool.
// A window it can't read is an error; the pool then has the other one's.
func ParseAgyUsage(raw string) (gemini, claude PoolQuota, err error) {
	const weekly, fiveHour = "Weekly Limit Remaining", "Five Hour Limit Remaining"
	geminiWindows, claudeWindows := map[string]PoolQuota{}, map[string]PoolQuota{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) != 4 || (fields[1] != weekly && fields[1] != fiveHour) {
			continue
		}
		var windows map[string]PoolQuota
		switch fields[0] {
		case "Gemini Models":
			windows = geminiWindows
		case "Claude and GPT models":
			windows = claudeWindows
		default:
			continue
		}
		value, percent := strings.CutSuffix(fields[2], "%")
		pct, pctErr := strconv.ParseFloat(value, 64)
		reset, resetErr := time.Parse(time.RFC3339, fields[3])
		if !percent || pctErr != nil || math.IsNaN(pct) || pct < 0 || pct > 100 || resetErr != nil {
			continue
		}
		q := PoolQuota{RemainingPct: pct, Source: "agy-usage", Known: true}
		if reset.Unix() != 0 { // the epoch marks a window not running
			q.ResetAt = &reset
		}
		windows[fields[1]] = q
	}

	tightest := func(windows map[string]PoolQuota) PoolQuota {
		w, h := windows[weekly], windows[fiveHour]
		if !w.Known || !h.Known {
			return cmp.Or(w, h)
		}
		if h.RemainingPct < w.RemainingPct || (h.RemainingPct == w.RemainingPct && w.ResetAt == nil) {
			return h
		}
		return w
	}

	gemini, claude = tightest(geminiWindows), tightest(claudeWindows)
	switch {
	case len(geminiWindows) < 2 && len(claudeWindows) < 2:
		err = errors.New("could not parse agy usage output: expected weekly and five-hour limits for both pools")
	case len(geminiWindows) < 2:
		err = errors.New("agy-gemini is missing a valid weekly or five-hour limit in agy usage output")
	case len(claudeWindows) < 2:
		err = errors.New("agy-claude is missing a valid weekly or five-hour limit in agy usage output")
	}
	return gemini, claude, err
}

type codexRolloutLine struct {
	Type    string `json:"type"`
	Payload struct {
		Type       string `json:"type"`
		RateLimits *struct {
			LimitID   string           `json:"limit_id"`
			Primary   *codexRateWindow `json:"primary"`
			Secondary *codexRateWindow `json:"secondary"`
		} `json:"rate_limits"`
	} `json:"payload"`
}

type codexRateWindow struct {
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    int64   `json:"resets_at"`
}

// ParseCodexRollout extracts the most recent token_count rate_limits snapshot from a Codex rollout JSONL buffer.
func ParseCodexRollout(data []byte, now time.Time) (PoolQuota, error) {
	var best *codexRolloutLine
	var fallback *codexRolloutLine
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || !bytes.Contains(line, []byte(`"rate_limits"`)) {
			continue
		}
		var ev codexRolloutLine
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Type != "event_msg" || ev.Payload.Type != "token_count" || ev.Payload.RateLimits == nil {
			continue
		}
		rl := ev.Payload.RateLimits
		if rl.Primary == nil && rl.Secondary == nil {
			continue
		}
		if rl.LimitID == "codex" || rl.LimitID == "" {
			copyEv := ev
			best = &copyEv
		} else {
			copyEv := ev
			fallback = &copyEv
		}
	}
	chosen := best
	if chosen == nil {
		chosen = fallback
	}
	if chosen == nil {
		return PoolQuota{}, errors.New("selector: no codex rate_limits event in rollout")
	}

	rl := chosen.Payload.RateLimits
	var windows []struct {
		rem     float64
		resetAt *time.Time
	}
	for _, w := range []*codexRateWindow{rl.Primary, rl.Secondary} {
		if w == nil {
			continue
		}
		var resetAt *time.Time
		if w.ResetsAt > 0 {
			rt := time.Unix(w.ResetsAt, 0)
			if now.After(rt) {
				windows = append(windows, struct {
					rem     float64
					resetAt *time.Time
				}{rem: 100})
				continue
			}
			resetAt = &rt
		}
		rem := 100 - w.UsedPercent
		if rem < 0 {
			rem = 0
		}
		if rem > 100 {
			rem = 100
		}
		windows = append(windows, struct {
			rem     float64
			resetAt *time.Time
		}{rem: rem, resetAt: resetAt})
	}
	if len(windows) == 0 {
		return PoolQuota{}, errors.New("selector: codex rate_limits has no windows")
	}
	tight := windows[0]
	for _, w := range windows[1:] {
		if w.rem < tight.rem {
			tight = w
		}
	}
	return PoolQuota{
		RemainingPct: tight.rem,
		Source:       "codex-rollout",
		ResetAt:      tight.resetAt,
		Known:        true,
	}, nil
}

func readCodexQuota(codexHome string, now time.Time) PoolQuota {
	if codexHome == "" {
		codexHome = os.Getenv("CODEX_HOME")
	}
	if codexHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return PoolQuota{}
		}
		codexHome = filepath.Join(home, ".codex")
	}
	sessionsDir := filepath.Join(codexHome, "sessions")
	type fileMod struct {
		path    string
		modTime time.Time
		size    int64
	}
	var rollouts []fileMod
	_ = filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rollouts = append(rollouts, fileMod{path: path, modTime: info.ModTime(), size: info.Size()})
		return nil
	})
	if len(rollouts) == 0 {
		return PoolQuota{}
	}
	slices.SortFunc(rollouts, func(a, b fileMod) int {
		if b.modTime.After(a.modTime) {
			return 1
		}
		if a.modTime.After(b.modTime) {
			return -1
		}
		return strings.Compare(b.path, a.path)
	})
	// Check the most recent rollout files until one has token_count rate_limits.
	limit := len(rollouts)
	if limit > 5 {
		limit = 5
	}
	for _, r := range rollouts[:limit] {
		data, err := readFileTail(r.path, maxRolloutReadEnd)
		if err != nil {
			continue
		}
		if q, err := ParseCodexRollout(data, now); err == nil {
			return q
		}
	}
	return PoolQuota{}
}

func readFileTail(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size <= maxBytes {
		return os.ReadFile(path)
	}
	if _, err := f.Seek(size-maxBytes, 0); err != nil {
		return nil, err
	}
	buf := make([]byte, maxBytes)
	n, err := f.Read(buf)
	if err != nil {
		return nil, err
	}
	buf = buf[:n]
	if idx := bytes.IndexByte(buf, '\n'); idx >= 0 && idx+1 < len(buf) {
		buf = buf[idx+1:]
	}
	return buf, nil
}

// ClaudeQuota reports Claude quota as 0% during a short cooldown after a recent rate_limit event in selector.jsonl;
// otherwise Known is false (fail-open). Reads only the tail of selector.jsonl.
func ClaudeQuota(stateDir string, now time.Time) PoolQuota {
	data, err := readFileTail(filepath.Join(stateDir, "selector.jsonl"), maxRolloutReadEnd)
	if err != nil {
		return PoolQuota{}
	}
	var latestRateLimit time.Time
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" || !strings.Contains(line, `"rate_limit"`) {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		if e.Event == "rate_limit" && e.Time.After(latestRateLimit) {
			latestRateLimit = e.Time
		}
	}
	if !latestRateLimit.IsZero() && now.Sub(latestRateLimit) >= 0 && now.Sub(latestRateLimit) < claudeRateWindow {
		until := latestRateLimit.Add(claudeRateWindow)
		return PoolQuota{
			RemainingPct: 0,
			Source:       "selector.jsonl:rate_limit",
			ResetAt:      &until,
			Known:        true,
		}
	}
	return PoolQuota{}
}
