package selector

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
)

const (
	// FableModel is the model claude_on_fable puts every Claude option on.
	FableModel       = "fable"
	claudeFableFile  = "claude-fable.json"
	fableUsageWait   = 15 * time.Second
	fableLockWait    = fableUsageWait + 2*time.Second // a little over one ask
	fableNormalTable = ": normal table"
)

// FableMeter is Fable's own weekly meter of one account, as claude's /usage gave it at At.
type FableMeter struct {
	UsedPct float64   `json:"used_pct"`
	Resets  string    `json:"resets,omitempty"` // in /usage's words
	At      time.Time `json:"at"`
	// Asked is when claude was last asked, and Error why that gave no figure ("" when it did): one that fails isn't
	// asked at every pick
	Asked time.Time `json:"asked,omitzero"`
	Error string    `json:"error,omitempty"`
}

// isFable reports whether model is Fable by any of its names (the alias, a full id).
func isFable(model string) bool {
	return strings.Contains(strings.ToLower(model), FableModel)
}

// Fable is the claude_on_fable setting at a pick; a nil one is the setting off.
type Fable struct {
	Out   bool        `json:"out"`             // Fable's week is used up or a Fable session of the account hit a limit: picks go by the normal table
	Note  string      `json:"note"`            // what the pick's reason says of it
	Meter *FableMeter `json:"meter,omitempty"` // nil when unknown: never read, or read over paceFreshTTL ago
}

// Subagent is the model a Claude worker on model gives its subagents: Fable for a Fable worker while f is on and not
// out, else "".
func (f *Fable) Subagent(model string) string {
	if f == nil || f.Out || !isFable(model) {
		return ""
	}
	return FableModel
}

// takes reports whether a pick with --model model goes through apply: none given, or Fable's own name while f is on
// and not out, which is then the pick's model and no override.
func (f *Fable) takes(model string) bool {
	return model == "" || model == FableModel && f != nil && !f.Out
}

// apply is opts with their Claude options on Fable (one without an effort on low, a repeated one left out), and the
// note for the pick's reason: opts as they are when f is off or out, or models doesn't allow Fable.
func (f *Fable) apply(opts []Option, models map[string][]string) ([]Option, string) {
	isClaude := func(o Option) bool { return o.Agent == agent.Claude }
	if f == nil || !slices.ContainsFunc(opts, isClaude) {
		return opts, ""
	}
	if f.Out {
		return opts, f.Note
	}
	if !ModelAllowed(models, agent.Claude, FableModel) {
		return opts, "fable is not on the allowed models list" + fableNormalTable
	}
	var out []Option
	for _, o := range opts {
		if isClaude(o) {
			o.Model, o.Effort = FableModel, cmp.Or(o.Effort, "low")
			if slices.Contains(out, o) {
				continue
			}
		}
		out = append(out, o)
	}
	return out, f.Note
}

// fableUsage asks claude for its /usage text: a local command that asks no model. Tests replace it.
var fableUsage = func(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, fableUsageWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, agent.Claude, "-p", "/usage", "--output-format", "json")
	// No dev, tmux or session marker: its hooks must not take it for the caller's session
	for _, k := range []string{"HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "LANG", "LC_ALL", "SHELL", "CLAUDE_CONFIG_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Dir, cmd.WaitDelay = os.TempDir(), time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", cmp.Or(ctx.Err(), err)
	}
	var r struct {
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
	}
	if err := json.Unmarshal(out, &r); err != nil || r.IsError {
		return "", errors.New("it gave no usage text")
	}
	return r.Result, nil
}

var fableUsageLine = regexp.MustCompile(`(?m)^\s*Current week \(Fable\):\s*(\d+(?:\.\d+)?)% used(?: · resets ([^\r\n]+?))?\s*$`)

// parseFableUsage is the Fable week of /usage's text; ok is false for a text without one.
func parseFableUsage(text string) (used float64, resets string, ok bool) {
	m := fableUsageLine.FindStringSubmatch(text)
	if m == nil {
		return 0, "", false
	}
	used, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, "", false
	}
	return math.Min(used, 100), strings.TrimSpace(m[2]), true
}

func readFableMeters(path string) map[string]FableMeter {
	var all map[string]FableMeter
	if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &all) != nil {
		return nil // one that can't be parsed is started anew
	}
	return all
}

// ReadFable is the claude_on_fable state at now by the account's meter kept in stateDir. With refresh, claude is asked
// again when it was last asked over quotaCacheTTL ago, or before a limit hit of a Fable session of the account. With no
// figure of the last paceFreshTTL, Fable stays on with the meter unknown and the note saying why: no figure is ever
// made up.
func ReadFable(ctx context.Context, stateDir string, now time.Time, refresh bool) *Fable {
	path, account := filepath.Join(stateDir, claudeFableFile), ClaudeAccount()
	hit := latestFableHit(stateDir, account)
	due := func(m FableMeter) bool {
		age := now.Sub(m.Asked)
		return m.Asked.IsZero() || age > quotaCacheTTL || age < -time.Minute || hit.After(m.Asked)
	}
	m, warn := readFableMeters(path)[account], ""
	if refresh && due(m) {
		// One pick asks at a time, and the next reads what it kept: a failed ask never replaces a newer figure
		unlock, lockErr := lockFable(ctx, path)
		if lockErr != nil && ctx.Err() == nil {
			warn = "; " + claudeFableFile + ".lock can't be taken (" + lockErr.Error() + "), so the figure asked now isn't kept"
		}
		defer unlock()
		all := readFableMeters(path)
		m = all[account]
		// A cancelled pick keeps no "just asked": the next one asks
		if !due(m) || ctx.Err() != nil {
			return fableAt(m, hit, now, warn)
		}
		kept := m
		m.Asked, m.Error = now, ""
		text, err := fableUsage(ctx)
		used, resets, ok := parseFableUsage(text)
		switch {
		case err != nil:
			m.Error = "claude /usage: " + err.Error()
		case !ok:
			m.Error = "claude /usage names no Fable week"
		default:
			m.UsedPct, m.Resets, m.At = used, resets, now
		}
		if ctx.Err() != nil {
			return fableAt(kept, hit, now, warn)
		}
		if lockErr != nil {
			// all may be older than what the lock's holder saves: writing it would put back another account's figure
			return fableAt(m, hit, now, warn)
		}
		if all == nil {
			all = map[string]FableMeter{}
		}
		all[account] = m
		if writeState(path, all) != nil {
			warn += "; " + claudeFableFile + " can't be written, so claude is asked at every pick"
		}
	}
	return fableAt(m, hit, now, warn)
}

// lockFable takes the lock of the meters file at path until unlock is called, waiting for a pick that asks claude at
// most fableLockWait or until ctx is done. One that can't be taken is an error and locks nothing: the pick still goes on.
func lockFable(ctx context.Context, path string) (unlock func(), err error) {
	unlock = func() {}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return unlock, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return unlock, err
	}
	for began := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return func() { _ = lock.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) || time.Since(began) > fableLockWait {
			return unlock, errors.Join(err, lock.Close())
		}
		if ctx.Err() != nil {
			return unlock, errors.Join(ctx.Err(), lock.Close())
		}
	}
}

// fableAt is the state at now by the account's meter m and its last limit hit; warn, what went wrong keeping m, ends
// the note.
func fableAt(m FableMeter, hit, now time.Time, warn string) *Fable {
	f := &Fable{}
	if age := now.Sub(m.At); !m.At.IsZero() && age <= paceFreshTTL && age >= -time.Minute {
		f.Meter = &m
	}
	switch since := now.Sub(hit); {
	case f.Meter != nil && m.UsedPct >= 100:
		f.Out, f.Note = true, "Fable week 100% used"+fableNormalTable
	case !hit.IsZero() && since >= 0 && since < claudeRateWindow:
		f.Out, f.Note = true, "Fable limit hit"+fableNormalTable
	case f.Meter != nil:
		f.Note = fmt.Sprintf("Claude on Fable, its week %.0f%% used", math.Floor(m.UsedPct))
	default:
		f.Note = "Claude on Fable, its week unknown"
	}
	if f.Meter == nil && m.Error != "" {
		f.Note += " (" + m.Error + ")"
	}
	f.Note += warn
	return f
}

// ConfiguredFable is ReadFable in dev's state directory when cfg sets claude_on_fable, else nil.
func ConfiguredFable(ctx context.Context, cfg config.SelectorConfig, now time.Time, refresh bool) (*Fable, error) {
	if !cfg.ClaudeOnFable {
		return nil, nil
	}
	dir, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	return ReadFable(ctx, dir, now, refresh), nil
}

// latestFableHit is when a Claude session of account that dev started on Fable last hit a limit, by selector.jsonl's
// tail; zero for none.
func latestFableHit(stateDir, account string) time.Time {
	return latestRateLimitEntry(stateDir, func(e Entry) bool {
		return cmp.Or(e.Agent, agent.Claude) == agent.Claude && isFable(e.Model) && e.Account == account
	}).Time
}
