package channels

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/config"
)

const (
	// DailyLimit is the maximum number of boss deliveries per channel per day.
	DailyLimit = 6

	StatusOK              = "ok"
	StatusMailClosed      = "mail_closed"
	StatusPermDenied      = "permission_denied"
	StatusAccountErr      = "account_unavailable"
	StatusAccountDenied   = "account_denied"
	StatusTimeout         = "timeout"
	StatusInvalidResponse = "invalid_response"
	StatusUnsupported     = "unsupported_message_id"
	StatusError           = "error"

	stateLockName = "state.lock"
)

// NormalizeStatus maps any status code to a known closed-set status constant.
// Unknown or arbitrary strings collapse to StatusError so driver diagnostics cannot enter durable state.
func NormalizeStatus(status string) string {
	switch status {
	case StatusOK, StatusMailClosed, StatusPermDenied, StatusAccountErr,
		StatusAccountDenied, StatusTimeout, StatusInvalidResponse, StatusUnsupported, StatusError:
		return status
	default:
		return StatusError
	}
}

// StatusSummary returns a fixed, metadata-free human summary for a channel status code.
func StatusSummary(status string) string {
	switch NormalizeStatus(status) {
	case StatusOK:
		return ""
	case StatusMailClosed:
		return "Mail.app is not running"
	case StatusPermDenied:
		return "macOS Automation permission denied"
	case StatusAccountErr:
		return "configured account or source unavailable"
	case StatusAccountDenied:
		return "configured account is denied"
	case StatusTimeout:
		return "channel poll timed out"
	case StatusInvalidResponse:
		return "invalid response from channel driver"
	case StatusUnsupported:
		return "matching message has no unique Message-ID"
	default:
		return "channel poll failed"
	}
}

// ErrState reports an unreadable or damaged channel state file.
var ErrState = errors.New("channel state file is unavailable")

// StateFile holds per-project, per-channel runtime state in <StateDir>/channels/state.json.
// Message subjects, senders, and bodies are NEVER stored here.
type StateFile struct {
	Projects map[string]map[string]*ChannelState `json:"projects"`
}

// ChannelState stores privacy-preserving poll state for a single (project, channel).
// Only message IDs, counts, timestamps, and availability status codes are recorded.
type ChannelState struct {
	SeenIDs           map[string]time.Time `json:"seen_ids,omitempty"`
	QueuedIDs         []string             `json:"queued_ids,omitempty"`
	DailyDate         string               `json:"daily_date,omitempty"`
	DailyCount        int                  `json:"daily_count,omitempty"`
	DailyCapWarnedOn  string               `json:"daily_cap_warned_on,omitempty"`
	QuotaWarnedOn     string               `json:"quota_warned_on,omitempty"`
	DeliveryError     string               `json:"delivery_error,omitempty"`
	LastCheckedAt     *time.Time           `json:"last_checked_at,omitempty"`
	LastDeliveredAt   *time.Time           `json:"last_delivered_at,omitempty"`
	LastStatus        string               `json:"last_status,omitempty"`
	LastError         string               `json:"last_error,omitempty"`
	WarnedStatus      string               `json:"warned_status,omitempty"`
	ConsecutiveErrors int                  `json:"consecutive_errors,omitempty"`
}

// NewStateFile returns an empty, initialized StateFile.
func NewStateFile() *StateFile {
	return &StateFile{Projects: make(map[string]map[string]*ChannelState)}
}

// Get returns the state for (project, channel), or nil if none has been recorded.
func (sf *StateFile) Get(project, channel string) *ChannelState {
	if sf == nil || sf.Projects == nil {
		return nil
	}
	chMap := sf.Projects[project]
	if chMap == nil {
		return nil
	}
	return chMap[channel]
}

// Ensure returns the state for (project, channel), creating it if absent.
func (sf *StateFile) Ensure(project, channel string) *ChannelState {
	if sf.Projects == nil {
		sf.Projects = make(map[string]map[string]*ChannelState)
	}
	chMap := sf.Projects[project]
	if chMap == nil {
		chMap = make(map[string]*ChannelState)
		sf.Projects[project] = chMap
	}
	cs := chMap[channel]
	if cs == nil {
		cs = &ChannelState{}
		chMap[channel] = cs
	}
	return cs
}

// IsSeen reports whether id has already been delivered for this channel.
func (cs *ChannelState) IsSeen(id string) bool {
	if cs == nil || id == "" {
		return false
	}
	_, ok := cs.SeenIDs[id]
	return ok
}

// FilterUnseen returns the deduplicated subset of ids that have not yet been delivered.
func (cs *ChannelState) FilterUnseen(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seenBatch := make(map[string]bool, len(ids))
	var out []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seenBatch[id] || cs.IsSeen(id) {
			continue
		}
		seenBatch[id] = true
		out = append(out, id)
	}
	return out
}

// PendingIDs returns the deduplicated union of previously queued unseen IDs and newly discovered unseen IDs,
// preserving order without marking any ID as delivered yet.
func (cs *ChannelState) PendingIDs(discovered []string) []string {
	seenBatch := make(map[string]bool, len(cs.QueuedIDs)+len(discovered))
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seenBatch[id] || cs.IsSeen(id) {
			return
		}
		seenBatch[id] = true
		out = append(out, id)
	}
	for _, id := range cs.QueuedIDs {
		add(id)
	}
	for _, id := range discovered {
		add(id)
	}
	return out
}

// Queue appends any unseen, not-yet-queued IDs to QueuedIDs and returns the newly added IDs.
func (cs *ChannelState) Queue(ids []string) []string {
	existing := make(map[string]bool, len(cs.QueuedIDs))
	for _, id := range cs.QueuedIDs {
		existing[id] = true
	}
	var added []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || existing[id] || cs.IsSeen(id) {
			continue
		}
		existing[id] = true
		cs.QueuedIDs = append(cs.QueuedIDs, id)
		added = append(added, id)
	}
	return added
}

// Due reports whether checkMinutes have elapsed since LastCheckedAt (or the channel was never checked).
func (cs *ChannelState) Due(checkMinutes int, now time.Time) bool {
	if cs == nil || cs.LastCheckedAt == nil {
		return true
	}
	if checkMinutes < 1 {
		checkMinutes = config.DefaultCheckMinutes
	}
	return !now.Before(cs.LastCheckedAt.Add(time.Duration(checkMinutes) * time.Minute))
}

func dayKey(now time.Time) string {
	return now.Format("2006-01-02")
}

// DailyUsed returns the number of deliveries recorded for today's date (0 if DailyDate is an earlier day).
func (cs *ChannelState) DailyUsed(now time.Time) int {
	if cs == nil || cs.DailyDate != dayKey(now) {
		return 0
	}
	return cs.DailyCount
}

// DailyRemaining returns how many deliveries remain under DailyLimit (6/day) for today.
func (cs *ChannelState) DailyRemaining(now time.Time) int {
	rem := DailyLimit - cs.DailyUsed(now)
	if rem < 0 {
		return 0
	}
	return rem
}

// CanDeliverToday reports whether the channel is below DailyLimit for today.
func (cs *ChannelState) CanDeliverToday(now time.Time) bool {
	return cs.DailyRemaining(now) > 0
}

// RecordDailyCapHit queues deferred message IDs when DailyLimit has been reached for today.
// Returns shouldWarn=true at most once per calendar day so the user gets a single warning.
func (cs *ChannelState) RecordDailyCapHit(ids []string, now time.Time) (shouldWarn bool) {
	cs.Queue(ids)
	today := dayKey(now)
	if cs.DailyDate != today {
		cs.DailyDate = today
		cs.DailyCount = 0
	}
	if cs.DailyCapWarnedOn == today {
		return false
	}
	cs.DailyCapWarnedOn = today
	return true
}

// MarkDelivered records confirmed delivery of ids: promotes them into SeenIDs, removes them from
// QueuedIDs, and increments today's DailyCount by 1 (one batch delivery). Seen IDs are kept durably
// so drivers that rescan full mailboxes never requeue previously delivered messages.
// Must only be called AFTER the recipient confirms delivery.
func (cs *ChannelState) MarkDelivered(ids []string, now time.Time) {
	utc := now.UTC()
	if cs.SeenIDs == nil {
		cs.SeenIDs = make(map[string]time.Time, len(ids))
	}
	delivered := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		cs.SeenIDs[id] = utc
		delivered[id] = true
	}
	if len(delivered) > 0 && len(cs.QueuedIDs) > 0 {
		kept := cs.QueuedIDs[:0]
		for _, id := range cs.QueuedIDs {
			if !delivered[id] {
				kept = append(kept, id)
			}
		}
		if len(kept) == 0 {
			cs.QueuedIDs = nil
		} else {
			cs.QueuedIDs = kept
		}
	}

	today := dayKey(now)
	if cs.DailyDate != today {
		cs.DailyDate = today
		cs.DailyCount = 0
	}
	if len(delivered) > 0 {
		cs.DailyCount++
		cs.LastDeliveredAt = &utc
	}
}

// PruneSeenOlderThan removes seen IDs recorded strictly before cutoff.
// Callers must only invoke this when the channel driver enforces a matching discovery boundary
// so pruned IDs cannot be rediscovered.
func (cs *ChannelState) PruneSeenOlderThan(cutoff time.Time) {
	for id, at := range cs.SeenIDs {
		if at.Before(cutoff) {
			delete(cs.SeenIDs, id)
		}
	}
}

// RecordSuccess marks a successful poll, clearing any active error/warning state.
func (cs *ChannelState) RecordSuccess(now time.Time) {
	utc := now.UTC()
	cs.LastCheckedAt = &utc
	cs.LastStatus = StatusOK
	cs.LastError = ""
	cs.WarnedStatus = ""
	cs.ConsecutiveErrors = 0
}

// RecordFailure records an unavailable-channel or driver failure using a normalized closed-set
// status code and its fixed summary (never persisting arbitrary driver diagnostics).
// Returns shouldWarn=true once when consecutive failures reach minConsecutive for a new error
// status, suppresses repeats while the same status persists, and resets on RecordSuccess.
func (cs *ChannelState) RecordFailure(status string, minConsecutive int, now time.Time) (shouldWarn bool) {
	utc := now.UTC()
	cs.LastCheckedAt = &utc
	norm := NormalizeStatus(status)
	if norm == StatusOK {
		norm = StatusError
	}
	if minConsecutive < 1 {
		minConsecutive = 1
	}
	if cs.LastStatus == norm {
		cs.ConsecutiveErrors++
	} else {
		cs.ConsecutiveErrors = 1
	}
	cs.LastStatus = norm
	cs.LastError = StatusSummary(norm)
	if cs.ConsecutiveErrors >= minConsecutive && cs.WarnedStatus != norm {
		cs.WarnedStatus = norm
		return true
	}
	return false
}

// StateStore reads and atomically updates <StateDir>/channels/state.json.
type StateStore struct {
	Path string
}

// DefaultStatePath returns <config.StateDir()>/channels/state.json.
func DefaultStatePath() (string, error) {
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "channels", "state.json"), nil
}

// DefaultStateStore opens a StateStore at the default state location.
func DefaultStateStore() (*StateStore, error) {
	p, err := DefaultStatePath()
	if err != nil {
		return nil, err
	}
	return NewStateStore(p), nil
}

// NewStateStore creates a StateStore rooted at an explicit path.
func NewStateStore(path string) *StateStore {
	return &StateStore{Path: path}
}

// Load reads state.json under a shared lock when state.lock exists.
// Missing file or directory returns an empty StateFile without error.
func (s *StateStore) Load() (*StateFile, error) {
	dir := filepath.Dir(s.Path)
	base := filepath.Base(s.Path)
	dirFD, err := openRealDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrState, err)
	}
	if dirFD < 0 {
		return NewStateFile(), nil
	}
	defer func() { _ = unix.Close(dirFD) }()

	lockFD, err := unix.Openat(dirFD, stateLockName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err == nil {
		lockFile := os.NewFile(uintptr(lockFD), stateLockName)
		defer func() { _ = lockFile.Close() }()
		st, serr := lockFile.Stat()
		if serr != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: state lock is not a regular file", ErrState)
		}
		if ferr := unix.Flock(int(lockFile.Fd()), unix.LOCK_SH); ferr != nil {
			return nil, fmt.Errorf("%w: lock state: %v", ErrState, ferr)
		}
		defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()
	} else if !errors.Is(err, unix.ENOENT) {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: state lock must be a regular file, not a symlink", ErrState)
		}
		return nil, fmt.Errorf("%w: open state lock: %v", ErrState, err)
	}

	return readStateAt(dirFD, base, s.Path)
}

// Save atomically writes sf to s.Path under an exclusive lock (0700 dir, 0600 file).
func (s *StateStore) Save(sf *StateFile) error {
	if sf == nil {
		sf = NewStateFile()
	}
	return withDirLock(filepath.Dir(s.Path), stateLockName, unix.LOCK_EX, ErrState, func(dirFD int) error {
		return writeStateAt(dirFD, filepath.Base(s.Path), sf)
	})
}

// Update performs an atomic locked read-modify-write of s.Path.
func (s *StateStore) Update(fn func(sf *StateFile) error) error {
	return withDirLock(filepath.Dir(s.Path), stateLockName, unix.LOCK_EX, ErrState, func(dirFD int) error {
		base := filepath.Base(s.Path)
		sf, err := readStateAt(dirFD, base, s.Path)
		if err != nil {
			return err
		}
		if err := fn(sf); err != nil {
			return err
		}
		return writeStateAt(dirFD, base, sf)
	})
}

func readStateAt(dirFD int, base, displayPath string) (*StateFile, error) {
	fd, err := unix.Openat(dirFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return NewStateFile(), nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: %s must be a regular file, not a symlink", ErrState, displayPath)
		}
		return nil, fmt.Errorf("%w: %v", ErrState, err)
	}
	f := os.NewFile(uintptr(fd), displayPath)
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrState, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrState, displayPath)
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrState, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return NewStateFile(), nil
	}
	var sf StateFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sf); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrState, displayPath, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: %s: trailing data after JSON object", ErrState, displayPath)
	}
	if sf.Projects == nil {
		sf.Projects = make(map[string]map[string]*ChannelState)
	}
	return &sf, nil
}

func writeStateAt(dirFD int, base string, sf *StateFile) error {
	if sf.Projects == nil {
		sf.Projects = make(map[string]map[string]*ChannelState)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(sf); err != nil {
		return err
	}
	data := buf.Bytes()

	// Verify destination is not a symlink if it already exists.
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, base, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("%w: %s must be a regular file", ErrState, base)
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: stat %s: %v", ErrState, base, err)
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpName := fmt.Sprintf(".%s.tmp.%d.%s", base, os.Getpid(), hex.EncodeToString(rnd[:]))
	fd, err := unix.Openat(dirFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmp := os.NewFile(uintptr(fd), tmpName)
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Unlinkat(dirFD, tmpName, 0)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Sync()
	}
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, base); err != nil {
		return fmt.Errorf("rename state file: %w", err)
	}
	cleanup = false
	return unix.Fsync(dirFD)
}
