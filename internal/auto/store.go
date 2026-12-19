package auto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/secrets"
	"github.com/ppf/dev/internal/todo"
)

// Escalation pins a bot-escalated card at (Project, ItemID, Rev) so it does not loop back until rev changes or user intervenes.
type Escalation struct {
	Project string    `json:"project"`
	ItemID  int       `json:"item_id"`
	AskKey  string    `json:"ask_key,omitempty"`
	Rev     uint64    `json:"rev"`
	BotID   string    `json:"bot_id,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
}

// DialogEscalation pins a bot-escalated permission/question dialog at (Project, Session, Nonce, Key).
type DialogEscalation struct {
	Project       string    `json:"project"`
	Session       string    `json:"session"`
	Nonce         string    `json:"nonce"`
	Key           string    `json:"key"`
	CommandSHA256 string    `json:"command_sha256,omitempty"`
	Tool          string    `json:"tool,omitempty"`
	Kind          string    `json:"kind,omitempty"`
	BotID         string    `json:"bot_id,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	At            time.Time `json:"at"`
}

// Receipt is the durable idempotency record for one committed Auto Mode decision.
type Receipt struct {
	RequestID   string    `json:"request_id"`
	Fingerprint string    `json:"fingerprint"`
	Kind        string    `json:"kind,omitempty"`
	Project     string    `json:"project"`
	ItemID      int       `json:"item_id,omitempty"`
	AskKey      string    `json:"ask_key,omitempty"`
	Rev         uint64    `json:"rev,omitempty"`
	Session     string    `json:"session,omitempty"`
	Nonce       string    `json:"nonce,omitempty"`
	Key         string    `json:"key,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	Option      int       `json:"option,omitempty"`
	Pick        string    `json:"pick"`
	Reason      string    `json:"reason"`
	BotID       string    `json:"bot_id"`
	Action      string    `json:"action"`
	DecisionSeq uint64    `json:"decision_seq,omitempty"`
	Result      string    `json:"result,omitempty"`
	Error       string    `json:"error,omitempty"`
	At          time.Time `json:"at"`
}

// State is stored in $XDG_STATE_HOME/dev/auto-mode.json under auto-mode.lock.
type State struct {
	Enabled           bool               `json:"enabled"`
	Until             time.Time          `json:"until,omitempty"`
	BotID             string             `json:"bot_id,omitempty"`
	EnabledBy         string             `json:"enabled_by,omitempty"`
	UpdatedAt         time.Time          `json:"updated_at"`
	Consecutive       int                `json:"consecutive"`
	Epoch             uint64             `json:"epoch,omitempty"`
	ActivationEpoch   uint64             `json:"activation_epoch,omitempty"`
	Escalations       []Escalation       `json:"escalations,omitempty"`
	DialogEscalations []DialogEscalation `json:"dialog_escalations,omitempty"`
	Requests          map[string]Receipt `json:"requests,omitempty"`
}

// IsActive reports whether Auto Mode is enabled and unexpired at now (fail-closed).
func (st State) IsActive(now time.Time) bool {
	return st.Enabled && !st.Until.IsZero() && now.Before(st.Until)
}

// IsEscalated reports whether (project, itemID, rev) is currently on the persistent escalation list.
func (st State) IsEscalated(project string, itemID int, askKey string, rev uint64) bool {
	for _, e := range st.Escalations {
		if e.Project != project || e.ItemID != itemID || e.Rev != rev {
			continue
		}
		if askKey != "" && e.AskKey != "" && e.AskKey != askKey {
			continue
		}
		return true
	}
	return false
}

// IsDialogEscalated reports whether (project, nonce, key) is on the persistent dialog escalation list.
func (st State) IsDialogEscalated(project, nonce, key string) bool {
	for _, e := range st.DialogEscalations {
		if e.Project == project && e.Nonce == nonce && e.Key == key {
			return true
		}
	}
	return false
}

// Status is the read-only view of Auto Mode state for CLI and /manager UI.
type Status struct {
	Enabled        bool      `json:"enabled"`
	Active         bool      `json:"active"`
	Until          time.Time `json:"until,omitempty"`
	BotID          string    `json:"bot_id,omitempty"`
	EnabledBy      string    `json:"enabled_by,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
	Consecutive    int       `json:"consecutive"`
	EscalatedCount int       `json:"escalated_count"`
}

// DecideRequest is the input to Store.Decide.
type DecideRequest struct {
	ItemID    int
	AskKey    string
	Rev       uint64
	Pick      string
	Reason    string
	BotID     string
	Action    string
	RequestID string
	Mail      MailTarget
}

// DecideResult is returned by Store.Decide.
type DecideResult struct {
	Receipt    Receipt   `json:"receipt"`
	Item       todo.Item `json:"-"`
	Idempotent bool      `json:"idempotent,omitempty"`
}

// EscalateRequest is the input to Store.Escalate.
type EscalateRequest struct {
	ItemID int
	AskKey string
	Rev    uint64
	BotID  string
	Reason string
}

// Store manages $XDG_STATE_HOME/dev/auto-mode.json and auto-mode-audit.jsonl under flock.
type Store struct {
	dir         string
	now         func() time.Time
	loadProject func(string) (config.Project, error)
}

// WithClock returns a copy of s that uses now for live time checks (defaults to time.Now when nil).
func (s Store) WithClock(now func() time.Time) Store {
	s.now = now
	return s
}

// WithProjectLoader returns a copy of s that reloads project config via fn during in-flight permission checks.
func (s Store) WithProjectLoader(fn func(string) (config.Project, error)) Store {
	s.loadProject = fn
	return s
}

func (s Store) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Open returns the Store rooted at $XDG_STATE_HOME/dev.
func Open() (Store, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Store{}, err
	}
	return Store{dir: dir}, nil
}

// OpenDir returns a Store rooted at dir (for tests).
func OpenDir(dir string) Store {
	return Store{dir: dir}
}

// StatePath returns $XDG_STATE_HOME/dev/auto-mode.json.
func (s Store) StatePath() string {
	return filepath.Join(s.dir, "auto-mode.json")
}

func (s Store) lockPath() string {
	return filepath.Join(s.dir, "auto-mode.lock")
}

var processLocks sync.Map // lockPath -> *sync.Mutex

func (s Store) locked(fn func() error) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	lp := s.lockPath()
	muAny, _ := processLocks.LoadOrStore(lp, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock %s: %w", lp, err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (s Store) readLocked() (State, error) {
	data, err := os.ReadFile(s.StatePath())
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, fmt.Errorf("auto-mode state corrupt: %w", err)
	}
	return st, nil
}

func (s Store) writeLocked(st State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return openbot.WriteSnapshot(s.StatePath(), data, nil)
}

// Read returns the persisted state (missing file -> disabled zero State; corrupt file -> error).
func (s Store) Read() (State, error) {
	var st State
	err := s.locked(func() error {
		var rerr error
		st, rerr = s.readLocked()
		return rerr
	})
	return st, err
}

// Status returns the fail-closed effective status at now.
func (s Store) Status(now time.Time) (Status, error) {
	st, err := s.Read()
	if err != nil {
		return Status{}, err
	}
	return Status{
		Enabled:        st.Enabled,
		Active:         st.IsActive(now),
		Until:          st.Until,
		BotID:          st.BotID,
		EnabledBy:      st.EnabledBy,
		UpdatedAt:      st.UpdatedAt,
		Consecutive:    st.Consecutive,
		EscalatedCount: len(st.Escalations) + len(st.DialogEscalations),
	}, nil
}

// Enable turns Auto Mode on for duration (must be > 0), resetting consecutive to 0.
func (s Store) Enable(duration time.Duration, botID, enabledBy string, now time.Time) (State, error) {
	if duration <= 0 {
		return State{}, errors.New("duration must be positive")
	}
	botID = strings.TrimSpace(botID)
	enabledBy = strings.TrimSpace(enabledBy)
	if err := CheckInvisible(botID, enabledBy); err != nil {
		return State{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	var st State
	err := s.locked(func() error {
		cur, err := s.readLocked()
		if err != nil {
			return err
		}
		cur.Enabled = true
		cur.Until = now.Add(duration).UTC()
		cur.BotID = botID
		cur.EnabledBy = enabledBy
		cur.UpdatedAt = now.UTC()
		cur.Consecutive = 0
		cur.Epoch++
		cur.ActivationEpoch++
		if err := s.writeLocked(cur); err != nil {
			return err
		}
		st = cur
		return nil
	})
	return st, err
}

// Disable turns Auto Mode off and resets the consecutive fuse counter to 0.
func (s Store) Disable(by string, now time.Time) (State, error) {
	if now.IsZero() {
		now = time.Now()
	}
	var st State
	err := s.locked(func() error {
		cur, err := s.readLocked()
		if err != nil {
			return err
		}
		cur.Enabled = false
		cur.Until = time.Time{}
		cur.Consecutive = 0
		cur.Epoch++
		cur.ActivationEpoch++
		cur.UpdatedAt = now.UTC()
		if err := s.writeLocked(cur); err != nil {
			return err
		}
		st = cur
		return nil
	})
	return st, err
}

// RecordUserIntervention resets the consecutive fuse counter and clears escalations for (project, itemID).
// It is a no-op if auto-mode.json does not exist yet.
func (s Store) RecordUserIntervention(project string, itemID int, now time.Time) error {
	if _, err := os.Stat(s.StatePath()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	return s.locked(func() error {
		cur, err := s.readLocked()
		if err != nil {
			return err
		}
		changed := cur.Consecutive != 0
		cur.Consecutive = 0
		if project != "" && itemID > 0 && len(cur.Escalations) > 0 {
			before := len(cur.Escalations)
			cur.Escalations = slices.DeleteFunc(cur.Escalations, func(e Escalation) bool {
				return e.Project == project && e.ItemID == itemID
			})
			if len(cur.Escalations) != before {
				changed = true
			}
		}
		if !changed {
			return nil
		}
		cur.Epoch++
		cur.UpdatedAt = now.UTC()
		return s.writeLocked(cur)
	})
}

// RecordUserDialogIntervention resets the shared consecutive fuse counter and clears dialog escalations for (session, nonce).
// It is a no-op if auto-mode.json does not exist yet.
func (s Store) RecordUserDialogIntervention(session, nonce string, now time.Time) error {
	if _, err := os.Stat(s.StatePath()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	return s.locked(func() error {
		cur, err := s.readLocked()
		if err != nil {
			return err
		}
		changed := cur.Consecutive != 0
		cur.Consecutive = 0
		if (session != "" || nonce != "") && len(cur.DialogEscalations) > 0 {
			before := len(cur.DialogEscalations)
			cur.DialogEscalations = slices.DeleteFunc(cur.DialogEscalations, func(e DialogEscalation) bool {
				if nonce != "" {
					return e.Nonce == nonce
				}
				return session != "" && e.Session == session
			})
			if len(cur.DialogEscalations) != before {
				changed = true
			}
		}
		if !changed {
			return nil
		}
		cur.Epoch++
		cur.UpdatedAt = now.UTC()
		return s.writeLocked(cur)
	})
}

// FilterPending filters open asks through the escalation list and deterministic gate,
// logging gate-stopped cards to auto-mode-audit.jsonl without any card content.
func (s Store) FilterPending(p config.Project, botID string, items []todo.Item, now time.Time) ([]todo.Item, error) {
	if now.IsZero() {
		now = time.Now()
	}
	var allowed []todo.Item
	err := s.locked(func() error {
		st, err := s.readLocked()
		if err != nil {
			return err
		}
		for _, it := range items {
			rev := todo.ItemRev(it)
			askKey := todo.ItemAskKey(it)
			if st.IsEscalated(p.Name, it.ID, askKey, rev) {
				continue
			}
			if gerr := CheckPendingGate(st, p, botID, it, now); gerr != nil {
				var ge GateError
				code := ""
				msg := gerr.Error()
				if errors.As(gerr, &ge) {
					code = ge.Code
					msg = ge.Message
				}
				_ = s.appendAuditLocked(sanitizeStoppedEntry(AuditEntry{
					At:       now,
					Outcome:  AuditOutcomeStopped,
					Project:  p.Name,
					ItemID:   it.ID,
					AskKey:   askKey,
					Rev:      rev,
					BotID:    botID,
					GateCode: code,
					Reason:   msg,
					Source:   "pending",
				}))
				continue
			}
			allowed = append(allowed, it)
		}
		return nil
	})
	return allowed, err
}

// Escalate records (project, item_id, rev) on the persistent escalation list so the card does not return until rev changes or user intervenes.
func (s Store) Escalate(p config.Project, req EscalateRequest, now time.Time) error {
	if req.ItemID < 1 {
		return errors.New("item_id must be positive")
	}
	if req.Rev == 0 {
		return errors.New("rev is required")
	}
	req.BotID = strings.TrimSpace(req.BotID)
	req.Reason = todo.Clean(req.Reason)
	if req.Reason == "" {
		return errors.New("reason is required")
	}
	if err := CheckInvisible(req.BotID, req.Reason); err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now()
	}
	return s.locked(func() error {
		st, err := s.readLocked()
		if err != nil {
			return err
		}
		if req.BotID == "" && st.BotID != "" {
			req.BotID = st.BotID
		}
		if err := CheckStateActive(st, req.BotID, now); err != nil {
			s.logGateStopLocked(p.Name, req.ItemID, req.AskKey, req.Rev, req.BotID, "", "", "escalate", err, now)
			return err
		}
		if err := CheckProjectTodo(p); err != nil {
			s.logGateStopLocked(p.Name, req.ItemID, req.AskKey, req.Rev, req.BotID, "", "", "escalate", err, now)
			return err
		}
		if st.IsEscalated(p.Name, req.ItemID, req.AskKey, req.Rev) {
			return nil
		}
		st.Escalations = append(st.Escalations, Escalation{
			Project: p.Name,
			ItemID:  req.ItemID,
			AskKey:  req.AskKey,
			Rev:     req.Rev,
			BotID:   req.BotID,
			Reason:  safeReason(req.Reason),
			At:      now.UTC(),
		})
		st.UpdatedAt = now.UTC()
		if err := s.writeLocked(st); err != nil {
			return err
		}
		return s.appendAuditLocked(AuditEntry{
			At:       now,
			Outcome:  AuditOutcomeEscalated,
			Project:  p.Name,
			ItemID:   req.ItemID,
			AskKey:   req.AskKey,
			Rev:      req.Rev,
			BotID:    req.BotID,
			GateCode: GateEscalated,
			Reason:   safeReason(req.Reason),
			Source:   "escalate",
		})
	})
}

// Decide atomically enforces idempotency, TTL, consecutive fuse, deterministic gate, commit, and audit under auto-mode.lock.
func (s Store) Decide(p config.Project, req DecideRequest, commit func(botID string, checkItem func(todo.Item) error) (todo.AutoDecisionResult, error), now time.Time) (DecideResult, error) {
	if err := openbot.CheckRequestID(req.RequestID); err != nil {
		return DecideResult{}, err
	}
	if req.ItemID < 1 {
		return DecideResult{}, errors.New("item_id must be positive")
	}
	if req.Rev == 0 {
		return DecideResult{}, errors.New("rev is required")
	}
	if strings.TrimSpace(req.Pick) == "" {
		return DecideResult{}, errors.New("pick is required")
	}
	if strings.TrimSpace(req.Reason) == "" {
		return DecideResult{}, errors.New("reason is required")
	}
	if req.Action == "" {
		req.Action = ActionTodoAnswer
	}
	req.BotID = strings.TrimSpace(req.BotID)
	if now.IsZero() {
		now = time.Now()
	}

	var out DecideResult
	err := s.locked(func() error {
		st, err := s.readLocked()
		if err != nil {
			return err
		}
		if req.BotID == "" && st.BotID != "" {
			req.BotID = st.BotID
		}
		if req.BotID == "" {
			return errors.New("bot_id is required")
		}
		fp := decideFingerprint(p.Name, req)
		if prev, ok := st.Requests[req.RequestID]; ok {
			if prev.Fingerprint != fp {
				return ErrRequestIDConflict
			}
			out = DecideResult{Receipt: prev, Idempotent: true}
			return nil
		}

		if err := CheckDecisionGate(st, p, req, now); err != nil {
			s.logGateStopLocked(p.Name, req.ItemID, req.AskKey, req.Rev, req.BotID, req.Action, req.RequestID, "decide", err, now)
			return err
		}

		res, err := commit(req.BotID, func(it todo.Item) error {
			return CheckCardItem(it)
		})
		if err != nil {
			var ge GateError
			if errors.As(err, &ge) {
				s.logGateStopLocked(p.Name, req.ItemID, req.AskKey, req.Rev, req.BotID, req.Action, req.RequestID, "decide", err, now)
			} else if errors.Is(err, todo.ErrStaleAsk) {
				s.logGateStopLocked(p.Name, req.ItemID, req.AskKey, req.Rev, req.BotID, req.Action, req.RequestID, "decide",
					GateError{Code: GateRevMismatch, Message: "card revision changed or card is no longer open"}, now)
			}
			return err
		}

		askKey := req.AskKey
		if res.AskKey != "" {
			askKey = res.AskKey
		}
		rec := Receipt{
			RequestID:   req.RequestID,
			Fingerprint: fp,
			Project:     p.Name,
			ItemID:      req.ItemID,
			AskKey:      askKey,
			Rev:         req.Rev,
			Pick:        res.Item.Answer,
			Reason:      safeReason(req.Reason),
			BotID:       req.BotID,
			Action:      req.Action,
			DecisionSeq: res.Seq,
			At:          now.UTC(),
		}
		if st.Requests == nil {
			st.Requests = make(map[string]Receipt)
		}
		st.Requests[req.RequestID] = rec
		st.Consecutive++
		st.UpdatedAt = now.UTC()
		if err := s.writeLocked(st); err != nil {
			return err
		}
		_ = s.appendAuditLocked(AuditEntry{
			At:          now,
			Outcome:     AuditOutcomeDecided,
			Project:     p.Name,
			ItemID:      req.ItemID,
			AskKey:      askKey,
			Rev:         req.Rev,
			BotID:       req.BotID,
			Action:      req.Action,
			Reason:      safeReason(req.Reason),
			Pick:        safeReason(res.Item.Answer),
			DecisionSeq: res.Seq,
			RequestID:   req.RequestID,
			Source:      "decide",
		})
		out = DecideResult{Receipt: rec, Item: res.Item}
		return nil
	})
	return out, err
}

func (s Store) logGateStopLocked(project string, itemID int, askKey string, rev uint64, botID, action, requestID, source string, err error, now time.Time) {
	var ge GateError
	code, msg := "", err.Error()
	if errors.As(err, &ge) {
		code, msg = ge.Code, ge.Message
	}
	_ = s.appendAuditLocked(sanitizeStoppedEntry(AuditEntry{
		At:        now,
		Outcome:   AuditOutcomeStopped,
		Project:   project,
		ItemID:    itemID,
		AskKey:    askKey,
		Rev:       rev,
		BotID:     botID,
		Action:    action,
		GateCode:  code,
		Reason:    msg,
		RequestID: requestID,
		Source:    source,
	}))
}

func safeReason(text string) string {
	clean := todo.Clean(text)
	if clean == "" {
		return ""
	}
	if _, found := secrets.Check(clean); found {
		return "[redacted]"
	}
	if todo.HasSecretInText(clean) {
		return "[redacted]"
	}
	return clean
}

func decideFingerprint(project string, req DecideRequest) string {
	raw, _ := json.Marshal(struct {
		Project string     `json:"project"`
		ItemID  int        `json:"item_id"`
		AskKey  string     `json:"ask_key"`
		Rev     uint64     `json:"rev"`
		Pick    string     `json:"pick"`
		Reason  string     `json:"reason"`
		BotID   string     `json:"bot_id"`
		Action  string     `json:"action"`
		Mail    MailTarget `json:"mail"`
	}{project, req.ItemID, req.AskKey, req.Rev, req.Pick, req.Reason, req.BotID, req.Action, req.Mail})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Stamp returns a lightweight version string for auto-mode state and audit files (for SSE invalidation).
func (s Store) Stamp() string {
	stat := func(path string) string {
		fi, err := os.Stat(path)
		if err != nil {
			return "0:0"
		}
		return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
	}
	return stat(s.StatePath()) + "|" + stat(s.AuditPath())
}
