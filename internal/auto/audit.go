package auto

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/secrets"
)

// Audit outcome values written to $XDG_STATE_HOME/dev/auto-mode-audit.jsonl.
const (
	AuditOutcomeDecided              = "decided"
	AuditOutcomeDeliveredUnconfirmed = "delivered_unconfirmed"
	AuditOutcomeStopped              = "stopped"
	AuditOutcomeEscalated            = "escalated"
	// AuditOutcomeStarted is written before a decision is sent or committed, AuditOutcomeUnconfirmed when an error after
	// that leaves its outcome open, AuditOutcomeNotSent when nothing left dev. ReadAudit shows a started one only while
	// no later record of its request closed it.
	AuditOutcomeStarted     = "started"
	AuditOutcomeUnconfirmed = "unconfirmed"
	AuditOutcomeNotSent     = "not_sent"
)

// AuditEntry is one JSONL record in $XDG_STATE_HOME/dev/auto-mode-audit.jsonl.
// Stopped entries never contain card or dialog content so restricted project text cannot leak.
type AuditEntry struct {
	At            time.Time `json:"at"`
	Outcome       string    `json:"outcome"`
	Kind          string    `json:"kind,omitempty"`
	Project       string    `json:"project"`
	ItemID        int       `json:"item_id,omitempty"`
	AskKey        string    `json:"ask_key,omitempty"`
	Rev           uint64    `json:"rev,omitempty"`
	Session       string    `json:"session,omitempty"`
	Nonce         string    `json:"nonce,omitempty"`
	Key           string    `json:"key,omitempty"`
	Tool          string    `json:"tool,omitempty"`
	CommandSHA256 string    `json:"command_sha256,omitempty"`
	BotID         string    `json:"bot_id,omitempty"`
	Action        string    `json:"action,omitempty"`
	GateCode      string    `json:"gate_code,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	Error         string    `json:"error,omitempty"`
	Pick          string    `json:"pick,omitempty"`
	DecisionSeq   uint64    `json:"decision_seq,omitempty"`
	RequestID     string    `json:"request_id,omitempty"`
	Source        string    `json:"source,omitempty"`
}

// AuditPath returns $XDG_STATE_HOME/dev/auto-mode-audit.jsonl.
func (s Store) AuditPath() string {
	return filepath.Join(s.dir, "auto-mode-audit.jsonl")
}

// stoppedAuditKey deduplicates repeated gate-stop audit records so polling does not spam the audit log or bump StreamVersion.
type stoppedAuditKey struct {
	Project  string
	ItemID   int
	Rev      uint64
	GateCode string
}

// RecordStopped appends a gate-stopped audit record without any card content (at most once per project/item_id/rev/code).
func (s Store) RecordStopped(e AuditEntry) error {
	return s.locked(func() error {
		return s.appendStoppedOnceLocked(e, nil)
	})
}

func (s Store) readStoppedKeysLocked() map[stoppedAuditKey]bool {
	seen := make(map[stoppedAuditKey]bool)
	f, err := os.Open(s.AuditPath())
	if err != nil {
		return seen
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e AuditEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Outcome != AuditOutcomeStopped {
			continue
		}
		seen[stoppedAuditKey{e.Project, e.ItemID, e.Rev, e.GateCode}] = true
	}
	return seen
}

func (s Store) appendStoppedOnceLocked(e AuditEntry, seen map[stoppedAuditKey]bool) error {
	e = sanitizeStoppedEntry(e)
	if seen == nil {
		seen = s.readStoppedKeysLocked()
	}
	key := stoppedAuditKey{e.Project, e.ItemID, e.Rev, e.GateCode}
	if seen[key] {
		return nil
	}
	if err := s.appendAuditLocked(e); err != nil {
		return err
	}
	seen[key] = true
	return nil
}

func (s Store) checkAuditWritableLocked() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.AuditPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func sanitizeStoppedEntry(e AuditEntry) AuditEntry {
	e.Outcome = AuditOutcomeStopped
	e.Pick = ""
	if CheckInvisible(e.BotID) != nil {
		e.BotID = ""
	}
	if CheckInvisible(e.Action) != nil {
		e.Action = ""
	}
	if CheckInvisible(e.Session) != nil {
		e.Session = ""
	}
	if CheckInvisible(e.Tool) != nil {
		e.Tool = ""
	}
	if CheckInvisible(e.Nonce) != nil {
		e.Nonce = ""
	}
	if CheckInvisible(e.Key) != nil {
		e.Key = ""
	}
	if e.Reason != "" {
		if _, found := secrets.Check(e.Reason); found || CheckInvisible(e.Reason) != nil {
			e.Reason = e.GateCode
		}
	}
	return e
}

func (s Store) appendAuditLocked(e AuditEntry) error {
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	} else {
		e.At = e.At.UTC()
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.AuditPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// ReadAudit reads audit entries filtered by ""/"all", "decided" (also started and unconfirmed), or "stopped" (stopped + escalated), newest first.
func (s Store) ReadAudit(filter string, limit int) ([]AuditEntry, int, error) {
	f, err := os.Open(s.AuditPath())
	if errors.Is(err, fs.ErrNotExist) {
		return []AuditEntry{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()

	norm := strings.ToLower(strings.TrimSpace(filter))
	var all []AuditEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e AuditEntry
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		all = append(all, e)
	}
	if err := sc.Err(); err != nil {
		return nil, 0, err
	}
	closed, decided := map[string]bool{}, map[string]bool{}
	var matched []AuditEntry
	for _, e := range slices.Backward(all) {
		switch e.Outcome {
		case AuditOutcomeDecided:
			if decided[e.RequestID] { // written again after a failed state write
				continue
			}
			decided[e.RequestID], closed[e.RequestID] = true, true
		case AuditOutcomeUnconfirmed:
			closed[e.RequestID] = true
		case AuditOutcomeStarted:
			if closed[e.RequestID] {
				continue
			}
		}
		if matchesAuditFilter(e.Outcome, norm) {
			matched = append(matched, e)
		}
	}
	total := len(matched)
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	if matched == nil {
		matched = []AuditEntry{}
	}
	return matched, total, nil
}

func matchesAuditFilter(outcome, filter string) bool {
	switch filter {
	case "", "all":
		return true
	case "decided":
		return outcome == AuditOutcomeDecided || outcome == AuditOutcomeDeliveredUnconfirmed ||
			outcome == AuditOutcomeStarted || outcome == AuditOutcomeUnconfirmed
	case "stopped":
		return outcome == AuditOutcomeStopped || outcome == AuditOutcomeEscalated
	case "escalated":
		return outcome == AuditOutcomeEscalated
	default:
		return outcome == filter
	}
}
