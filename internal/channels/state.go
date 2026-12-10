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
	"slices"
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
	SeenIDs map[string]time.Time `json:"seen_ids,omitempty"`
	// BaselineAt is the channel's first successful poll, which took the messages already there as seen, undelivered;
	// a state from before it gets it on its next poll
	BaselineAt *time.Time `json:"baseline_at,omitempty"`
	// Queued holds IDs waiting for a batch, by the approval (SHA256) they were found under: only the channel's current
	// approval's are handed on, the others wait for theirs
	Queued map[string][]string `json:"queued,omitempty"`
	// Batches are the batches made for the boss: open until its inbox took one, kept until its file can go (Poller)
	Batches           []*Batch   `json:"batches,omitempty"`
	DailyDate         string     `json:"daily_date,omitempty"`
	DailyCount        int        `json:"daily_count,omitempty"`
	DailyCapWarnedOn  string     `json:"daily_cap_warned_on,omitempty"`
	QuotaWarnedOn     string     `json:"quota_warned_on,omitempty"`
	DeliveryError     string     `json:"delivery_error,omitempty"`
	LastCheckedAt     *time.Time `json:"last_checked_at,omitempty"`
	LastDeliveredAt   *time.Time `json:"last_delivered_at,omitempty"`
	LastStatus        string     `json:"last_status,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	WarnedStatus      string     `json:"warned_status,omitempty"`
	ConsecutiveErrors int        `json:"consecutive_errors,omitempty"`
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

// Batch is one hand-over of IDs to the project's boss, its ID the inbox's delivery ID: a retry sends the same batch.
type Batch struct {
	ID string `json:"id"`
	// SHA256 is the approval its IDs were found under
	SHA256 string   `json:"sha256"`
	IDs    []string `json:"ids"`
	File   string   `json:"file"`
	// Socket is the tmux server socket where this batch was enqueued, so Taken and Waiting inspect the same inbox.
	Socket string    `json:"socket,omitempty"`
	At     time.Time `json:"at"`
	// Delivered is when the boss's inbox took it; Received when the boss got it (its note left the inbox)
	Delivered *time.Time `json:"delivered_at,omitempty"`
	Received  *time.Time `json:"received_at,omitempty"`
}

// OpenBatch is the batch made under approval sha its boss's inbox hasn't taken yet, nil for none.
func (cs *ChannelState) OpenBatch(sha string) *Batch {
	if cs == nil {
		return nil
	}
	for _, b := range cs.Batches {
		if b.SHA256 == sha && b.Delivered == nil {
			return b
		}
	}
	return nil
}

// inOpenBatch reports id in approval sha's open batch: one found again by a later approval's own read goes under it.
func (cs *ChannelState) inOpenBatch(sha, id string) bool {
	b := cs.OpenBatch(sha)
	return b != nil && slices.Contains(b.IDs, id)
}

// PendingIDs returns the deduplicated union of the IDs queued under approval sha and newly discovered unseen IDs
// that are not in sha's open batch, preserving order without marking any ID as delivered yet.
func (cs *ChannelState) PendingIDs(sha string, discovered []string) []string {
	var queued []string
	if cs != nil {
		queued = cs.Queued[sha]
	}
	seenBatch := make(map[string]bool, len(queued)+len(discovered))
	var out []string
	for _, id := range slices.Concat(queued, discovered) {
		id = strings.TrimSpace(id)
		if id == "" || seenBatch[id] || cs.IsSeen(id) || cs.inOpenBatch(sha, id) {
			continue
		}
		seenBatch[id] = true
		out = append(out, id)
	}
	return out
}

// Queue queues ids found under approval sha (unseen, not in its open batch), moving one queued under another approval to
// sha's, and returns the newly added IDs.
func (cs *ChannelState) Queue(sha string, ids []string) []string {
	var added []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || cs.IsSeen(id) || cs.inOpenBatch(sha, id) || slices.Contains(cs.Queued[sha], id) {
			continue
		}
		cs.unqueue(id)
		if cs.Queued == nil {
			cs.Queued = make(map[string][]string)
		}
		cs.Queued[sha] = append(cs.Queued[sha], id)
		added = append(added, id)
	}
	return added
}

// unqueue removes id from every approval's queue.
func (cs *ChannelState) unqueue(id string) {
	for sha, q := range cs.Queued {
		if q = slices.DeleteFunc(q, func(x string) bool { return x == id }); len(q) == 0 {
			delete(cs.Queued, sha)
		} else {
			cs.Queued[sha] = q
		}
	}
}

// StartBatch makes the IDs queued under approval sha batch id, kept in file on socket, at now; nil when none are queued.
func (cs *ChannelState) StartBatch(sha, id, file, socket string, now time.Time) *Batch {
	ids := cs.PendingIDs(sha, nil)
	if len(ids) == 0 {
		return nil
	}
	b := &Batch{ID: id, SHA256: sha, IDs: ids, File: file, Socket: socket, At: now.UTC()}
	cs.Batches = append(cs.Batches, b)
	delete(cs.Queued, sha)
	return b
}

// BatchDelivered records batch id taken by its boss's inbox at now, its IDs delivered (MarkDelivered).
func (cs *ChannelState) BatchDelivered(id string, now time.Time) {
	i := slices.IndexFunc(cs.Batches, func(b *Batch) bool { return b.ID == id })
	if i < 0 || cs.Batches[i].Delivered != nil {
		return
	}
	utc := now.UTC()
	cs.Batches[i].Delivered = &utc
	cs.MarkDelivered(cs.Batches[i].IDs, now)
}

// DropBatch removes open batch id, which its boss's inbox never took, its IDs not delivered since queued again under
// its approval; it returns the batch's file, "" for no such batch.
func (cs *ChannelState) DropBatch(id string) string {
	i := slices.IndexFunc(cs.Batches, func(b *Batch) bool { return b.ID == id && b.Delivered == nil })
	if i < 0 {
		return ""
	}
	b := cs.Batches[i]
	cs.Batches = slices.Delete(cs.Batches, i, i+1)
	cs.Queue(b.SHA256, b.IDs)
	return b.File
}

// QueuedCount is how many IDs wait: queued under any approval or in an open batch, not delivered since.
func (cs *ChannelState) QueuedCount() int {
	if cs == nil {
		return 0
	}
	n := 0
	for _, q := range cs.Queued {
		n += len(q)
	}
	for _, b := range cs.Batches {
		if b.Delivered == nil {
			for _, id := range b.IDs {
				if !cs.IsSeen(id) {
					n++
				}
			}
		}
	}
	return n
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

// RecordDailyCapHit records DailyLimit reached for today, the IDs left queued.
// Returns shouldWarn=true at most once per calendar day so the user gets a single warning.
func (cs *ChannelState) RecordDailyCapHit(now time.Time) (shouldWarn bool) {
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
// every queue, and increments today's DailyCount by 1 (one batch delivery). Seen IDs are kept durably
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
	for id := range delivered {
		cs.unqueue(id)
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

// NeedsBaseline reports a channel that never had a successful poll: its first one takes the messages already there as
// seen. A state written before BaselineAt existed counts as started once it has any trace of a success.
func (cs *ChannelState) NeedsBaseline() bool {
	return cs == nil || cs.BaselineAt == nil && len(cs.SeenIDs) == 0 && len(cs.Queued) == 0 && len(cs.Batches) == 0 &&
		cs.LastDeliveredAt == nil && cs.LastStatus != StatusOK
}

// Baseline records ids as seen without delivering them (no daily count) and the start point at now; it returns how
// many it took.
func (cs *ChannelState) Baseline(ids []string, now time.Time) int {
	utc := now.UTC()
	unseen := cs.FilterUnseen(ids)
	if cs.SeenIDs == nil {
		cs.SeenIDs = make(map[string]time.Time, len(unseen))
	}
	for _, id := range unseen {
		cs.SeenIDs[id] = utc
	}
	cs.BaselineAt = &utc
	return len(unseen)
}

// RecordSuccess marks a successful poll, the channel started (BaselineAt), clearing any active error/warning state.
func (cs *ChannelState) RecordSuccess(now time.Time) {
	utc := now.UTC()
	cs.LastCheckedAt = &utc
	if cs.BaselineAt == nil {
		cs.BaselineAt = &utc
	}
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
	// Before LastStatus goes: a state from before BaselineAt that had a success stays started
	if cs.BaselineAt == nil && !cs.NeedsBaseline() {
		cs.BaselineAt = &utc
	}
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
