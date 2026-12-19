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
	"syscall"
	"time"
)

// DefaultMinRemainingPct is the default low-quota floor across all tracked pools.
const DefaultMinRemainingPct = 10

const (
	quotaCacheFile      = "quota-cache.json"
	codexQuotaCacheFile = "codex-quota-cache.json"
	quotaCacheTTL       = 5 * time.Minute
	paceFreshTTL        = 30 * time.Minute
	claudeRateWindow    = 15 * time.Minute
	codexRateCooldown   = 15 * time.Minute
	// openCodeRateCooldown: an OpenCode limit hit names no reset (a burst, or the month's allowance used up)
	openCodeRateCooldown = time.Hour
	agyUsageTimeout      = 5 * time.Second
	codexUsageTimeout    = 5 * time.Second
	// codexLoginAge leaves a login's refresh to the user's own Codex (its token lasts 10 days): one killed halfway loses the login
	codexLoginAge     = 7 * 24 * time.Hour
	maxRolloutReadEnd = 256 * 1024

	// The errors themselves may hold account data, and the page shows these
	agyFailed   = "agy usage failed"
	agyPartly   = "agy usage not fully read"
	agyUnread   = "agy usage's output can't be read"
	codexFailed = "Codex didn't give its limits"
)

const (
	SourceStatusline = "claude-statusline"
	SourceCodex      = "codex-live"
	SourceCodexFile  = "codex-rollout"
	SourceAgy        = "agy-usage"
	SourceLimitHit   = "selector.jsonl:rate_limit"
)

var errCodexLogin = errors.New("codex's login is due for a refresh")

// PoolQuota is one agent pool's quota. Picks go by RemainingPct and ResetAt, its tightest window's, and only when Known;
// the rest is for show.
type PoolQuota struct {
	RemainingPct float64    `json:"remaining_pct"`
	Source       string     `json:"source,omitempty"`
	ResetAt      *time.Time `json:"reset_at,omitempty"`
	Known        bool       `json:"known"`
	FiveHour     *Window    `json:"five_hour,omitempty"`
	Week         *Window    `json:"week,omitempty"`
	At           time.Time  `json:"at,omitzero"`     // when it was read, written to Codex's session file or hit
	Error        string     `json:"error,omitempty"` // why its windows are old or missing, fit for the page
	// ResetUnknown: ResetAt is how long picks skip the pool, not when it is back
	ResetUnknown bool `json:"reset_unknown,omitempty"`
}

func (q PoolQuota) hit() bool { return q.Source == SourceLimitHit }

func (q PoolQuota) hasDisabledWindow() bool {
	return q.FiveHour != nil && q.FiveHour.Disabled || q.Week != nil && q.Week.Disabled
}

func (q PoolQuota) allDisabled() bool {
	return q.FiveHour != nil && q.FiveHour.Disabled && q.Week != nil && q.Week.Disabled
}

// QuotaSnapshot holds per-pool remaining quota data at FetchedAt.
type QuotaSnapshot struct {
	FetchedAt time.Time            `json:"fetched_at"`
	Pools     map[string]PoolQuota `json:"pools"`
}

// Pool returns the quota pool ID for an option: "claude", "codex", "agy-claude", "agy-gemini", "opencode" (the Google
// AI Ultra plan's allowance for other apps), or "" if untracked.
func Pool(agent, model string) string {
	switch agent {
	case "claude":
		return "claude"
	case "codex":
		return "codex"
	case "opencode":
		if strings.HasPrefix(model, "local/") {
			return "local"
		}
		return "opencode"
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

// PoolState summarizes one quota pool's state at pick time for display and selector.jsonl logging.
type PoolState struct {
	Pool         string     `json:"pool"`
	RemainingPct *float64   `json:"remaining_pct,omitempty"`
	ResetAt      *time.Time `json:"reset_at,omitempty"`
	HeadroomPP   *float64   `json:"headroom_pp,omitempty"`
	Fresh        bool       `json:"fresh,omitempty"`
	Stale        bool       `json:"stale,omitempty"`
	Unknown      bool       `json:"unknown,omitempty"`
	Skipped      bool       `json:"skipped,omitempty"`
	Source       string     `json:"source,omitempty"`
}

// PoolStateAt evaluates pool's remaining quota and linear pace headroom at now.
// When both 5h and weekly windows are fresh, the tighter (smaller) headroom governs;
// when one is missing (e.g. Claude 5h not_reported or Codex 5h unknown), the available window is used.
// Stale or missing windows mark Stale or Unknown so pace balancing does not reorder on unreliable data.
func (q *QuotaSnapshot) PoolStateAt(pool string, now time.Time) PoolState {
	st := PoolState{Pool: pool}
	if q == nil || pool == "" || len(q.Pools) == 0 {
		st.Unknown = true
		return st
	}
	pq, ok := q.Pools[pool]
	if !ok {
		st.Unknown = true
		return st
	}
	st.Source = pq.Source
	pct, known := q.Remaining(pool, now)
	if !known {
		st.Unknown = true
		return st
	}
	st.RemainingPct = &pct
	if pq.ResetAt != nil && !pq.ResetAt.IsZero() && pq.ResetAt.After(now) {
		reset := *pq.ResetAt
		st.ResetAt = &reset
	}
	if pq.hit() {
		st.Unknown = true
		return st
	}
	fallbackAt := cmp.Or(pq.At, q.FetchedAt)
	var bestHeadroom float64
	var hasFresh, hasStale bool
	for _, wl := range []struct {
		w      *Window
		length time.Duration
	}{
		{pq.FiveHour, fiveHours},
		{pq.Week, week},
	} {
		h, fresh, stale := windowHeadroom(wl.w, wl.length, fallbackAt, now)
		if fresh {
			if !hasFresh || h < bestHeadroom {
				bestHeadroom = h
			}
			hasFresh = true
		} else if stale {
			hasStale = true
		}
	}
	switch {
	case hasFresh:
		st.Fresh = true
		st.HeadroomPP = &bestHeadroom
	case hasStale:
		st.Stale = true
	default:
		st.Unknown = true
	}
	return st
}

func windowHeadroom(w *Window, length time.Duration, fallbackAt, now time.Time) (headroom float64, fresh, stale bool) {
	if w == nil || w.Disabled || w.ResetAt == nil || !now.Before(*w.ResetAt) {
		return 0, false, false
	}
	at := cmp.Or(w.At, fallbackAt)
	if at.IsZero() || now.Sub(at) > paceFreshTTL || now.Sub(at) < -time.Minute {
		return 0, false, true
	}
	timeLeft := w.ResetAt.Sub(now)
	timeLeftPct := min(max(float64(timeLeft)/float64(length)*100, 0), 100)
	h := math.Round((w.RemainingPct-timeLeftPct)*10) / 10
	return h, true, false
}

// QuotaReader customizes how ReadQuota fetches local/CLI quota sources (primarily for tests).
type QuotaReader struct {
	StateDir  string
	CodexHome string
	Allowed   []string // non-empty restricts probing to pools allowed for the project
	// MinRemainingPct is the threshold a cached Codex figure must meet to be used without asking Codex; 0 uses DefaultMinRemainingPct
	MinRemainingPct float64
	// Windows reads again over a fresh cached figure without windows, which a dev before them wrote
	Windows bool
	// CacheOnly asks neither agy nor Codex: the last figures, however old, and the limits hit since
	CacheOnly bool
	Now       time.Time
	RunAgy    func(context.Context) ([]byte, error)
	RunCodex  func(context.Context, string) ([]byte, error)
}

// ReadQuota gathers the pools' quota snapshot ("claude", "codex", "agy-gemini", "agy-claude", "opencode").
// When Allowed is non-empty, only pools for allowed agents are probed so Claude-only projects never invoke agy usage
// or query Codex. On an agy read error, the available quotas are still returned.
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
	// Beside agy's: either may take its whole timeout
	codexQ := make(chan PoolQuota, 1)
	if probe("codex") {
		go func() { codexQ <- readCodexPool(ctx, r, now) }()
	} else {
		codexQ <- PoolQuota{}
	}
	if r.StateDir != "" && probe("claude") {
		snap.Pools["claude"] = readClaudePool(r.StateDir, now)
	}
	var err error
	if probe("agy") {
		err = readAgyPools(ctx, r, now, snap)
	}
	if r.StateDir != "" && probe("opencode") {
		snap.Pools["opencode"] = openCodePool(r.StateDir, now)
	}
	snap.Pools["codex"] = <-codexQ
	return snap, err
}

func readAgyPools(ctx context.Context, r QuotaReader, now time.Time, snap *QuotaSnapshot) error {
	pools := []string{"agy-gemini", "agy-claude"}
	last := &QuotaSnapshot{}
	var cachePath string
	if r.StateDir != "" {
		cachePath = filepath.Join(r.StateDir, quotaCacheFile)
		last = readQuotaCache(cachePath)
		gemHit, gemQ := latestRateLimit(r.StateDir, "agy-gemini", now)
		clHit, clQ := latestRateLimit(r.StateDir, "agy-claude", now)
		// A newer agy rate_limit event invalidates the cached snapshot so agy usage is re-queried live.
		if last.fresh(now, r.Windows, pools...) && !gemHit.After(last.FetchedAt) && !clHit.After(last.FetchedAt) {
			for _, pool := range pools {
				snap.Pools[pool] = last.Pools[pool]
			}
			return nil
		}
		if r.CacheOnly {
			snap.Pools["agy-gemini"] = last.sinceHit("agy-gemini", gemHit, gemQ)
			snap.Pools["agy-claude"] = last.sinceHit("agy-claude", clHit, clQ)
			return nil
		}
		// Unless the live read replaces them
		gemQ.Error, clQ.Error = agyFailed, agyFailed
		snap.Pools["agy-gemini"], snap.Pools["agy-claude"] = gemQ.showing(last.Pools["agy-gemini"]), clQ.showing(last.Pools["agy-claude"])
	}
	if r.CacheOnly {
		return nil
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
		for _, pool := range pools {
			if q, ok := snap.Pools[pool]; ok {
				q.Error = failedText(agyFailed, err)
				snap.Pools[pool] = q
			}
		}
		return fmt.Errorf("agy usage: %w", err)
	}
	gem, cl, err := ParseAgyUsage(string(out))
	gem, cl = gem.stamped(now), cl.stamped(now)
	cached := map[string]PoolQuota{"agy-gemini": gem, "agy-claude": cl}
	for pool, q := range cached {
		if !q.Known && !q.allDisabled() {
			old := last.Pools[pool]
			old.Error = agyUnread
			cached[pool] = old
			if shown, ok := snap.Pools[pool]; ok {
				shown.Error = agyUnread
				snap.Pools[pool] = shown
			}
			continue
		}
		if q.FiveHour == nil || q.Week == nil {
			old := last.Pools[pool]
			q.FiveHour, q.Week, q.Error = cmp.Or(q.FiveHour, old.FiveHour), cmp.Or(q.Week, old.Week), agyPartly
		}
		snap.Pools[pool], cached[pool] = q, q
	}
	if err != nil {
		// Not Known: for show only, as picks ask agy again
		for pool, q := range cached {
			cached[pool] = PoolQuota{Source: q.Source, At: q.At, FiveHour: q.FiveHour, Week: q.Week, Error: q.Error}
		}
	}
	// A display-only answer doesn't replace one picks still go by, which another dev may have got meanwhile.
	completeForPicks := err == nil && !gem.hasDisabledWindow() && !cl.hasDisabledWindow()
	anyRead := gem.Known || gem.allDisabled() || cl.Known || cl.allDisabled()
	if cachePath != "" && (completeForPicks || anyRead && !readQuotaCache(cachePath).fresh(now, false, pools...)) {
		_ = writeQuotaCache(cachePath, &QuotaSnapshot{FetchedAt: now, Pools: cached})
	}
	return err
}

// failedText is text with why, as far as that holds no account data.
func failedText(text string, err error) string {
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return text + ": not found on PATH"
	case errors.Is(err, context.DeadlineExceeded):
		return text + ": no answer in time"
	}
	return text
}

func defaultRunAgyUsage(ctx context.Context) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "agy", "usage")
	cmd.WaitDelay = time.Second // a child holding its stdout
	return cmd.Output()
}

// readQuotaCache is the snapshot cached at path, however old; empty when there is none that can be read.
func readQuotaCache(path string) *QuotaSnapshot {
	var snap QuotaSnapshot
	if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &snap) != nil {
		return &QuotaSnapshot{}
	}
	return &snap
}

// fresh checks whether the cached figures can be reused. Windows requests are for display and accept disabled windows.
func (q *QuotaSnapshot) fresh(now time.Time, windows bool, pools ...string) bool {
	if q.FetchedAt.IsZero() || now.Sub(q.FetchedAt) > quotaCacheTTL || now.Before(q.FetchedAt.Add(-time.Minute)) {
		return false
	}
	for _, pool := range pools {
		p := q.Pools[pool]
		if !p.Known && !(windows && p.allDisabled() && p.Error == "") || windows && p.FiveHour == nil && p.Week == nil || !windows && p.hasDisabledWindow() {
			return false
		}
		if p.ResetAt != nil && !now.Before(*p.ResetAt) {
			// The tightest window has reset: read again, as the pool's other window may now be the limit.
			return false
		}
	}
	return true
}

// sinceHit is a cached q's pool, or hit, the limit a session hit at, when that is newer and still counts.
func (q *QuotaSnapshot) sinceHit(pool string, at time.Time, hit PoolQuota) PoolQuota {
	last := q.Pools[pool]
	read := last.At // a partly read agy leaves a pool older than the snapshot, or never read
	if last.Known {
		read = cmp.Or(read, q.FetchedAt) // a dev before At wrote it
	}
	if hit.Known && at.After(read) {
		return hit.showing(last)
	}
	return last
}

func writeQuotaCache(path string, snap *QuotaSnapshot) error { return writeState(path, snap) }

// writeState writes v to path as JSON, whole or not at all.
func writeState(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".quota-*.json")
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

// ParseAgyUsage reads each pool's weekly and five-hour windows and the tightest of them; the caller stamps when.
// A disabled window has no figure, and the pool goes by the other one (or Known false when both are disabled).
// A window that can't be read is an error.
func ParseAgyUsage(raw string) (gemini, claude PoolQuota, err error) {
	const weekly, fiveHour = "Weekly Limit Remaining", "Five Hour Limit Remaining"
	geminiWindows, claudeWindows := map[string]PoolQuota{}, map[string]PoolQuota{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if (len(fields) != 3 && len(fields) != 4) || (fields[1] != weekly && fields[1] != fiveHour) {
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
		if len(fields) == 3 && fields[2] == "disabled" { // its reset is empty, and trimmed with its tab
			windows[fields[1]] = PoolQuota{Source: SourceAgy}
			continue
		}
		value, percent := strings.CutSuffix(fields[2], "%")
		pct, pctErr := strconv.ParseFloat(value, 64)
		if !percent || pctErr != nil || math.IsNaN(pct) || pct < 0 || pct > 100 {
			continue
		}
		q := PoolQuota{RemainingPct: pct, Source: SourceAgy, Known: true}
		if len(fields) == 4 && fields[3] != "" {
			reset, resetErr := time.Parse(time.RFC3339, fields[3])
			if resetErr != nil {
				continue
			}
			if reset.Unix() != 0 { // the epoch marks a window not running
				q.ResetAt = &reset
			}
		}
		windows[fields[1]] = q
	}
	shown := func(q PoolQuota, windows map[string]PoolQuota) PoolQuota {
		for name, length := range map[string]time.Duration{weekly: week, fiveHour: fiveHours} {
			if w, ok := windows[name]; ok {
				q.window(length, Window{RemainingPct: w.RemainingPct, ResetAt: w.ResetAt, Source: w.Source, Disabled: !w.Known})
			}
		}
		return q
	}

	tightest := func(windows map[string]PoolQuota) PoolQuota {
		w, h := windows[weekly], windows[fiveHour]
		if !h.Known {
			return w
		}
		if !w.Known || h.RemainingPct < w.RemainingPct || (h.RemainingPct == w.RemainingPct && w.ResetAt == nil) {
			return h
		}
		return w
	}

	gemini, claude = shown(tightest(geminiWindows), geminiWindows), shown(tightest(claudeWindows), claudeWindows)
	geminiRead, claudeRead := len(geminiWindows) == 2, len(claudeWindows) == 2
	switch {
	case !geminiRead && !claudeRead:
		err = errors.New("could not parse agy usage output: expected weekly and five-hour limits for both pools")
	case !geminiRead:
		err = errors.New("agy-gemini is missing a valid weekly or five-hour limit in agy usage output")
	case !claudeRead:
		err = errors.New("agy-claude is missing a valid weekly or five-hour limit in agy usage output")
	}
	return gemini, claude, err
}

type codexRolloutLine struct {
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`
	Payload   struct {
		Type       string `json:"type"`
		RateLimits *struct {
			LimitID   string           `json:"limit_id"`
			Primary   *codexRateWindow `json:"primary"`
			Secondary *codexRateWindow `json:"secondary"`
		} `json:"rate_limits"`
	} `json:"payload"`
}

type codexRateWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int     `json:"window_minutes"`
	ResetsAt      int64   `json:"resets_at"`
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
	var tight, shown PoolQuota
	for _, w := range []*codexRateWindow{rl.Primary, rl.Secondary} {
		if w == nil {
			continue
		}
		shown.codexWindow(SourceCodexFile, w.UsedPercent, w.WindowMinutes, w.ResetsAt)
		if q := codexWindowQuota(SourceCodexFile, w.UsedPercent, w.ResetsAt, now); !tight.Known || q.RemainingPct < tight.RemainingPct {
			tight = q
		}
	}
	tight.At = chosen.Timestamp
	return tight.showing(shown.stamped(tight.At)), nil
}

// codexWindowQuota is one Codex rate window's quota: all of it once the window has reset.
func codexWindowQuota(source string, usedPct float64, resetsAt int64, now time.Time) PoolQuota {
	q := PoolQuota{RemainingPct: min(max(100-usedPct, 0), 100), Source: source, Known: true}
	if resetsAt > 0 {
		reset := time.Unix(resetsAt, 0)
		if now.After(reset) {
			q.RemainingPct = 100
		} else {
			q.ResetAt = &reset
		}
	}
	return q
}

// codexWindow sets q's window of this many minutes to Codex's own figure: after its reset too, unlike codexWindowQuota.
func (q *PoolQuota) codexWindow(source string, usedPct float64, minutes int, resetsAt int64) {
	w := Window{RemainingPct: min(max(100-usedPct, 0), 100), Source: source}
	if resetsAt > 0 {
		reset := time.Unix(resetsAt, 0)
		w.ResetAt = &reset
	}
	q.window(time.Duration(minutes)*time.Minute, w)
}

// ParseCodexRateLimits parses the result JSON of codex app-server's account/rateLimits/read RPC.
func ParseCodexRateLimits(data []byte, now time.Time) (PoolQuota, error) {
	var resp struct {
		OrdinaryUsageAllowed *bool                       `json:"ordinaryUsageAllowed"`
		RateLimits           *codexLiveLimits            `json:"rateLimits"`
		RateLimitsByLimitID  map[string]*codexLiveLimits `json:"rateLimitsByLimitId"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return PoolQuota{}, fmt.Errorf("selector: codex live rate limits: %w", err)
	}
	snap := resp.RateLimitsByLimitID["codex"]
	if snap == nil {
		snap = resp.RateLimits
	}
	if snap == nil || (snap.Primary == nil && snap.Secondary == nil) {
		if resp.OrdinaryUsageAllowed != nil && !*resp.OrdinaryUsageAllowed {
			return PoolQuota{RemainingPct: 0, Source: SourceCodex, Known: true, At: now}, nil
		}
		return PoolQuota{}, errors.New("selector: codex live rate limits has no windows")
	}
	var tight, shown PoolQuota
	for _, w := range []*codexLiveWindow{snap.Primary, snap.Secondary} {
		if w == nil {
			continue
		}
		shown.codexWindow(SourceCodex, w.UsedPercent, w.WindowMinutes, w.ResetsAt)
		q := codexWindowQuota(SourceCodex, w.UsedPercent, w.ResetsAt, now)
		if !tight.Known || q.RemainingPct < tight.RemainingPct || (q.RemainingPct == tight.RemainingPct && tight.ResetAt == nil) {
			tight = q
		}
	}
	if resp.OrdinaryUsageAllowed != nil && !*resp.OrdinaryUsageAllowed {
		tight.ResetUnknown = tight.RemainingPct > 0 // what blocks it isn't that window
		tight.RemainingPct = 0
	}
	tight.At = now
	return tight.showing(shown.stamped(now)), nil
}

type codexLiveLimits struct {
	Primary   *codexLiveWindow `json:"primary"`
	Secondary *codexLiveWindow `json:"secondary"`
}

type codexLiveWindow struct {
	UsedPercent   float64 `json:"usedPercent"`
	WindowMinutes int     `json:"windowDurationMins"`
	ResetsAt      int64   `json:"resetsAt"`
}

// readCodexPool prefers the live limits, as a reset the user triggered makes rollout files and logged rate_limit events stale;
// those are the fallback when the live query fails.
func readCodexPool(ctx context.Context, r QuotaReader, now time.Time) PoolQuota {
	var hitTime time.Time
	var rateQ PoolQuota
	var cachePath string
	last := &QuotaSnapshot{}
	minPct := cmp.Or(r.MinRemainingPct, DefaultMinRemainingPct)
	if r.StateDir != "" {
		hitTime, rateQ = latestRateLimit(r.StateDir, "codex", now)
		cachePath = filepath.Join(r.StateDir, codexQuotaCacheFile)
		last = readQuotaCache(cachePath)
		// A low figure is cached for show only, so a user-triggered reset after depletion is picked up immediately
		if q := last.Pools["codex"]; last.fresh(now, r.Windows, "codex") && !hitTime.After(last.FetchedAt) && q.RemainingPct >= minPct {
			return q
		}
	}
	if r.CacheOnly {
		return last.sinceHit("codex", hitTime, rateQ)
	}
	cache := func(q PoolQuota, at time.Time) {
		if cachePath != "" {
			_ = writeQuotaCache(cachePath, &QuotaSnapshot{FetchedAt: at, Pools: map[string]PoolQuota{"codex": q}})
		}
	}

	run := r.RunCodex
	if run == nil {
		run = defaultRunCodexRateLimits
	}
	cctx, cancel := context.WithTimeout(ctx, codexUsageTimeout)
	defer cancel()
	raw, err := run(cctx, r.CodexHome)
	if err == nil {
		if liveQ, err := ParseCodexRateLimits(raw, now); err == nil && liveQ.Known {
			cache(liveQ, now)
			return liveQ
		}
	}

	q := readCodexRollouts(r.CodexHome, now)
	// The newer one's windows, and the other's for one it lacks
	shown, other := last.Pools["codex"], q
	newer := q.At.After(last.FetchedAt)
	if newer {
		shown, other = other, shown
	}
	shown.FiveHour, shown.Week = cmp.Or(shown.FiveHour, other.FiveHour), cmp.Or(shown.Week, other.Week)
	// Another dev may have been answered since last was read
	if newer && q.At.After(readQuotaCache(cachePath).FetchedAt) {
		// Not Known: for show only, as picks ask Codex again
		cache(PoolQuota{Source: q.Source, At: q.At, FiveHour: shown.FiveHour, Week: shown.Week}, q.At)
	}
	if rateQ.Known && !q.At.After(hitTime) {
		q = rateQ
	}
	q = q.showing(shown)
	q.Error = failedText(codexFailed, err)
	if errors.Is(err, errCodexLogin) {
		q.Error = errCodexLogin.Error()
	}
	return q
}

// defaultRunCodexRateLimits queries codex app-server over stdio for live account/rateLimits/read. It runs in a
// throwaway CODEX_HOME, as app-server writes databases, caches and plugin checkouts to its home; only auth.json is the
// user's, a link rather than a copy so a token Codex refreshes is kept. Its stderr is dropped: it may hold account data.
func defaultRunCodexRateLimits(ctx context.Context, codexHome string) ([]byte, error) {
	auth, err := filepath.Abs(filepath.Join(codexDir(codexHome), "auth.json"))
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(auth)
	if err != nil {
		return nil, err
	}
	var login struct {
		LastRefresh time.Time `json:"last_refresh"`
	}
	if err := json.Unmarshal(raw, &login); err != nil {
		return nil, errors.New("codex's auth.json can't be parsed")
	}
	if !login.LastRefresh.IsZero() && time.Since(login.LastRefresh) > codexLoginAge {
		return nil, errCodexLogin
	}
	home, err := os.MkdirTemp("", "dev-codex-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	if err := os.Symlink(auth, filepath.Join(home, "auth.json")); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(cctx, "codex", "app-server", "--listen", "stdio://", "-c", "features.plugins=false")
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	// Its children go with it
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// A child that left the group may hold stdout open: the read ends with ctx all the same
	defer context.AfterFunc(cctx, func() { _ = stdout.Close() })()
	defer func() {
		// It ends by itself at the end of its input
		_ = stdin.Close()
		defer time.AfterFunc(time.Second, cancel).Stop()
		_ = cmd.Wait()
		// One it was forking during the kill may have escaped it
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}()
	const reqs = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"dev","version":"1.0"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read"}` + "\n"
	if _, err := stdin.Write([]byte(reqs)); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		if string(bytes.TrimSpace(msg.ID)) != "2" {
			continue
		}
		if msg.Error != nil {
			return nil, errors.New(msg.Error.Message)
		}
		if len(msg.Result) == 0 {
			return nil, errors.New("codex account/rateLimits/read returned empty result")
		}
		return bytes.Clone(msg.Result), nil
	}
	if cctx.Err() != nil {
		return nil, cctx.Err()
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("codex app-server exited without response")
}

// codexDir is home, or Codex's own default: $CODEX_HOME, else ~/.codex.
func codexDir(home string) string {
	if home = cmp.Or(home, os.Getenv("CODEX_HOME")); home != "" {
		return home
	}
	user, _ := os.UserHomeDir() // without one no file is found
	return filepath.Join(user, ".codex")
}

func readCodexRollouts(codexHome string, now time.Time) PoolQuota {
	sessionsDir := filepath.Join(codexDir(codexHome), "sessions")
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
	// The newest figure of the most recent files: another line may have been written to an older one's file since
	var newest PoolQuota
	limit := len(rollouts)
	if limit > 5 {
		limit = 5
	}
	for _, r := range rollouts[:limit] {
		data, err := readFileTail(r.path, maxRolloutReadEnd)
		if err != nil {
			continue
		}
		if q, err := ParseCodexRollout(data, now); err == nil && (!newest.Known || q.At.After(newest.At)) {
			newest = q
		}
	}
	return newest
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

// openCodeBlind is the opencode pool's note: Google gives no meter for the plan's allowance yet, so dev counts the pool
// out only after a limit hit.
const openCodeBlind = "no meter: Google shows none for the plan yet; out only after a limit hit"

// openCodePool is the opencode pool: blind (openCodeBlind), out after a limit hit until its reset, or for
// openCodeRateCooldown when the hit named none.
func openCodePool(stateDir string, now time.Time) PoolQuota {
	_, q := latestRateLimit(stateDir, "opencode", now)
	q.Error = openCodeBlind
	return q
}

// ClaudeQuota reports Claude quota as 0% during a short cooldown after a recent Claude rate_limit event in
// selector.jsonl; otherwise Known is false (fail-open). Reads only the tail of selector.jsonl.
func ClaudeQuota(stateDir string, now time.Time) PoolQuota {
	account := ClaudeAccount()
	// Fable's week is each account's own: another account's Fable hit says nothing of this one's Claude
	_, q := rateLimitQuota(latestRateLimitEntry(stateDir, func(e Entry) bool {
		return Pool(cmp.Or(e.Agent, "claude"), e.Model) == "claude" && (!isFable(e.Model) || e.Account == account)
	}), "claude", now)
	return q
}

// latestRateLimitEntry is the newest rate_limit event in selector.jsonl's tail that match takes, zero for none.
func latestRateLimitEntry(stateDir string, match func(Entry) bool) Entry {
	var latest Entry
	data, err := readFileTail(filepath.Join(stateDir, "selector.jsonl"), maxRolloutReadEnd)
	if err != nil {
		return latest
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" || !strings.Contains(line, `"rate_limit"`) {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Event != "rate_limit" {
			continue
		}
		if match(e) && e.Time.After(latest.Time) {
			latest = e
		}
	}
	return latest
}

// latestRateLimit is pool's newest rate_limit event in selector.jsonl and the quota it means; older entries without Agent are Claude's.
func latestRateLimit(stateDir, pool string, now time.Time) (time.Time, PoolQuota) {
	return rateLimitQuota(latestRateLimitEntry(stateDir, func(e Entry) bool { return Pool(cmp.Or(e.Agent, "claude"), e.Model) == pool }), pool, now)
}

// rateLimitQuota is when pool's rate_limit event latest came and the quota it means at now.
func rateLimitQuota(latest Entry, pool string, now time.Time) (time.Time, PoolQuota) {
	if latest.ResetAt != nil && !latest.ResetAt.IsZero() {
		if now.Before(*latest.ResetAt) {
			return latest.Time, PoolQuota{
				RemainingPct: 0,
				Source:       SourceLimitHit,
				ResetAt:      latest.ResetAt,
				Known:        true,
				At:           latest.Time,
			}
		}
		return latest.Time, PoolQuota{}
	}
	window := claudeRateWindow
	switch pool {
	case "codex":
		window = codexRateCooldown
	case "opencode":
		window = openCodeRateCooldown
	}
	if now.Sub(latest.Time) >= 0 && now.Sub(latest.Time) < window {
		until := latest.Time.Add(window)
		return latest.Time, PoolQuota{
			RemainingPct: 0,
			Source:       SourceLimitHit,
			ResetAt:      &until,
			Known:        true,
			At:           latest.Time,
			ResetUnknown: true,
		}
	}
	return latest.Time, PoolQuota{}
}
