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

// DefaultMinRemainingPct is the default minimum remaining quota percentage required to pick a pool before
// falling back to another allowed option.
const DefaultMinRemainingPct = 10

const (
	quotaCacheFile      = "quota-cache.json"
	codexQuotaCacheFile = "codex-quota-cache.json"
	quotaCacheTTL       = 5 * time.Minute
	claudeRateWindow    = 15 * time.Minute
	codexRateCooldown   = 15 * time.Minute
	agyUsageTimeout     = 5 * time.Second
	codexUsageTimeout   = 5 * time.Second
	// codexLoginAge leaves a login's refresh to the user's own Codex (its token lasts 10 days): one killed halfway loses the login
	codexLoginAge     = 7 * 24 * time.Hour
	maxRolloutReadEnd = 256 * 1024
)

// PoolQuota records the tightest remaining quota window known for one agent pool.
type PoolQuota struct {
	RemainingPct float64    `json:"remaining_pct"`
	Source       string     `json:"source,omitempty"`
	ResetAt      *time.Time `json:"reset_at,omitempty"`
	Known        bool       `json:"known"`
	at           time.Time  // when Codex wrote it to its session file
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
	// MinRemainingPct is the threshold a Codex figure must meet to be cached; 0 uses DefaultMinRemainingPct
	MinRemainingPct float64
	Now             time.Time
	RunAgy          func(context.Context) ([]byte, error)
	RunCodex        func(context.Context, string) ([]byte, error)
}

// ReadQuota gathers the 4-pool quota snapshot ("claude", "codex", "agy-gemini", "agy-claude").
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
		if claudeQ := ClaudeQuota(r.StateDir, now); claudeQ.Known {
			snap.Pools["claude"] = claudeQ
		}
	}
	var err error
	if probe("agy") {
		err = readAgyPools(ctx, r, now, snap)
	}
	if q := <-codexQ; q.Known {
		snap.Pools["codex"] = q
	}
	return snap, err
}

func readAgyPools(ctx context.Context, r QuotaReader, now time.Time, snap *QuotaSnapshot) error {
	var cachePath string
	if r.StateDir != "" {
		cachePath = filepath.Join(r.StateDir, quotaCacheFile)
		gemHit, gemQ := latestRateLimit(r.StateDir, "agy-gemini", now)
		clHit, clQ := latestRateLimit(r.StateDir, "agy-claude", now)
		// A newer agy rate_limit event invalidates the cached snapshot so agy usage is re-queried live.
		if cached, ok := loadQuotaCache(cachePath, now); ok && !gemHit.After(cached.FetchedAt) && !clHit.After(cached.FetchedAt) {
			for _, pool := range []string{"agy-gemini", "agy-claude"} {
				snap.Pools[pool] = cached.Pools[pool]
			}
			return nil
		}
		// Unless the live read replaces them
		snap.Pools["agy-gemini"], snap.Pools["agy-claude"] = gemQ, clQ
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
	cmd := exec.CommandContext(ctx, "agy", "usage")
	cmd.WaitDelay = time.Second // a child holding its stdout
	return cmd.Output()
}

func loadQuotaCache(path string, now time.Time) (*QuotaSnapshot, bool) {
	return loadPoolCache(path, now, "agy-gemini", "agy-claude")
}

// loadPoolCache is the snapshot cached at path while it is fresh and knows each of pools.
func loadPoolCache(path string, now time.Time, pools ...string) (*QuotaSnapshot, bool) {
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
	for _, pool := range pools {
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
	var tight PoolQuota
	for _, w := range []*codexRateWindow{rl.Primary, rl.Secondary} {
		if w == nil {
			continue
		}
		if q := codexWindowQuota("codex-rollout", w.UsedPercent, w.ResetsAt, now); !tight.Known || q.RemainingPct < tight.RemainingPct {
			tight = q
		}
	}
	tight.at = chosen.Timestamp
	return tight, nil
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
			return PoolQuota{RemainingPct: 0, Source: "codex-live", Known: true}, nil
		}
		return PoolQuota{}, errors.New("selector: codex live rate limits has no windows")
	}
	var tight PoolQuota
	for _, w := range []*codexLiveWindow{snap.Primary, snap.Secondary} {
		if w == nil {
			continue
		}
		q := codexWindowQuota("codex-live", w.UsedPercent, w.ResetsAt, now)
		if !tight.Known || q.RemainingPct < tight.RemainingPct || (q.RemainingPct == tight.RemainingPct && tight.ResetAt == nil) {
			tight = q
		}
	}
	if resp.OrdinaryUsageAllowed != nil && !*resp.OrdinaryUsageAllowed {
		tight.RemainingPct = 0
	}
	return tight, nil
}

type codexLiveLimits struct {
	Primary   *codexLiveWindow `json:"primary"`
	Secondary *codexLiveWindow `json:"secondary"`
}

type codexLiveWindow struct {
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    int64   `json:"resetsAt"`
}

// readCodexPool prefers the live limits, as a reset the user triggered makes rollout files and logged rate_limit events stale;
// those are the fallback when the live query fails.
func readCodexPool(ctx context.Context, r QuotaReader, now time.Time) PoolQuota {
	var hitTime time.Time
	var rateQ PoolQuota
	var cachePath string
	minPct := cmp.Or(r.MinRemainingPct, DefaultMinRemainingPct)
	if r.StateDir != "" {
		hitTime, rateQ = latestRateLimit(r.StateDir, "codex", now)
		cachePath = filepath.Join(r.StateDir, codexQuotaCacheFile)
		if cached, ok := loadPoolCache(cachePath, now, "codex"); ok && !hitTime.After(cached.FetchedAt) {
			if q := cached.Pools["codex"]; q.RemainingPct >= minPct {
				return q
			}
		}
	}

	run := r.RunCodex
	if run == nil {
		run = defaultRunCodexRateLimits
	}
	cctx, cancel := context.WithTimeout(ctx, codexUsageTimeout)
	defer cancel()
	if raw, err := run(cctx, r.CodexHome); err == nil {
		if liveQ, err := ParseCodexRateLimits(raw, now); err == nil && liveQ.Known {
			// Only cache healthy reads so a user-triggered reset after depletion is picked up immediately.
			if cachePath != "" && liveQ.RemainingPct >= minPct {
				_ = writeQuotaCache(cachePath, &QuotaSnapshot{
					FetchedAt: now,
					Pools:     map[string]PoolQuota{"codex": liveQ},
				})
			}
			return liveQ
		}
	}

	rolloutQ := readCodexRollouts(r.CodexHome, now)
	if rateQ.Known && !rolloutQ.at.After(hitTime) {
		return rateQ
	}
	return rolloutQ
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
		return nil, errors.New("codex's login is due for a refresh")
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
		if q, err := ParseCodexRollout(data, now); err == nil && (!newest.Known || q.at.After(newest.at)) {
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

// ClaudeQuota reports Claude quota as 0% during a short cooldown after a recent Claude rate_limit event in
// selector.jsonl; otherwise Known is false (fail-open). Reads only the tail of selector.jsonl.
func ClaudeQuota(stateDir string, now time.Time) PoolQuota {
	_, q := latestRateLimit(stateDir, "claude", now)
	return q
}

// latestRateLimit is pool's newest rate_limit event in selector.jsonl and the quota it means; older entries without Agent are Claude's.
func latestRateLimit(stateDir, pool string, now time.Time) (time.Time, PoolQuota) {
	data, err := readFileTail(filepath.Join(stateDir, "selector.jsonl"), maxRolloutReadEnd)
	if err != nil {
		return time.Time{}, PoolQuota{}
	}
	var latest Entry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" || !strings.Contains(line, `"rate_limit"`) {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Event != "rate_limit" {
			continue
		}
		if Pool(cmp.Or(e.Agent, "claude"), e.Model) == pool && e.Time.After(latest.Time) {
			latest = e
		}
	}
	if latest.ResetAt != nil && !latest.ResetAt.IsZero() {
		if now.Before(*latest.ResetAt) {
			return latest.Time, PoolQuota{
				RemainingPct: 0,
				Source:       "selector.jsonl:rate_limit",
				ResetAt:      latest.ResetAt,
				Known:        true,
			}
		}
		return latest.Time, PoolQuota{}
	}
	window := claudeRateWindow
	if pool == "codex" {
		window = codexRateCooldown
	}
	if now.Sub(latest.Time) >= 0 && now.Sub(latest.Time) < window {
		until := latest.Time.Add(window)
		return latest.Time, PoolQuota{
			RemainingPct: 0,
			Source:       "selector.jsonl:rate_limit",
			ResetAt:      &until,
			Known:        true,
		}
	}
	return latest.Time, PoolQuota{}
}
