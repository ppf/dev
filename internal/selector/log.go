package selector

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ppf/dev/internal/config"
)

// Entry is one line of the selector log ($XDG_STATE_HOME/dev/selector.jsonl), for the daily analysis to judge the
// table by: a worker's start, takeover (--from), close, or rate limit.
type Entry struct {
	Time    time.Time `json:"time"`
	Event   string    `json:"event"` // start, takeover, close, rate_limit
	Session string    `json:"session"`
	Project string    `json:"project,omitempty"`
	// Kind is a start's or takeover's --kind, "none" without one
	Kind       string          `json:"kind,omitempty"`
	Change     string          `json:"change,omitempty"`
	Area       string          `json:"area,omitempty"`
	Agent      string          `json:"agent,omitempty"`
	Model      string          `json:"model,omitempty"`
	Effort     string          `json:"effort,omitempty"`
	Pick       *Option         `json:"pick,omitempty"` // with --kind, the table's pick
	Rule       string          `json:"rule,omitempty"`
	PickReason string          `json:"pick_reason,omitempty"`
	Pools      []PoolState     `json:"pools,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Override   string          `json:"override,omitempty"`
	Skipped    []SkippedOption `json:"skipped,omitempty"`
	QuotaNote  string          `json:"quota_note,omitempty"`
	ResetAt    *time.Time      `json:"reset_at,omitempty"`
	Item       int             `json:"item,omitempty"`
	// Account is a Claude rate_limit's account (ClaudeAccount), "" for the default one
	Account string `json:"account,omitempty"`
	// Reused is a start that found the session running and started nothing
	Reused bool `json:"reused,omitempty"`
	// Delivered is a close's: its HEAD found in the default branch or an open or merged PR; false for --local and a
	// --from takeover's close, which don't check it; left out for a close by the sidebar, the board or the agent's exit
	Delivered *bool `json:"delivered,omitempty"`
	// Cost is a Claude close's estimated USD (control.Agent.CostUSD), of its last conversation; left out when unknown
	Cost *float64 `json:"cost_usd,omitempty"`
	// Lost is how many commits on no remote a --local --force close lost
	Lost int `json:"lost,omitempty"`
	// PR is the PR/MR a plain close found the worker's HEAD in; left out when the HEAD is in the default branch, and
	// for a close that doesn't look it up (--local, a takeover's, the sidebar's)
	PR int `json:"pr,omitempty"`
	// Why is a takeover's --why (Whys); left out when the coordinator gave none
	Why string `json:"why,omitempty"`
	// Rounds and NotFixed are a close's review rounds and findings left, from the worker's final note (ReviewFields);
	// both left out, never zero, when the note has no such line or the close found no note
	Rounds   *int `json:"rounds,omitempty"`
	NotFixed *int `json:"not_fixed,omitempty"`
}

// Whys are the values of dev agent start --from's --why: the old worker hit its limit, got stuck, delivered wrong
// work, or anything else.
var Whys = []string{"limit", "stuck", "wrong", "other"}

// Log appends e, stamped now when it has no time, to the selector log.
func Log(e Entry) error {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	dir, err := config.StateDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "selector.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}
