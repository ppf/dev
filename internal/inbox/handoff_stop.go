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
	"unicode/utf8"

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

// Tmux options carrying no-card handoff IDs through active boss turns and child worker assignments.
const (
	// OptActiveHandoff is a boss pane option holding "<id1[,id2,...]>:<expectedPrompt>" (e.g. "H42:6" or "H1,H2:6")
	// while that exact prompt turn executes one or more batched no-card handoffs.
	OptActiveHandoff = "@dev_active_handoff"
	// OptWorkerHandoff is a child worker session option holding "<id1[,id2,...]>" (e.g. "H42" or "H1,H2") when the
	// worker was started by a boss whose active turn was executing those handoffs.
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

// ErrStopDelivery is wrapped around live cancellation, worker-lookup, or final-state persistence failures when
// CancelState remains "requested" so callers can surface the error and retry safely.
var ErrStopDelivery = errors.New("handoff stop recorded as false_start, but cancellation did not finish")

// ErrRatingUserOnly is returned when a non-user caller attempts to rate a manager handoff decision.
var ErrRatingUserOnly = errors.New("only the user can rate decisions")

// ErrRatingInvalid is returned when a handoff rating request has an invalid id, verdict, or why_not field.
var ErrRatingInvalid = errors.New("invalid handoff rating")

// ErrHandoffNotFound is returned when the requested delivered no-card handoff ID does not exist.
var ErrHandoffNotFound = errors.New("handoff not found")

// Test seams for live tmux cancellation.
var (
	stopSendKeys           = control.SendKeys
	stopResolve            = control.Resolve
	stopList               = control.List
	stopStartedBy          = control.StartedBy
	stopReadStatus         = control.ReadStatus
	stopRecipient          = Recipient
	stopReadActiveHandoffs = ReadBossActiveHandoffs
	stopReadWorkerHandoffs = ReadWorkerHandoffs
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

// BatchHandoffIDs returns all unique normalized HandoffIDs carried by bt's notes, in delivery order.
func BatchHandoffIDs(bt Batch) []string {
	var out []string
	for _, n := range bt.Notes {
		if id := NormalizeHandoffID(n.HandoffID); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// MarkBossActiveHandoff stamps a single handoff ID on OptActiveHandoff for expectedPrompt.
func MarkBossActiveHandoff(c *tmux.Client, pane, handoffID string, expectedPrompt int) {
	if id := NormalizeHandoffID(handoffID); id != "" {
		MarkBossActiveHandoffs(c, pane, []string{id}, expectedPrompt)
	}
}

// MarkBossActiveHandoffs stamps all handoff IDs delivered together in one turn onto OptActiveHandoff
// ("<id1[,id2,...]>:<expectedPrompt>") so stopping any handoff in a multi-handoff batch finds its active turn and workers.
func MarkBossActiveHandoffs(c *tmux.Client, pane string, ids []string, expectedPrompt int) {
	if c == nil || pane == "" || expectedPrompt <= 0 {
		return
	}
	clean := normalizeIDList(ids)
	if len(clean) == 0 {
		return
	}
	_, _ = c.Run("set-option", "-p", "-t", pane, OptActiveHandoff, fmt.Sprintf("%s:%d", strings.Join(clean, ","), expectedPrompt))
}

// ClearBossActiveHandoff unsets OptActiveHandoff on pane when the handoff turn finishes or fails before delivery.
func ClearBossActiveHandoff(c *tmux.Client, pane string) {
	if c == nil || pane == "" {
		return
	}
	if _, _, ok := ReadBossActiveHandoffs(c, pane); !ok {
		return
	}
	_, _ = c.Run("set-option", "-pu", "-t", pane, OptActiveHandoff)
}

// ReadBossActiveHandoffs parses OptActiveHandoff ("<id1[,id2,...]>:<expectedPrompt>") from pane.
func ReadBossActiveHandoffs(c *tmux.Client, pane string) (ids []string, expectedPrompt int, ok bool) {
	if c == nil || pane == "" {
		return nil, 0, false
	}
	raw, err := c.Run("display-message", "-p", "-t", pane, "#{"+OptActiveHandoff+"}")
	if err != nil {
		return nil, 0, false
	}
	return parseActiveHandoffs(raw)
}

func parseActiveHandoffs(raw string) (ids []string, expectedPrompt int, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, 0, false
	}
	left, right, found := strings.Cut(s, ":")
	if !found {
		return nil, 0, false
	}
	ids = parseIDList(left)
	n, err := strconv.Atoi(strings.TrimSpace(right))
	if len(ids) == 0 || err != nil || n <= 0 {
		return nil, 0, false
	}
	return ids, n, true
}

// ActiveHandoffIDs returns all handoff IDs currently executing on pane ONLY when OptActiveHandoff matches pane's exact
// live @agent_prompts turn number; otherwise nil so child workers started on unrelated turns never inherit handoff IDs.
func ActiveHandoffIDs(c *tmux.Client, pane string) []string {
	ids, expected, ok := ReadBossActiveHandoffs(c, pane)
	if !ok {
		return nil
	}
	cur, pok := readPanePrompts(c, pane)
	if !pok || cur != expected {
		return nil
	}
	return ids
}

// ActiveHandoffID returns the first active handoff ID on pane when @agent_prompts matches expectedPrompt, else "".
func ActiveHandoffID(c *tmux.Client, pane string) string {
	ids := ActiveHandoffIDs(c, pane)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// ReadWorkerHandoffs reads all explicit OptWorkerHandoff IDs ("H1,H2") stamped on a child worker's tmux session.
// Non-missing-session tmux errors are returned so callers never silently treat a lookup failure as "no matching worker".
func ReadWorkerHandoffs(c *tmux.Client, session string) ([]string, error) {
	if c == nil || session == "" {
		return nil, nil
	}
	raw, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(session), "#{"+OptWorkerHandoff+"}")
	if err != nil {
		if isMissingSessionErr(err) {
			return nil, nil
		}
		return nil, err
	}
	return parseIDList(raw), nil
}

func parseIDList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return normalizeIDList(strings.Split(raw, ","))
}

func normalizeIDList(raw []string) []string {
	var out []string
	for _, part := range raw {
		if id := NormalizeHandoffID(part); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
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
	return n, err == nil && n >= 0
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
		if !h.IsNoCardWork() || (h.Pending && !h.FalseStart) {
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
// When limit <= 0, all delivered no-card work handoffs are returned.
func (s Handoffs) RecentNoCard(limit int) ([]Handoff, error) {
	items, _, err := s.RecentNoCardPage(limit)
	return items, err
}

// RecentNoCardPage returns up to limit most recent delivered no-card work handoffs (newest first)
// along with the total count of delivered no-card work handoffs in the store.
// When limit <= 0, all delivered no-card work handoffs are returned.
func (s Handoffs) RecentNoCardPage(limit int) ([]Handoff, int, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return nil, 0, err
	}
	var out []Handoff
	total := 0
	for i := len(all) - 1; i >= 0; i-- {
		if !all[i].IsNoCardWork() || all[i].Pending {
			continue
		}
		total++
		if limit <= 0 || len(out) < limit {
			out = append(out, all[i])
		}
	}
	return out, total, nil
}

// MarkFalseStart marks the named no-card handoff (or the latest unstopped/pending-cancel one when id == "") as
// false_start with CancelState="requested" and returns the effective policy (deriving auto-fallback durably even if
// policy.json cannot be written).
func (s Handoffs) MarkFalseStart(id, by string, now time.Time) (h Handoff, alreadyStopped bool, autoFallback bool, policy HandOnPolicy, err error) {
	h, _, alreadyStopped, _, autoFallback, policy, err = s.beginStop("", id, by, now)
	return h, alreadyStopped, autoFallback, policy, err
}

func handoffHasStopRequest(h Handoff, reqID string) bool {
	return reqID != "" && (h.StopRequestID == reqID || slices.Contains(h.StopRequestIDs, reqID))
}

// beginStop atomically resolves the target handoff (honoring requestID idempotency via StopRequestID/StopRequestIDs
// persisted in the SAME atomic handoffs.json write — never split across two files), records FalseStart=true +
// CancelState=CancelRequested + EVERY accepted requestID in handoffs.json, and derives/best-effort persists auto-fallback.
func (s Handoffs) beginStop(requestID, id, by string, now time.Time) (target Handoff, all []Handoff, alreadyDone, wasInactive, autoFallback bool, policy HandOnPolicy, err error) {
	requestID = strings.TrimSpace(requestID)
	wantID := ""
	if strings.TrimSpace(id) != "" {
		wantID = NormalizeHandoffID(id)
		if wantID == "" {
			return Handoff{}, nil, false, false, false, HandOnPolicy{}, fmt.Errorf("invalid handoff id %q (expected H<n>)", id)
		}
	}

	hLock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, nil, false, false, false, HandOnPolicy{}, err
	}
	defer func() { _ = hLock.Close() }()
	pLock, err := lockPath(s.policyPath())
	if err != nil {
		return Handoff{}, nil, false, false, false, HandOnPolicy{}, err
	}
	defer func() { _ = pLock.Close() }()

	all, err = s.read()
	if err != nil {
		return Handoff{}, nil, false, false, false, HandOnPolicy{}, err
	}
	persistedPolicy, err := s.readPolicy()
	if err != nil {
		persistedPolicy = HandOnPolicy{}
	}

	// Atomic single-file idempotency lookup across all recorded StopRequestID / StopRequestIDs.
	idx := -1
	matchedByReqID := false
	if requestID != "" {
		for i := len(all) - 1; i >= 0; i-- {
			if handoffHasStopRequest(all[i], requestID) {
				if wantID != "" && !strings.EqualFold(wantID, all[i].ID) {
					return Handoff{}, nil, false, false, false, persistedPolicy, fmt.Errorf("%w (%s vs %s)", ErrStopConflict, all[i].ID, wantID)
				}
				idx = i
				matchedByReqID = true
				break
			}
		}
	}

	if idx < 0 {
		for i := len(all) - 1; i >= 0; i-- {
			if !all[i].IsNoCardWork() || NormalizeHandoffID(all[i].ID) == "" {
				continue
			}
			if wantID != "" {
				if strings.EqualFold(all[i].ID, wantID) {
					idx = i
					break
				}
				continue
			}
			// Bare /stop targets only the newest valid-ID no-card handoff and never falls back to an older one.
			idx = i
			break
		}
	}
	if idx < 0 {
		eff, _, _ := deriveEffectivePolicy(all, persistedPolicy, now)
		if wantID != "" {
			return Handoff{}, nil, false, false, false, eff, fmt.Errorf("handoff #%s not found", wantID)
		}
		return Handoff{}, nil, false, false, false, eff, errors.New("no active no-card handoff to stop")
	}

	// Confirmed stops are final; requested stops are always retryable; unverified stops are retryable by explicit ID
	// (or while Pending); inactive stops are not final while the order may still wait or start running, unless replayed
	// via the same requestID. Always persist a fresh requestID binding before returning so reusing that requestID with
	// a bare /stop later can never select a newer handoff.
	wasInactive = all[idx].FalseStart && all[idx].CancelState == CancelInactive
	isTerminal := false
	if all[idx].FalseStart {
		switch all[idx].CancelState {
		case CancelRequested:
			isTerminal = false
		case CancelUnverified:
			isTerminal = wantID == "" && !all[idx].Pending
		case CancelInactive:
			isTerminal = matchedByReqID && !all[idx].Pending
		default: // CancelConfirmed or legacy ""
			isTerminal = true
		}
	}
	if isTerminal {
		if requestID != "" && !handoffHasStopRequest(all[idx], requestID) {
			if all[idx].StopRequestID == "" {
				all[idx].StopRequestID = requestID
			}
			all[idx].StopRequestIDs = append(all[idx].StopRequestIDs, requestID)
			if err := writeJSON(s.path, all); err != nil {
				return Handoff{}, nil, false, false, false, persistedPolicy, err
			}
		}
		eff, _, _ := deriveEffectivePolicy(all, persistedPolicy, now)
		return all[idx], all, true, wasInactive, false, eff, nil
	}

	needWrite := false
	if !all[idx].FalseStart {
		all[idx].FalseStart = true
		all[idx].CancelState = CancelRequested
		all[idx].StoppedAt = now.Unix()
		all[idx].StoppedBy = by
		needWrite = true
	} else if all[idx].CancelState == CancelUnverified || all[idx].CancelState == CancelInactive {
		all[idx].CancelState = CancelRequested
		needWrite = true
	}
	// Persist EVERY accepted request ID on the target handoff so a second bare request selecting a still-pending
	// handoff can NEVER retarget a newer handoff when retried.
	if requestID != "" && !handoffHasStopRequest(all[idx], requestID) {
		if all[idx].StopRequestID == "" {
			all[idx].StopRequestID = requestID
		}
		all[idx].StopRequestIDs = append(all[idx].StopRequestIDs, requestID)
		needWrite = true
	}
	if needWrite {
		if err := writeJSON(s.path, all); err != nil {
			return Handoff{}, nil, false, false, false, persistedPolicy, err
		}
	}

	effPolicy, _, tripped := deriveEffectivePolicy(all, persistedPolicy, now)
	if tripped {
		autoFallback = true
		_ = writeJSON(s.policyPath(), effPolicy)
	}
	return all[idx], all, false, wasInactive, autoFallback, effPolicy, nil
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

// RateNoCard records the user's explicit rating ("agree" or "disagree") on a delivered no-card handoff.
// Matches R2 (#705) semantics: user-only, appends to Ratings while setting Rating to the latest entry,
// idempotent on identical repeat, and never stops or alters live work or card policy.
func (s Handoffs) RateNoCard(id, verdict, whyNot, actor, via, device string, now time.Time) (Handoff, error) {
	actor = strings.TrimSpace(actor)
	via = strings.TrimSpace(via)
	device = strings.TrimSpace(device)
	if actor != "user" || agent.InAgent() || (via == "page" && device == "") {
		return Handoff{}, ErrRatingUserOnly
	}
	if via == "" {
		return Handoff{}, fmt.Errorf("%w: via is required", ErrRatingInvalid)
	}
	wantID := NormalizeHandoffID(id)
	if wantID == "" {
		return Handoff{}, fmt.Errorf("%w: invalid handoff id %q (expected H<n>)", ErrRatingInvalid, id)
	}
	verdict = strings.ToLower(strings.TrimSpace(verdict))
	if verdict != RatingAgree && verdict != RatingDisagree {
		return Handoff{}, fmt.Errorf("%w: verdict %q (want %q or %q)", ErrRatingInvalid, verdict, RatingAgree, RatingDisagree)
	}
	whyNot = strings.TrimSpace(whyNot)
	if verdict == RatingAgree && whyNot != "" {
		return Handoff{}, fmt.Errorf("%w: why_not is only allowed with %q", ErrRatingInvalid, RatingDisagree)
	}
	if n := utf8.RuneCountInString(whyNot); n > MaxRatingWhyNot {
		return Handoff{}, fmt.Errorf("%w: why_not is %d characters, at most %d", ErrRatingInvalid, n, MaxRatingWhyNot)
	}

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
		if !all[i].IsNoCardWork() || all[i].Pending || NormalizeHandoffID(all[i].ID) == "" {
			continue
		}
		if NormalizeHandoffID(all[i].ID) != wantID {
			continue
		}
		if cur := all[i].Rating; cur.IsPersonal() && cur.Verdict == verdict && cur.WhyNot == whyNot {
			return all[i], nil
		}
		r := HandoffRating{
			Verdict: verdict,
			WhyNot:  whyNot,
			Actor:   "user",
			Via:     via,
			At:      now.Unix(),
			Device:  strings.TrimSpace(device),
		}
		all[i].Rating = &r
		all[i].Ratings = append(all[i].Ratings, r)
		if err := writeJSON(s.path, all); err != nil {
			return Handoff{}, err
		}
		return all[i], nil
	}
	return Handoff{}, fmt.Errorf("%w: #%s", ErrHandoffNotFound, wantID)
}

// StoppableHandoffs reports which normalized handoff IDs in hs are currently stoppable from the UI:
// either a retryable CancelRequested stop, or an unstopped / CancelUnverified handoff with a valid ID that is still live
// (queued in its live boss session's inbox, actively executing on its boss pane with matching @dev_active_handoff
// and exact @agent_prompts, or running on a Working child worker tagged with @dev_handoff_id).
// Pre-v0.126.0 ID-less entries, completed turns, pre-restart turns, and confirmed/inactive stops (or unverified stops
// not proven live) are false.
func StoppableHandoffs(c *tmux.Client, socket string, hs []Handoff) map[string]bool {
	out := make(map[string]bool, len(hs))
	var liveCandidates []Handoff
	for _, h := range hs {
		id := NormalizeHandoffID(h.ID)
		if id == "" || !h.IsNoCardWork() {
			continue
		}
		if h.FalseStart {
			switch h.CancelState {
			case CancelRequested:
				out[id] = true
				continue
			case CancelUnverified, CancelInactive:
			default:
				continue
			}
		}
		if h.Pending {
			out[id] = true
			continue
		}
		liveCandidates = append(liveCandidates, h)
	}
	if len(liveCandidates) == 0 {
		return out
	}

	// Cache current tmux session ID ("$id-$created") per boss name so pre-restart records fail closed quickly.
	curSessions := map[string]string{}
	getCurSession := func(boss string) string {
		if s, ok := curSessions[boss]; ok {
			return s
		}
		if c == nil || boss == "" {
			curSessions[boss] = ""
			return ""
		}
		raw, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(boss), "#{session_id}-#{session_created}")
		if err != nil {
			curSessions[boss] = ""
			return ""
		}
		s := strings.TrimSpace(raw)
		curSessions[boss] = s
		return s
	}

	// Queued notes can follow a restart. Active turns and workers must still match the original session.
	var remaining []Handoff
	for _, h := range liveCandidates {
		id := NormalizeHandoffID(h.ID)
		if h.Session == "" {
			continue
		}
		var current string
		if c != nil {
			current = getCurSession(h.Boss)
			if current == "" {
				continue
			}
		}
		if socket != "" && (h.Pending || h.MessageID != "" || h.Delivery == "message") {
			queued, taken := waitingHandoff(socket, current, h)
			if queued || taken {
				out[id] = true
				continue
			}
		}
		if current == h.Session {
			remaining = append(remaining, h)
		}
	}
	if len(remaining) == 0 {
		return out
	}

	// Step 2: check boss pane active turn (@dev_active_handoff + exact @agent_prompts + matching BossConv)
	// and Working child workers tagged with @dev_handoff_id, caching lookups per boss/pane/worker.
	type bossSnap struct {
		ok           bool
		pane         string
		conv         string
		working      bool
		prompts      int
		promptsOK    bool
		activeIDs    []string
		expectedTurn int
		activeOK     bool
	}
	bosses := map[string]bossSnap{}
	getBoss := func(boss string) bossSnap {
		if snap, ok := bosses[boss]; ok {
			return snap
		}
		var snap bossSnap
		a, err := stopResolve(c, boss)
		if err != nil {
			bosses[boss] = snap
			return snap
		}
		st, err := stopReadStatus(c, a.Pane)
		if err != nil {
			bosses[boss] = snap
			return snap
		}
		curPrompts, promptsOK := parseIntField(st.Prompts)
		activeIDs, expected, activeOK := stopReadActiveHandoffs(c, a.Pane)
		snap = bossSnap{
			ok:           true,
			pane:         a.Pane,
			conv:         st.Session,
			working:      st.Trusted() == agent.Working,
			prompts:      curPrompts,
			promptsOK:    promptsOK,
			activeIDs:    activeIDs,
			expectedTurn: expected,
			activeOK:     activeOK,
		}
		bosses[boss] = snap
		return snap
	}

	var needWorkers []Handoff
	for _, h := range remaining {
		id := NormalizeHandoffID(h.ID)
		snap := getBoss(h.Boss)
		if !snap.ok {
			continue
		}
		if h.BossConv != "" && snap.conv != "" && snap.conv != h.BossConv {
			continue
		}
		if snap.activeOK && snap.promptsOK &&
			slices.ContainsFunc(snap.activeIDs, func(x string) bool { return strings.EqualFold(x, id) }) &&
			((snap.working && snap.prompts == snap.expectedTurn) || snap.prompts < snap.expectedTurn) {
			out[id] = true
			continue
		}
		if h.Delivery == "prompt_queued" && !(h.BossPrompts != nil && snap.promptsOK && snap.prompts > *h.BossPrompts+1) {
			out[id] = true
			continue
		}
		needWorkers = append(needWorkers, h)
	}
	if len(needWorkers) == 0 {
		return out
	}

	agents, err := stopList(c)
	if err != nil {
		return out
	}
	kidsByPane := map[string][]control.Agent{}
	workerIDs := map[string][]string{}
	for _, h := range needWorkers {
		id := NormalizeHandoffID(h.ID)
		snap := bosses[h.Boss]
		kids, cached := kidsByPane[snap.pane]
		if !cached {
			k, kerr := stopStartedBy(c, agents, snap.pane)
			if kerr != nil {
				kids = nil
			} else {
				kids = k
			}
			kidsByPane[snap.pane] = kids
		}
		for _, w := range kids {
			if w.Pane == snap.pane || w.State != agent.Working {
				continue
			}
			wids, ok := workerIDs[w.Session]
			if !ok {
				readIDs, werr := stopReadWorkerHandoffs(c, w.Session)
				if werr == nil {
					wids = readIDs
				}
				workerIDs[w.Session] = wids
			}
			if slices.ContainsFunc(wids, func(x string) bool { return strings.EqualFold(x, id) }) {
				out[id] = true
				break
			}
		}
	}
	return out
}

// StopHandoff stops a misunderstood no-card handoff without an external idempotency request ID.
func StopHandoff(c *tmux.Client, socket, id, by string, now time.Time) (StopResult, error) {
	return StopHandoffWithRequestID(c, socket, "", id, by, now)
}

// StopHandoffWithRequestID stops a misunderstood no-card handoff safely and idempotently:
//  1. Atomically resolves the target and persists FalseStart=true, CancelState="requested", and every accepted
//     requestID together in handoffs.json so a retry never retargets a newer handoff, and derives auto-fallback durably.
//  2. Removes a queued note by HandoffID because Place stamps its message key (CancelState="confirmed", no Escape needed).
//  3. Otherwise verifies live tmux session, conversation, explicit @dev_active_handoff containing h.ID at exact
//     @agent_prompts == expectedPrompt, and explicit @dev_handoff_id containing h.ID on working child workers before
//     sending Escape and queuing a stop note. Worker lookup errors stay retryable (never masked as confirmed/inactive).
//  4. Persists the final CancelState ("confirmed", "inactive", or "unverified"); if live cancellation, worker lookup,
//     or saving the final CancelState fails, keeps CancelState="requested" and returns an error wrapping ErrStopDelivery.
func StopHandoffWithRequestID(c *tmux.Client, socket, requestID, id, by string, now time.Time) (StopResult, error) {
	store, err := OpenHandoffs(socket)
	if err != nil {
		return StopResult{}, err
	}
	h, _, alreadyDone, wasInactive, fallback, policy, err := store.beginStop(requestID, id, by, now)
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
		if res.CancelState == CancelUnverified {
			res.Message = formatStopMessage(res)
		} else {
			res.Message = fmt.Sprintf("Handoff #%s (%s) was already stopped (%s).", h.ID, h.Boss, res.CancelState)
		}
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
	if wasInactive && cancelState == CancelInactive && !cancelledQueued && len(interrupted) == 0 && !noteSent {
		res.AlreadyStopped = true
		res.Message = fmt.Sprintf("Handoff #%s (%s) was already stopped (%s).", h.ID, h.Boss, res.CancelState)
		return res, nil
	}
	res.Message = formatStopMessage(res)
	return res, nil
}

func queueHandoffStopNote(c *tmux.Client, h Handoff, owner Box, now time.Time) (bool, error) {
	stopText := fmt.Sprintf("[dev stop #%s] User stopped the no-card handoff %q. Stop work on it immediately and leave any uncommitted or unpushed local branch/worktree paused without touching main.", h.ID, h.Line)
	n := Note{
		Key:    "stop:" + h.ID,
		Kind:   Message,
		Worker: Manager,
		Text:   stopText,
		At:     now.Unix(),
	}
	if owner.path != "" {
		if _, err := owner.Add(n, now); err != nil {
			return false, fmt.Errorf("queuing stop note to %s: %w", h.Boss, err)
		}
		return true, nil
	}
	b, berr := stopRecipient(c, h.Boss)
	if berr != nil {
		return false, fmt.Errorf("resolving inbox for %s: %w", h.Boss, berr)
	}
	if _, err := b.Box.Add(n, now); err != nil {
		return false, fmt.Errorf("queuing stop note to %s: %w", h.Boss, err)
	}
	return true, nil
}

func finishUninterruptedStop(c *tmux.Client, h Handoff, taken bool, owner Box, now time.Time, fallbackState string) (string, bool, []string, bool, error) {
	if taken {
		noteSent, err := queueHandoffStopNote(c, h, owner, now)
		if err != nil {
			return CancelRequested, false, nil, false, err
		}
		return CancelUnverified, false, nil, noteSent, nil
	}
	if h.Pending {
		return CancelUnverified, false, nil, false, nil
	}
	return fallbackState, false, nil, false, nil
}

func cancelLiveHandoff(c *tmux.Client, socket string, h Handoff, now time.Time) (cancelState string, cancelledQueued bool, interrupted []string, noteSent bool, err error) {
	// Step 1a: If this handoff is still pending in the boss session's inbox queue, remove it directly before delivery.
	if h.Session != "" && (h.Pending || h.MessageID != "" || h.Delivery == "message") {
		removed, rerr := withdrawQueuedHandoff(socket, h)
		if rerr != nil {
			return CancelRequested, false, nil, false, fmt.Errorf("removing queued handoff %s: %w", h.ID, rerr)
		}
		if removed {
			return CancelConfirmed, true, nil, false, nil
		}
	}

	// Step 1b: If the batch carrying this handoff was already taken into InFlight or Held, mark it Gone so it cannot
	// be redelivered on expire/restore/restart and keep its owning box so a stop note reaches it even if the boss's
	// turn has not counted the batch yet.
	var taken bool
	var takenBox Box
	if socket != "" && (h.Session != "" || h.Boss != "") && (h.Pending || h.MessageID != "" || h.Delivery == "message") {
		var terr error
		taken, takenBox, terr = withdrawTakenHandoff(socket, h)
		if terr != nil {
			return CancelRequested, false, nil, false, fmt.Errorf("marking taken handoff %s gone: %w", h.ID, terr)
		}
	}

	// Step 2: Fail closed unless we have a tmux client, boss name, and recorded session ID to verify live identity.
	if c == nil || h.Boss == "" || h.Session == "" {
		return finishUninterruptedStop(c, h, taken, takenBox, now, CancelUnverified)
	}
	curSession, serr := c.Run("display-message", "-p", "-t", tmux.SessionTarget(h.Boss), "#{session_id}-#{session_created}")
	if serr != nil {
		if isMissingSessionErr(serr) {
			return finishUninterruptedStop(c, h, taken, takenBox, now, CancelInactive)
		}
		return finishUninterruptedStop(c, h, taken, takenBox, now, CancelUnverified)
	}
	if strings.TrimSpace(curSession) != h.Session {
		return finishUninterruptedStop(c, h, taken, takenBox, now, CancelInactive)
	}

	bossAgent, rerr := stopResolve(c, h.Boss)
	if rerr != nil {
		if control.NoAgent(rerr) || isMissingSessionErr(rerr) {
			return finishUninterruptedStop(c, h, taken, takenBox, now, CancelInactive)
		}
		return finishUninterruptedStop(c, h, taken, takenBox, now, CancelUnverified)
	}
	st, stErr := stopReadStatus(c, bossAgent.Pane)
	if stErr != nil {
		return finishUninterruptedStop(c, h, taken, takenBox, now, CancelUnverified)
	}
	if h.BossConv != "" && st.Session != "" && st.Session != h.BossConv {
		return finishUninterruptedStop(c, h, taken, takenBox, now, CancelInactive)
	}

	bossState := st.Trusted()
	curPrompts, promptsOK := parseIntField(st.Prompts)
	activeIDs, expectedPrompt, activeOK := stopReadActiveHandoffs(c, bossAgent.Pane)
	activeMatchesH := activeOK && slices.ContainsFunc(activeIDs, func(x string) bool { return strings.EqualFold(x, h.ID) })

	// Strict boss active-turn match: requires explicit @dev_active_handoff containing h.ID AND exact
	// @agent_prompts == expectedPrompt while the boss is actively Working. An unchanged prompt count or later turn
	// NEVER qualifies.
	bossActiveOnH := bossState == agent.Working && activeMatchesH && promptsOK && curPrompts == expectedPrompt

	// Strict child-worker match: ONLY Working child workers whose @dev_handoff_id contains h.ID.
	// Worker lookup errors are tracked and kept retryable (never masked as confirmed/inactive while a child may run).
	var targetWorkers []control.Agent
	var workerLookupErrs []error
	agents, lerr := stopList(c)
	if lerr != nil {
		workerLookupErrs = append(workerLookupErrs, fmt.Errorf("listing workers for #%s: %w", h.ID, lerr))
	} else {
		kids, kerr := stopStartedBy(c, agents, bossAgent.Pane)
		if kerr != nil {
			workerLookupErrs = append(workerLookupErrs, fmt.Errorf("listing child workers of %s for #%s: %w", h.Boss, h.ID, kerr))
		} else {
			for _, w := range kids {
				if w.Pane == bossAgent.Pane || w.State != agent.Working {
					continue
				}
				wids, werr := stopReadWorkerHandoffs(c, w.Session)
				if werr != nil {
					workerLookupErrs = append(workerLookupErrs, fmt.Errorf("reading handoff id of worker %s: %w", w.Session, werr))
					continue
				}
				if slices.ContainsFunc(wids, func(x string) bool { return strings.EqualFold(x, h.ID) }) {
					targetWorkers = append(targetWorkers, w)
				}
			}
		}
	}

	if !bossActiveOnH && len(targetWorkers) == 0 {
		if len(workerLookupErrs) > 0 {
			return CancelRequested, false, nil, false, errors.Join(workerLookupErrs...)
		}
		preHookPasted := activeMatchesH && promptsOK && curPrompts < expectedPrompt
		promptQueuedPending := h.Delivery == "prompt_queued" && !(h.BossPrompts != nil && promptsOK && curPrompts > *h.BossPrompts+1)
		if preHookPasted || promptQueuedPending {
			taken = true
		}
		fallback := CancelUnverified
		switch {
		case bossState == agent.Idle || bossState == agent.Waiting:
			fallback = CancelInactive
		case activeOK && !activeMatchesH:
			fallback = CancelInactive
		case activeMatchesH && promptsOK && curPrompts > expectedPrompt:
			fallback = CancelInactive
		case h.BossPrompts != nil && promptsOK && curPrompts > *h.BossPrompts+1:
			fallback = CancelInactive
		}
		return finishUninterruptedStop(c, h, taken, takenBox, now, fallback)
	}

	var errs []error
	errs = append(errs, workerLookupErrs...)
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

	if sent, serr := queueHandoffStopNote(c, h, takenBox, now); serr != nil {
		errs = append(errs, serr)
	} else {
		noteSent = sent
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
		if res.NoteSent {
			msg = fmt.Sprintf("Oznaczono #%s (%s: %s) jako false_start (partia była już pobrana — wysłano notatkę stop, ale nie udało się potwierdzić aktywnej tury).", h.ID, h.Boss, h.Line)
		} else {
			msg = fmt.Sprintf("Oznaczono #%s (%s: %s) jako false_start (nie udało się potwierdzić aktywnej tury — nic nie przerwano).", h.ID, h.Boss, h.Line)
		}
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
		return 0, true // fresh pane before its first prompt has 0 prompts
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0
}
