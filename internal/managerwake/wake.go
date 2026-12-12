// Package managerwake serializes and rate-limits automatic starts of the closed manager session:
// flock against concurrent wake races, daily wake cap, exponential error cooldown, and
// quota-aware selection across the configured auto-start agent order (default: claude -> agy).
package managerwake

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/selector"
)

const (
	// DefaultDailyCap bounds automatic manager starts per calendar day.
	DefaultDailyCap = 12
	// DefaultErrorCooldown is the initial cooldown after a failed manager start.
	DefaultErrorCooldown = 10 * time.Minute
	// MaxErrorCooldown caps exponential backoff on consecutive failed starts.
	MaxErrorCooldown = time.Hour
	// DefaultQuotaFloor is the minimum remaining quota percentage required for an auto-start pool.
	DefaultQuotaFloor = 10.0
)

// Outcome describes what a Wake attempt did.
type Outcome string

const (
	OutcomeAlreadyRunning Outcome = "already_running"
	OutcomeDisabled       Outcome = "disabled"
	OutcomeNoPending      Outcome = "no_pending"
	OutcomeLocked         Outcome = "locked"
	OutcomeDailyCap       Outcome = "daily_cap"
	OutcomeCooldown       Outcome = "cooldown"
	OutcomeQuotaLow       Outcome = "quota_low"
	OutcomeStarted        Outcome = "started"
	OutcomeFailed         Outcome = "failed"
)

// Result is the structured result of one Wake attempt.
type Result struct {
	Outcome      Outcome `json:"outcome"`
	Agent        string  `json:"agent,omitempty"`
	Model        string  `json:"model,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	PendingCount int     `json:"pending_count,omitempty"`
	UrgentCount  int     `json:"urgent_count,omitempty"`
	MatureCount  int     `json:"mature_count,omitempty"`
}

// PendingStatus summarizes notes waiting in the manager's pending queue.
type PendingStatus struct {
	Total  int
	Urgent int
	Mature int
}

// State is the durable wake state stored under <StateDir>/manager/wake-state-<serverKey>.json.
type State struct {
	DailyDate         string     `json:"daily_date,omitempty"`
	DailyCount        int        `json:"daily_count,omitempty"`
	DailyCapWarnedOn  string     `json:"daily_cap_warned_on,omitempty"`
	QuotaWarnedOn     string     `json:"quota_warned_on,omitempty"`
	ConsecutiveErrors int        `json:"consecutive_errors,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	LastErrorAt       *time.Time `json:"last_error_at,omitempty"`
	ErrorWarned       bool       `json:"error_warned,omitempty"`
	LastStartedAt     *time.Time `json:"last_started_at,omitempty"`
	LastAgent         string     `json:"last_agent,omitempty"`
}

// Waker coordinates flock-serialized, quota-checked, capped auto-starts of the manager.
type Waker struct {
	Dir           string // state directory (e.g. <StateDir>/manager)
	ServerKey     string // tmux server key; "" defaults to "default"
	Enabled       bool
	Agents        []string // preference order; empty defaults to config.DefaultManagerAutoStartAgents
	QuotaFloor    float64  // <= 0 uses DefaultQuotaFloor (10%)
	DailyCap      int      // <= 0 uses DefaultDailyCap
	ErrorCooldown time.Duration
	WaitForLock   bool // false: non-blocking flock (OutcomeLocked on contention); true: block until lock free
	Now           func() time.Time

	IsRunning       func() (bool, error)
	Pending         func(now time.Time) (PendingStatus, error)
	ReadQuota       func(ctx context.Context, agents []string, now time.Time) (*selector.QuotaSnapshot, error)
	CanStartAgent   func(agentKind string) error
	AgyModelForPool func(ctx context.Context, pool string) (string, error)
	Start           func(ctx context.Context, agentKind, model string) error
	Warn            func(text string)
}

func (w *Waker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Waker) warn(text string) {
	if w.Warn != nil {
		w.Warn(text)
	}
}

func (w *Waker) serverKey() string {
	k := strings.TrimSpace(w.ServerKey)
	if k == "" {
		return "default"
	}
	return k
}

func (w *Waker) lockName() string  { return "wake-" + w.serverKey() + ".lock" }
func (w *Waker) stateName() string { return "wake-state-" + w.serverKey() + ".json" }

// DefaultCanStartAgent reports whether the manager currently supports running on agentKind.
func DefaultCanStartAgent(agentKind string) error {
	switch {
	case config.ManagerRunsOn(agentKind):
		return nil
	case agentKind == agent.Codex:
		return errors.New("manager does not support codex yet")
	default:
		return fmt.Errorf("unknown agent %q", agentKind)
	}
}

// Wake checks opt-out, flock, running state, pending notes (unless force), cooldown, daily cap,
// and pool quotas in configured agent order, starting the manager via Start at most once.
func (w *Waker) Wake(ctx context.Context, force bool) (Result, error) {
	if !w.Enabled {
		return Result{Outcome: OutcomeDisabled, Reason: "manager_auto_start is disabled"}, nil
	}
	if w.Dir == "" {
		return Result{Outcome: OutcomeFailed, Reason: "wake state directory is empty"}, errors.New("managerwake: Dir is required")
	}
	if w.IsRunning == nil {
		return Result{Outcome: OutcomeFailed, Reason: "IsRunning check is not configured"}, errors.New("managerwake: IsRunning is required")
	}
	if w.Start == nil {
		return Result{Outcome: OutcomeFailed, Reason: "Start callback is not configured"}, errors.New("managerwake: Start is required")
	}

	var res Result
	lockFlags := unix.LOCK_EX | unix.LOCK_NB
	if w.WaitForLock {
		lockFlags = unix.LOCK_EX
	}
	err := withDirLock(w.Dir, w.lockName(), lockFlags, func(dirFD int) error {
		running, err := w.IsRunning()
		if err != nil {
			res = Result{Outcome: OutcomeFailed, Reason: err.Error()}
			return err
		}
		if running {
			res = Result{Outcome: OutcomeAlreadyRunning}
			return nil
		}

		now := w.now()
		if w.Pending != nil {
			ps, err := w.Pending(now)
			if err != nil {
				res = Result{Outcome: OutcomeFailed, Reason: err.Error()}
				return err
			}
			res.PendingCount = ps.Total
			res.UrgentCount = ps.Urgent
			res.MatureCount = ps.Mature
			if !force && ps.Urgent == 0 && ps.Mature == 0 {
				res.Outcome = OutcomeNoPending
				if ps.Total > 0 {
					res.Reason = "only immature non-urgent notes waiting"
				}
				return nil
			}
		}

		st, err := readStateAt(dirFD, w.stateName())
		if err != nil {
			res.Outcome, res.Reason = OutcomeFailed, err.Error()
			return err
		}
		today := dayKey(now)
		if st.DailyDate != today {
			st.DailyDate = today
			st.DailyCount = 0
		}

		if st.ConsecutiveErrors > 0 && st.LastErrorAt != nil {
			cd := errorBackoff(w.baseCooldown(), st.ConsecutiveErrors)
			if rem := st.LastErrorAt.Add(cd).Sub(now); rem > 0 {
				res.Outcome = OutcomeCooldown
				res.Reason = fmt.Sprintf("error cooldown (%s remaining after %d failure(s))", rem.Round(time.Second), st.ConsecutiveErrors)
				return nil
			}
		}

		dailyCap := cmp.Or(w.DailyCap, DefaultDailyCap)
		if st.DailyCount >= dailyCap {
			res.Outcome = OutcomeDailyCap
			res.Reason = fmt.Sprintf("daily wake cap reached (%d/%d)", st.DailyCount, dailyCap)
			if st.DailyCapWarnedOn != today {
				st.DailyCapWarnedOn = today
				if werr := writeStateAt(dirFD, w.stateName(), st); werr != nil {
					return werr
				}
				w.warn(fmt.Sprintf("daily auto-start limit (%d/day) reached: pending notes wait for tomorrow or manual dev boss", dailyCap))
			}
			return nil
		}

		picked, model, quotaLow, skipReasons := w.pickAgent(ctx, now)
		if picked == "" {
			reason := strings.Join(skipReasons, "; ")
			if reason == "" {
				reason = "no healthy manager agent configured"
			}
			if quotaLow {
				res.Outcome = OutcomeQuotaLow
				res.Reason = reason
				if st.QuotaWarnedOn != today {
					st.QuotaWarnedOn = today
					if werr := writeStateAt(dirFD, w.stateName(), st); werr != nil {
						return werr
					}
					w.warn("all configured manager pools are below quota (" + reason + "): notes remain in pending")
				}
				return nil
			}
			// No supported/ready agent at all: record failure so cooldown prevents spinning.
			utc := w.now().UTC()
			st.ConsecutiveErrors++
			st.LastError = clipReason(reason)
			st.LastErrorAt = &utc
			warn := !st.ErrorWarned
			st.ErrorWarned = true
			res.Outcome, res.Reason = OutcomeFailed, reason
			werr := writeStateAt(dirFD, w.stateName(), st)
			if warn {
				w.warn("manager auto-start unavailable (" + reason + "): notes remain in pending")
			}
			return errors.Join(errors.New(reason), werr)
		}

		// Reserve the daily attempt durably before invoking the launcher so repeated launch failures
		// cannot bypass the daily cap.
		st.DailyDate = today
		st.DailyCount++
		if err := writeStateAt(dirFD, w.stateName(), st); err != nil {
			res.Outcome, res.Agent, res.Model, res.Reason = OutcomeFailed, picked, model, "failed to persist wake attempt"
			return err
		}

		if err := w.Start(ctx, picked, model); err != nil {
			// Timestamp cooldown at failure completion so the launch timeout does not consume part of it.
			utc := w.now().UTC()
			st.ConsecutiveErrors++
			st.LastError = clipReason(err.Error())
			st.LastErrorAt = &utc
			warn := !st.ErrorWarned
			st.ErrorWarned = true
			res.Outcome = OutcomeFailed
			res.Agent = picked
			res.Model = model
			res.Reason = err.Error()
			werr := writeStateAt(dirFD, w.stateName(), st)
			if warn {
				w.warn(fmt.Sprintf("manager auto-start (%s) failed: %s (cooling down; notes remain in pending)", picked, clipReason(err.Error())))
			}
			return errors.Join(err, werr)
		}

		utc := w.now().UTC()
		st.ConsecutiveErrors = 0
		st.LastError = ""
		st.LastErrorAt = nil
		st.ErrorWarned = false
		st.QuotaWarnedOn = ""
		st.LastStartedAt = &utc
		st.LastAgent = picked
		if err := writeStateAt(dirFD, w.stateName(), st); err != nil {
			res.Outcome, res.Agent, res.Model, res.Reason = OutcomeStarted, picked, model, "started, but failed to persist wake state"
			return err
		}
		res.Outcome = OutcomeStarted
		res.Agent = picked
		res.Model = model
		return nil
	})
	if errors.Is(err, unix.EWOULDBLOCK) {
		return Result{Outcome: OutcomeLocked, Reason: "another manager wake is in progress"}, nil
	}
	return res, err
}

func (w *Waker) baseCooldown() time.Duration {
	if w.ErrorCooldown > 0 {
		return w.ErrorCooldown
	}
	return DefaultErrorCooldown
}

func (w *Waker) quotaFloor() float64 {
	if w.QuotaFloor > 0 {
		return w.QuotaFloor
	}
	return DefaultQuotaFloor
}

func errorBackoff(base time.Duration, consecutive int) time.Duration {
	if consecutive <= 1 {
		return min(base, MaxErrorCooldown)
	}
	d := base
	for i := 1; i < consecutive; i++ {
		if d >= MaxErrorCooldown/2 {
			return MaxErrorCooldown
		}
		d *= 2
	}
	return min(d, MaxErrorCooldown)
}

func (w *Waker) pickAgent(ctx context.Context, now time.Time) (picked, model string, anyQuotaLow bool, reasons []string) {
	agents := w.Agents
	if len(agents) == 0 {
		agents = config.DefaultManagerAutoStartAgents
	}
	canStart := w.CanStartAgent
	if canStart == nil {
		canStart = DefaultCanStartAgent
	}

	var candidates []string
	for _, a := range agents {
		if err := canStart(a); err != nil {
			reasons = append(reasons, fmt.Sprintf("%s: %s", a, err.Error()))
			continue
		}
		candidates = append(candidates, a)
	}
	if len(candidates) == 0 {
		return "", "", false, reasons
	}

	var snap *selector.QuotaSnapshot
	if w.ReadQuota != nil {
		var qerr error
		if snap, qerr = w.ReadQuota(ctx, candidates, now); qerr != nil {
			w.warn(fmt.Sprintf("quota unread, starting by agent order: %v", qerr))
		}
	}
	floor := w.quotaFloor()
	var limits map[string]selector.PoolLimits
	if snap != nil {
		limits = make(map[string]selector.PoolLimits, 4)
		for _, p := range snap.Limits(floor, now) {
			limits[p.Pool] = p
		}
	}

	for _, a := range candidates {
		if a == agent.Agy {
			healthyPool, depleted, why := agyPoolStatus(limits, floor)
			if depleted {
				anyQuotaLow = true
				reasons = append(reasons, fmt.Sprintf("%s: %s", a, why))
				continue
			}
			if healthyPool != "" {
				// One agy pool is known depleted while the other is healthy: constrain the launch
				// explicitly to a model in the healthy pool so agy cannot start on a depleted default.
				if w.AgyModelForPool == nil {
					anyQuotaLow = true
					reasons = append(reasons, fmt.Sprintf("%s: %s (cannot pin %s model)", a, why, healthyPool))
					continue
				}
				m, err := w.AgyModelForPool(ctx, healthyPool)
				if err != nil || strings.TrimSpace(m) == "" || selector.Pool(agent.Agy, m) != healthyPool {
					anyQuotaLow = true
					if err != nil {
						reasons = append(reasons, fmt.Sprintf("%s: %s (pin %s: %v)", a, why, healthyPool, err))
					} else {
						reasons = append(reasons, fmt.Sprintf("%s: %s (no %s model available)", a, why, healthyPool))
					}
					continue
				}
				return a, m, false, reasons
			}
			return a, "", false, reasons
		}
		if depleted, why := AgentQuotaDepleted(a, limits, floor); depleted {
			anyQuotaLow = true
			reasons = append(reasons, fmt.Sprintf("%s: %s", a, why))
			continue
		}
		return a, "", false, reasons
	}
	return "", "", anyQuotaLow, reasons
}

// agyPoolStatus inspects agy's two quota pools (agy-gemini and agy-claude):
//   - both known depleted -> ("", true, reason)
//   - only one known depleted -> (otherHealthyPool, false, depletedReason) so the caller must pin a model in that pool
//   - neither known depleted -> ("", false, "")
func agyPoolStatus(limits map[string]selector.PoolLimits, floor float64) (healthyPool string, depleted bool, reason string) {
	if len(limits) == 0 {
		return "", false, ""
	}
	gem, hasGem := limits["agy-gemini"]
	cl, hasCl := limits["agy-claude"]
	var gemLow, clLow bool
	var gemWhy, clWhy string
	if hasGem {
		gemLow, gemWhy = poolDepleted(gem, floor)
	}
	if hasCl {
		clLow, clWhy = poolDepleted(cl, floor)
	}
	switch {
	case gemLow && clLow:
		return "", true, fmt.Sprintf("agy-gemini (%s) and agy-claude (%s)", gemWhy, clWhy)
	case clLow:
		return "agy-gemini", false, fmt.Sprintf("agy-claude (%s)", clWhy)
	case gemLow:
		return "agy-claude", false, fmt.Sprintf("agy-gemini (%s)", gemWhy)
	default:
		return "", false, ""
	}
}

// AgentQuotaDepleted reports whether agentKind's quota pool(s) are below floor or exhausted.
// Unknown figures do not hold back auto-start (matching cmd/channels_poll.go's claudeQuotaLow).
func AgentQuotaDepleted(agentKind string, limits map[string]selector.PoolLimits, floor float64) (bool, string) {
	if len(limits) == 0 {
		return false, ""
	}
	switch agentKind {
	case agent.Claude:
		if p, ok := limits["claude"]; ok {
			return poolDepleted(p, floor)
		}
	case agent.Codex:
		if p, ok := limits["codex"]; ok {
			return poolDepleted(p, floor)
		}
	case agent.Agy:
		gem, hasGem := limits["agy-gemini"]
		cl, hasCl := limits["agy-claude"]
		if !hasGem && !hasCl {
			return false, ""
		}
		gemLow, gemWhy := poolDepleted(gem, floor)
		clLow, clWhy := poolDepleted(cl, floor)
		if hasGem && hasCl && gemLow && clLow {
			return true, fmt.Sprintf("agy-gemini (%s) and agy-claude (%s)", gemWhy, clWhy)
		}
		if hasGem && !hasCl && gemLow {
			return true, gemWhy
		}
		if hasCl && !hasGem && clLow {
			return true, clWhy
		}
	}
	return false, ""
}

func poolDepleted(p selector.PoolLimits, floor float64) (bool, string) {
	if p.Out {
		return true, "quota out"
	}
	if p.FiveHour.RemainingPct != nil && *p.FiveHour.RemainingPct < floor {
		return true, fmt.Sprintf("5h %.0f%% < %.0f%%", *p.FiveHour.RemainingPct, floor)
	}
	if p.Week.RemainingPct != nil && *p.Week.RemainingPct < floor {
		return true, fmt.Sprintf("week %.0f%% < %.0f%%", *p.Week.RemainingPct, floor)
	}
	if p.FiveHour.State == selector.LimitDisabled && p.Week.State == selector.LimitDisabled {
		return true, "disabled"
	}
	return false, ""
}

func dayKey(now time.Time) string { return now.Format("2006-01-02") }

func clipReason(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		return string(r[:199]) + "…"
	}
	return s
}

// WithActivityLock serializes auto-close's final check + kill against admission of new manager
// activity (web sends, manager asks, notes to its inbox, and closed-manager pending notes) on socket.
// Lock ordering: WithActivityLock is always acquired outside todo, pending, queue and user-sends locks, and inside
// DeliverOnce's deliveries lock; never take the deliveries lock while holding it.
func WithActivityLock(socket string, fn func() error) error {
	if strings.TrimSpace(socket) == "" {
		return fn()
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(stateDir, "manager")
	lockName := "activity-" + config.ServerKey(socket) + ".lock"
	return withDirLock(dir, lockName, unix.LOCK_EX, func(int) error {
		return fn()
	})
}

func withDirLock(dir, lockName string, flockFlags int, fn func(dirFD int) error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	lockFile, err := openOrCreateRegularAt(dirFD, lockName, unix.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", filepath.Join(dir, lockName), err)
	}
	defer func() { _ = lockFile.Close() }()

	st, err := lockFile.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Join(dir, lockName))
	}
	if err := unix.Flock(int(lockFile.Fd()), flockFlags); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()

	return fn(dirFD)
}

func openOrCreateRegularAt(dirFD int, name string, flags int, mode uint32) (*os.File, error) {
	var fd int
	var err error
	for range 8 {
		fd, err = unix.Openat(dirFD, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err == nil {
			return os.NewFile(uintptr(fd), name), nil
		}
		if !errors.Is(err, unix.ENOENT) {
			return nil, err
		}
		fd, err = unix.Openat(dirFD, name, flags|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, mode)
		if err == nil {
			return os.NewFile(uintptr(fd), name), nil
		}
		if !errors.Is(err, unix.EEXIST) && !errors.Is(err, unix.ENOENT) {
			return nil, err
		}
	}
	return nil, err
}

func readStateAt(dirFD int, base string) (*State, error) {
	fd, err := unix.Openat(dirFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return &State{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", base, err)
	}
	f := os.NewFile(uintptr(fd), base)
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", base)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &State{}, nil
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("decode %s: %w", base, err)
	}
	return &s, nil
}

func writeStateAt(dirFD int, base string, s *State) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		return err
	}
	data := buf.Bytes()

	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, base, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("%s is not a regular file", base)
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("stat %s: %w", base, err)
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpName := fmt.Sprintf(".%s.tmp.%d.%s", base, os.Getpid(), hex.EncodeToString(rnd[:]))
	fd, err := unix.Openat(dirFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create temp %s: %w", tmpName, err)
	}
	tmp := os.NewFile(uintptr(fd), tmpName)
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Unlinkat(dirFD, tmpName, 0)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Sync()
	}
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, base); err != nil {
		return fmt.Errorf("rename %s: %w", base, err)
	}
	cleanup = false
	return unix.Fsync(dirFD)
}
