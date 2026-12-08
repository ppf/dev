// Package channels manages user-approved project communication channels, privacy-preserving
// poll state, and pluggable channel drivers.
package channels

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
)

// Action is an entry type in approvals.jsonl.
type Action string

const (
	ActionApprove  Action = "approve"
	ActionWithdraw Action = "withdraw"
)

// State is the computed status of a channel on read. Only StateActive may ever be polled.
type State string

const (
	StateWaiting   State = "waiting"
	StateActive    State = "active"
	StateChanged   State = "changed"
	StateWithdrawn State = "withdrawn"
	StateInvalid   State = "invalid"
)

var (
	// ErrApprovals reports an unreadable or damaged approvals file (fail closed: no channel is active).
	ErrApprovals = errors.New("channel approvals file is unavailable; no channel is active")
	// ErrChanged reports that a channel's configuration or approval changed between showing and acting.
	ErrChanged = errors.New("channel configuration changed since it was shown")
	// ErrNotFound reports that no matching project or channel exists.
	ErrNotFound = errors.New("channel not found")
	// ErrInvalid reports invalid input or configuration for an approval operation.
	ErrInvalid = errors.New("channel is invalid")
	// ErrAlreadyApproved reports that a channel is already active with the exact same configuration.
	ErrAlreadyApproved = errors.New("channel is already active with this exact configuration")
	// ErrNotApproved reports that a channel has no active approval to withdraw.
	ErrNotApproved = errors.New("channel is not approved")
	// ErrAgentRefused reports an approval or withdrawal attempted from inside an agent session.
	ErrAgentRefused = errors.New("refused in an agent's session: only the user approves or withdraws a channel")
)

// Record is one line in <state dir>/channels/approvals.jsonl.
type Record struct {
	At       time.Time `json:"at"`
	Action   Action    `json:"action"`
	Project  string    `json:"project"`
	Channel  string    `json:"channel"`
	SHA256   string    `json:"sha256"`
	Snapshot string    `json:"snapshot"`
	Via      string    `json:"via"`
}

// Entry is the combined, read-time view of a configured channel and its approval state.
type Entry struct {
	Project          string         `json:"project"`
	Channel          config.Channel `json:"channel"`
	CheckMinutes     int            `json:"check_minutes"`
	Drafts           string         `json:"drafts,omitempty"`
	State            State          `json:"state"`
	Reason           string         `json:"reason,omitempty"`
	SHA256           string         `json:"sha256,omitempty"`
	Snapshot         string         `json:"snapshot,omitempty"`
	ApprovedAt       *time.Time     `json:"approved_at,omitempty"`
	ApprovedVia      string         `json:"approved_via,omitempty"`
	ApprovedSHA256   string         `json:"approved_sha256,omitempty"`
	ApprovedSnapshot string         `json:"approved_snapshot,omitempty"`
	WithdrawnAt      *time.Time     `json:"withdrawn_at,omitempty"`
	WithdrawnVia     string         `json:"withdrawn_via,omitempty"`
}

// Usable reports whether this channel may be polled. Only StateActive is usable.
func (e Entry) Usable() bool { return e.State == StateActive }

// canonicalChannel defines the exact fields bound into a channel's approval hash.
// Project-level check_minutes and drafts are intentionally excluded so tuning them
// does not invalidate channel approval.
type canonicalChannel struct {
	Project       string            `json:"project"`
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Account       string            `json:"account,omitempty"`
	KeychainItem  string            `json:"keychain_item,omitempty"`
	Sources       []string          `json:"sources,omitempty"`
	SenderDomains []string          `json:"sender_domains,omitempty"`
	Senders       []string          `json:"senders,omitempty"`
	NeverAccounts []string          `json:"never_accounts,omitempty"`
	NeverDomains  []string          `json:"never_domains,omitempty"`
	NeverSenders  []string          `json:"never_senders,omitempty"`
	Options       map[string]string `json:"options,omitempty"`
	Check         string            `json:"check,omitempty"`
	Never         string            `json:"never,omitempty"`
}

// CanonicalJSON returns the deterministic canonical JSON representation of (project, ch).
func CanonicalJSON(project string, ch config.Channel) (string, error) {
	c := canonicalChannel{
		Project:       project,
		Name:          ch.Name,
		Type:          ch.Type,
		Account:       ch.Account,
		KeychainItem:  ch.KeychainItem,
		Sources:       ch.Sources,
		SenderDomains: ch.SenderDomains,
		Senders:       ch.Senders,
		NeverAccounts: ch.NeverAccounts,
		NeverDomains:  ch.NeverDomains,
		NeverSenders:  ch.NeverSenders,
		Options:       ch.Options,
		Check:         ch.Check,
		Never:         ch.Never,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// SHA256Hex returns the lowercase hex SHA-256 digest of raw.
func SHA256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// CanonicalSHA256 computes both the canonical JSON snapshot and its SHA-256 hex digest.
func CanonicalSHA256(project string, ch config.Channel) (digest, snapshot string, err error) {
	snapshot, err = CanonicalJSON(project, ch)
	if err != nil {
		return "", "", err
	}
	return SHA256Hex([]byte(snapshot)), snapshot, nil
}

// Store manages channel approvals bound to projects.toml at ConfigPath.
type Store struct {
	ConfigPath    string
	ApprovalsPath string
	Reserved      []string
	Now           func() time.Time
}

// DefaultApprovalsPath returns <config.StateDir()>/channels/approvals.jsonl.
func DefaultApprovalsPath() (string, error) {
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "channels", "approvals.jsonl"), nil
}

// DefaultStore opens a Store at the default config and state locations.
func DefaultStore(reserved []string) (*Store, error) {
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	approvalsPath, err := DefaultApprovalsPath()
	if err != nil {
		return nil, err
	}
	return NewStore(cfgPath, approvalsPath, reserved), nil
}

// NewStore creates a Store rooted at explicit config and approvals paths.
func NewStore(configPath, approvalsPath string, reserved []string) *Store {
	return &Store{
		ConfigPath:    configPath,
		ApprovalsPath: approvalsPath,
		Reserved:      slices.Clone(reserved),
	}
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

const approvalsLockName = "approvals.lock"

type channelKey struct {
	project string
	channel string
}

type approvalState struct {
	last        Record
	lastApprove *Record
}

// Load reads every configured channel from s.ConfigPath and computes its approval state
// against s.ApprovalsPath. If the approvals file is unreadable or damaged, Load fails closed:
// every returned entry is marked StateInvalid (never active) and a wrapped ErrApprovals is returned.
func (s *Store) Load() ([]Entry, error) {
	projects, err := config.Load(s.ConfigPath, s.Reserved)
	if err != nil {
		return nil, err
	}
	return s.LoadFromProjects(projects)
}

// LoadFromProjects computes approval state for the given validated projects against s.ApprovalsPath.
func (s *Store) LoadFromProjects(projects []config.Project) ([]Entry, error) {
	var entries []Entry
	for _, p := range projects {
		checkMin := p.EffectiveCheckMinutes()
		for _, ch := range p.Channels {
			digest, snap, err := CanonicalSHA256(p.Name, ch)
			if err != nil {
				return nil, fmt.Errorf("hash channel %s/%s: %w", p.Name, ch.Name, err)
			}
			entries = append(entries, Entry{
				Project:      p.Name,
				Channel:      ch,
				CheckMinutes: checkMin,
				Drafts:       p.Drafts,
				State:        StateWaiting,
				SHA256:       digest,
				Snapshot:     snap,
			})
		}
	}

	records, approvalsErr := s.readApprovals()
	if approvalsErr != nil {
		// Fail closed: even if a caller inspects entries without checking err, no channel is active.
		for i := range entries {
			entries[i].State = StateInvalid
			entries[i].Reason = approvalsErr.Error()
		}
		return entries, approvalsErr
	}

	history := buildApprovalHistory(records)
	for i := range entries {
		e := &entries[i]
		key := channelKey{project: e.Project, channel: e.Channel.Name}
		if h, ok := history[key]; ok {
			applyApprovalHistory(e, h)
		}
	}
	return entries, nil
}

// List returns all channels, or when project != "" only channels belonging to project.
func (s *Store) List(project string) ([]Entry, error) {
	all, err := s.Load()
	if project == "" {
		return all, err
	}
	var out []Entry
	for _, e := range all {
		if e.Project == project {
			out = append(out, e)
		}
	}
	return out, err
}

// Find returns the single configured channel matching (project, channel).
func (s *Store) Find(project, channel string) (Entry, error) {
	all, err := s.Load()
	if err != nil {
		return Entry{}, err
	}
	for _, e := range all {
		if e.Project == project && e.Channel.Name == channel {
			return e, nil
		}
	}
	return Entry{}, fmt.Errorf("%w: %s/%s", ErrNotFound, project, channel)
}

// Approve records a user approval of (project, channel) pinned to expectedSHA256 and attributed to via.
// Refused inside agent sessions. Under the exclusive approvals lock it re-reads approvals.jsonl and
// projects.toml, verifying that the channel configuration did not change since expectedSHA256 was shown.
func (s *Store) Approve(project, channel, expectedSHA256, via string) (Record, error) {
	if agent.InAgent() {
		return Record{}, ErrAgentRefused
	}
	if strings.TrimSpace(project) == "" {
		return Record{}, fmt.Errorf("%w: project name is required", ErrInvalid)
	}
	if strings.TrimSpace(channel) == "" {
		return Record{}, fmt.Errorf("%w: channel name is required", ErrInvalid)
	}
	if !isValidSHA256Hex(expectedSHA256) {
		return Record{}, fmt.Errorf("%w: invalid expected sha256 %q", ErrInvalid, expectedSHA256)
	}
	if strings.TrimSpace(via) == "" {
		return Record{}, fmt.Errorf("%w: approval source (via) is required", ErrInvalid)
	}

	var rec Record
	err := withDirLock(filepath.Dir(s.ApprovalsPath), approvalsLockName, unix.LOCK_EX, ErrApprovals, func(dirFD int) error {
		base := filepath.Base(s.ApprovalsPath)
		records, raw, err := readApprovalsWithRawAt(dirFD, base, s.ApprovalsPath)
		if err != nil {
			return err
		}
		projects, err := config.Load(s.ConfigPath, s.Reserved)
		if err != nil {
			return err
		}
		ch, ok := findConfiguredChannel(projects, project, channel)
		if !ok {
			return fmt.Errorf("%w: %s/%s", ErrNotFound, project, channel)
		}
		digest, snap, err := CanonicalSHA256(project, ch)
		if err != nil {
			return err
		}
		if digest != expectedSHA256 {
			return fmt.Errorf("%w: channel %s/%s modified since it was shown", ErrChanged, project, channel)
		}

		history := buildApprovalHistory(records)
		key := channelKey{project: project, channel: channel}
		if h, ok := history[key]; ok && h.last.Action == ActionApprove && h.last.SHA256 == digest {
			return fmt.Errorf("%w: %s/%s", ErrAlreadyApproved, project, channel)
		}

		rec = Record{
			At:       s.now(),
			Action:   ActionApprove,
			Project:  project,
			Channel:  channel,
			SHA256:   digest,
			Snapshot: snap,
			Via:      via,
		}
		return appendRecordAt(dirFD, base, raw, len(records), rec)
	})
	return rec, err
}

// Withdraw records a user withdrawal of the current approval for (project, channel), attributed to via.
// Refused inside agent sessions. When expectedSHA256 is non-empty, it must match the outstanding approval hash.
func (s *Store) Withdraw(project, channel, expectedSHA256, via string) (Record, error) {
	if agent.InAgent() {
		return Record{}, ErrAgentRefused
	}
	if strings.TrimSpace(project) == "" {
		return Record{}, fmt.Errorf("%w: project name is required", ErrInvalid)
	}
	if strings.TrimSpace(channel) == "" {
		return Record{}, fmt.Errorf("%w: channel name is required", ErrInvalid)
	}
	if expectedSHA256 != "" && !isValidSHA256Hex(expectedSHA256) {
		return Record{}, fmt.Errorf("%w: invalid expected sha256 %q", ErrInvalid, expectedSHA256)
	}
	if strings.TrimSpace(via) == "" {
		return Record{}, fmt.Errorf("%w: withdrawal source (via) is required", ErrInvalid)
	}

	var rec Record
	err := withDirLock(filepath.Dir(s.ApprovalsPath), approvalsLockName, unix.LOCK_EX, ErrApprovals, func(dirFD int) error {
		base := filepath.Base(s.ApprovalsPath)
		records, raw, err := readApprovalsWithRawAt(dirFD, base, s.ApprovalsPath)
		if err != nil {
			// If a prior withdrawal was synced to approvals.jsonl right before a crash (before
			// approvals.jsonl.head was replaced), safely seal the head forward so withdrawal
			// is never locked out while preserving fail-closed semantics for approvals.
			sealed, sealedRaw, recoveredRec, ok, serr := trySealInterruptedWithdrawalAt(dirFD, base, s.ApprovalsPath, project, channel, expectedSHA256)
			if serr != nil {
				return serr
			}
			if !ok {
				return err
			}
			if recoveredRec != nil {
				rec = *recoveredRec
				return nil
			}
			records, raw = sealed, sealedRaw
		}
		history := buildApprovalHistory(records)
		key := channelKey{project: project, channel: channel}
		h, ok := history[key]
		if !ok || h.last.Action != ActionApprove {
			return fmt.Errorf("%w: %s/%s", ErrNotApproved, project, channel)
		}
		if expectedSHA256 != "" && h.last.SHA256 != expectedSHA256 {
			return fmt.Errorf("%w: approval for %s/%s changed since it was shown", ErrChanged, project, channel)
		}

		rec = Record{
			At:       s.now(),
			Action:   ActionWithdraw,
			Project:  project,
			Channel:  channel,
			SHA256:   h.last.SHA256,
			Snapshot: h.last.Snapshot,
			Via:      via,
		}
		return appendRecordAt(dirFD, base, raw, len(records), rec)
	})
	return rec, err
}

func findConfiguredChannel(projects []config.Project, project, channel string) (config.Channel, bool) {
	p, ok := config.Find(projects, project)
	if !ok {
		return config.Channel{}, false
	}
	for _, ch := range p.Channels {
		if ch.Name == channel {
			return ch, true
		}
	}
	return config.Channel{}, false
}

func buildApprovalHistory(records []Record) map[channelKey]approvalState {
	m := make(map[channelKey]approvalState)
	for _, rec := range records {
		key := channelKey{project: rec.Project, channel: rec.Channel}
		h := m[key]
		h.last = rec
		if rec.Action == ActionApprove {
			cp := rec
			h.lastApprove = &cp
		}
		m[key] = h
	}
	return m
}

func applyApprovalHistory(e *Entry, h approvalState) {
	if h.lastApprove != nil {
		at := h.lastApprove.At
		e.ApprovedAt = &at
		e.ApprovedVia = h.lastApprove.Via
		e.ApprovedSHA256 = h.lastApprove.SHA256
		e.ApprovedSnapshot = h.lastApprove.Snapshot
	}
	if h.last.Action == ActionWithdraw {
		at := h.last.At
		e.WithdrawnAt = &at
		e.WithdrawnVia = h.last.Via
	}
	if e.State == StateInvalid {
		return
	}
	switch h.last.Action {
	case ActionWithdraw:
		e.State = StateWithdrawn
	case ActionApprove:
		if e.SHA256 == h.last.SHA256 {
			e.State = StateActive
		} else {
			e.State = StateChanged
		}
	}
}

func (s *Store) readApprovals() ([]Record, error) {
	dir := filepath.Dir(s.ApprovalsPath)
	base := filepath.Base(s.ApprovalsPath)
	dirFD, err := openRealDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if dirFD < 0 {
		return nil, nil
	}
	defer func() { _ = unix.Close(dirFD) }()

	// Acquire a shared lock on approvals.lock through the same verified directory handle when it exists.
	lockFD, err := unix.Openat(dirFD, approvalsLockName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err == nil {
		lockFile := os.NewFile(uintptr(lockFD), approvalsLockName)
		defer func() { _ = lockFile.Close() }()
		st, serr := lockFile.Stat()
		if serr != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: approvals lock is not a regular file", ErrApprovals)
		}
		if ferr := unix.Flock(int(lockFile.Fd()), unix.LOCK_SH); ferr != nil {
			return nil, fmt.Errorf("%w: lock approvals: %v", ErrApprovals, ferr)
		}
		defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()
	} else if !errors.Is(err, unix.ENOENT) {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: approvals lock must be a regular file, not a symlink", ErrApprovals)
		}
		return nil, fmt.Errorf("%w: open approvals lock: %v", ErrApprovals, err)
	}

	return readApprovalsAt(dirFD, base, s.ApprovalsPath)
}

type approvalsHead struct {
	Count  int    `json:"count"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func headFileName(base string) string {
	return base + ".head"
}

func readRegularAt(dirFD int, name, displayPath string) (data []byte, exists bool, err error) {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, false, fmt.Errorf("%w: %s must be a regular file, not a symlink", ErrApprovals, displayPath)
		}
		return nil, false, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	f := os.NewFile(uintptr(fd), displayPath)
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if !st.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %s is not a regular file", ErrApprovals, displayPath)
	}
	data, err = io.ReadAll(f)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	return data, true, nil
}

func parseApprovalsHead(data []byte, displayPath string) (approvalsHead, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return approvalsHead{}, fmt.Errorf("%w: %s is empty", ErrApprovals, displayPath)
	}
	var h approvalsHead
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil {
		return approvalsHead{}, fmt.Errorf("%w: %s: %v", ErrApprovals, displayPath, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return approvalsHead{}, fmt.Errorf("%w: %s: trailing data after JSON object", ErrApprovals, displayPath)
	}
	if h.Count < 1 || h.Size < 1 || !isValidSHA256Hex(h.SHA256) {
		return approvalsHead{}, fmt.Errorf("%w: %s has invalid head metadata", ErrApprovals, displayPath)
	}
	return h, nil
}

func readApprovalsAt(dirFD int, base, displayPath string) ([]Record, error) {
	records, _, err := readApprovalsWithRawAt(dirFD, base, displayPath)
	return records, err
}

func readApprovalsWithRawAt(dirFD int, base, displayPath string) ([]Record, []byte, error) {
	headBase := headFileName(base)
	headDisplay := headFileName(displayPath)

	data, logExists, err := readRegularAt(dirFD, base, displayPath)
	if err != nil {
		return nil, nil, err
	}
	headData, headExists, err := readRegularAt(dirFD, headBase, headDisplay)
	if err != nil {
		return nil, nil, err
	}

	switch {
	case !logExists && !headExists:
		return nil, nil, nil
	case headExists && !logExists:
		return nil, nil, fmt.Errorf("%w: %s is missing while committed head %s exists", ErrApprovals, displayPath, headDisplay)
	case logExists && !headExists:
		return nil, nil, fmt.Errorf("%w: %s is missing its committed head marker %s", ErrApprovals, displayPath, headDisplay)
	}

	head, err := parseApprovalsHead(headData, headDisplay)
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) != head.Size || SHA256Hex(data) != head.SHA256 {
		return nil, nil, fmt.Errorf("%w: %s does not match committed head %s (log may be truncated or interrupted; run \"dev channels recover\" to repair)", ErrApprovals, displayPath, headDisplay)
	}
	records, err := parseApprovalsRecords(data, displayPath)
	if err != nil {
		return nil, nil, err
	}
	if len(records) != head.Count {
		return nil, nil, fmt.Errorf("%w: %s record count %d does not match committed head %d", ErrApprovals, displayPath, len(records), head.Count)
	}
	return records, data, nil
}

func parseApprovalsRecords(data []byte, displayPath string) ([]Record, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: %s is empty", ErrApprovals, displayPath)
	}
	if data[len(data)-1] != '\n' {
		return nil, fmt.Errorf("%w: %s has an incomplete trailing line", ErrApprovals, displayPath)
	}

	var records []Record
	outstanding := make(map[channelKey]string)
	rest := data
	lineNum := 0
	for len(rest) > 0 {
		lineNum++
		line, after, _ := bytes.Cut(rest, []byte{'\n'})
		rest = after
		if len(bytes.TrimSpace(line)) == 0 {
			return nil, fmt.Errorf("%w: %s:%d: empty line", ErrApprovals, displayPath, lineNum)
		}
		var rec Record
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			return nil, fmt.Errorf("%w: %s:%d: %v", ErrApprovals, displayPath, lineNum, err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: %s:%d: trailing data after JSON object", ErrApprovals, displayPath, lineNum)
		}
		if err := validateRecord(rec); err != nil {
			return nil, fmt.Errorf("%w: %s:%d: %v", ErrApprovals, displayPath, lineNum, err)
		}

		// Replay consistency: every withdrawal must match a preceding, outstanding approval
		// for the exact same project, channel, and sha256.
		key := channelKey{project: rec.Project, channel: rec.Channel}
		switch rec.Action {
		case ActionApprove:
			outstanding[key] = rec.SHA256
		case ActionWithdraw:
			wantSHA, ok := outstanding[key]
			if !ok {
				return nil, fmt.Errorf("%w: %s:%d: withdrawal for %s/%s has no preceding outstanding approval", ErrApprovals, displayPath, lineNum, rec.Project, rec.Channel)
			}
			if rec.SHA256 != wantSHA {
				return nil, fmt.Errorf("%w: %s:%d: withdrawal sha256 for %s/%s does not match outstanding approval", ErrApprovals, displayPath, lineNum, rec.Project, rec.Channel)
			}
			delete(outstanding, key)
		}
		records = append(records, rec)
	}
	return records, nil
}

// RecoverAction describes how Store.Recover repaired an inconsistent approval journal.
type RecoverAction string

const (
	RecoverNone              RecoverAction = "none"
	RecoverSealedWithdrawals RecoverAction = "sealed_withdrawals"
	RecoverWithdrewPending   RecoverAction = "withdrew_pending"
	RecoverArchivedDamaged   RecoverAction = "archived_damaged"
)

// RecoverResult summarizes the outcome of Store.Recover.
type RecoverResult struct {
	Action    RecoverAction `json:"action"`
	Withdrawn int           `json:"withdrawn,omitempty"`
	Archived  []string      `json:"archived,omitempty"`
}

// Recover repairs an interrupted, pre-head, or damaged approval journal under the exclusive lock
// without ever reactivating a withdrawn channel or activating an uncommitted approval:
//   - Interrupted withdrawal (valid committed prefix + trailing withdrawals): seals .head forward.
//   - Interrupted approval (valid committed prefix + trailing approvals): appends compensating
//     withdrawals for uncommitted approvals and seals .head.
//   - Pre-fix journal without .head: preserves all history/withdrawals, appends withdrawals for
//     every unverified outstanding approval, and seals .head.
//   - Truncated or corrupt journal: archives the damaged file(s) so all channels start waiting (off).
//
// Refused inside agent sessions.
func (s *Store) Recover(via string) (RecoverResult, error) {
	if agent.InAgent() {
		return RecoverResult{}, ErrAgentRefused
	}
	if strings.TrimSpace(via) == "" {
		return RecoverResult{}, fmt.Errorf("%w: recovery source (via) is required", ErrInvalid)
	}

	var res RecoverResult
	err := withDirLock(filepath.Dir(s.ApprovalsPath), approvalsLockName, unix.LOCK_EX, ErrApprovals, func(dirFD int) error {
		base := filepath.Base(s.ApprovalsPath)
		headBase := headFileName(base)
		headDisplay := headFileName(s.ApprovalsPath)

		if _, _, err := readApprovalsWithRawAt(dirFD, base, s.ApprovalsPath); err == nil {
			res = RecoverResult{Action: RecoverNone}
			return nil
		}

		data, logExists, logErr := readRegularAt(dirFD, base, s.ApprovalsPath)
		if logErr != nil {
			return logErr
		}
		headData, headExists, headErr := readRegularAt(dirFD, headBase, headDisplay)
		if headErr != nil {
			return headErr
		}

		// Case 1: Interrupted write (valid committed prefix matching head's size, hash, record boundary,
		// and exact record count, followed by valid complete records).
		if logExists && headExists {
			if head, herr := parseApprovalsHead(headData, headDisplay); herr == nil {
				if records, ok := verifyCommittedPrefix(data, head, s.ApprovalsPath); ok {
					// Collect channels whose uncommitted tail ended in ActionApprove.
					tailHistory := buildApprovalHistory(records[head.Count:])
					var pending []Record
					for _, h := range tailHistory {
						if h.last.Action == ActionApprove {
							pending = append(pending, h.last)
						}
					}
					if len(pending) == 0 {
						if err := writeHeadAt(dirFD, headBase, approvalsHead{
							Count:  len(records),
							Size:   int64(len(data)),
							SHA256: SHA256Hex(data),
						}); err != nil {
							return err
						}
						res = RecoverResult{Action: RecoverSealedWithdrawals}
						return nil
					}
					if err := s.appendCompensatingWithdrawalsAt(dirFD, base, data, len(records), pending, via); err != nil {
						return err
					}
					res = RecoverResult{Action: RecoverWithdrewPending, Withdrawn: len(pending)}
					return nil
				}
			}
		}

		// Case 2: Pre-fix valid journal without a head marker. Preserve all history and withdrawals,
		// withdraw any unverified outstanding approvals so nothing activates silently, and seal .head.
		if logExists && !headExists && len(data) > 0 {
			if records, perr := parseApprovalsRecords(data, s.ApprovalsPath); perr == nil {
				history := buildApprovalHistory(records)
				var pending []Record
				for _, h := range history {
					if h.last.Action == ActionApprove {
						pending = append(pending, h.last)
					}
				}
				if len(pending) == 0 {
					if err := writeHeadAt(dirFD, headBase, approvalsHead{
						Count:  len(records),
						Size:   int64(len(data)),
						SHA256: SHA256Hex(data),
					}); err != nil {
						return err
					}
					res = RecoverResult{Action: RecoverSealedWithdrawals}
					return nil
				}
				if err := s.appendCompensatingWithdrawalsAt(dirFD, base, data, len(records), pending, via); err != nil {
					return err
				}
				res = RecoverResult{Action: RecoverWithdrewPending, Withdrawn: len(pending)}
				return nil
			}
		}

		// Case 3: Truncated, mismatched, or corrupt journal. Archive damaged files so no withdrawn
		// channel can ever be reactivated; all channels return to waiting (off).
		ts := s.now().Format("20060102T150405.000000000Z")
		var archived []string
		for _, target := range []struct {
			name   string
			exists bool
		}{
			{base, logExists},
			{headBase, headExists},
		} {
			if !target.exists {
				continue
			}
			dst := fmt.Sprintf("%s.damaged.%s", target.name, ts)
			if err := unix.Renameat(dirFD, target.name, dirFD, dst); err != nil {
				return fmt.Errorf("archive damaged %s: %w", target.name, err)
			}
			archived = append(archived, filepath.Join(filepath.Dir(s.ApprovalsPath), dst))
		}
		if err := unix.Fsync(dirFD); err != nil {
			return err
		}
		res = RecoverResult{Action: RecoverArchivedDamaged, Archived: archived}
		return nil
	})
	return res, err
}

func (s *Store) appendCompensatingWithdrawalsAt(dirFD int, base string, curRaw []byte, curCount int, pending []Record, via string) error {
	slices.SortFunc(pending, func(a, b Record) int {
		if c := cmp.Compare(a.Project, b.Project); c != 0 {
			return c
		}
		return cmp.Compare(a.Channel, b.Channel)
	})
	raw := curRaw
	count := curCount
	for _, p := range pending {
		wrec := Record{
			At:       s.now(),
			Action:   ActionWithdraw,
			Project:  p.Project,
			Channel:  p.Channel,
			SHA256:   p.SHA256,
			Snapshot: p.Snapshot,
			Via:      via,
		}
		nextRaw, err := appendRecordOnlyAt(dirFD, base, raw, wrec)
		if err != nil {
			return err
		}
		raw = nextRaw
		count++
	}
	return writeHeadAt(dirFD, headFileName(base), approvalsHead{
		Count:  count,
		Size:   int64(len(raw)),
		SHA256: SHA256Hex(raw),
	})
}

// verifyCommittedPrefix checks that data extends a valid committed prefix matching head's exact
// byte size, SHA-256, record boundary, and parsed record count, and that the full data parses
// cleanly with strictly more records than head.Count.
func verifyCommittedPrefix(data []byte, head approvalsHead, displayPath string) ([]Record, bool) {
	if head.Size < 1 || head.Count < 1 || int64(len(data)) <= head.Size {
		return nil, false
	}
	prefix := data[:head.Size]
	if SHA256Hex(prefix) != head.SHA256 {
		return nil, false
	}
	prefixRecords, err := parseApprovalsRecords(prefix, displayPath)
	if err != nil || len(prefixRecords) != head.Count {
		return nil, false
	}
	allRecords, err := parseApprovalsRecords(data, displayPath)
	if err != nil || len(allRecords) <= head.Count {
		return nil, false
	}
	return allRecords, true
}

func trySealInterruptedWithdrawalAt(dirFD int, base, displayPath, project, channel, expectedSHA256 string) (records []Record, raw []byte, alreadyWithdrawn *Record, ok bool, err error) {
	headBase := headFileName(base)
	headDisplay := headFileName(displayPath)

	data, logExists, logErr := readRegularAt(dirFD, base, displayPath)
	if logErr != nil || !logExists {
		return nil, nil, nil, false, nil
	}
	headData, headExists, headErr := readRegularAt(dirFD, headBase, headDisplay)
	if headErr != nil || !headExists {
		return nil, nil, nil, false, nil
	}
	head, herr := parseApprovalsHead(headData, headDisplay)
	if herr != nil {
		return nil, nil, nil, false, nil
	}
	parsed, ok := verifyCommittedPrefix(data, head, displayPath)
	if !ok {
		return nil, nil, nil, false, nil
	}
	// Only seal automatically if every uncommitted trailing record is a withdrawal (never an approval).
	var matched *Record
	for i := head.Count; i < len(parsed); i++ {
		if parsed[i].Action != ActionWithdraw {
			return nil, nil, nil, false, nil
		}
		if parsed[i].Project == project && parsed[i].Channel == channel &&
			(expectedSHA256 == "" || parsed[i].SHA256 == expectedSHA256) {
			cp := parsed[i]
			matched = &cp
		}
	}
	if err := writeHeadAt(dirFD, headBase, approvalsHead{
		Count:  len(parsed),
		Size:   int64(len(data)),
		SHA256: SHA256Hex(data),
	}); err != nil {
		return nil, nil, nil, false, err
	}
	return parsed, data, matched, true, nil
}

func validateRecord(rec Record) error {
	if rec.At.IsZero() {
		return errors.New("missing timestamp (at)")
	}
	if rec.Action != ActionApprove && rec.Action != ActionWithdraw {
		return fmt.Errorf("invalid action %q", rec.Action)
	}
	if strings.TrimSpace(rec.Project) == "" {
		return errors.New("missing project")
	}
	if strings.TrimSpace(rec.Channel) == "" {
		return errors.New("missing channel")
	}
	if strings.TrimSpace(rec.Via) == "" {
		return errors.New("missing via")
	}
	if !isValidSHA256Hex(rec.SHA256) {
		return fmt.Errorf("invalid sha256 %q", rec.SHA256)
	}
	if rec.Snapshot == "" {
		return errors.New("missing snapshot")
	}
	if SHA256Hex([]byte(rec.Snapshot)) != rec.SHA256 {
		return errors.New("sha256 does not match snapshot")
	}
	var snap canonicalChannel
	dec := json.NewDecoder(strings.NewReader(rec.Snapshot))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("invalid snapshot json: %v", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("snapshot contains trailing data")
	}
	if snap.Project != rec.Project || snap.Name != rec.Channel {
		return fmt.Errorf("snapshot (%s/%s) does not match record (%s/%s)", snap.Project, snap.Name, rec.Project, rec.Channel)
	}
	return nil
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func appendRecordAt(dirFD int, base string, priorRaw []byte, priorCount int, rec Record) error {
	nextRaw, err := appendRecordOnlyAt(dirFD, base, priorRaw, rec)
	if err != nil {
		return err
	}
	head := approvalsHead{
		Count:  priorCount + 1,
		Size:   int64(len(nextRaw)),
		SHA256: SHA256Hex(nextRaw),
	}
	return writeHeadAt(dirFD, headFileName(base), head)
}

func appendRecordOnlyAt(dirFD int, base string, priorRaw []byte, rec Record) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		return nil, err
	}
	line := buf.Bytes()

	f, err := openOrCreateRegularAt(dirFD, base, unix.O_WRONLY|unix.O_APPEND, 0o600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: %s must be a regular file, not a symlink", ErrApprovals, base)
		}
		return nil, err
	}
	st, serr := f.Stat()
	if serr != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrApprovals, base)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	_, werr := f.Write(line)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		return nil, err
	}
	if err := unix.Fsync(dirFD); err != nil {
		return nil, err
	}

	nextRaw := make([]byte, 0, len(priorRaw)+len(line))
	nextRaw = append(nextRaw, priorRaw...)
	nextRaw = append(nextRaw, line...)
	return nextRaw, nil
}

func writeHeadAt(dirFD int, headBase string, h approvalsHead) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, headBase, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("%w: %s must be a regular file", ErrApprovals, headBase)
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: stat %s: %v", ErrApprovals, headBase, err)
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpName := fmt.Sprintf(".%s.tmp.%d.%s", headBase, os.Getpid(), hex.EncodeToString(rnd[:]))
	fd, err := unix.Openat(dirFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create temp approvals head: %w", err)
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
	if err := unix.Renameat(dirFD, tmpName, dirFD, headBase); err != nil {
		return fmt.Errorf("rename approvals head: %w", err)
	}
	cleanup = false
	return unix.Fsync(dirFD)
}

// openRealDir opens path as a real directory without following a symlink at path itself.
// Returns (-1, nil) when path does not exist.
func openRealDir(path string) (int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		return fd, nil
	}
	if errors.Is(err, unix.ENOENT) {
		return -1, nil
	}
	if info, lerr := os.Lstat(path); lerr == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return -1, fmt.Errorf("%s must be a real directory, not a symlink", path)
		}
		if !info.IsDir() {
			return -1, fmt.Errorf("%s is not a directory", path)
		}
	}
	if errors.Is(err, unix.ELOOP) {
		return -1, fmt.Errorf("%s must be a real directory, not a symlink", path)
	}
	return -1, err
}

// withDirLock ensures dir exists (0700, non-symlink), acquires an flock on lockName inside dirFD,
// and invokes fn with the verified dirFD.
func withDirLock(dir, lockName string, lockHow int, wrapErr error, fn func(dirFD int) error) error {
	wrap := func(err error) error {
		if wrapErr != nil {
			return fmt.Errorf("%w: %v", wrapErr, err)
		}
		return err
	}

	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return fmt.Errorf("create channels parent directory: %w", err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create channels directory: %w", err)
		}
	case err != nil:
		return wrap(err)
	case info.Mode()&fs.ModeSymlink != 0:
		return wrap(fmt.Errorf("%s must be a real directory, not a symlink", dir))
	case !info.IsDir():
		return wrap(fmt.Errorf("%s is not a directory", dir))
	}

	dirFD, err := openRealDir(dir)
	if err != nil {
		return wrap(err)
	}
	if dirFD < 0 {
		return wrap(fmt.Errorf("%s disappeared", dir))
	}
	defer func() { _ = unix.Close(dirFD) }()

	if err := unix.Fchmod(dirFD, 0o700); err != nil {
		return fmt.Errorf("chmod channels directory: %w", err)
	}

	lockFile, err := openOrCreateRegularAt(dirFD, lockName, unix.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return wrap(fmt.Errorf("%s must be a regular file, not a symlink", lockName))
		}
		return wrap(fmt.Errorf("open %s: %v", lockName, err))
	}
	defer func() { _ = lockFile.Close() }()
	st, err := lockFile.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return wrap(fmt.Errorf("%s is not a regular file", lockName))
	}
	if err := lockFile.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod %s: %w", lockName, err)
	}
	if err := unix.Flock(int(lockFile.Fd()), lockHow); err != nil {
		return fmt.Errorf("lock %s: %w", lockName, err)
	}
	defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()

	return fn(dirFD)
}

// openOrCreateRegularAt opens or atomically creates name inside dirFD without following symlinks.
// Splitting open-existing from O_CREAT|O_EXCL avoids Darwin's concurrent O_CREAT|O_NOFOLLOW ENOENT race.
func openOrCreateRegularAt(dirFD int, name string, flags int, mode uint32) (*os.File, error) {
	var fd int
	var err error
	for range 4 {
		fd, err = unix.Openat(dirFD, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err == nil {
			return os.NewFile(uintptr(fd), name), nil
		}
		if !errors.Is(err, unix.ENOENT) {
			return nil, err
		}
		fd, err = unix.Openat(dirFD, name, flags|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, mode)
		if err == nil {
			return os.NewFile(uintptr(fd), name), nil
		}
		if !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
	}
	return nil, err
}

// DiffSnapshots renders a line-level unified diff between two canonical JSON channel snapshots.
func DiffSnapshots(approvedJSON, currentJSON string) string {
	if approvedJSON == currentJSON {
		return ""
	}
	oldPretty := prettyJSON(approvedJSON)
	newPretty := prettyJSON(currentJSON)
	if oldPretty == newPretty {
		return fmt.Sprintf("--- approved\n+++ current\n-%s\n+%s\n", approvedJSON, currentJSON)
	}
	oldLines := strings.Split(oldPretty, "\n")
	newLines := strings.Split(newPretty, "\n")

	n, m := len(oldLines), len(newLines)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}

	var b strings.Builder
	b.WriteString("--- approved\n")
	b.WriteString("+++ current\n")
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case oldLines[i] == newLines[j]:
			b.WriteString(" " + oldLines[i] + "\n")
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			b.WriteString("-" + oldLines[i] + "\n")
			i++
		default:
			b.WriteString("+" + newLines[j] + "\n")
			j++
		}
	}
	for ; i < n; i++ {
		b.WriteString("-" + oldLines[i] + "\n")
	}
	for ; j < m; j++ {
		b.WriteString("+" + newLines[j] + "\n")
	}
	return b.String()
}

func prettyJSON(raw string) string {
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(raw), "", "  "); err != nil {
		return raw
	}
	return buf.String()
}

// SortEntries orders channel entries stably by project name, then channel name.
func SortEntries(list []Entry) {
	slices.SortFunc(list, func(a, b Entry) int {
		if c := cmp.Compare(a.Project, b.Project); c != 0 {
			return c
		}
		return cmp.Compare(a.Channel.Name, b.Channel.Name)
	})
}
