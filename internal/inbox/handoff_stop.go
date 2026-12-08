package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// Auto-fallback thresholds enforced by dev in code:
// if at least FalseStartWindowThreshold (3) of the last FalseStartWindow (20) no-card handoffs are stopped as false
// starts, or FalseStartConsecutiveMax (2) consecutive no-card handoffs are false starts, dev automatically disables
// selective card-skipping and requires hand-on cards (--approval <id>) for all work sends.
const (
	FalseStartWindow          = 20
	FalseStartWindowThreshold = 3
	FalseStartConsecutiveMax  = 2
	FalseStart7dWindow        = 7 * 24 * time.Hour
)

// HandOnPolicy is the server's persisted card-requirement state (manual or auto-fallback).
type HandOnPolicy struct {
	RequireCards bool   `json:"require_cards"`
	Reason       string `json:"reason,omitempty"`
	UpdatedAt    int64  `json:"updated_at,omitempty"`
	UpdatedBy    string `json:"updated_by,omitempty"` // "auto" | "cli" | "page" | "chat"
	EpochID      int    `json:"epoch_id,omitempty"`   // highest H<n> when selective mode was last enabled
}

// FalseStartStats summarizes the moving 20-handoff and 7-day false-start windows alongside the current policy.
type FalseStartStats struct {
	RequireCards      bool   `json:"require_cards"`
	Reason            string `json:"reason,omitempty"`
	WindowTotal       int    `json:"window_total"`
	WindowFalseStarts int    `json:"window_false_starts"`
	ConsecutiveFalse  int    `json:"consecutive_false_starts"`
	Last7dTotal       int    `json:"last_7d_total"`
	Last7dFalseStarts int    `json:"last_7d_false_starts"`
}

// StopResult describes the outcome of stopping a no-card handoff.
type StopResult struct {
	Handoff        Handoff      `json:"handoff"`
	AlreadyStopped bool         `json:"already_stopped,omitempty"`
	Interrupted    []string     `json:"interrupted,omitempty"`
	NoteSent       bool         `json:"note_sent,omitempty"`
	AutoFallback   bool         `json:"auto_fallback,omitempty"`
	Policy         HandOnPolicy `json:"policy"`
	Message        string       `json:"message"`
}

var stopCmdRe = regexp.MustCompile(`(?i)^/stop(?:\s+#?h?(\d+))?$`)

// ParseStopCommand parses an explicit /stop or /stop <id> command.
//
// Stop safety (m1910): words like "stop", "anuluj", or "cofnij" appearing alone or inside an ordinary sentence MUST
// NEVER match and stop another running task. Only an exact "/stop" or "/stop <id>" (e.g. "/stop H42", "/stop #H42",
// "/stop 42") with no trailing words matches.
func ParseStopCommand(text string) (id string, ok bool) {
	m := stopCmdRe.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return "", false
	}
	if m[1] == "" {
		return "", true
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return "", false
	}
	return fmt.Sprintf("H%d", n), true
}

// NormalizeHandoffID normalizes "42", "h42", "H42", or "#H42" to "H42"; returns "" for invalid input.
func NormalizeHandoffID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "#")
	if len(s) > 0 && (s[0] == 'h' || s[0] == 'H') {
		s = s[1:]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return ""
	}
	return fmt.Sprintf("H%d", n)
}

// FormatNoCardNotice formats the one-line chat notice for a no-card work handoff.
func FormatNoCardNotice(h Handoff) string {
	return fmt.Sprintf("[przekazano #%s → %s: %s · zatrzymaj: /stop %s lub przycisk „Zatrzymaj”]", h.ID, h.Boss, h.Line, h.ID)
}

func (s Handoffs) policyPath() string {
	return strings.TrimSuffix(s.path, ".json") + ".policy.json"
}

func (s Handoffs) readPolicy() (HandOnPolicy, error) {
	var p HandOnPolicy
	data, err := os.ReadFile(s.policyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("handoffs policy %s: %w", s.policyPath(), err)
	}
	return p, nil
}

// Policy returns the current hand-on card policy.
func (s Handoffs) Policy() (HandOnPolicy, error) {
	lock, err := lockPath(s.policyPath())
	if err != nil {
		return HandOnPolicy{}, err
	}
	defer func() { _ = lock.Close() }()
	return s.readPolicy()
}

// SetRequireCards switches mandatory hand-on cards on (require=true) or re-enables selective skipping (require=false).
// Re-enabling advances EpochID past existing handoffs so prior false starts do not immediately re-trip auto-fallback.
func (s Handoffs) SetRequireCards(require bool, reason, by string, now time.Time) (HandOnPolicy, error) {
	hLock, err := lockPath(s.path)
	if err != nil {
		return HandOnPolicy{}, err
	}
	defer func() { _ = hLock.Close() }()
	pLock, err := lockPath(s.policyPath())
	if err != nil {
		return HandOnPolicy{}, err
	}
	defer func() { _ = pLock.Close() }()
	all, err := s.read()
	if err != nil {
		return HandOnPolicy{}, err
	}
	p, err := s.readPolicy()
	if err != nil {
		return HandOnPolicy{}, err
	}
	p.RequireCards = require
	p.Reason = strings.TrimSpace(reason)
	if p.Reason == "" {
		if require {
			p.Reason = "manual"
		}
	}
	p.UpdatedAt = now.Unix()
	p.UpdatedBy = by
	if !require {
		p.EpochID = maxHandoffNum(all)
	}
	if err := writeJSON(s.policyPath(), p); err != nil {
		return HandOnPolicy{}, err
	}
	return p, nil
}

// Stats returns false-start window statistics and the current policy.
func (s Handoffs) Stats(now time.Time) (FalseStartStats, error) {
	hLock, err := lockPath(s.path)
	if err != nil {
		return FalseStartStats{}, err
	}
	defer func() { _ = hLock.Close() }()
	pLock, err := lockPath(s.policyPath())
	if err != nil {
		return FalseStartStats{}, err
	}
	defer func() { _ = pLock.Close() }()
	all, err := s.read()
	if err != nil {
		return FalseStartStats{}, err
	}
	p, err := s.readPolicy()
	if err != nil {
		return FalseStartStats{}, err
	}
	return computeFalseStartStats(all, p, now), nil
}

func computeFalseStartStats(all []Handoff, p HandOnPolicy, now time.Time) FalseStartStats {
	st := FalseStartStats{
		RequireCards: p.RequireCards,
		Reason:       p.Reason,
	}
	cutoff7d := now.Add(-FalseStart7dWindow).Unix()
	var sinceEpoch []Handoff
	for _, h := range all {
		if !h.IsNoCardWork() {
			continue
		}
		if h.At >= cutoff7d {
			st.Last7dTotal++
			if h.FalseStart {
				st.Last7dFalseStarts++
			}
		}
		if p.EpochID == 0 || parseHandoffNum(h.ID) > p.EpochID {
			sinceEpoch = append(sinceEpoch, h)
		}
	}
	if len(sinceEpoch) > FalseStartWindow {
		sinceEpoch = sinceEpoch[len(sinceEpoch)-FalseStartWindow:]
	}
	st.WindowTotal = len(sinceEpoch)
	for _, h := range sinceEpoch {
		if h.FalseStart {
			st.WindowFalseStarts++
		}
	}
	for i := len(sinceEpoch) - 1; i >= 0; i-- {
		if !sinceEpoch[i].FalseStart {
			break
		}
		st.ConsecutiveFalse++
	}
	return st
}

// RecentNoCard returns up to limit most recent no-card work handoffs, newest first.
func (s Handoffs) RecentNoCard(limit int) ([]Handoff, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return nil, err
	}
	var out []Handoff
	for i := len(all) - 1; i >= 0; i-- {
		if !all[i].IsNoCardWork() {
			continue
		}
		out = append(out, all[i])
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// MarkFalseStart marks the named no-card handoff (or the latest unstopped one when id == "") as false_start and
// triggers auto-fallback to mandatory hand-on cards if the 3/20 or 2-consecutive threshold is reached.
func (s Handoffs) MarkFalseStart(id, by string, now time.Time) (h Handoff, alreadyStopped bool, autoFallback bool, policy HandOnPolicy, err error) {
	wantID := ""
	if strings.TrimSpace(id) != "" {
		wantID = NormalizeHandoffID(id)
		if wantID == "" {
			return Handoff{}, false, false, HandOnPolicy{}, fmt.Errorf("invalid handoff id %q (expected H<n>)", id)
		}
	}
	hLock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, false, false, HandOnPolicy{}, err
	}
	defer func() { _ = hLock.Close() }()
	pLock, err := lockPath(s.policyPath())
	if err != nil {
		return Handoff{}, false, false, HandOnPolicy{}, err
	}
	defer func() { _ = pLock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, false, false, HandOnPolicy{}, err
	}
	policy, err = s.readPolicy()
	if err != nil {
		return Handoff{}, false, false, HandOnPolicy{}, err
	}

	idx := -1
	for i := len(all) - 1; i >= 0; i-- {
		if !all[i].IsNoCardWork() {
			continue
		}
		if wantID != "" {
			if strings.EqualFold(all[i].ID, wantID) {
				idx = i
				break
			}
			continue
		}
		if !all[i].FalseStart {
			idx = i
			break
		}
	}
	if idx < 0 {
		if wantID != "" {
			return Handoff{}, false, false, policy, fmt.Errorf("handoff #%s not found", wantID)
		}
		return Handoff{}, false, false, policy, errors.New("no active no-card handoff to stop")
	}
	if all[idx].FalseStart {
		return all[idx], true, false, policy, nil
	}
	all[idx].FalseStart = true
	all[idx].StoppedAt = now.Unix()
	all[idx].StoppedBy = by
	if err := writeJSON(s.path, all); err != nil {
		return Handoff{}, false, false, policy, err
	}
	stats := computeFalseStartStats(all, policy, now)
	if !policy.RequireCards {
		switch {
		case stats.ConsecutiveFalse >= FalseStartConsecutiveMax:
			policy.RequireCards = true
			policy.Reason = fmt.Sprintf("auto-fallback: %d consecutive false starts", stats.ConsecutiveFalse)
			policy.UpdatedAt = now.Unix()
			policy.UpdatedBy = "auto"
			autoFallback = true
		case stats.WindowFalseStarts >= FalseStartWindowThreshold:
			policy.RequireCards = true
			policy.Reason = fmt.Sprintf("auto-fallback: %d/%d false starts in last %d", stats.WindowFalseStarts, stats.WindowTotal, FalseStartWindow)
			policy.UpdatedAt = now.Unix()
			policy.UpdatedBy = "auto"
			autoFallback = true
		}
		if autoFallback {
			if err := writeJSON(s.policyPath(), policy); err != nil {
				return all[idx], false, false, policy, err
			}
		}
	}
	return all[idx], false, autoFallback, policy, nil
}

// StopHandoff stops a misunderstood no-card handoff in one move:
//  1. Marks the handoff as false_start in handoffs (and checks auto-fallback 3/20 or 2 consecutive).
//  2. Sends an immediate interrupt (Escape) to the target boss and any active workers started by it
//     (only when the boss's live tmux session matches the recorded session, avoiding unrelated restarts).
//  3. Queues a stop note in the boss's inbox telling it to pause/revert local unpushed changes without touching main.
func StopHandoff(c *tmux.Client, socket, id, by string, now time.Time) (StopResult, error) {
	store, err := OpenHandoffs(socket)
	if err != nil {
		return StopResult{}, err
	}
	h, already, fallback, policy, err := store.MarkFalseStart(id, by, now)
	if err != nil {
		return StopResult{}, err
	}
	res := StopResult{
		Handoff:        h,
		AlreadyStopped: already,
		AutoFallback:   fallback,
		Policy:         policy,
	}
	if already {
		res.Message = fmt.Sprintf("Handoff #%s (%s) was already stopped.", h.ID, h.Boss)
		return res, nil
	}

	if c != nil && h.Boss != "" {
		if bossAgent, rerr := control.Resolve(c, h.Boss); rerr == nil {
			sameSession := true
			if h.Session != "" {
				if cur, serr := c.Run("display-message", "-p", "-t", tmux.SessionTarget(h.Boss), "#{session_id}-#{session_created}"); serr == nil {
					sameSession = strings.TrimSpace(cur) == h.Session
				}
			}
			if sameSession {
				if agents, lerr := control.List(c); lerr == nil {
					if kids, kerr := control.StartedBy(c, agents, bossAgent.Pane); kerr == nil {
						for _, w := range kids {
							if w.Pane != bossAgent.Pane && (w.State == agent.Working || w.State == "") {
								if control.SendKeys(c, w.Pane, []string{"esc"}) == nil {
									res.Interrupted = append(res.Interrupted, w.Session)
								}
							}
						}
					}
				}
				if control.SendKeys(c, bossAgent.Pane, []string{"esc"}) == nil {
					res.Interrupted = append(res.Interrupted, h.Boss)
				}
				if b, berr := Recipient(c, h.Boss); berr == nil {
					stopText := fmt.Sprintf("[dev stop #%s] User stopped the no-card handoff %q. Stop work on it immediately and leave any uncommitted or unpushed local branch/worktree paused without touching main.", h.ID, h.Line)
					if _, aerr := b.Box.Add(Note{
						Key:    "stop:" + h.ID,
						Kind:   Message,
						Worker: Manager,
						Text:   stopText,
						At:     now.Unix(),
					}, now); aerr == nil {
						res.NoteSent = true
					}
				}
			}
		}
	}

	msg := fmt.Sprintf("Zatrzymano #%s (%s: %s).", h.ID, h.Boss, h.Line)
	if len(res.Interrupted) > 0 {
		msg += " Przerwano: " + strings.Join(res.Interrupted, ", ") + "."
	}
	if fallback {
		msg += fmt.Sprintf(" Auto-powrót do kart hand-on (%s).", policy.Reason)
	}
	res.Message = msg
	return res, nil
}
