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
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/todo"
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
		return Approval{}, fmt.Errorf("--approval %s: expired: %s again", id, PutUpCard)
	case !strings.EqualFold(a.TargetBoss, targetBoss):
		return Approval{}, fmt.Errorf("--approval %s: approved for %s, not %s", id, a.TargetBoss, targetBoss)
	case ExactSum(brief) != a.BriefSHA256:
		return Approval{}, fmt.Errorf("--approval %s: brief changed since the user approved ask #%d (rev %d): send that brief unchanged, or %s with the new one", id, a.AskID, a.Revision, PutUpCard)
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

// RevokeApprovals drops the approvals of brief on ask askID, as the user took their answer back; a claimed one too, so a
// send that fails doesn't bring it back (ReleaseApproval).
func (s Handoffs) RevokeApprovals(askID int, brief string) error {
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
	n := len(all)
	all = slices.DeleteFunc(all, func(a Approval) bool {
		return a.AskID == askID && a.BriefSHA256 == ExactSum(brief)
	})
	if len(all) == n {
		return nil
	}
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

// pendingPath is the file of the notes waiting for closed boss's next start on the tmux server at socket.
func pendingPath(socket, boss string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	// Both keyed as their own: two names or sockets that read alike in a file name stay two
	return filepath.Join(dir, "inbox", "pending-"+todo.SessionKey(boss)+"-"+config.ServerKey(socket)+".json"), nil
}

// AddPendingNote queues n for boss, closed, to get at its next start.
func AddPendingNote(socket, boss string, n Note) error {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return err
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := readPending(p)
	if err != nil {
		return err
	}
	// Its own, so a drain knows it again (Box.drainPending)
	n.Key += pendingMark + strconv.FormatInt(time.Now().UnixNano(), 10)
	return writeJSON(p, append(all, n))
}

// pendingMark comes before the time in a pending note's key; an older dev's has none.
const pendingMark = "\x00pending "

func readPending(path string) ([]Note, error) {
	all := []Note{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(data) == 0 {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("pending notes %s: %w", path, err)
	}
	return all, nil
}

// WithdrawPending drops the newest answer to item id, text, still waiting for closed boss's next start, if any.
func WithdrawPending(socket, boss string, id int, text string) error {
	return changePending(socket, boss, func(all []Note) ([]Note, error) {
		for i, n := range slices.Backward(all) {
			if n.Kind == Answered && strings.HasPrefix(n.Text, answerPrefix(id, text)) {
				return slices.Delete(all, i, i+1), nil
			}
		}
		return all, nil
	})
}

// DrainPending passes the notes queued for boss while it was closed (AddPendingNote) to deliver, under their lock, and
// removes them only when that succeeds.
func DrainPending(socket, boss string, deliver func([]Note) error) error {
	return changePending(socket, boss, func(all []Note) ([]Note, error) {
		if len(all) == 0 {
			return nil, nil
		}
		return nil, deliver(all)
	})
}

// changePending writes what f leaves of the notes pending for boss, under their lock; none left removes the file.
func changePending(socket, boss string, f func([]Note) ([]Note, error)) error {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return err
	}
	// Before the lock: most calls find none, and leave no lock file
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := readPending(p)
	if err != nil {
		return err
	}
	had := len(all)
	left, err := f(all)
	if err != nil {
		return err
	}
	switch {
	case len(left) > 0 && len(left) == had:
		return nil
	case len(left) > 0:
		return writeJSON(p, left)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
