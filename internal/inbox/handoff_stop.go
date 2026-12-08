package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// Auto-fallback thresholds enforced by dev in code:
// if at least FalseStartWindowThreshold (3) of the last FalseStartWindow (20) no-card handoffs are stopped as false
// starts, or FalseStartConsecutiveMax (2) adjacent no-card handoffs in that window are false starts, dev automatically
// disables selective card-skipping and requires hand-on cards (--approval <id>) for all work sends.
const (
	FalseStartWindow          = 20
	FalseStartWindowThreshold = 3
	FalseStartConsecutiveMax  = 2
	FalseStart7dWindow        = 7 * 24 * time.Hour

	stopRequestPruneAge = 7 * 24 * time.Hour
)

// Cancellation lifecycle states tracked on Handoff.CancelState and StopResult.CancelState.
const (
	CancelRequested  = "requested"  // stop recorded; live cancellation pending or failed (retryable)
	CancelConfirmed  = "confirmed"  // queued message removed or confirmed active work interrupted + stop note sent
	CancelInactive   = "inactive"   // target boss/session/turn is no longer active on this handoff
	CancelUnverified = "unverified" // live session/turn identity could not be verified; nothing interrupted
)

// ErrStopConflict is returned when a request_id is reused for a different explicit handoff ID.
var ErrStopConflict = errors.New("stop request_id already used for a different handoff")

// ErrStopDelivery is wrapped around live cancellation failures (RemoveNote, Escape, or stop note delivery)
// when CancelState remains "requested" so callers can surface the error and retry safely.
var ErrStopDelivery = errors.New("handoff stop recorded as false_start, but live cancellation failed")

// Test seams for live tmux cancellation.
var (
	stopSendKeys   = control.SendKeys
	stopResolve    = control.Resolve
	stopList       = control.List
	stopStartedBy  = control.StartedBy
	stopReadStatus = control.ReadStatus
	stopRecipient  = Recipient
)

// HandOnPolicy is the server's persisted card-requirement state (manual or auto-fallback).
type HandOnPolicy struct {
	RequireCards bool   `json:"require_cards"`
	Reason       string `json:"reason,omitempty"`
	UpdatedAt    int64  `json:"updated_at,omitempty"`
	UpdatedBy    string `json:"updated_by,omitempty"` // "auto" | "cli" | "page" | "chat"
	EpochID      int    `json:"epoch_id,omitempty"`   // highest H<n> when selective mode was last enabled
}

// FalseStartStats summarizes the moving 20-handoff and 7-day false-start windows alongside the effective policy.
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
	Handoff         Handoff      `json:"handoff"`
	AlreadyStopped  bool         `json:"already_stopped,omitempty"`
	CancelState     string       `json:"cancel_state,omitempty"`
	CancelledQueued bool         `json:"cancelled_queued,omitempty"`
	Interrupted     []string     `json:"interrupted,omitempty"`
	NoteSent        bool         `json:"note_sent,omitempty"`
	AutoFallback    bool         `json:"auto_fallback,omitempty"`
	Policy          HandOnPolicy `json:"policy"`
	Message         string       `json:"message"`
}

type stopRequestRecord struct {
	RequestID string `json:"request_id"`
	TargetID  string `json:"target_id"`
	By        string `json:"by,omitempty"`
	At        int64  `json:"at"`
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

func (s Handoffs) stopsPath() string {
	return strings.TrimSuffix(s.path, ".json") + ".stops.json"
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

func (s Handoffs) readStopRequests() ([]stopRequestRecord, error) {
	all := []stopRequestRecord{}
	data, err := os.ReadFile(s.stopsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("handoffs stops %s: %w", s.stopsPath(), err)
	}
	return all, nil
}

// Policy returns the effective hand-on card policy, deriving auto-fallback from the durable handoffs record even if
// policy.json could not be written at the threshold.
func (s Handoffs) Policy() (HandOnPolicy, error) {
	p, _, err := s.EffectivePolicy(time.Now())
	return p, err
}

// EffectivePolicy returns the effective card-requirement policy and false-start statistics derived atomically from
// handoffs.json and policy.json. Even if writing policy.json failed at the auto-fallback threshold, RequireCards stays
// true until selective mode is explicitly re-enabled via SetRequireCards(false, ...).
func (s Handoffs) EffectivePolicy(now time.Time) (HandOnPolicy, FalseStartStats, error) {
	hLock, err := lockPath(s.path)
	if err != nil {
		return HandOnPolicy{}, FalseStartStats{}, err
	}
	defer func() { _ = hLock.Close() }()
	pLock, err := lockPath(s.policyPath())
	if err != nil {
		return HandOnPolicy{}, FalseStartStats{}, err
	}
	defer func() { _ = pLock.Close() }()
	all, err := s.read()
	if err != nil {
		return HandOnPolicy{}, FalseStartStats{}, err
	}
	p, err := s.readPolicy()
	if err != nil {
		return HandOnPolicy{}, FalseStartStats{}, err
	}
	eff, stats, _ := deriveEffectivePolicy(all, p, now)
	return eff, stats, nil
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
	if p.Reason == "" && require {
		p.Reason = "manual"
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

// Stats returns false-start window statistics and the effective policy.
func (s Handoffs) Stats(now time.Time) (FalseStartStats, error) {
	_, stats, err := s.EffectivePolicy(now)
	return stats, err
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
	curRun, maxRun := 0, 0
	for _, h := range sinceEpoch {
		if h.FalseStart {
			st.WindowFalseStarts++
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	st.ConsecutiveFalse = maxRun
	return st
}

// deriveEffectivePolicy combines persisted policy.json with the durable false-start history in handoffs.json.
// tripped reports whether auto-fallback was triggered by the durable history while p.RequireCards was still false.
func deriveEffectivePolicy(all []Handoff, p HandOnPolicy, now time.Time) (HandOnPolicy, FalseStartStats, bool) {
	stats := computeFalseStartStats(all, p, now)
	tripped := false
	if !p.RequireCards {
		switch {
		case stats.ConsecutiveFalse >= FalseStartConsecutiveMax:
			p.RequireCards = true
			p.Reason = fmt.Sprintf("auto-fallback: %d consecutive false starts", stats.ConsecutiveFalse)
			p.UpdatedAt = now.Unix()
			p.UpdatedBy = "auto"
			tripped = true
		case stats.WindowFalseStarts >= FalseStartWindowThreshold:
			p.RequireCards = true
			p.Reason = fmt.Sprintf("auto-fallback: %d/%d false starts in last %d", stats.WindowFalseStarts, stats.WindowTotal, FalseStartWindow)
			p.UpdatedAt = now.Unix()
			p.UpdatedBy = "auto"
			tripped = true
		}
	}
	stats.RequireCards = p.RequireCards
	stats.Reason = p.Reason
	return p, stats, tripped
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

// MarkFalseStart marks the named no-card handoff (or the latest unstopped/pending-cancel one when id == "") as
// false_start with CancelState="requested" and returns the effective policy (deriving auto-fallback durably even if
// policy.json cannot be written).
func (s Handoffs) MarkFalseStart(id, by string, now time.Time) (h Handoff, alreadyStopped bool, autoFallback bool, policy HandOnPolicy, err error) {
	h, _, alreadyStopped, autoFallback, policy, err = s.beginStop("", id, by, now)
	return h, alreadyStopped, autoFallback, policy, err
}

// beginStop atomically resolves the target handoff (honoring requestID idempotency when non-empty), records
// FalseStart=true + CancelState=CancelRequested in handoffs.json, persists requestID -> targetID in stops.json,
// and derives/best-effort persists auto-fallback policy.
func (s Handoffs) beginStop(requestID, id, by string, now time.Time) (target Handoff, all []Handoff, alreadyDone bool, autoFallback bool, policy HandOnPolicy, err error) {
	requestID = strings.TrimSpace(requestID)
	wantID := ""
	if strings.TrimSpace(id) != "" {
		wantID = NormalizeHandoffID(id)
		if wantID == "" {
			return Handoff{}, nil, false, false, HandOnPolicy{}, fmt.Errorf("invalid handoff id %q (expected H<n>)", id)
		}
	}

	hLock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, nil, false, false, HandOnPolicy{}, err
	}
	defer func() { _ = hLock.Close() }()
	pLock, err := lockPath(s.policyPath())
	if err != nil {
		return Handoff{}, nil, false, false, HandOnPolicy{}, err
	}
	defer func() { _ = pLock.Close() }()
	sLock, err := lockPath(s.stopsPath())
	if err != nil {
		return Handoff{}, nil, false, false, HandOnPolicy{}, err
	}
	defer func() { _ = sLock.Close() }()

	all, err = s.read()
	if err != nil {
		return Handoff{}, nil, false, false, HandOnPolicy{}, err
	}
	persistedPolicy, err := s.readPolicy()
	if err != nil {
		// Policy cache corruption/unreadable should not block stopping; fall back to zero policy and derive from handoffs.
		persistedPolicy = HandOnPolicy{}
	}
	stops, err := s.readStopRequests()
	if err != nil {
		return Handoff{}, nil, false, false, HandOnPolicy{}, err
	}

	// Idempotent request lookup: if this requestID already resolved a target, always reuse that exact targetID.
	existingReq := false
	if requestID != "" {
		if ri := slices.IndexFunc(stops, func(r stopRequestRecord) bool { return r.RequestID == requestID }); ri >= 0 {
			existingReq = true
			recordedID := stops[ri].TargetID
			if wantID != "" && !strings.EqualFold(wantID, recordedID) {
				return Handoff{}, nil, false, false, persistedPolicy, fmt.Errorf("%w (%s vs %s)", ErrStopConflict, recordedID, wantID)
			}
			wantID = recordedID
		}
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
		if !all[i].FalseStart || all[i].CancelState == CancelRequested {
			idx = i
			break
		}
	}
	if idx < 0 {
		eff, _, _ := deriveEffectivePolicy(all, persistedPolicy, now)
		if wantID != "" {
			return Handoff{}, nil, false, false, eff, fmt.Errorf("handoff #%s not found", wantID)
		}
		return Handoff{}, nil, false, false, eff, errors.New("no active no-card handoff to stop")
	}

	wasAlreadyFalse := all[idx].FalseStart
	if wasAlreadyFalse && all[idx].CancelState != CancelRequested {
		eff, _, _ := deriveEffectivePolicy(all, persistedPolicy, now)
		return all[idx], all, true, false, eff, nil
	}

	if !wasAlreadyFalse {
		all[idx].FalseStart = true
		all[idx].CancelState = CancelRequested
		all[idx].StoppedAt = now.Unix()
		all[idx].StoppedBy = by
		if err := writeJSON(s.path, all); err != nil {
			return Handoff{}, nil, false, false, persistedPolicy, err
		}
	}

	if requestID != "" && !existingReq {
		cutoff := now.Add(-stopRequestPruneAge).Unix()
		kept := make([]stopRequestRecord, 0, len(stops)+1)
		for _, r := range stops {
			if r.At >= cutoff {
				kept = append(kept, r)
			}
		}
		kept = append(kept, stopRequestRecord{
			RequestID: requestID,
			TargetID:  all[idx].ID,
			By:        by,
			At:        now.Unix(),
		})
		if err := writeJSON(s.stopsPath(), kept); err != nil {
			return all[idx], all, false, false, persistedPolicy, err
		}
	}

	effPolicy, _, tripped := deriveEffectivePolicy(all, persistedPolicy, now)
	if tripped {
		autoFallback = true
		// Best-effort persist policy.json; EffectivePolicy still enforces RequireCards=true from handoffs.json even if
		// this cache write fails, and we never skip live cancellation because of a policy cache write error.
		_ = writeJSON(s.policyPath(), effPolicy)
	}
	return all[idx], all, false, autoFallback, effPolicy, nil
}

func (s Handoffs) setCancelState(id, state string) (Handoff, error) {
	hLock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, err
	}
	defer func() { _ = hLock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, err
	}
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].IsNoCardWork() && strings.EqualFold(all[i].ID, id) {
			all[i].CancelState = state
			if err := writeJSON(s.path, all); err != nil {
				return all[i], err
			}
			return all[i], nil
		}
	}
	return Handoff{}, nil
}

// StopHandoff stops a misunderstood no-card handoff without an external idempotency request ID.
func StopHandoff(c *tmux.Client, socket, id, by string, now time.Time) (StopResult, error) {
	return StopHandoffWithRequestID(c, socket, "", id, by, now)
}

// StopHandoffWithRequestID stops a misunderstood no-card handoff safely and idempotently:
//  1. Resolves the target (honoring requestID so retrying bare /stop never stops a second handoff), records
//     FalseStart=true with CancelState="requested", and derives auto-fallback durably from handoffs.json.
//  2. If the handoff was delivered as a queued inbox message and is still pending in that session's inbox,
//     removes the queued note directly (CancelState="confirmed", no Escape needed).
//  3. Otherwise verifies live tmux session, conversation, turn, and worker attribution (failing closed on missing
//     or unreadable session/state) before sending Escape and queuing a stop note. Unrelated newer work, idle bosses,
//     pre-existing workers, and unknown-state workers are never interrupted.
//  4. Transitions CancelState to "confirmed", "inactive", or "unverified" once finished; if Escape/note/remove fails,
//     leaves CancelState="requested" and returns an error wrapping ErrStopDelivery so retries can complete cancellation
//     without double-counting false starts.
func StopHandoffWithRequestID(c *tmux.Client, socket, requestID, id, by string, now time.Time) (StopResult, error) {
	store, err := OpenHandoffs(socket)
	if err != nil {
		return StopResult{}, err
	}
	h, all, alreadyDone, fallback, policy, err := store.beginStop(requestID, id, by, now)
	if err != nil {
		return StopResult{}, err
	}
	res := StopResult{
		Handoff:        h,
		AlreadyStopped: alreadyDone,
		CancelState:    h.CancelState,
		AutoFallback:   fallback,
		Policy:         policy,
	}
	if alreadyDone {
		if res.CancelState == "" {
			res.CancelState = CancelConfirmed
		}
		res.Message = fmt.Sprintf("Handoff #%s (%s) was already stopped (%s).", h.ID, h.Boss, res.CancelState)
		return res, nil
	}

	cancelState, cancelledQueued, interrupted, noteSent, cancelErr := cancelLiveHandoff(c, socket, all, h, now)
	res.CancelledQueued = cancelledQueued
	res.Interrupted = interrupted
	res.NoteSent = noteSent
	if cancelErr != nil {
		res.CancelState = CancelRequested
		res.Message = fmt.Sprintf("Zarejestrowano zatrzymanie #%s (%s), ale przerwanie nie powiodło się — ponów /stop %s.", h.ID, h.Boss, h.ID)
		return res, fmt.Errorf("%w: %w", ErrStopDelivery, cancelErr)
	}

	res.CancelState = cancelState
	if updated, uerr := store.setCancelState(h.ID, cancelState); uerr == nil && updated.ID != "" {
		res.Handoff = updated
	} else {
		res.Handoff.CancelState = cancelState
	}

	res.Message = formatStopMessage(res)
	return res, nil
}

func cancelLiveHandoff(c *tmux.Client, socket string, all []Handoff, h Handoff, now time.Time) (cancelState string, cancelledQueued bool, interrupted []string, noteSent bool, err error) {
	// Step 1: If this was a queued inbox message, remove the pending note directly before delivery.
	if h.Delivery == "message" && h.MessageID != "" && h.Session != "" {
		box, oerr := Open(socket, h.Session)
		if oerr != nil {
			return CancelRequested, false, nil, false, fmt.Errorf("opening inbox for queued handoff #%s: %w", h.ID, oerr)
		}
		removed, rerr := box.RemoveNote(h.MessageID)
		if rerr != nil {
			return CancelRequested, false, nil, false, fmt.Errorf("removing queued message %s: %w", h.MessageID, rerr)
		}
		if removed {
			return CancelConfirmed, true, nil, false, nil
		}
	}

	// Step 2: Fail closed unless we have a tmux client, boss name, and recorded session ID to verify identity.
	if c == nil || h.Boss == "" || h.Session == "" {
		return CancelUnverified, false, nil, false, nil
	}
	curSession, serr := c.Run("display-message", "-p", "-t", tmux.SessionTarget(h.Boss), "#{session_id}-#{session_created}")
	if serr != nil {
		if isMissingSessionErr(serr) {
			return CancelInactive, false, nil, false, nil
		}
		return CancelUnverified, false, nil, false, nil
	}
	if strings.TrimSpace(curSession) != h.Session {
		return CancelInactive, false, nil, false, nil
	}

	bossAgent, rerr := stopResolve(c, h.Boss)
	if rerr != nil {
		if control.NoAgent(rerr) || isMissingSessionErr(rerr) {
			return CancelInactive, false, nil, false, nil
		}
		return CancelUnverified, false, nil, false, nil
	}
	st, stErr := stopReadStatus(c, bossAgent.Pane)
	if stErr != nil {
		return CancelUnverified, false, nil, false, nil
	}
	if h.BossConv != "" && st.Session != "" && st.Session != h.BossConv {
		return CancelInactive, false, nil, false, nil
	}

	newerAt := newerHandoffTime(all, h)
	bossState := st.Trusted()
	curPrompts, promptsOK := parseIntField(st.Prompts)
	sinceSec, sinceOK := parseInt64Field(st.Since)

	bossMovedPast := h.BossPrompts != nil && promptsOK && curPrompts > *h.BossPrompts+1

	// Determine whether the boss itself is confirmed to be actively working on THIS handoff.
	bossActiveOnH := false
	if bossState == agent.Working && newerAt == 0 && !bossMovedPast {
		switch {
		case h.BossPrompts != nil:
			if promptsOK {
				// If prompt count hasn't incremented yet and the current working stretch started well before h.At,
				// the boss is still on an unrelated earlier turn; do not interrupt it.
				if curPrompts > *h.BossPrompts || !sinceOK || sinceSec == 0 || sinceSec >= h.At-5 {
					bossActiveOnH = true
				}
			}
		default:
			// Legacy handoff without BossPrompts: only interrupt if @agent_since proves the turn started at/after h.At.
			if sinceOK && sinceSec >= h.At-5 {
				bossActiveOnH = true
			}
		}
	}

	// Find active child workers strictly attributable to this handoff:
	// - state MUST be Working (never unknown "" or idle/waiting),
	// - NOT in h.ExistingWorkers (never pre-existing workers),
	// - session created at/after h.At-2 (and strictly before any newer handoff to the same boss).
	var targetWorkers []control.Agent
	if agents, lerr := stopList(c); lerr == nil {
		if kids, kerr := stopStartedBy(c, agents, bossAgent.Pane); kerr == nil {
			for _, w := range kids {
				if w.Pane == bossAgent.Pane || w.State != agent.Working {
					continue
				}
				if slices.Contains(h.ExistingWorkers, w.Session) {
					continue
				}
				createdRaw, cerr := c.Run("display-message", "-p", "-t", tmux.SessionTarget(w.Session), "#{session_created}")
				if cerr != nil {
					continue
				}
				createdSec, ok := parseInt64Field(createdRaw)
				if !ok || createdSec < h.At-2 {
					continue
				}
				if newerAt > 0 && createdSec >= newerAt {
					continue
				}
				targetWorkers = append(targetWorkers, w)
			}
		}
	}

	if !bossActiveOnH && len(targetWorkers) == 0 {
		if bossState == agent.Idle || bossState == agent.Waiting || bossMovedPast {
			return CancelInactive, false, nil, false, nil
		}
		return CancelUnverified, false, nil, false, nil
	}

	var errs []error
	for _, w := range targetWorkers {
		if kerr := stopSendKeys(c, w.Pane, []string{"esc"}); kerr != nil {
			errs = append(errs, fmt.Errorf("interrupting worker %s: %w", w.Session, kerr))
		} else {
			interrupted = append(interrupted, w.Session)
		}
	}
	if bossActiveOnH {
		if kerr := stopSendKeys(c, bossAgent.Pane, []string{"esc"}); kerr != nil {
			errs = append(errs, fmt.Errorf("interrupting %s: %w", h.Boss, kerr))
		} else {
			interrupted = append(interrupted, h.Boss)
		}
	}

	b, berr := stopRecipient(c, h.Boss)
	if berr != nil {
		errs = append(errs, fmt.Errorf("resolving inbox for %s: %w", h.Boss, berr))
	} else {
		stopText := fmt.Sprintf("[dev stop #%s] User stopped the no-card handoff %q. Stop work on it immediately and leave any uncommitted or unpushed local branch/worktree paused without touching main.", h.ID, h.Line)
		if _, aerr := b.Box.Add(Note{
			Key:    "stop:" + h.ID,
			Kind:   Message,
			Worker: Manager,
			Text:   stopText,
			At:     now.Unix(),
		}, now); aerr != nil {
			errs = append(errs, fmt.Errorf("queuing stop note to %s: %w", h.Boss, aerr))
		} else {
			noteSent = true
		}
	}

	if len(errs) > 0 {
		return CancelRequested, false, interrupted, noteSent, errors.Join(errs...)
	}
	return CancelConfirmed, false, interrupted, noteSent, nil
}

func formatStopMessage(res StopResult) string {
	h := res.Handoff
	var msg string
	switch res.CancelState {
	case CancelConfirmed:
		if res.CancelledQueued {
			msg = fmt.Sprintf("Anulowano oczekujące #%s (%s: %s) przed dostarczeniem.", h.ID, h.Boss, h.Line)
		} else {
			msg = fmt.Sprintf("Zatrzymano #%s (%s: %s).", h.ID, h.Boss, h.Line)
			if len(res.Interrupted) > 0 {
				msg += " Przerwano: " + strings.Join(res.Interrupted, ", ") + "."
			}
		}
	case CancelInactive:
		msg = fmt.Sprintf("Oznaczono #%s (%s: %s) jako false_start (zlecenie nie jest już aktywne — nic nie przerwano).", h.ID, h.Boss, h.Line)
	default:
		msg = fmt.Sprintf("Oznaczono #%s (%s: %s) jako false_start (nie udało się potwierdzić aktywnej tury — nic nie przerwano).", h.ID, h.Boss, h.Line)
	}
	if res.AutoFallback {
		msg += fmt.Sprintf(" Auto-powrót do kart hand-on (%s).", res.Policy.Reason)
	}
	return msg
}

func newerHandoffTime(all []Handoff, h Handoff) int64 {
	found := false
	for _, x := range all {
		if !found {
			if x.ID != "" && h.ID != "" && strings.EqualFold(x.ID, h.ID) {
				found = true
			}
			continue
		}
		if x.Boss != h.Boss {
			continue
		}
		if x.Session != "" && h.Session != "" && x.Session != h.Session {
			continue
		}
		if x.Kind == Dropped || x.Kind == Corrected || x.Kind == Refused {
			continue
		}
		return x.At
	}
	return 0
}

func isMissingSessionErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "can't find session") ||
		strings.Contains(msg, "no server running") ||
		strings.Contains(msg, "no session")
}

func parseIntField(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func parseInt64Field(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}
