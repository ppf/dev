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

// RecordStopped appends a gate-stopped audit record without any card content.
func (s Store) RecordStopped(e AuditEntry) error {
	return s.locked(func() error {
		return s.appendAuditLocked(sanitizeStoppedEntry(e))
	})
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

// ReadAudit reads audit entries filtered by ""/"all", "decided", or "stopped" (stopped + escalated), newest first.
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
	var matched []AuditEntry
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
		if !matchesAuditFilter(e.Outcome, norm) {
			continue
		}
		matched = append(matched, e)
	}
	if err := sc.Err(); err != nil {
		return nil, 0, err
	}
	slices.Reverse(matched)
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
		return outcome == AuditOutcomeDecided || outcome == AuditOutcomeDeliveredUnconfirmed
	case "stopped":
		return outcome == AuditOutcomeStopped || outcome == AuditOutcomeEscalated
	case "escalated":
		return outcome == AuditOutcomeEscalated
	default:
		return outcome == filter
	}
}
