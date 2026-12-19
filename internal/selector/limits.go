package selector

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
)

const (
	claudeLimitsFile = "claude-limits.json"
	// claudeLimitsWait bounds the wait for another session's write: the status line waits on it, and runs again in seconds
	claudeLimitsWait = 100 * time.Millisecond
	fiveHours        = 5 * time.Hour
	week             = 7 * 24 * time.Hour
)

// Window is one limit window's figure as its source gave it, for show only: picks go by its PoolQuota's own fields.
type Window struct {
	RemainingPct float64    `json:"remaining_pct"`
	ResetAt      *time.Time `json:"reset_at,omitempty"` // nil: the window isn't running
	At           time.Time  `json:"at"`                 // when it was read; Claude's: when it last changed or was refreshed
	ChangedAt    time.Time  `json:"changed_at,omitempty"`
	Source       string     `json:"source"`
	Disabled     bool       `json:"disabled,omitempty"` // agy's word for a window it gives no figure of
}

// window sets q's window of the given length, when it is one shown.
func (q *PoolQuota) window(length time.Duration, w Window) {
	switch length.Round(time.Hour) { // a source may be a minute off
	case fiveHours:
		q.FiveHour = &w
	case week:
		q.Week = &w
	}
}

func (q PoolQuota) stamped(at time.Time) PoolQuota {
	for _, w := range []*Window{q.FiveHour, q.Week} {
		if w != nil {
			w.At = at
		}
	}
	q.At = at
	return q
}

// showing is q with the windows of from, the one a hit limit q names by its reset at 0.
func (q PoolQuota) showing(from PoolQuota) PoolQuota {
	out := func(w *Window) *Window {
		if w == nil || !q.hit() || q.ResetUnknown || w.ResetAt == nil || q.ResetAt.Sub(*w.ResetAt).Abs() > time.Minute {
			return w
		}
		changedAt := w.At
		if !w.ChangedAt.IsZero() {
			changedAt = w.ChangedAt
		}
		if !q.At.After(changedAt) {
			return w
		}
		return &Window{ResetAt: w.ResetAt, At: q.At, Source: q.Source}
	}
	q.FiveHour, q.Week = out(from.FiveHour), out(from.Week)
	return q
}

// ClaudeAccount is the account's key in claudeLimitsFile, so two don't mix figures: its config directory, "" for the default.
func ClaudeAccount() string {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		return ""
	}
	dir = filepath.Clean(dir)
	if home, err := os.UserHomeDir(); err == nil && dir == filepath.Join(home, ".claude") {
		return ""
	}
	return dir
}

type sessionStatus struct {
	Cost         float64   `json:"cost,omitempty"`
	CostOK       bool      `json:"cost_ok,omitempty"`
	FiveUsed     *float64  `json:"five_used,omitempty"`
	FiveResetsAt int64     `json:"five_resets_at,omitempty"`
	WeekUsed     *float64  `json:"week_used,omitempty"`
	WeekResetsAt int64     `json:"week_resets_at,omitempty"`
	At           time.Time `json:"at"`
}

type windowSignal struct {
	known   bool // st.SessionID != ""
	active  bool // costUp || windowChanged
	dropped bool // same ResetsAt and UsedPct < prev
	// since is when the session's record last changed before it took the figures of a new answer, zero without one: they are
	// newer than any read before since
	since time.Time
}

// accountWindows is one account's windows: each the newest, by its reset, any of its sessions gave.
type accountWindows struct {
	FiveHour *Window                  `json:"five_hour,omitempty"`
	Week     *Window                  `json:"week,omitempty"`
	Sessions map[string]sessionStatus `json:"sessions,omitempty"`
}

// RecordClaudeLimits keeps the account's limits of a status line's st in stateDir. Every session gives its own last
// figures, idle ones old ones: of the same reset the highest use counts unless an active session reports a drop in its
// own use, or figures surely newer than the account's, and a later reset replaces it.
func RecordClaudeLimits(stateDir string, st agent.Status, now time.Time) error {
	account, path := ClaudeAccount(), filepath.Join(stateDir, claudeLimitsFile)
	merge := func() (map[string]accountWindows, bool, error) {
		all, err := readClaudeLimits(path)
		// One that can't be parsed is started anew
		if _, unread := errors.AsType[*fs.PathError](err); unread && !errors.Is(err, fs.ErrNotExist) {
			return nil, false, err
		}
		w := all[account]
		fiveSig, weekSig, sessionChanged := recordSession(&w, st, now)
		five := newerLimit(&w.FiveHour, st.FiveHour, fiveHours, now, fiveSig)
		sevenDay := newerLimit(&w.Week, st.SevenDay, week, now, weekSig)
		if all == nil {
			all = map[string]accountWindows{}
		}
		all[account] = w
		return all, five || sevenDay || sessionChanged, nil
	}
	// Most runs change nothing: no lock, no write
	if _, changed, err := merge(); !changed {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	for began := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) || time.Since(began) > claudeLimitsWait {
			return fmt.Errorf("%s: %w", path+".lock", err)
		}
	}
	all, changed, err := merge()
	if !changed {
		return err
	}
	return writeState(path, all)
}

func recordSession(w *accountWindows, st agent.Status, now time.Time) (fiveSig, weekSig windowSignal, changed bool) {
	if st.SessionID == "" || (!st.CostOK && st.FiveHour.ResetsAt == 0 && st.SevenDay.ResetsAt == 0) {
		return windowSignal{}, windowSignal{}, false
	}
	// A reading of no current reset is none: kept, it would make the session's next one look new
	if !current(w.FiveHour, st.FiveHour, fiveHours, now) {
		st.FiveHour = agent.RateLimit{}
	}
	if !current(w.Week, st.SevenDay, week, now) {
		st.SevenDay = agent.RateLimit{}
	}
	prev, seen := w.Sessions[st.SessionID]
	costUp := st.CostOK && prev.CostOK && st.Cost > prev.Cost
	// moved is never an idle session's: its first figures may come late, with a line that lacked them before
	moved := func(l agent.RateLimit, used *float64, resetsAt int64) bool {
		return l.ResetsAt > 0 && used != nil && (l.UsedPct != *used || l.ResetsAt != resetsAt)
	}
	fiveChanged := moved(st.FiveHour, prev.FiveUsed, prev.FiveResetsAt)
	weekChanged := moved(st.SevenDay, prev.WeekUsed, prev.WeekResetsAt)
	fiveSig = windowSignal{known: true, active: costUp || fiveChanged, dropped: fiveChanged && st.FiveHour.ResetsAt == prev.FiveResetsAt && st.FiveHour.UsedPct < *prev.FiveUsed}
	weekSig = windowSignal{known: true, active: costUp || weekChanged, dropped: weekChanged && st.SevenDay.ResetsAt == prev.WeekResetsAt && st.SevenDay.UsedPct < *prev.WeekUsed}
	// An answer brings both windows, so one that changed vouches for the other
	firstAnswer := costUp && prev.FiveUsed == nil && prev.WeekUsed == nil
	if firstAnswer || fiveChanged || weekChanged {
		fiveSig.since, weekSig.since = prev.At, prev.At
	}

	cur := prev
	cur.At = now
	if st.CostOK {
		cur.Cost, cur.CostOK = st.Cost, true
	}
	if st.FiveHour.ResetsAt > 0 {
		v := st.FiveHour.UsedPct
		cur.FiveUsed = &v
		cur.FiveResetsAt = st.FiveHour.ResetsAt
	}
	if st.SevenDay.ResetsAt > 0 {
		v := st.SevenDay.UsedPct
		cur.WeekUsed = &v
		cur.WeekResetsAt = st.SevenDay.ResetsAt
	}
	if seen && sameSessionStatus(prev, cur) {
		return fiveSig, weekSig, false
	}
	if w.Sessions == nil {
		w.Sessions = map[string]sessionStatus{}
	}
	cutoff := now.Add(-week)
	for id, s := range w.Sessions {
		if s.At.Before(cutoff) {
			delete(w.Sessions, id)
		}
	}
	w.Sessions[st.SessionID] = cur
	return fiveSig, weekSig, true
}

func sameSessionStatus(a, b sessionStatus) bool {
	return a.CostOK == b.CostOK && a.Cost == b.Cost &&
		a.FiveResetsAt == b.FiveResetsAt && a.WeekResetsAt == b.WeekResetsAt &&
		sameFloatPtr(a.FiveUsed, b.FiveUsed) && sameFloatPtr(a.WeekUsed, b.WeekUsed)
}

func sameFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// current is whether l, of a window this long, is of w's reset or a later one. A reset past, or too far ahead to be true
// (it would never be replaced), says nothing.
func current(w *Window, l agent.RateLimit, length time.Duration, now time.Time) bool {
	reset := time.Unix(l.ResetsAt, 0)
	return l.ResetsAt != 0 && reset.After(now) && !reset.After(now.Add(length+time.Hour)) &&
		(w == nil || w.ResetAt == nil || !reset.Before(*w.ResetAt))
}

// newerLimit puts l, of a window this long, in *w when it says more, and reports that it did.
func newerLimit(w **Window, l agent.RateLimit, length time.Duration, now time.Time, sig windowSignal) bool {
	if !current(*w, l, length, now) {
		return false
	}
	reset := time.Unix(l.ResetsAt, 0)
	left := 100 - l.UsedPct
	var changedAt time.Time
	if old := *w; old != nil && old.ResetAt != nil {
		if reset.Equal(*old.ResetAt) {
			if sig.known && !sig.active && !sig.since.After(old.At) {
				return false
			}
			switch {
			case left < old.RemainingPct:
			case left > old.RemainingPct:
				if !sig.dropped && !sig.since.After(old.At) {
					return false
				}
			default:
				if !sig.active || !now.After(old.At) {
					return false
				}
				changedAt = old.ChangedAt
				if changedAt.IsZero() {
					changedAt = old.At
				}
			}
		}
	}
	*w = &Window{RemainingPct: left, ResetAt: &reset, At: now, ChangedAt: changedAt, Source: SourceStatusline}
	return true
}

func readClaudeLimits(path string) (map[string]accountWindows, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var all map[string]accountWindows
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return all, nil
}

// readClaudePool is the Claude pool: a recent rate_limit hit in selector.jsonl counts as 0% out;
// otherwise, active windows from claude-limits.json (written by dev statusline) supply the tightest
// remaining percentage for picks and (when fresh) pace balancing.
func readClaudePool(stateDir string, now time.Time) PoolQuota {
	all, err := readClaudeLimits(filepath.Join(stateDir, claudeLimitsFile))
	w := all[ClaudeAccount()]
	q := ClaudeQuota(stateDir, now).showing(PoolQuota{FiveHour: w.FiveHour, Week: w.Week})
	if !q.Known {
		if tight := tightestActiveWindow(w.FiveHour, w.Week, now); tight != nil {
			q.RemainingPct = tight.RemainingPct
			q.ResetAt = tight.ResetAt
			q.At = tight.At
			q.Source = tight.Source
			q.Known = true
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		q.Error = "dev's record of the status line can't be read"
	}
	return q
}

func tightestActiveWindow(fiveHour, weekly *Window, now time.Time) *Window {
	var best *Window
	for _, w := range []*Window{weekly, fiveHour} {
		if w == nil || w.Disabled || w.ResetAt == nil || !now.Before(*w.ResetAt) {
			continue
		}
		if best == nil || w.RemainingPct < best.RemainingPct {
			best = w
		}
	}
	return best
}

const (
	LimitOK      = "ok"
	LimitLow     = "low"     // at most LowPct left; for the eye only
	LimitOut     = "out"     // nothing left
	LimitReset   = "reset"   // its reset passed and no source gave a figure since
	LimitUnknown = "unknown" // no source gave one, or only one of a window not running, too long ago
	// LimitNotReported: Claude gave the other window without this one: ever, or since this one's reset
	LimitNotReported = "not_reported"
	LimitDisabled    = "disabled" // agy has it disabled and gives no figure, as while the week is out
)

// Limit is one window of a pool as the command and the page show it.
type Limit struct {
	State        string     `json:"state"`
	RemainingPct *float64   `json:"remaining_pct,omitempty"` // with ok, low and out
	ResetAt      *time.Time `json:"reset_at,omitempty"`
	At           *time.Time `json:"at,omitempty"`
	Source       string     `json:"source,omitempty"`
}

// PoolLimits is one pool's limits as the command and the page show them.
type PoolLimits struct {
	Pool string `json:"pool"`
	Name string `json:"name"`
	// Out: a window is out or dev counts the pool as out, by OutSource's word of OutAt, until OutUntil when the reset is known
	Out       bool       `json:"out"`
	OutUntil  *time.Time `json:"out_until,omitempty"`
	OutAt     time.Time  `json:"out_at,omitzero"`
	OutSource string     `json:"out_source,omitempty"`
	FiveHour  Limit      `json:"five_hour"`
	Week      Limit      `json:"week"`
	Error     string     `json:"error,omitempty"` // why its figures are old or missing
	// Fable is Claude's pool under claude_on_fable: Fable's own week, with no Meter when unknown
	Fable *Fable `json:"fable,omitempty"`
}

var poolNames = []struct{ pool, name string }{
	{"claude", "Claude"}, {"codex", "Codex"}, {"agy-gemini", "Gemini (agy)"}, {"agy-claude", "Claude/GPT (agy)"},
	{"opencode", "Gemini (OpenCode, Ultra plan)"},
}

// Limits is every pool's limits at now.
func (q *QuotaSnapshot) Limits(now time.Time) []PoolLimits {
	var all []PoolLimits
	for _, p := range poolNames {
		pq := q.Pools[p.pool]
		l := PoolLimits{Pool: p.pool, Name: p.name, FiveHour: pq.FiveHour.limit(fiveHours, now), Week: pq.Week.limit(week, now), Error: pq.Error}
		if p.pool == "claude" {
			l.FiveHour, l.Week = l.FiveHour.besides(l.Week), l.Week.besides(l.FiveHour)
		}
		if left, known := q.Remaining(p.pool, now); known && left <= 0 {
			l.Out, l.OutAt, l.OutSource = true, pq.At, pq.Source
			if !pq.ResetUnknown {
				l.OutUntil = pq.ResetAt
			}
		}
		// It is back once every window that is out has reset
		for _, w := range []Limit{l.FiveHour, l.Week} {
			if w.State != LimitOut {
				continue
			}
			if !l.Out {
				l.Out, l.OutAt, l.OutSource = true, *w.At, w.Source
			}
			if w.ResetAt != nil && (l.OutUntil == nil || w.ResetAt.After(*l.OutUntil)) {
				l.OutUntil = w.ResetAt
			}
		}
		all = append(all, l)
	}
	return all
}

// besides is l, or LimitNotReported, judged by other, the pool's other window.
func (l Limit) besides(other Limit) Limit {
	if other.RemainingPct == nil || l.RemainingPct != nil {
		return l
	}
	if l.State == LimitReset && !other.At.After(*l.ResetAt) {
		return l
	}
	return Limit{State: LimitNotReported}
}

func (w *Window) limit(length time.Duration, now time.Time) Limit {
	if w == nil {
		return Limit{State: LimitUnknown}
	}
	l := Limit{ResetAt: w.ResetAt, At: &w.At, Source: w.Source, State: LimitOK}
	if w.ResetAt != nil && !now.Before(*w.ResetAt) {
		l.State = LimitReset
		return l
	}
	if w.ResetAt == nil && now.Sub(w.At) >= length {
		l.State = LimitUnknown // it says nothing of today's window
		return l
	}
	if w.Disabled {
		l.State = LimitDisabled
		return l
	}
	l.RemainingPct = &w.RemainingPct
	switch {
	case w.RemainingPct <= 0:
		l.State = LimitOut
	case w.RemainingPct <= LowPct:
		l.State = LimitLow
	}
	return l
}
