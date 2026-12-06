package inbox

import (
	"crypto/rand"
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
	"time"

	"github.com/ppf/dev/internal/config"
)

// ApprovalTTL is how long an issued hand-on brief approval remains valid before expiring.
const ApprovalTTL = 24 * time.Hour

const approvalPruneAge = 7 * 24 * time.Hour

// ExactSum returns the full hex SHA-256 of exact bytes of text (without collapsing whitespace).
func ExactSum(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// Approval binds a user's hand-on decision to an immutable snapshot of the brief, ask revision, and target boss.
type Approval struct {
	ID          string `json:"id"`
	TargetBoss  string `json:"target_boss"`
	Brief       string `json:"brief"`
	BriefSHA256 string `json:"brief_sha256"`
	AskID       int    `json:"ask_id"`
	Revision    int    `json:"revision"`
	Via         string `json:"via,omitempty"`
	IssuedAt    int64  `json:"issued_at"`
	ExpiresAt   int64  `json:"expires_at"`
	ConsumedAt  int64  `json:"consumed_at,omitempty"`
}

func (s Handoffs) approvalsPath() string {
	return strings.TrimSuffix(s.path, ".json") + ".approvals.json"
}

func (s Handoffs) readApprovals() ([]Approval, error) {
	all := []Approval{}
	data, err := os.ReadFile(s.approvalsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("approvals %s: %w", s.approvalsPath(), err)
	}
	return all, nil
}

// IssueApproval records an immutable snapshot approval tied to targetBoss, exact brief bytes, askID, and revision.
func (s Handoffs) IssueApproval(targetBoss, brief string, askID, revision int, via string, now time.Time) (Approval, error) {
	targetBoss = strings.TrimSpace(targetBoss)
	if targetBoss == "" {
		return Approval{}, errors.New("hand-on approval requires a target boss")
	}
	if brief == "" {
		return Approval{}, errors.New("hand-on approval requires a non-empty brief")
	}
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	a := Approval{
		ID:          hex.EncodeToString(raw),
		TargetBoss:  targetBoss,
		Brief:       brief,
		BriefSHA256: ExactSum(brief),
		AskID:       askID,
		Revision:    revision,
		Via:         via,
		IssuedAt:    now.Unix(),
		ExpiresAt:   now.Add(ApprovalTTL).Unix(),
	}
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return Approval{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return Approval{}, err
	}
	cutoff := now.Add(-approvalPruneAge).Unix()
	kept := make([]Approval, 0, len(all)+1)
	for _, x := range all {
		if x.ExpiresAt >= cutoff {
			kept = append(kept, x)
		}
	}
	kept = append(kept, a)
	if err := writeJSON(p, kept); err != nil {
		return Approval{}, err
	}
	return a, nil
}

// ClaimApproval atomically verifies and marks id consumed for targetBoss and exact brief bytes.
func (s Handoffs) ClaimApproval(id, targetBoss, brief string, now time.Time) (Approval, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Approval{}, errors.New("empty --approval id")
	}
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return Approval{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return Approval{}, err
	}
	i := slices.IndexFunc(all, func(a Approval) bool { return a.ID == id })
	if i < 0 {
		return Approval{}, fmt.Errorf("--approval %s: unknown approval id", id)
	}
	a := all[i]
	switch {
	case a.ConsumedAt > 0:
		return Approval{}, fmt.Errorf("--approval %s: already used", id)
	case now.Unix() >= a.ExpiresAt:
		return Approval{}, fmt.Errorf("--approval %s: expired: ask the user again", id)
	case !strings.EqualFold(a.TargetBoss, targetBoss):
		return Approval{}, fmt.Errorf("--approval %s: approved for %s, not %s", id, a.TargetBoss, targetBoss)
	case ExactSum(brief) != a.BriefSHA256:
		return Approval{}, fmt.Errorf("--approval %s: brief changed since the user approved ask #%d (rev %d): revise and ask again", id, a.AskID, a.Revision)
	}
	a.ConsumedAt = now.Unix()
	all[i] = a
	if err := writeJSON(p, all); err != nil {
		return Approval{}, err
	}
	return a, nil
}

// ReleaseApproval restores a claimed approval when delivery definitively failed before anything reached the boss.
func (s Handoffs) ReleaseApproval(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(a Approval) bool { return a.ID == id })
	if i < 0 || all[i].ConsumedAt == 0 {
		return nil
	}
	all[i].ConsumedAt = 0
	return writeJSON(p, all)
}

// GetApproval returns an approval record by id without claiming it.
func (s Handoffs) GetApproval(id string) (Approval, bool, error) {
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return Approval{}, false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return Approval{}, false, err
	}
	i := slices.IndexFunc(all, func(a Approval) bool { return a.ID == id })
	if i < 0 {
		return Approval{}, false, nil
	}
	return all[i], true, nil
}

func pendingManagerPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	name := strings.Trim(unsafe.ReplaceAllString(socket, "_"), "_")
	return filepath.Join(dir, "inbox", "pending-manager-"+name+".json"), nil
}

// AddPendingManagerNote queues a note for the manager to receive at its next start while offline.
func AddPendingManagerNote(socket string, n Note) error {
	p, err := pendingManagerPath(socket)
	if err != nil {
		return err
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all := []Note{}
	data, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &all); err != nil {
			return fmt.Errorf("pending manager notes %s: %w", p, err)
		}
	}
	return writeJSON(p, append(all, n))
}

// DrainPendingManagerNotes takes and clears any queued notes waiting for the manager while it was offline.
func DrainPendingManagerNotes(socket string) ([]Note, error) {
	var out []Note
	err := DrainPendingManagerNotesWith(socket, func(notes []Note) error {
		out = notes
		return nil
	})
	return out, err
}

// DrainPendingManagerNotesWith reads any queued offline manager notes under lock, passes them to deliver, and removes
// the pending file only when deliver succeeds.
func DrainPendingManagerNotesWith(socket string, deliver func([]Note) error) error {
	p, err := pendingManagerPath(socket)
	if err != nil {
		return err
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var all []Note
	if len(data) > 0 {
		if err := json.Unmarshal(data, &all); err != nil {
			return fmt.Errorf("pending manager notes %s: %w", p, err)
		}
	}
	if len(all) > 0 && deliver != nil {
		if err := deliver(all); err != nil {
			return err
		}
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
