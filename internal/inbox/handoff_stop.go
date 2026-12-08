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
// starts, or FalseStartConsecutiveMax (2) adjacent no-card handoffs in that window are false starts, dev automatically
// disables selective card-skipping and requires hand-on cards (--approval <id>) for all work sends.
const (
	FalseStartWindow          = 20
	FalseStartWindowThreshold = 3
	FalseStartConsecutiveMax  = 2
	FalseStart7dWindow        = 7 * 24 * time.Hour
)

// Tmux options carrying the no-card handoff ID through active boss turns and child worker assignments.
const (
	// OptActiveHandoff is a boss pane option holding "<HandoffID>:<expectedPrompt>" (e.g. "H42:6") while that exact
	// prompt turn executes the no-card handoff.
	OptActiveHandoff = "@dev_active_handoff"
	// OptWorkerHandoff is a child worker session option holding "<HandoffID>" (e.g. "H42") when the worker was started
	// by a boss whose active turn was executing that handoff.
	OptWorkerHandoff = "@dev_handoff_id"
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

// ErrStopDelivery is wrapped around live cancellation or final-state persistence failures when CancelState remains
// "requested" so callers can surface the error and retry safely.
var ErrStopDelivery = errors.New("handoff stop recorded as false_start, but cancellation did not finish")

// Test seams for live tmux cancellation.
var (
	stopSendKeys          = control.SendKeys
	stopResolve           = control.Resolve
	stopList              = control.List
	stopStartedBy         = control.StartedBy
	stopReadStatus        = control.ReadStatus
	stopRecipient         = Recipient
	stopReadActiveHandoff = ReadBossActiveHandoff
	stopReadWorkerHandoff = ReadWorkerHandoff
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

// BatchHandoffID returns the latest non-empty HandoffID carried by bt's notes, or "".
func BatchHandoffID(bt Batch) string {
	for i := len(bt.Notes) - 1; i >= 0; i-- {
		if id := strings.TrimSpace(bt.Notes[i].HandoffID); id != "" {
			return id
		}
	}
	return ""
}

// MarkBossActiveHandoff stamps OptActiveHandoff on a boss pane for expectedPrompt so live stops and child worker
// starts can attribute work strictly to handoffID on that exact turn.
func MarkBossActiveHandoff(c *tmux.Client, pane, handoffID string, expectedPrompt int) {
	if c == nil || pane == "" || handoffID == "" || expectedPrompt <= 0 {
		return
	}
	_, _ = c.Run("set-option", "-p", "-t", pane, OptActiveHandoff, fmt.Sprintf("%s:%d", handoffID, expectedPrompt))
}

// ClearBossActiveHandoff unsets OptActiveHandoff on pane when the handoff turn finishes or fails before delivery.
func ClearBossActiveHandoff(c *tmux.Client, pane string) {
	if c == nil || pane == "" {
		return
	}
	if _, _, ok := ReadBossActiveHandoff(c, pane); !ok {
		return
	}
	_, _ = c.Run("set-option", "-pu", "-t", pane, OptActiveHandoff)
}

// ReadBossActiveHandoff parses OptActiveHandoff ("<HandoffID>:<expectedPrompt>") from pane.
func ReadBossActiveHandoff(c *tmux.Client, pane string) (id string, expectedPrompt int, ok bool) {
	if c == nil || pane == "" {
		return "", 0, false
	}
	raw, err := c.Run("display-message", "-p", "-t", pane, "#{"+OptActiveHandoff+"}")
	if err != nil {
		return "", 0, false
	}
	return parseActiveHandoff(raw)
}

func parseActiveHandoff(raw string) (id string, expectedPrompt int, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0, false
	}
	left, right, found := strings.Cut(s, ":")
	if !found {
		return "", 0, false
	}
	id = NormalizeHandoffID(left)
	n, err := strconv.Atoi(strings.TrimSpace(right))
	if id == "" || err != nil || n <= 0 {
		return "", 0, false
	}
	return id, n, true
}

// ActiveHandoffID returns the handoff ID currently executing on pane ONLY when OptActiveHandoff matches pane's exact
// live @agent_prompts turn number; otherwise "" so child workers started on unrelated turns never inherit a handoff ID.
func ActiveHandoffID(c *tmux.Client, pane string) string {
	id, expected, ok := ReadBossActiveHandoff(c, pane)
	if !ok {
		return ""
	}
	cur, pok := readPanePrompts(c, pane)
	if !pok || cur != expected {
		return ""
	}
	return id
}

// ReadWorkerHandoff reads the explicit OptWorkerHandoff ("H<n>") stamped on a child worker's tmux session.
func ReadWorkerHandoff(c *tmux.Client, session string) string {
	if c == nil || session == "" {
		return ""
	}
	raw, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(session), "#{"+OptWorkerHandoff+"}")
	if err != nil {
		return ""
	}
	return NormalizeHandoffID(raw)
}

func readPanePrompts(c *tmux.Client, pane string) (int, bool) {
	if c == nil || pane == "" {
		return 0, false
	}
	raw, err := c.Run("display-message", "-p", "-t", pane, "#{@agent_prompts}")
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, true // fresh pane before its first prompt has 0 prompts
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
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
		if !h.IsNoCardWork() || h.Pending {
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

// RecentNoCard returns up to limit most recent delivered no-card work handoffs, newest first.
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
		if !all[i].IsNoCardWork() || all[i].Pending {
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

// beginStop atomically resolves the target handoff (honoring requestID idempotency via StopRequestID persisted in the
// SAME atomic handoffs.json write — never split across two files), records FalseStart=true + CancelState=CancelRequested
// + StopRequestID in handoffs.json, and derives/best-effort persists auto-fallback policy.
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

	all, err = s.read()
	if err != nil {
		return Handoff{}, nil, false, false, HandOnPolicy{}, err
	}
	persistedPolicy, err := s.readPolicy()
	if err != nil {
		persistedPolicy = HandOnPolicy{}
	}

	// Atomic single-file idempotency lookup: StopRequestID is stored right on the target Handoff inside handoffs.json,
	// so a partial write can NEVER save FalseStart without also saving the retry target mapping.
	idx := -1
	if requestID != "" {
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].StopRequestID == requestID {
				if wantID != "" && !strings.EqualFold(wantID, all[i].ID) {
					return Handoff{}, nil, false, false, persistedPolicy, fmt.Errorf("%w (%s vs %s)", ErrStopConflict, all[i].ID, wantID)
				}
				idx = i
				break
			}
		}
	}

	if idx < 0 {
		for i := len(all) - 1; i >= 0; i-- {
			if !all[i].IsNoCardWork() || all[i].Pending {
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
	}
	if idx < 0 {
		eff, _, _ := deriveEffectivePolicy(all, persistedPolicy, now)
		if wantID != "" {
			return Handoff{}, nil, false, false, eff, fmt.Errorf("handoff #%s not found", wantID)
		}
		return Handoff{}, nil, false, false, eff, errors.New("no active no-card handoff to stop")
	}

	// Completed or inactive stops are idempotent; requested and unverified stops can be retried explicitly by ID
	// (or by bare /stop when still CancelRequested).
	if all[idx].FalseStart && all[idx].CancelState != CancelRequested && (wantID == "" || all[idx].CancelState != CancelUnverified) {
		eff, _, _ := deriveEffectivePolicy(all, persistedPolicy, now)
		return all[idx], all, true, false, eff, nil
	}

	needWrite := false
	if !all[idx].FalseStart {
		all[idx].FalseStart = true
		all[idx].CancelState = CancelRequested
		all[idx].StoppedAt = now.Unix()
		all[idx].StoppedBy = by
		needWrite = true
	} else if all[idx].CancelState == CancelUnverified {
		all[idx].CancelState = CancelRequested
		needWrite = true
	}
	if requestID != "" && all[idx].StopRequestID == "" {
		all[idx].StopRequestID = requestID
		needWrite = true
	}
	if needWrite {
		if err := writeJSON(s.path, all); err != nil {
			return Handoff{}, nil, false, false, persistedPolicy, err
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
				return Handoff{}, err
			}
			return all[i], nil
		}
	}
	return Handoff{}, fmt.Errorf("handoff #%s not found while recording cancel state %s", id, state)
}

// StopHandoff stops a misunderstood no-card handoff without an external idempotency request ID.
func StopHandoff(c *tmux.Client, socket, id, by string, now time.Time) (StopResult, error) {
	return StopHandoffWithRequestID(c, socket, "", id, by, now)
}

// StopHandoffWithRequestID stops a misunderstood no-card handoff safely and idempotently:
//  1. Atomically resolves the target and persists FalseStart=true, CancelState="requested", and StopRequestID together
//     in handoffs.json so a partial write can never lose the retry target, and derives auto-fallback durably.
//  2. If the handoff is still queued in that boss session's inbox (MessageID or HandoffID), removes the pending note
//     directly before delivery (CancelState="confirmed", no Escape needed).
//  3. Otherwise verifies live tmux session, conversation, explicit @dev_active_handoff == "H<n>:<expectedPrompt>" with
//     exact @agent_prompts == expectedPrompt, and explicit @dev_handoff_id == H<n> on working child workers before
//     sending Escape and queuing a stop note. Unrelated turns, unchanged prompt counts, and untagged workers are never
//     interrupted.
//  4. Persists the final CancelState ("confirmed", "inactive", or "unverified"); if either live cancellation or saving
//     the final CancelState fails, keeps CancelState="requested" and returns an error wrapping ErrStopDelivery.
func StopHandoffWithRequestID(c *tmux.Client, socket, requestID, id, by string, now time.Time) (StopResult, error) {
	store, err := OpenHandoffs(socket)
	if err != nil {
		return StopResult{}, err
	}
	h, _, alreadyDone, fallback, policy, err := store.beginStop(requestID, id, by, now)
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

	cancelState, cancelledQueued, interrupted, noteSent, cancelErr := cancelLiveHandoff(c, socket, h, now)
	res.CancelledQueued = cancelledQueued
	res.Interrupted = interrupted
	res.NoteSent = noteSent
	if cancelErr != nil {
		res.CancelState = CancelRequested
		res.Handoff.CancelState = CancelRequested
		res.Message = fmt.Sprintf("Zarejestrowano zatrzymanie #%s (%s), ale przerwanie nie powiodło się — ponów /stop %s.", h.ID, h.Boss, h.ID)
		return res, fmt.Errorf("%w: %w", ErrStopDelivery, cancelErr)
	}

	updated, uerr := store.setCancelState(h.ID, cancelState)
	if uerr != nil {
		res.CancelState = CancelRequested
		res.Handoff.CancelState = CancelRequested
		res.Message = fmt.Sprintf("Przerwano #%s (%s), ale zapis stanu anulowania nie powiódł się — ponów /stop %s.", h.ID, h.Boss, h.ID)
		return res, fmt.Errorf("%w: saving cancel state %s: %w", ErrStopDelivery, cancelState, uerr)
	}
	res.Handoff = updated
	res.CancelState = cancelState
	res.Message = formatStopMessage(res)
	return res, nil
}

func cancelLiveHandoff(c *tmux.Client, socket string, h Handoff, now time.Time) (cancelState string, cancelledQueued bool, interrupted []string, noteSent bool, err error) {
	// Step 1: If this handoff is still pending in the boss session's inbox queue, remove it directly before delivery.
	if h.Session != "" && (h.MessageID != "" || h.Delivery == "message") {
		box, oerr := Open(socket, h.Session)
		if oerr != nil {
			return CancelRequested, false, nil, false, fmt.Errorf("opening inbox for queued handoff #%s: %w", h.ID, oerr)
		}
		key := h.MessageID
		if key == "" {
			key = h.ID
		}
		removed, rerr := box.RemoveNote(key)
		if rerr != nil {
			return CancelRequested, false, nil, false, fmt.Errorf("removing queued handoff %s: %w", key, rerr)
		}
		if removed {
			return CancelConfirmed, true, nil, false, nil
		}
	}

	// Step 2: Fail closed unless we have a tmux client, boss name, and recorded session ID to verify live identity.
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

	bossState := st.Trusted()
	curPrompts, promptsOK := parseIntField(st.Prompts)
	activeID, expectedPrompt, activeOK := stopReadActiveHandoff(c, bossAgent.Pane)

	// Strict boss active-turn match: requires explicit @dev_active_handoff == "<h.ID>:<expectedPrompt>" AND exact
	// @agent_prompts == expectedPrompt while the boss is actively Working. An unchanged prompt count or later turn
	// NEVER qualifies.
	bossActiveOnH := bossState == agent.Working &&
		activeOK && strings.EqualFold(activeID, h.ID) &&
		promptsOK && curPrompts == expectedPrompt

	// Strict child-worker match: ONLY Working child workers explicitly stamped with @dev_handoff_id == h.ID.
	// Never infers worker ownership from parent session or creation timestamp.
	var targetWorkers []control.Agent
	if agents, lerr := stopList(c); lerr == nil {
		if kids, kerr := stopStartedBy(c, agents, bossAgent.Pane); kerr == nil {
			for _, w := range kids {
				if w.Pane == bossAgent.Pane || w.State != agent.Working {
					continue
				}
				if strings.EqualFold(stopReadWorkerHandoff(c, w.Session), h.ID) {
					targetWorkers = append(targetWorkers, w)
				}
			}
		}
	}

	if !bossActiveOnH && len(targetWorkers) == 0 {
		switch {
		case bossState == agent.Idle || bossState == agent.Waiting:
			return CancelInactive, false, nil, false, nil
		case activeOK && !strings.EqualFold(activeID, h.ID):
			return CancelInactive, false, nil, false, nil
		case activeOK && promptsOK && curPrompts > expectedPrompt:
			return CancelInactive, false, nil, false, nil
		case h.BossPrompts != nil && promptsOK && curPrompts > *h.BossPrompts+1:
			return CancelInactive, false, nil, false, nil
		default:
			return CancelUnverified, false, nil, false, nil
		}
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
			ClearBossActiveHandoff(c, bossAgent.Pane)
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
