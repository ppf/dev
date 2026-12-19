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
	"github.com/ppf/dev/internal/tmux"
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
	SentAt      int64  `json:"sent_at,omitempty"`
	RevokedAt   int64  `json:"revoked_at,omitempty"`
	ReportedAt  int64  `json:"reported_at,omitempty"`
}

// ApprovalBlockReason classifies why WithBatchApprovalLock refused to deliver an approval-gated note.
type ApprovalBlockReason string

const (
	BlockRevoked        ApprovalBlockReason = "revoked"
	BlockExpired        ApprovalBlockReason = "expired"
	BlockAlreadySent    ApprovalBlockReason = "already_sent"
	BlockTargetMismatch ApprovalBlockReason = "target_mismatch"
)

// ErrApprovalRevoked is returned when a hand-on approval is revoked before the order is queued or pasted.
var (
	ErrApprovalRevoked        = errors.New("approval revoked before delivery")
	ErrApprovalExpired        = errors.New("approval expired before delivery")
	ErrApprovalAlreadySent    = errors.New("approval already sent")
	ErrApprovalTargetMismatch = errors.New("approval target boss mismatch")
)

// RevokeStatus reports what RevokeApprovalWithStatus found when revoking an approval.
type RevokeStatus struct {
	Found       bool
	Consumed    bool
	AlreadySent bool
	TargetBoss  string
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
		// Never prune a claimed, unrevoked approval that has not yet been delivered or still sits in pending.json
		// (e.g. an uncertain delivery to a closed boss).
		if x.ExpiresAt >= cutoff || (x.ConsumedAt > 0 && x.RevokedAt == 0 && (x.SentAt == 0 || pendingHasApproval(s.socket, x.TargetBoss, x.ID))) {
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
	case a.RevokedAt > 0:
		return Approval{}, fmt.Errorf("--approval %s: %w", id, ErrApprovalRevoked)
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
	if i < 0 || all[i].ConsumedAt == 0 || all[i].RevokedAt > 0 || all[i].SentAt > 0 {
		return nil
	}
	all[i].ConsumedAt = 0
	return writeJSON(p, all)
}

// RevokeApproval removes the exact approval of a withdrawn answer, even if a send has already claimed it.
func (s Handoffs) RevokeApproval(id string) error {
	_, err := s.RevokeApprovalWithStatus(id)
	return err
}

// RevokeApprovalWithStatus removes the exact approval under the approvals lock and reports whether it had already
// been claimed or irreversibly sent.
func (s Handoffs) RevokeApprovalWithStatus(id string) (RevokeStatus, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return RevokeStatus{}, nil
	}
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return RevokeStatus{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return RevokeStatus{}, err
	}
	i := slices.IndexFunc(all, func(a Approval) bool { return a.ID == id })
	if i < 0 || all[i].RevokedAt > 0 {
		return RevokeStatus{}, nil
	}
	a := all[i]
	st := RevokeStatus{
		Found:       true,
		Consumed:    a.ConsumedAt > 0,
		AlreadySent: a.SentAt > 0,
		TargetBoss:  a.TargetBoss,
	}
	all[i].RevokedAt = time.Now().Unix()
	if err := writeJSON(p, all); err != nil {
		return RevokeStatus{}, err
	}
	return st, nil
}

// WithApprovalLock holds the approvals file lock across the final consent check and the irreversible send fn.
// If fn reports sent=true, SentAt is recorded before releasing the lock so any subsequent revoke sees AlreadySent.
func (s Handoffs) WithApprovalLock(id, targetBoss, brief string, now time.Time, fn func() (sent bool, err error)) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("empty --approval id")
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
	if i < 0 {
		return fmt.Errorf("--approval %s: %w", id, ErrApprovalRevoked)
	}
	a := all[i]
	switch {
	case a.RevokedAt > 0:
		return fmt.Errorf("--approval %s: %w", id, ErrApprovalRevoked)
	case a.ConsumedAt == 0:
		return fmt.Errorf("--approval %s: not claimed", id)
	case a.SentAt > 0:
		return fmt.Errorf("--approval %s: already sent", id)
	case now.Unix() >= a.ExpiresAt:
		return fmt.Errorf("--approval %s: expired: %s again", id, PutUpCard)
	case !strings.EqualFold(a.TargetBoss, targetBoss):
		return fmt.Errorf("--approval %s: approved for %s, not %s", id, a.TargetBoss, targetBoss)
	case ExactSum(brief) != a.BriefSHA256:
		return fmt.Errorf("--approval %s: brief changed since the user approved ask #%d (rev %d): send that brief unchanged, or %s with the new one", id, a.AskID, a.Revision, PutUpCard)
	}
	sent, sendErr := fn()
	if sent {
		all[i].SentAt = now.Unix()
		if werr := writeJSON(p, all); werr != nil {
			return errors.Join(sendErr, werr)
		}
	}
	return sendErr
}

// ApprovalReadyToQueue verifies under the approvals lock that id is claimed, unrevoked, unsent,
// unexpired, and bound to targetBoss before queuing a note into pending.json or a boss inbox.
func (s Handoffs) ApprovalReadyToQueue(id, targetBoss string, now time.Time) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrApprovalRevoked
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
	if i < 0 || all[i].RevokedAt > 0 || all[i].ConsumedAt == 0 {
		return fmt.Errorf("--approval %s: %w", id, ErrApprovalRevoked)
	}
	a := all[i]
	switch {
	case a.SentAt > 0:
		return fmt.Errorf("--approval %s: %w", id, ErrApprovalAlreadySent)
	case now.Unix() >= a.ExpiresAt:
		return fmt.Errorf("--approval %s: %w", id, ErrApprovalExpired)
	case targetBoss != "" && !strings.EqualFold(a.TargetBoss, targetBoss):
		return fmt.Errorf("--approval %s: %w (approved for %s, not %s)", id, ErrApprovalTargetMismatch, a.TargetBoss, targetBoss)
	}
	return nil
}

// WithBatchApprovalLock holds the approvals file lock across the final consent check and an irreversible batch send.
// Any id that is missing, unclaimed, revoked, expired, already sent, or bound to another boss is returned in blocked with its
// distinct ApprovalBlockReason without calling fn. The clock now (defaulting to time.Now when nil) is read inside the lock
// immediately before validation so an approval expiring while waiting for the lock cannot be authorized. When fn returns
// sent=true (including unknown transport outcomes), SentAt is stamped before releasing the lock so concurrent revocations
// see AlreadySent and no second delivery can occur.
// Callers must never acquire pending or inbox locks inside fn (lock order: deliveries -> legacy -> pending -> inbox -> approvals).
func (s Handoffs) WithBatchApprovalLock(targetBoss string, ids []string, now func() time.Time, fn func() (sent bool, err error)) (blocked map[string]ApprovalBlockReason, err error) {
	want := make(map[string]bool, len(ids))
	for _, raw := range ids {
		if id := strings.TrimSpace(raw); id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		_, err := fn()
		return nil, err
	}
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	checkedAt := now()
	foundIdx := make(map[string]int, len(want))
	for i, a := range all {
		if want[a.ID] {
			foundIdx[a.ID] = i
		}
	}
	validIdx := make(map[string]int, len(want))
	for id := range want {
		idx, ok := foundIdx[id]
		if !ok {
			if blocked == nil {
				blocked = make(map[string]ApprovalBlockReason)
			}
			blocked[id] = BlockRevoked
			continue
		}
		a := all[idx]
		switch {
		case a.ConsumedAt == 0 || a.RevokedAt > 0:
			if blocked == nil {
				blocked = make(map[string]ApprovalBlockReason)
			}
			blocked[id] = BlockRevoked
		case targetBoss != "" && !strings.EqualFold(a.TargetBoss, targetBoss):
			if blocked == nil {
				blocked = make(map[string]ApprovalBlockReason)
			}
			blocked[id] = BlockTargetMismatch
		case a.SentAt > 0:
			if blocked == nil {
				blocked = make(map[string]ApprovalBlockReason)
			}
			blocked[id] = BlockAlreadySent
		case checkedAt.Unix() >= a.ExpiresAt:
			if blocked == nil {
				blocked = make(map[string]ApprovalBlockReason)
			}
			blocked[id] = BlockExpired
		default:
			validIdx[id] = idx
		}
	}
	if len(blocked) > 0 {
		return blocked, nil
	}
	sent, sendErr := fn()
	if sent {
		ts := checkedAt.Unix()
		for _, idx := range validIdx {
			if all[idx].SentAt == 0 {
				all[idx].SentAt = ts
			}
		}
		if werr := writeJSON(p, all); werr != nil {
			return nil, errors.Join(sendErr, werr)
		}
	}
	return nil, sendErr
}

// approvalDeliveryCheck inspects id under the approvals lock after a flush removed the note from the inbox.
// It returns sent=true when SentAt is recorded without an unconfirmed-delivery report (ReportedAt == 0);
// otherwise sent=false with blockErr explaining why it was not sent, ioErr if approvals state could not be read,
// or (false, nil, nil) when delivery is unconfirmed or the approval is still unblocked.
func (s Handoffs) approvalDeliveryCheck(id, targetBoss string, now func() time.Time) (sent bool, blockErr, ioErr error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, ErrApprovalRevoked, nil
	}
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return false, nil, err
	}
	if now == nil {
		now = time.Now
	}
	checkedAt := now()
	i := slices.IndexFunc(all, func(a Approval) bool { return a.ID == id })
	if i < 0 || all[i].ConsumedAt == 0 {
		return false, fmt.Errorf("--approval %s: %w", id, ErrApprovalRevoked), nil
	}
	a := all[i]
	if targetBoss != "" && !strings.EqualFold(a.TargetBoss, targetBoss) {
		return false, fmt.Errorf("--approval %s: %w (approved for %s, not %s)", id, ErrApprovalTargetMismatch, a.TargetBoss, targetBoss), nil
	}
	if a.SentAt > 0 {
		if a.ReportedAt > 0 {
			return false, nil, nil
		}
		return true, nil, nil
	}
	switch {
	case a.RevokedAt > 0:
		return false, fmt.Errorf("--approval %s: %w", id, ErrApprovalRevoked), nil
	case checkedAt.Unix() >= a.ExpiresAt:
		return false, fmt.Errorf("--approval %s: %w", id, ErrApprovalExpired), nil
	default:
		return false, nil, nil
	}
}

// ClaimApprovalReport atomically marks id as reported (ReportedAt = now) once so unconfirmed-delivery reports
// are emitted at most once across concurrent hooks, Watch ticks, and restarts.
func (s Handoffs) ClaimApprovalReport(id string, now time.Time) (a Approval, claimed bool, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Approval{}, false, nil
	}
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
	i := slices.IndexFunc(all, func(cur Approval) bool { return cur.ID == id })
	if i < 0 {
		return Approval{}, false, nil
	}
	if all[i].ReportedAt > 0 || all[i].RevokedAt > 0 {
		return all[i], false, nil
	}
	all[i].ReportedAt = now.Unix()
	if err := writeJSON(p, all); err != nil {
		return Approval{}, false, err
	}
	return all[i], true, nil
}

// UnclaimApprovalReport clears ReportedAt when every attempt to queue the unconfirmed-delivery report failed.
func (s Handoffs) UnclaimApprovalReport(id string) error {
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
	i := slices.IndexFunc(all, func(cur Approval) bool { return cur.ID == id })
	if i < 0 || all[i].ReportedAt == 0 {
		return nil
	}
	all[i].ReportedAt = 0
	return writeJSON(p, all)
}

// ApprovalExists reports whether approval id is still present (not revoked) in approvals.json.
func (s Handoffs) ApprovalExists(id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	revoked, err := s.revokedApprovalSet([]string{id})
	if err != nil {
		return false, err
	}
	return !revoked[id], nil
}

func (s Handoffs) revokedApprovalSet(ids []string) (map[string]bool, error) {
	want := make(map[string]bool, len(ids))
	for _, raw := range ids {
		if id := strings.TrimSpace(raw); id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	p := s.approvalsPath()
	lock, err := lockPath(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.readApprovals()
	if err != nil {
		return nil, err
	}
	// Fail closed: an approval is valid for delivery ONLY when present, claimed, and not revoked.
	// Never equate missing proof with permission.
	valid := make(map[string]bool, len(all))
	for _, a := range all {
		if a.ConsumedAt > 0 && a.RevokedAt == 0 {
			valid[a.ID] = true
		}
	}
	revoked := make(map[string]bool)
	for id := range want {
		if !valid[id] {
			revoked[id] = true
		}
	}
	return revoked, nil
}

// MarkApprovalsSent records SentAt on delivered approvals so they can be pruned normally after approvalPruneAge.
func (s Handoffs) MarkApprovalsSent(ids []string, now time.Time) error {
	want := make(map[string]bool, len(ids))
	for _, raw := range ids {
		if id := strings.TrimSpace(raw); id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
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
	changed := false
	for i := range all {
		if want[all[i].ID] && all[i].SentAt == 0 {
			all[i].SentAt = now.Unix()
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return writeJSON(p, all)
}

// HasSentApprovalHandoff reports whether handoffs.json already holds a completed (non-Pending) record for approval id.
func (s Handoffs) HasSentApprovalHandoff(id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	lock, err := lockPath(s.path)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return false, err
	}
	wantGo := "approval:" + id
	for _, h := range all {
		if !h.Pending && h.Go == wantGo {
			return true, nil
		}
	}
	return false, nil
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
	if i < 0 || all[i].RevokedAt > 0 {
		return Approval{}, false, nil
	}
	return all[i], true, nil
}
func stripPendingMark(key string) string {
	base, _, _ := strings.Cut(key, pendingMark)
	return base
}

// addPendingNotes adds notes to closed boss's pending queue, keeping each note's semantic Key intact
// and recording a unique TransferID (and optional SkipSession so a closing session cannot reclaim them).
// When prepend is true, notes are placed ahead of closed-time notes (after any already carrying skipSession).
func addPendingNotes(socket, boss string, notes []Note, prepend bool, skipSession string) ([]string, error) {
	if len(notes) == 0 {
		return nil, nil
	}
	p, err := pendingPath(socket, boss)
	if err != nil {
		return nil, err
	}
	if err := adoptLegacyPending(filepath.Dir(p), socket, boss, ""); err != nil {
		return nil, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readPending(p)
	if err != nil {
		return nil, err
	}
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	tagged := make([]Note, 0, len(notes))
	ids := make([]string, 0, len(notes))
	updated := false
	for i, n := range notes {
		if n.DeliveryID != "" && slices.ContainsFunc(all, func(q Note) bool { return q.DeliveryID == n.DeliveryID }) {
			continue
		}
		tid := stamp + "-" + strconv.Itoa(i)
		if sure(n) {
			if idx := slices.IndexFunc(all, func(q Note) bool { return q.Key == n.Key }); idx >= 0 {
				all[idx].Box = ""
				all[idx].Socket = socket
				all[idx].Boss = boss
				all[idx].TransferID = tid
				all[idx].SkipSession = skipSession
				ids = append(ids, tid)
				updated = true
				continue
			}
		} else {
			n.Key = stripPendingMark(n.Key)
		}
		// Unique per note even within the same nanosecond, separate from semantic Key.
		n.TransferID = tid
		n.SkipSession = skipSession
		n.Box = ""
		n.Socket = socket
		n.Boss = boss
		tagged = append(tagged, n)
		ids = append(ids, n.TransferID)
	}
	if len(tagged) == 0 && !updated {
		return nil, nil
	}
	var next []Note
	if prepend && len(tagged) > 0 {
		// Insert after any notes already carried for the same closing session, ahead of closed-time notes.
		at := 0
		if skipSession != "" {
			for at < len(all) && all[at].SkipSession == skipSession {
				at++
			}
		}
		next = make([]Note, 0, len(all)+len(tagged))
		next = append(next, all[:at]...)
		next = append(next, tagged...)
		next = append(next, all[at:]...)
	} else {
		next = append(all, tagged...)
	}
	if err := writeJSON(p, next); err != nil {
		return nil, err
	}
	return ids, nil
}

// removePendingTransfers removes notes whose TransferID is in ids from boss's pending queue and returns them.
func removePendingTransfers(socket, boss string, ids []string) ([]Note, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var removed []Note
	err := changePendingNotes(socket, boss, func(all []Note) ([]Note, error) {
		var kept []Note
		for _, n := range all {
			if n.TransferID != "" && slices.Contains(ids, n.TransferID) {
				if sure(n) {
					n.TransferID = ""
					n.SkipSession = ""
					kept = append(kept, n)
				}
				n.TransferID = ""
				n.SkipSession = ""
				n.Box = ""
				n.Socket = ""
				n.Boss = ""
				removed = append(removed, n)
			} else {
				kept = append(kept, n)
			}
		}
		return kept, nil
	})
	return removed, err
}

func combinedUndelivered(inFlight *flight, notes []Note) []Note {
	var out []Note
	if inFlight != nil && len(inFlight.Notes) > 0 {
		out = append(out, inFlight.Notes...)
	}
	out = append(out, notes...)
	return out
}

// managerSessionPath tracks the last live manager tmux session (<id>-<created>) on the tmux server at socket.
// Uses a .session suffix so *.json globs over the inbox directory ignore it.
func managerSessionPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "manager-session-"+config.ServerKey(socket)+".session"), nil
}

// carryManagerClosing moves any undelivered notes from the closing manager's session-keyed inbox into
// the name-keyed pending queue, tagged with SkipSession so the closing session cannot drain them back
// before tmux kills it. Prompt provenance and spent-pick state stay scoped to the closing session's inbox.
func carryManagerClosing(c *tmux.Client) (undo func() error, err error) {
	v, err := view(c, tmux.SessionTarget(Manager))
	if err != nil || v.Herd == "" || v.Socket == "" || v.ID == "" || v.Created == "" {
		return nil, err
	}
	closingKey := v.ID + "-" + v.Created
	box, err := Open(v.Socket, closingKey)
	if err != nil {
		return nil, err
	}
	origNotes, origInFlight, err := box.takeUndelivered()
	if err != nil {
		return nil, err
	}
	carried := combinedUndelivered(origInFlight, origNotes)
	if len(carried) == 0 {
		return nil, nil
	}
	ids, err := addPendingNotes(v.Socket, Manager, carried, false, closingKey)
	if err != nil {
		return nil, errors.Join(err, box.restoreUndelivered(origNotes, origInFlight))
	}
	return func() error {
		removed, rerr := removePendingTransfers(v.Socket, Manager, ids)
		if len(removed) == 0 {
			return rerr
		}
		if len(removed) == len(carried) {
			return errors.Join(rerr, box.restoreUndelivered(origNotes, origInFlight))
		}
		return errors.Join(rerr, box.restoreUndelivered(removed, nil))
	}, nil
}

// carryPriorManager migrates any undelivered notes left in a previous manager session's inbox (e.g. after a raw
// tmux kill-session or crash that bypassed BossClosing) ahead of notes queued while closed, then records current.
func carryPriorManager(socket, current string) error {
	if socket == "" || current == "" {
		return nil
	}
	p, err := managerSessionPath(socket)
	if err != nil {
		return err
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	raw, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	prev := strings.TrimSpace(string(raw))
	if prev == current {
		return nil
	}
	if prev != "" {
		if boxSessionOlder(boxFileName(socket, current), boxFileName(socket, prev), socket) {
			return fmt.Errorf("inbox: manager session %s superseded by %s", current, prev)
		}
		prevBox, err := Open(socket, prev)
		if err != nil {
			return err
		}
		// Migrate pre-upgrade session-scoped GoSpent claims into the durable cross-restart store BEFORE moving notes or
		// advancing the manager-session pointer: if claim import fails, stay fail-closed and retryable so legacy claims
		// held only in the old inbox can never be replayed once writes recover.
		spent, err := prevBox.GoSpentCopy()
		if err != nil {
			return fmt.Errorf("reading prior manager claims from %s: %w", prev, err)
		}
		if len(spent) > 0 {
			claims, err := OpenMessageClaims()
			if err != nil {
				return fmt.Errorf("opening durable message claims: %w", err)
			}
			if err := claims.ImportClaims(spent); err != nil {
				return fmt.Errorf("importing prior manager claims from %s: %w", prev, err)
			}
		}
		origNotes, origInFlight, err := prevBox.takeUndelivered()
		if err != nil {
			return err
		}
		if carried := combinedUndelivered(origInFlight, origNotes); len(carried) > 0 {
			if _, err := addPendingNotes(socket, Manager, carried, true, prev); err != nil {
				return errors.Join(err, prevBox.restoreUndelivered(origNotes, origInFlight))
			}
		}
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(current+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

const (
	deliveryPending   = "pending"
	deliveryDelivered = "delivered"
)

type deliveryRecord struct {
	ID            string `json:"id"`
	State         string `json:"state"`                    // "pending" | "delivered"
	TargetSession string `json:"target_session,omitempty"` // "" means closed-boss pending queue
}

// DeliverOnce serializes and deduplicates delivery of deliveryID to boss across all boss sessions (running, restarted,
// or closed/pending) on socket under the boss-wide delivery lock:
//   - If deliveryID is already "delivered", send is skipped and (Fate{Queued: true}, true, nil) is returned.
//   - For a closed boss (targetSession == ""), the closed-boss pending queue itself is the durable source of truth:
//     if pending already holds deliveryID (from an earlier attempt whose ledger write failed), DeliverOnce promotes the
//     ledger to "delivered" and skips send; otherwise it calls send WITHOUT writing a blocking "pending" reservation
//     first (so a failed queue write or crash before writing never blocks retries), and records "delivered" after
//     fate.Queued is true. drainPendingFor promotes the ledger BEFORE removing pending notes (under the same lock
//     order: deliveries -> pending), so a drained note can never be requeued after boss exit.
//   - For a running boss (targetSession != ""), DeliverOnce uses a two-phase "pending" -> "delivered" record keyed to
//     targetSession so retries verify targetSession's inbox positively (no silent loss on failed rollback, no duplicate
//     on failed promotion across boss restarts, fail-closed if targetSession is unreadable).
func DeliverOnce(socket, boss, targetSession, deliveryID string, send func() (Fate, error)) (fate Fate, already bool, err error) {
	if strings.TrimSpace(deliveryID) == "" {
		fate, err = send()
		return fate, false, err
	}
	p, err := deliveriesPath(socket, boss)
	if err != nil {
		return Fate{}, false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return Fate{}, false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readDeliveries(p)
	if err != nil {
		return Fate{}, false, err
	}
	idx := slices.IndexFunc(all, func(r deliveryRecord) bool { return r.ID == deliveryID })
	if idx >= 0 {
		rec := all[idx]
		if rec.State == deliveryDelivered {
			return Fate{Queued: true}, true, nil
		}
		// Leftover "pending" reservation: verify positively against the recorded target before deciding.
		present, verr := verifyPendingDelivery(socket, boss, rec.TargetSession, targetSession, deliveryID)
		if verr != nil {
			return Fate{}, false, fmt.Errorf("delivery %s to %s is uncertain after an interrupted attempt: %w", deliveryID, boss, verr)
		}
		if present {
			all[idx].State = deliveryDelivered
			if werr := writeJSON(p, all); werr != nil {
				return Fate{Queued: true}, true, fmt.Errorf("finalizing delivery %s: %w", deliveryID, werr)
			}
			return Fate{Queued: true}, true, nil
		}
		// Proven NOT queued on the previous attempt: remove stale reservation so this retry can send cleanly.
		all = slices.Delete(all, idx, idx+1)
	}
	// Check the closed-boss pending queue BEFORE ANY new send (closed OR live target): if an earlier closed-boss
	// attempt queued deliveryID into pending but failed to write the ledger, promote the ledger and return already=true
	// without queuing a second copy into a live boss inbox (drainPendingFor delivers the single pending copy).
	inPending, perr := hasPendingDelivery(socket, boss, deliveryID)
	if perr != nil {
		return Fate{}, false, fmt.Errorf("checking pending queue for %s: %w", deliveryID, perr)
	}
	if inPending {
		if werr := markDeliveriesDoneLocked(p, all, []string{deliveryID}); werr != nil {
			return Fate{Queued: true}, true, fmt.Errorf("finalizing delivery %s: %w", deliveryID, werr)
		}
		return Fate{Queued: true}, true, nil
	}
	if targetSession == "" {
		// Closed-boss delivery: call send without writing a blocking pre-send reservation (the pending queue itself
		// is the durable source of truth), then record "delivered" once fate.Queued is true.
		fate, err = send()
		if !fate.Queued {
			return fate, false, err
		}
		if werr := markDeliveriesDoneLocked(p, all, []string{deliveryID}); werr != nil {
			return fate, false, errors.Join(err, fmt.Errorf("recording delivery %s: %w", deliveryID, werr))
		}
		return fate, false, err
	}
	pending := trimDeliveries(append(slices.Clone(all), deliveryRecord{ID: deliveryID, State: deliveryPending, TargetSession: targetSession}), maxBossDeliveries)
	if werr := writeJSON(p, pending); werr != nil {
		return Fate{}, false, fmt.Errorf("reserving delivery %s: %w", deliveryID, werr)
	}
	fate, err = send()
	if !fate.Queued {
		if rerr := writeJSON(p, all); rerr != nil {
			return fate, false, errors.Join(err, fmt.Errorf("rolling back delivery %s: %w", deliveryID, rerr))
		}
		return fate, false, err
	}
	delivered := slices.Clone(pending)
	delivered[len(delivered)-1].State = deliveryDelivered
	if werr := writeJSON(p, delivered); werr != nil {
		return fate, false, errors.Join(err, fmt.Errorf("recording delivery %s: %w", deliveryID, werr))
	}
	return fate, false, err
}

func verifyPendingDelivery(socket, boss, prevTarget, curTarget, deliveryID string) (bool, error) {
	if prevTarget != "" {
		box, err := Open(socket, prevTarget)
		if err != nil {
			return false, err
		}
		return box.HasDelivery(deliveryID)
	}
	// Previous attempt targeted closed boss's pending queue.
	inPending, err := hasPendingDelivery(socket, boss, deliveryID)
	if err != nil {
		return false, err
	}
	if inPending {
		return true, nil
	}
	if curTarget != "" {
		// Boss is now running: check whether curTarget drained deliveryID.
		box, err := Open(socket, curTarget)
		if err != nil {
			return false, err
		}
		inCur, err := box.HasDelivery(deliveryID)
		if err != nil {
			return false, err
		}
		if inCur {
			return true, nil
		}
	}
	// Never treat an empty/absent pending queue as proof the send never happened: an intervening boss session may
	// have started, drained the pending queue, and exited before this retry ran.
	return false, fmt.Errorf("closed-boss pending queue no longer holds %s; cannot prove an intervening %s session did not drain it", deliveryID, boss)
}

// markDeliveriesDoneLocked records ids as "delivered" in p while the caller already holds p's exclusive lock.
func markDeliveriesDoneLocked(p string, all []deliveryRecord, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	next := slices.Clone(all)
	changed := false
	for _, id := range ids {
		if id == "" {
			continue
		}
		if i := slices.IndexFunc(next, func(r deliveryRecord) bool { return r.ID == id }); i >= 0 {
			if next[i].State != deliveryDelivered {
				next[i].State = deliveryDelivered
				changed = true
			}
		} else {
			next = append(next, deliveryRecord{ID: id, State: deliveryDelivered})
			changed = true
		}
	}
	if !changed {
		return nil
	}
	next = trimDeliveries(next, maxBossDeliveries)
	return writeJSON(p, next)
}

// HasPendingDelivery reports the note with deliveryID still among boss's pending notes: its coordinator hasn't got it.
func HasPendingDelivery(socket, boss, deliveryID string) (bool, error) {
	return hasPendingDelivery(socket, boss, deliveryID)
}

// DropPendingDelivery takes the note with deliveryID back from boss's pending notes and, under the same lock, from the
// inbox of a session that pulled it. gone is false when the coordinator got it, or it is on its way there: a live hook
// holds it, or it is in flight in openBox, the Base of boss's open session's inbox ("": none open). That one stays
// pending too, to come again if it gets lost.
func DropPendingDelivery(socket, boss, deliveryID, openBox string) (gone bool, err error) {
	now := time.Now().Unix()
	return dropPending(socket, boss, func(n Note) bool { return n.DeliveryID == deliveryID }, func(s *state, n Note) bool {
		if f := s.Held; f != nil && (!alive(f.PID) || now-f.At >= int64(flightTimeout.Seconds())) {
			s.restore(f.batch())
			s.Held = nil
		}
		has := func(f *flight) bool {
			return f != nil && slices.ContainsFunc(f.Notes, func(q Note) bool { return !q.Gone && q.Key == n.Key })
		}
		return has(s.Held) || n.Box == openBox && has(s.InFlight)
	})
}

// Taken reports the note with deliveryID taken for boss: recorded delivered by DeliverOnce, or among its pending notes.
// A reservation an interrupted DeliverOnce left is settled as DeliverOnce settles it: found in its target's inbox,
// recorded delivered; proven absent, removed; else an error.
func Taken(socket, boss, deliveryID string) (bool, error) {
	p, err := deliveriesPath(socket, boss)
	if err != nil {
		return false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readDeliveries(p)
	if err != nil {
		return false, err
	}
	stale := false
	if i := slices.IndexFunc(all, func(r deliveryRecord) bool { return r.ID == deliveryID }); i >= 0 {
		if all[i].State == deliveryDelivered {
			return true, nil
		}
		present, err := verifyPendingDelivery(socket, boss, all[i].TargetSession, "", deliveryID)
		if err != nil {
			return false, fmt.Errorf("delivery %s to %s is uncertain after an interrupted attempt: %w", deliveryID, boss, err)
		}
		if present {
			return true, markDeliveriesDoneLocked(p, all, []string{deliveryID})
		}
		// Proven absent from the old session inbox: check boss-wide pending before classifying as untaken
		// (PlaceIf on a stale recipient writes only to pending).
		all = slices.Delete(all, i, i+1)
		stale = true
	}
	inPending, err := hasPendingDelivery(socket, boss, deliveryID)
	if err != nil {
		return false, err
	}
	if inPending {
		return true, markDeliveriesDoneLocked(p, all, []string{deliveryID})
	}
	if stale {
		return false, writeJSON(p, all)
	}
	return false, nil
}

func hasPendingDelivery(socket, boss, deliveryID string) (bool, error) {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return false, err
	}
	if err := adoptLegacyPending(filepath.Dir(p), socket, boss, ""); err != nil {
		return false, err
	}
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readPending(p)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(all, func(n Note) bool { return n.DeliveryID == deliveryID }), nil
}

const (
	maxBossDeliveries      = 2000
	channelDeliveryPrefix  = "channel "
	routineDeliveryPrefix  = "routine "
	triageDeliveryPrefix   = "triage:"
	botStartDeliveryPrefix = "bot-start:"
)

// kept reports a channel, routine, triage, or bot-start delivery record: bounded by daily limits or batches, and needed for
// settlement and retry across boss restarts.
func (r deliveryRecord) kept() bool {
	return strings.HasPrefix(r.ID, channelDeliveryPrefix) ||
		strings.HasPrefix(r.ID, routineDeliveryPrefix) ||
		strings.HasPrefix(r.ID, triageDeliveryPrefix) ||
		strings.HasPrefix(r.ID, botStartDeliveryPrefix)
}

// trimDeliveries keeps channel, routine, triage and bot-start delivery records (kept) and bounds the others to max.
func trimDeliveries(records []deliveryRecord, max int) []deliveryRecord {
	nonChannel := 0
	for _, r := range records {
		if !r.kept() {
			nonChannel++
		}
	}
	if nonChannel <= max {
		return records
	}
	drop := nonChannel - max
	out := make([]deliveryRecord, 0, len(records)-drop)
	for _, r := range records {
		if drop > 0 && !r.kept() {
			drop--
			continue
		}
		out = append(out, r)
	}
	return out
}

func deliveriesPath(socket, boss string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "deliveries-"+todo.SessionKey(boss)+"-"+config.ServerKey(socket)+".json"), nil
}

func readDeliveries(path string) ([]deliveryRecord, error) {
	var all []deliveryRecord
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return all, nil
	}
	if err := json.Unmarshal(data, &all); err == nil {
		for i := range all {
			if all[i].State == "" {
				all[i].State = deliveryDelivered
			}
		}
		return all, nil
	}
	// Backwards-compatibility with flat []string ledger format written by an earlier revision.
	var legacy []string
	if err := json.Unmarshal(data, &legacy); err != nil {
		return nil, fmt.Errorf("deliveries %s: %w", path, err)
	}
	all = make([]deliveryRecord, len(legacy))
	for i, id := range legacy {
		all[i] = deliveryRecord{ID: id, State: deliveryDelivered}
	}
	return all, nil
}

// DrainPending passes the notes queued for boss while it was closed (AddPendingNote) to deliver, under their lock, and
// removes them only when that succeeds.
func DrainPending(socket, boss string, deliver func([]Note) error) error {
	return drainPendingFor(socket, boss, "", deliver)
}

// drainPendingFor drains notes eligible for session (skipping notes reserved for a replacement via SkipSession == session)
// and leaves any held notes intact in the pending file. Any drained notes carrying a DeliveryID are promoted to
// "delivered" in the boss-wide deliveries ledger BEFORE the pending file is removed (under strict lock order:
// deliveries -> legacy -> pending -> box), so a failed promotion keeps the pending file intact for the next drain and a
// completed drain can never be requeued if the boss later exits.
func drainPendingFor(socket, boss, session string, deliver func([]Note) error) error {
	pp, err := pendingPath(socket, boss)
	if err != nil {
		return err
	}
	lp := legacyPendingIn(filepath.Dir(pp), socket, boss)
	if !havePending(pp) && !havePending(lp) {
		return nil
	}
	dp, err := deliveriesPath(socket, boss)
	if err != nil {
		return err
	}
	dLock, err := lockPath(dp)
	if err != nil {
		return err
	}
	defer func() { _ = dLock.Close() }()
	if err := adoptLegacyPending(filepath.Dir(pp), socket, boss, ""); err != nil {
		return err
	}
	stateDir := filepath.Dir(filepath.Dir(pp))
	return changePendingNotes(socket, boss, func(all []Note) ([]Note, error) {
		if len(all) == 0 {
			return nil, nil
		}
		now := time.Now()
		var eligible, held []Note
		var deliveredIDs []string
		for _, n := range all {
			if session != "" && n.SkipSession == session {
				held = append(held, n)
			} else if pendingObsolete(stateDir, socket, boss, n, all, now) {
				continue
			} else {
				eligible = append(eligible, n)
				if n.DeliveryID != "" {
					deliveredIDs = append(deliveredIDs, n.DeliveryID)
				}
			}
		}
		if len(eligible) == 0 {
			return held, nil
		}
		if len(deliveredIDs) > 0 {
			recs, err := readDeliveries(dp)
			if err != nil {
				return all, err
			}
			if err := markDeliveriesDoneLocked(dp, recs, deliveredIDs); err != nil {
				return all, err
			}
		}
		if err := deliver(eligible); err != nil {
			return all, err
		}
		return held, nil
	})
}

// changePendingNotes writes what f leaves of the notes pending for boss, under their lock; none left removes the file.
func changePendingNotes(socket, boss string, f func([]Note) ([]Note, error)) error {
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
	case len(left) > 0 && len(left) == had && slices.Equal(all, left):
		return nil
	case len(left) > 0:
		return writeJSON(p, left)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
