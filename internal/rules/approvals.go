package rules

import (
	"bytes"
	"cmp"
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

	"github.com/ppf/dev/internal/config"
)

// Action is an entry type in approvals.jsonl.
type Action string

const (
	ActionApprove  Action = "approve"
	ActionWithdraw Action = "withdraw"
	ActionPause    Action = "pause"
)

// State is the computed status of a rule on read. Only StateActive may ever be used.
type State string

const (
	StateWaiting   State = "waiting"
	StateActive    State = "active"
	StateChanged   State = "changed"
	StateWithdrawn State = "withdrawn"
	StateDeleted   State = "deleted"
	StateInvalid   State = "invalid"
	// StatePaused marks a rule paused by a user's "Nie zgadzam się" rating, overrule, or disabled kind.
	StatePaused State = "paused"
)

var (
	// ErrApprovals reports an unreadable or damaged approvals file (fail closed: no rule is active).
	ErrApprovals = errors.New("approvals file is unavailable; no rule is active")
	// ErrChanged reports that a rule's bytes or approval changed between showing and acting.
	ErrChanged = errors.New("rule changed since it was shown")
	// ErrNotFound reports that no matching rule exists.
	ErrNotFound = errors.New("rule not found")
	// ErrInvalid reports that a rule file is invalid and cannot be approved.
	ErrInvalid = errors.New("rule is invalid")
	// ErrAlreadyApproved reports that a rule is already active with the exact same bytes.
	ErrAlreadyApproved = errors.New("rule is already active with these exact bytes")
	// ErrNotApproved reports that a rule has no active approval to withdraw.
	ErrNotApproved = errors.New("rule is not approved")
)

// Record is one line in <state dir>/rules/approvals.jsonl.
type Record struct {
	At          time.Time `json:"at"`
	Action      Action    `json:"action"`
	Scope       string    `json:"scope"`
	Number      int       `json:"number"`
	SHA256      string    `json:"sha256"`
	Text        string    `json:"text"`
	Via         string    `json:"via"`
	Reason      string    `json:"reason,omitempty"`
	DecisionRef string    `json:"decision_ref,omitempty"`
}

// Rule is the combined, read-time view of a rule file and its approval state.
type Rule struct {
	Number         int               `json:"number"`
	Scope          string            `json:"scope"`
	Name           string            `json:"name,omitempty"`
	Type           string            `json:"type,omitempty"`
	Pick           string            `json:"pick,omitempty"`
	Summary        string            `json:"summary,omitempty"`
	State          State             `json:"state"`
	Reason         string            `json:"reason,omitempty"`
	Path           string            `json:"path,omitempty"`
	SHA256         string            `json:"sha256,omitempty"`
	Text           string            `json:"text,omitempty"`
	ApprovedAt     *time.Time        `json:"approved_at,omitempty"`
	ApprovedVia    string            `json:"approved_via,omitempty"`
	ApprovedSHA256 string            `json:"approved_sha256,omitempty"`
	ApprovedText   string            `json:"approved_text,omitempty"`
	WithdrawnAt    *time.Time        `json:"withdrawn_at,omitempty"`
	WithdrawnVia   string            `json:"withdrawn_via,omitempty"`
	PausedAt       *time.Time        `json:"paused_at,omitempty"`
	PausedVia      string            `json:"paused_via,omitempty"`
	PausedReason   string            `json:"paused_reason,omitempty"`
	PausedDecision string            `json:"paused_decision,omitempty"`
	Proposal       *RevisionProposal `json:"proposal,omitempty"`
}

// Usable reports whether this rule may be used to settle a decision. Only StateActive is usable.
func (r Rule) Usable() bool { return r.State == StateActive }

// Store manages rule files under Dir and their approval log at ApprovalsPath.
type Store struct {
	Dir           string
	ApprovalsPath string
	Now           func() time.Time
}

// DefaultDir returns <config dir>/decisions, beside config.DefaultPath().
func DefaultDir() (string, error) {
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(cfgPath), "decisions"), nil
}

// DefaultApprovalsPath returns <config.StateDir()>/rules/approvals.jsonl.
func DefaultApprovalsPath() (string, error) {
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "rules", "approvals.jsonl"), nil
}

// DefaultStore opens a Store at the default config and state locations.
func DefaultStore() (*Store, error) {
	dir, err := DefaultDir()
	if err != nil {
		return nil, err
	}
	approvalsPath, err := DefaultApprovalsPath()
	if err != nil {
		return nil, err
	}
	return NewStore(dir, approvalsPath), nil
}

// NewStore creates a Store rooted at explicit rules and approvals paths.
func NewStore(rulesDir, approvalsPath string) *Store {
	return &Store{
		Dir:           rulesDir,
		ApprovalsPath: approvalsPath,
	}
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

const approvalsLockName = "approvals.lock"

type ruleKey struct {
	scope  string
	number int
}

type approvalState struct {
	last        Record
	lastApprove *Record
}

// ReadView is a consistent read-only view of a Store held under a shared approvals lock.
// Callers (such as rule-based settlement) may hold WithReadLock across validation and commit
// so concurrent DisableKind, Withdraw, or Pause operations cannot complete before commit finishes.
type ReadView struct {
	store *Store
	dirFD int // -1 when approvals directory does not exist yet
	base  string
}

// WithReadLock acquires a shared lock on approvals.lock (when the approvals directory and lock file exist)
// and invokes fn with a ReadView that reads rule and kind approvals without re-acquiring the lock.
func (s *Store) WithReadLock(fn func(v *ReadView) error) error {
	dir := filepath.Dir(s.ApprovalsPath)
	base := filepath.Base(s.ApprovalsPath)
	dirFD, err := openRealDir(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if dirFD >= 0 {
		defer func() { _ = unix.Close(dirFD) }()
		lockFD, lerr := unix.Openat(dirFD, approvalsLockName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if lerr == nil {
			lockFile := os.NewFile(uintptr(lockFD), approvalsLockName)
			defer func() { _ = lockFile.Close() }()
			st, serr := lockFile.Stat()
			if serr != nil || !st.Mode().IsRegular() {
				return fmt.Errorf("%w: approvals lock is not a regular file", ErrApprovals)
			}
			if ferr := unix.Flock(int(lockFile.Fd()), unix.LOCK_SH); ferr != nil {
				return fmt.Errorf("%w: lock approvals: %v", ErrApprovals, ferr)
			}
			defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()
		} else if !errors.Is(lerr, unix.ENOENT) {
			if errors.Is(lerr, unix.ELOOP) {
				return fmt.Errorf("%w: approvals lock must be a regular file, not a symlink", ErrApprovals)
			}
			return fmt.Errorf("%w: open approvals lock: %v", ErrApprovals, lerr)
		}
	}
	return fn(&ReadView{store: s, dirFD: dirFD, base: base})
}

// LoadKinds reads every custom kind under the already-held read lock.
func (v *ReadView) LoadKinds() ([]Kind, error) {
	return v.store.loadKindsAt(v.dirFD)
}

// FindKind looks up a custom kind by exact name under the already-held read lock.
func (v *ReadView) FindKind(name string) (Kind, bool, error) {
	all, err := v.LoadKinds()
	if err != nil {
		return Kind{}, false, err
	}
	for _, k := range all {
		if k.Kind == name {
			return k, true, nil
		}
	}
	return Kind{}, false, nil
}

// Load reads every rule under the already-held read lock.
func (v *ReadView) Load() ([]Rule, error) {
	return v.store.loadAt(v.dirFD, v.base)
}

// Find returns all rule entries matching number under the already-held read lock.
func (v *ReadView) Find(number int) ([]Rule, error) {
	all, err := v.Load()
	if err != nil {
		return nil, err
	}
	var out []Rule
	for _, r := range all {
		if r.Number == number {
			out = append(out, r)
		}
	}
	return out, nil
}

// Load reads every rule file under s.Dir and computes its state against s.ApprovalsPath.
// If the approvals file is unreadable or damaged, Load fails closed: every returned rule is
// marked invalid (never active) and a wrapped ErrApprovals is returned.
func (s *Store) Load() ([]Rule, error) {
	var rulesList []Rule
	var loadErr error
	err := s.WithReadLock(func(v *ReadView) error {
		rulesList, loadErr = v.Load()
		return nil
	})
	if err != nil {
		// Fail closed: scan disk rules and mark them invalid with err.
		diskKinds, _ := scanKinds(s.Dir)
		diskRules, serr := scanRules(s.Dir, validKindNames(diskKinds))
		if serr != nil {
			return nil, err
		}
		for i := range diskRules {
			if diskRules[i].State != StateInvalid {
				diskRules[i].State = StateInvalid
				diskRules[i].Reason = err.Error()
			}
		}
		sortRules(diskRules)
		return diskRules, err
	}
	return rulesList, loadErr
}

func (s *Store) loadAt(dirFD int, base string) ([]Rule, error) {
	loadedKinds, kindsErr := s.loadKindsAt(dirFD)
	extraTypes := validKindNames(loadedKinds)
	kindByName := make(map[string]Kind, len(loadedKinds))
	for _, k := range loadedKinds {
		kindByName[k.Kind] = k
	}

	diskRules, err := scanRules(s.Dir, extraTypes)
	if err != nil {
		return nil, err
	}

	var records []Record
	var approvalsErr error
	if dirFD >= 0 {
		records, approvalsErr = readApprovalsAt(dirFD, base, s.ApprovalsPath)
	}
	if approvalsErr != nil {
		// Fail closed: even if a caller inspects rules without checking err, no rule is active.
		for i := range diskRules {
			if diskRules[i].State != StateInvalid {
				diskRules[i].State = StateInvalid
				diskRules[i].Reason = approvalsErr.Error()
			}
		}
		sortRules(diskRules)
		return diskRules, approvalsErr
	}

	proposals, _ := s.loadProposalsAt(dirFD)

	history := buildApprovalHistory(records)
	seen := make(map[ruleKey]bool, len(diskRules))
	for i := range diskRules {
		r := &diskRules[i]
		if r.Number > 0 && r.Scope != "" {
			key := ruleKey{scope: r.Scope, number: r.Number}
			seen[key] = true
			if h, ok := history[key]; ok {
				applyApprovalHistory(r, h)
			}
			if prop, ok := proposals[key]; ok {
				cp := prop
				r.Proposal = &cp
			}
		}
		if r.State == "" {
			r.State = StateWaiting
		}
		// Enforce custom kind approval and project scope guardrails on read.
		if r.State != StateInvalid && r.Type != "" && !IsBuiltinType(r.Type) {
			if kindsErr != nil {
				r.State = StateInvalid
				r.Reason = kindsErr.Error()
			} else if k, ok := kindByName[r.Type]; !ok {
				r.State = StateInvalid
				r.Reason = fmt.Sprintf("custom kind %q is not defined", r.Type)
			} else if k.State == StateInvalid {
				r.State = StateInvalid
				r.Reason = fmt.Sprintf("custom kind %q is invalid: %s", k.Kind, k.Reason)
			} else if r.Scope != AllScope && !k.AppliesTo(r.Scope) {
				r.State = StateInvalid
				r.Reason = fmt.Sprintf("rule scope %q is outside custom kind %q projects (%s)", r.Scope, k.Kind, strings.Join(k.Projects, ", "))
			} else if r.State == StateActive && k.stopped(*r.ApprovedAt) {
				at := k.lastDisabled
				r.State, r.PausedAt, r.PausedVia, r.PausedReason = StatePaused, &at, PausedByKind, kindDisabledReason(k.Kind)
			} else if r.State == StateActive && !k.Usable() {
				r.State = StateWaiting
				r.Reason = fmt.Sprintf("custom kind %q is %s, not active", k.Kind, k.State)
			}
		}
	}

	// Any approved (scope, number) whose last action is approve and whose file is missing is deleted.
	for key, h := range history {
		if seen[key] || h.last.Action != ActionApprove {
			continue
		}
		at := h.last.At
		dr := Rule{
			Number:         key.number,
			Scope:          key.scope,
			State:          StateDeleted,
			Path:           filepath.Join(s.Dir, key.scope, fmt.Sprintf("%d.md", key.number)),
			ApprovedAt:     &at,
			ApprovedVia:    h.last.Via,
			ApprovedSHA256: h.last.SHA256,
			ApprovedText:   h.last.Text,
		}
		if p, err := ParseWithTypes([]byte(h.last.Text), extraTypes); err == nil {
			dr.Name = p.Name
			dr.Type = p.Type
			dr.Pick = p.Pick
			dr.Summary = p.Summary
		}
		diskRules = append(diskRules, dr)
	}

	sortRules(diskRules)
	if kindsErr != nil {
		// Only propagate kind-approvals failure if any custom kind or custom-kind rule exists.
		for _, r := range diskRules {
			if r.Type != "" && !IsBuiltinType(r.Type) {
				return diskRules, kindsErr
			}
		}
	}
	return diskRules, nil
}

// List returns all rules, or when project != "" only rules in project and _all.
func (s *Store) List(project string) ([]Rule, error) {
	all, err := s.Load()
	if project == "" {
		return all, err
	}
	var out []Rule
	for _, r := range all {
		if r.Scope == AllScope || r.Scope == project {
			out = append(out, r)
		}
	}
	return out, err
}

// Find returns all rule entries matching number (usually 0 or 1; more if duplicated or moved).
func (s *Store) Find(number int) ([]Rule, error) {
	all, err := s.Load()
	if err != nil {
		return nil, err
	}
	var out []Rule
	for _, r := range all {
		if r.Number == number {
			out = append(out, r)
		}
	}
	return out, nil
}

// Approve records a user approval of (scope, number) pinned to expectedSHA256 and attributed to via.
// Under the approvals lock it re-validates the approvals log, checks for duplicate numbers, re-reads
// and re-validates the file on disk, and refuses if the bytes changed since expectedSHA256 was computed.
func (s *Store) Approve(scope string, number int, expectedSHA256, via string) (Record, error) {
	if err := ValidateScope(scope); err != nil {
		return Record{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if number < 1 {
		return Record{}, fmt.Errorf("%w: rule number must be 1 or more", ErrInvalid)
	}
	if !isValidSHA256Hex(expectedSHA256) {
		return Record{}, fmt.Errorf("%w: invalid expected sha256 %q", ErrInvalid, expectedSHA256)
	}
	if strings.TrimSpace(via) == "" {
		return Record{}, fmt.Errorf("%w: approval source (via) is required", ErrInvalid)
	}

	var rec Record
	err := s.withWriteLock(func(dirFD int, base string) error {
		records, err := readApprovalsAt(dirFD, base, s.ApprovalsPath)
		if err != nil {
			return err
		}
		diskKinds, err := scanKinds(s.Dir)
		if err != nil {
			return err
		}
		extraTypes := validKindNames(diskKinds)
		diskRules, err := scanRules(s.Dir, extraTypes)
		if err != nil {
			return err
		}
		var target *Rule
		for i := range diskRules {
			if diskRules[i].Number == number && diskRules[i].Scope == scope {
				target = &diskRules[i]
				break
			}
		}
		if target == nil {
			return fmt.Errorf("%w: %s/%d.md", ErrNotFound, scope, number)
		}
		if target.State == StateInvalid {
			return fmt.Errorf("%w: %s", ErrInvalid, target.Reason)
		}
		if target.SHA256 != expectedSHA256 {
			return fmt.Errorf("%w: rule #%d (%s) modified since it was shown", ErrChanged, number, scope)
		}
		at := s.now()
		h := buildApprovalHistory(records)[ruleKey{scope: scope, number: number}]
		stopped := false
		if !IsBuiltinType(target.Type) {
			kindRecs, kerr := readKindApprovalsAt(dirFD, kindApprovalsFileName, s.KindApprovalsPath())
			if kerr != nil {
				return kerr
			}
			loadedKinds := applyKindHistoryAll(s.Dir, diskKinds, kindRecs)
			k, err := ensureCustomKindApproved(target.Type, scope, loadedKinds, at)
			if err != nil {
				return err
			}
			stopped = k.stopped(h.last.At)
		}

		if h.last.Action == ActionApprove && h.last.SHA256 == target.SHA256 && !stopped {
			return fmt.Errorf("%w: rule #%d (%s)", ErrAlreadyApproved, number, scope)
		}

		rec = Record{
			At:     at,
			Action: ActionApprove,
			Scope:  scope,
			Number: number,
			SHA256: target.SHA256,
			Text:   target.Text,
			Via:    via,
		}
		return appendJSONLineAt(dirFD, base, rec)
	})
	return rec, err
}

// Withdraw records a withdrawal of the current approval for (scope, number), attributed to via.
// When expectedSHA256 is non-empty, it must match the last approved sha256.
func (s *Store) Withdraw(scope string, number int, expectedSHA256, via string) (Record, error) {
	return s.withdraw(scope, number, expectedSHA256, via, false)
}

// WithdrawActive is Withdraw of a rule that is active with the text approvedSHA256 names. The lock's holder reads the
// rule's file again, and one changed, gone, paused or not approved any more is ErrChanged.
func (s *Store) WithdrawActive(scope string, number int, approvedSHA256, via string) (Record, error) {
	if approvedSHA256 == "" {
		return Record{}, fmt.Errorf("%w: the approved sha256 is required", ErrInvalid)
	}
	return s.withdraw(scope, number, approvedSHA256, via, true)
}

func (s *Store) withdraw(scope string, number int, expectedSHA256, via string, onlyActive bool) (Record, error) {
	if err := ValidateScope(scope); err != nil {
		return Record{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if number < 1 {
		return Record{}, fmt.Errorf("%w: rule number must be 1 or more", ErrInvalid)
	}
	if expectedSHA256 != "" && !isValidSHA256Hex(expectedSHA256) {
		return Record{}, fmt.Errorf("%w: invalid expected sha256 %q", ErrInvalid, expectedSHA256)
	}
	if strings.TrimSpace(via) == "" {
		return Record{}, fmt.Errorf("%w: withdrawal source (via) is required", ErrInvalid)
	}

	var rec Record
	err := s.withWriteLock(func(dirFD int, base string) error {
		if onlyActive {
			all, err := s.loadAt(dirFD, base)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(all, func(r Rule) bool {
				return r.Scope == scope && r.Number == number && r.State == StateActive && r.ApprovedSHA256 == expectedSHA256
			}) {
				return fmt.Errorf("%w: rule #%d (%s) is not active with the approved text shown", ErrChanged, number, scope)
			}
		}
		records, err := readApprovalsAt(dirFD, base, s.ApprovalsPath)
		if err != nil {
			return err
		}
		history := buildApprovalHistory(records)
		key := ruleKey{scope: scope, number: number}
		h, ok := history[key]
		if !ok || h.last.Action != ActionApprove {
			return fmt.Errorf("%w: rule #%d (%s)", ErrNotApproved, number, scope)
		}
		if expectedSHA256 != "" && h.last.SHA256 != expectedSHA256 {
			return fmt.Errorf("%w: approval for rule #%d (%s) changed since it was shown", ErrChanged, number, scope)
		}

		rec = Record{
			At:     s.now(),
			Action: ActionWithdraw,
			Scope:  scope,
			Number: number,
			SHA256: h.last.SHA256,
			Text:   h.last.Text,
			Via:    via,
		}
		return appendJSONLineAt(dirFD, base, rec)
	})
	return rec, err
}

// Pause records an immediate pause of the currently active approval for (scope, number),
// e.g. after a "Nie zgadzam się" rating, an overrule, or disabling a custom kind.
// When expectedSHA256 is non-empty, it must match the currently approved sha256.
func (s *Store) Pause(scope string, number int, expectedSHA256, via, reason, decisionRef string) (Record, error) {
	if err := ValidateScope(scope); err != nil {
		return Record{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if number < 1 {
		return Record{}, fmt.Errorf("%w: rule number must be 1 or more", ErrInvalid)
	}
	if expectedSHA256 != "" && !isValidSHA256Hex(expectedSHA256) {
		return Record{}, fmt.Errorf("%w: invalid expected sha256 %q", ErrInvalid, expectedSHA256)
	}
	if strings.TrimSpace(via) == "" {
		return Record{}, fmt.Errorf("%w: pause source (via) is required", ErrInvalid)
	}

	var rec Record
	err := s.withWriteLock(func(dirFD int, base string) error {
		records, err := readApprovalsAt(dirFD, base, s.ApprovalsPath)
		if err != nil {
			return err
		}
		history := buildApprovalHistory(records)
		key := ruleKey{scope: scope, number: number}
		h, ok := history[key]
		if !ok || h.last.Action != ActionApprove {
			return fmt.Errorf("%w: rule #%d (%s)", ErrNotApproved, number, scope)
		}
		if expectedSHA256 != "" && h.last.SHA256 != expectedSHA256 {
			return fmt.Errorf("%w: approval for rule #%d (%s) changed", ErrChanged, number, scope)
		}
		rec = Record{
			At:          s.now(),
			Action:      ActionPause,
			Scope:       scope,
			Number:      number,
			SHA256:      h.last.SHA256,
			Text:        h.last.Text,
			Via:         via,
			Reason:      strings.TrimSpace(reason),
			DecisionRef: strings.TrimSpace(decisionRef),
		}
		return appendJSONLineAt(dirFD, base, rec)
	})
	return rec, err
}

// PauseByNumber pauses the currently active approval matching rule number (and expectedSHA256 when non-empty).
// Idempotent: if no active approval matches (e.g. already paused, withdrawn, or superseded by a newer approval),
// returns (Record{}, false, nil).
func (s *Store) PauseByNumber(number int, expectedSHA256, via, reason, decisionRef string) (Record, bool, error) {
	if number < 1 {
		return Record{}, false, nil
	}
	if expectedSHA256 != "" && !isValidSHA256Hex(expectedSHA256) {
		return Record{}, false, nil
	}
	if strings.TrimSpace(via) == "" {
		return Record{}, false, fmt.Errorf("%w: pause source (via) is required", ErrInvalid)
	}

	var rec Record
	paused := false
	err := s.withWriteLock(func(dirFD int, base string) error {
		records, err := readApprovalsAt(dirFD, base, s.ApprovalsPath)
		if err != nil {
			return err
		}
		history := buildApprovalHistory(records)
		var keys []ruleKey
		for key, h := range history {
			if key.number != number || h.last.Action != ActionApprove {
				continue
			}
			if expectedSHA256 != "" && h.last.SHA256 != expectedSHA256 {
				continue
			}
			keys = append(keys, key)
		}
		if len(keys) == 0 {
			return nil
		}
		slices.SortFunc(keys, func(a, b ruleKey) int { return strings.Compare(a.scope, b.scope) })
		now := s.now()
		for _, key := range keys {
			h := history[key]
			r := Record{
				At:          now,
				Action:      ActionPause,
				Scope:       key.scope,
				Number:      key.number,
				SHA256:      h.last.SHA256,
				Text:        h.last.Text,
				Via:         via,
				Reason:      strings.TrimSpace(reason),
				DecisionRef: strings.TrimSpace(decisionRef),
			}
			if err := appendJSONLineAt(dirFD, base, r); err != nil {
				return err
			}
			rec = r
			paused = true
		}
		return nil
	})
	return rec, paused, err
}

// ensureCustomKindApproved returns ruleType's active custom kind covering scope (the zero Kind for a built-in type),
// for a rule approval dated at.
func ensureCustomKindApproved(ruleType, scope string, loadedKinds []Kind, at time.Time) (Kind, error) {
	if IsBuiltinType(ruleType) {
		return Kind{}, nil
	}
	if IsForbiddenCustomKind(ruleType) {
		return Kind{}, fmt.Errorf("%w: %q is forbidden", ErrKindForbidden, ruleType)
	}
	for _, k := range loadedKinds {
		if k.Kind != ruleType {
			continue
		}
		if !k.Usable() {
			return Kind{}, fmt.Errorf("%w: custom kind %q is %s (approve it first with: dev rules approve-kind %s)", ErrKindNotApproved, k.Kind, k.State, k.Kind)
		}
		if scope != AllScope && !k.AppliesTo(scope) {
			return Kind{}, fmt.Errorf("%w: rule scope %q is outside custom kind %q projects (%s)", ErrInvalid, scope, k.Kind, strings.Join(k.Projects, ", "))
		}
		if k.stopped(at) {
			return Kind{}, fmt.Errorf("%w: the clock is behind custom kind %q's last disable (%s): approve the rule after that time", ErrInvalid, k.Kind, k.lastDisabled.Format(time.RFC3339))
		}
		return k, nil
	}
	return Kind{}, fmt.Errorf("%w: custom kind %q is not defined", ErrKindNotFound, ruleType)
}

// openRealDir opens path as a real directory (never following a symlink at path itself).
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

func readDirFromFD(fd int, name string) ([]os.DirEntry, error) {
	dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dupFD), name)
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	return entries, nil
}

func scanRules(root string, extraTypes []string) ([]Rule, error) {
	rootFD, err := openRealDir(root)
	if err != nil {
		return nil, fmt.Errorf("read rules directory: %w", err)
	}
	if rootFD < 0 {
		return nil, nil
	}
	defer func() { _ = unix.Close(rootFD) }()

	entries, err := readDirFromFD(rootFD, root)
	if err != nil {
		return nil, fmt.Errorf("read rules directory %s: %w", root, err)
	}

	var out []Rule
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == KindsDirName {
			continue
		}
		entryPath := filepath.Join(root, name)
		var st unix.Stat_t
		if err := unix.Fstatat(rootFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return nil, fmt.Errorf("stat %s: %w", entryPath, err)
		}
		kind := st.Mode & unix.S_IFMT
		if kind == unix.S_IFLNK {
			// Refuse symlinks at the scope boundary without enumerating or following their targets.
			if strings.HasSuffix(name, ".md") {
				n, _ := ParseNumber(name)
				out = append(out, Rule{
					Number: n,
					Path:   entryPath,
					State:  StateInvalid,
					Reason: "rule file must be a regular file inside a scope directory, not a symlink",
				})
			} else {
				out = append(out, Rule{
					Scope:  name,
					Path:   entryPath,
					State:  StateInvalid,
					Reason: fmt.Sprintf("scope %q must be a real directory, not a symlink", name),
				})
			}
			continue
		}
		if kind != unix.S_IFDIR {
			if strings.HasSuffix(name, ".md") {
				n, _ := ParseNumber(name)
				out = append(out, Rule{
					Number: n,
					Path:   entryPath,
					State:  StateInvalid,
					Reason: "rule file must be inside a scope directory (<scope>/<number>.md)",
				})
			}
			continue
		}

		scopeFD, err := unix.Openat(rootFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				out = append(out, Rule{
					Scope:  name,
					Path:   entryPath,
					State:  StateInvalid,
					Reason: fmt.Sprintf("scope %q must be a real directory, not a symlink", name),
				})
				continue
			}
			return nil, fmt.Errorf("open scope directory %s: %w", entryPath, err)
		}
		scopeErr := ValidateScope(name)
		files, derr := readDirFromFD(scopeFD, entryPath)
		if derr != nil {
			_ = unix.Close(scopeFD)
			return nil, fmt.Errorf("read scope directory %s: %w", entryPath, derr)
		}
		for _, f := range files {
			fname := f.Name()
			if strings.HasPrefix(fname, ".") || !strings.HasSuffix(fname, ".md") {
				continue
			}
			filePath := filepath.Join(entryPath, fname)
			r := Rule{
				Scope: name,
				Path:  filePath,
			}
			num, numErr := ParseNumber(fname)
			if numErr == nil {
				r.Number = num
			}
			if scopeErr != nil {
				r.State = StateInvalid
				r.Reason = scopeErr.Error()
				out = append(out, r)
				continue
			}
			if numErr != nil {
				r.State = StateInvalid
				r.Reason = numErr.Error()
				out = append(out, r)
				continue
			}
			raw, readErr := readRegularFileAt(scopeFD, fname)
			if readErr != nil {
				r.State = StateInvalid
				r.Reason = readErr.Error()
				out = append(out, r)
				continue
			}
			r.SHA256 = SHA256Hex(raw)
			parsed, parseErr := ParseWithTypes(raw, extraTypes)
			if parseErr != nil {
				r.State = StateInvalid
				r.Reason = parseErr.Error()
				// Withhold raw text whenever the secret checker rejected the file.
				if !errors.Is(parseErr, ErrSecret) {
					r.Text = string(raw)
				}
				out = append(out, r)
				continue
			}
			r.Text = parsed.Text
			r.Name = parsed.Name
			r.Type = parsed.Type
			r.Pick = parsed.Pick
			r.Summary = parsed.Summary
			out = append(out, r)
		}
		_ = unix.Close(scopeFD)
	}

	// A duplicate number across any scopes makes every file with that number invalid.
	byNum := map[int][]int{}
	for i, r := range out {
		if r.Number > 0 {
			byNum[r.Number] = append(byNum[r.Number], i)
		}
	}
	for num, idxs := range byNum {
		if len(idxs) < 2 {
			continue
		}
		scopes := make([]string, 0, len(idxs))
		for _, idx := range idxs {
			scopes = append(scopes, cmp.Or(out[idx].Scope, out[idx].Path))
		}
		slices.Sort(scopes)
		reason := fmt.Sprintf("duplicate rule number %d (found in %s)", num, strings.Join(scopes, ", "))
		for _, idx := range idxs {
			out[idx].State = StateInvalid
			out[idx].Reason = reason
		}
	}
	return out, nil
}

func buildApprovalHistory(records []Record) map[ruleKey]approvalState {
	m := make(map[ruleKey]approvalState)
	for _, rec := range records {
		key := ruleKey{scope: rec.Scope, number: rec.Number}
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

func applyApprovalHistory(r *Rule, h approvalState) {
	if h.lastApprove != nil {
		at := h.lastApprove.At
		r.ApprovedAt = &at
		r.ApprovedVia = h.lastApprove.Via
		r.ApprovedSHA256 = h.lastApprove.SHA256
		r.ApprovedText = h.lastApprove.Text
	}
	if h.last.Action == ActionWithdraw {
		at := h.last.At
		r.WithdrawnAt = &at
		r.WithdrawnVia = h.last.Via
	}
	if h.last.Action == ActionPause {
		at := h.last.At
		r.PausedAt = &at
		r.PausedVia = h.last.Via
		r.PausedReason = h.last.Reason
		r.PausedDecision = h.last.DecisionRef
	}
	if r.State == StateInvalid {
		return
	}
	switch h.last.Action {
	case ActionWithdraw:
		r.State = StateWithdrawn
	case ActionPause:
		if r.SHA256 == h.last.SHA256 {
			r.State = StatePaused
		} else {
			r.State = StateChanged
		}
	case ActionApprove:
		if r.SHA256 == h.last.SHA256 {
			r.State = StateActive
		} else {
			r.State = StateChanged
		}
	}
}

func sortRules(list []Rule) {
	slices.SortFunc(list, func(a, b Rule) int {
		// Positive numbers first, ascending; invalid-filename rules (Number == 0) at the end.
		if (a.Number == 0) != (b.Number == 0) {
			if a.Number == 0 {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(a.Number, b.Number); c != 0 {
			return c
		}
		if (a.Scope == AllScope) != (b.Scope == AllScope) {
			if a.Scope == AllScope {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.Scope, b.Scope); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
}

func readApprovalsAt(dirFD int, base, displayPath string) ([]Record, error) {
	fd, err := unix.Openat(dirFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: %s must be a regular file, not a symlink", ErrApprovals, displayPath)
		}
		return nil, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	f := os.NewFile(uintptr(fd), displayPath)
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrApprovals, displayPath)
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != '\n' {
		return nil, fmt.Errorf("%w: %s has an incomplete trailing line", ErrApprovals, displayPath)
	}

	var records []Record
	outstanding := make(map[ruleKey]string) // key -> currently approved sha256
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

		// Verify replay consistency: every withdrawal or pause must match a preceding, outstanding approval
		// for the exact same scope, number, and sha256.
		key := ruleKey{scope: rec.Scope, number: rec.Number}
		switch rec.Action {
		case ActionApprove:
			outstanding[key] = rec.SHA256
		case ActionWithdraw, ActionPause:
			wantSHA, ok := outstanding[key]
			if !ok {
				return nil, fmt.Errorf("%w: %s:%d: %s for %s/#%d has no preceding outstanding approval", ErrApprovals, displayPath, lineNum, rec.Action, rec.Scope, rec.Number)
			}
			if rec.SHA256 != wantSHA {
				return nil, fmt.Errorf("%w: %s:%d: %s sha256 for %s/#%d does not match outstanding approval", ErrApprovals, displayPath, lineNum, rec.Action, rec.Scope, rec.Number)
			}
			delete(outstanding, key)
		}
		records = append(records, rec)
	}
	return records, nil
}

func validateRecord(rec Record) error {
	if rec.At.IsZero() {
		return errors.New("missing timestamp (at)")
	}
	if rec.Action != ActionApprove && rec.Action != ActionWithdraw && rec.Action != ActionPause {
		return fmt.Errorf("invalid action %q", rec.Action)
	}
	if err := ValidateScope(rec.Scope); err != nil {
		return err
	}
	if rec.Number < 1 {
		return fmt.Errorf("invalid rule number %d", rec.Number)
	}
	if strings.TrimSpace(rec.Via) == "" {
		return errors.New("missing via")
	}
	if !isValidSHA256Hex(rec.SHA256) {
		return fmt.Errorf("invalid sha256 %q", rec.SHA256)
	}
	if rec.Text == "" {
		return errors.New("missing rule text")
	}
	if SHA256Hex([]byte(rec.Text)) != rec.SHA256 {
		return errors.New("sha256 does not match text")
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

func (s *Store) withWriteLock(fn func(dirFD int, base string) error) error {
	dir := filepath.Dir(s.ApprovalsPath)
	base := filepath.Base(s.ApprovalsPath)

	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return fmt.Errorf("create approvals parent directory: %w", err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create approvals directory: %w", err)
		}
	case err != nil:
		return fmt.Errorf("%w: %v", ErrApprovals, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%w: %s must be a real directory, not a symlink", ErrApprovals, dir)
	case !info.IsDir():
		return fmt.Errorf("%w: %s is not a directory", ErrApprovals, dir)
	}

	dirFD, err := openRealDir(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if dirFD < 0 {
		return fmt.Errorf("%w: %s disappeared", ErrApprovals, dir)
	}
	defer func() { _ = unix.Close(dirFD) }()

	if err := unix.Fchmod(dirFD, 0o700); err != nil {
		return fmt.Errorf("chmod approvals directory: %w", err)
	}

	lockFile, err := openOrCreateRegularAt(dirFD, approvalsLockName, unix.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return fmt.Errorf("%w: approvals lock must be a regular file, not a symlink", ErrApprovals)
		}
		return fmt.Errorf("%w: open approvals lock: %v", ErrApprovals, err)
	}
	defer func() { _ = lockFile.Close() }()
	st, err := lockFile.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("%w: approvals lock is not a regular file", ErrApprovals)
	}
	if err := lockFile.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod approvals lock: %w", err)
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("lock approvals: %w", err)
	}
	defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()

	return fn(dirFD, base)
}

var (
	appendWriteFn    = func(f *os.File, b []byte) (int, error) { return f.Write(b) }
	appendFileSyncFn = func(f *os.File) error { return f.Sync() }
	appendDirSyncFn  = func(dirFD int) error { return unix.Fsync(dirFD) }
	appendTruncateFn = func(f *os.File, size int64) error { return f.Truncate(size) }
	appendCloseFn    = func(f *os.File) error { return f.Close() }
)

func appendJSONLineAt(dirFD int, base string, rec any) error {
	_, err := appendJSONLineTrackedAt(dirFD, base, rec)
	return err
}

// appendJSONLineTrackedAt appends rec as a single JSON line to base inside dirFD under the caller's write lock.
// If a failure happens after writing starts, it tries to truncate the log back to its prior size.
// The returned bool is true only when the log is known to be unmodified (pre-write failure or durably synced truncate),
// so callers that staged .md files know whether rolling those files back is safe.
func appendJSONLineTrackedAt(dirFD int, base string, rec any) (bool, error) {
	line, err := json.Marshal(rec)
	if err != nil {
		return true, err
	}
	line = append(line, '\n')

	f, err := openOrCreateRegularAt(dirFD, base, unix.O_WRONLY|unix.O_APPEND, 0o600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return true, fmt.Errorf("%w: %s must be a regular file, not a symlink", ErrApprovals, base)
		}
		return true, err
	}
	st, serr := f.Stat()
	if serr != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return true, fmt.Errorf("%w: %s is not a regular file", ErrApprovals, base)
	}
	priorSize := st.Size()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return true, err
	}
	n, werr := appendWriteFn(f, line)
	if werr == nil && n != len(line) {
		werr = io.ErrShortWrite
	}
	if werr == nil {
		werr = appendFileSyncFn(f)
	}
	if werr == nil {
		werr = appendDirSyncFn(dirFD)
	}
	if werr != nil {
		// If nothing reached the file, no truncate is needed.
		if curSt, statErr := f.Stat(); statErr == nil && curSt.Size() == priorSize {
			cerr := appendCloseFn(f)
			return true, errors.Join(werr, cerr)
		}
		truncErr := appendTruncateFn(f, priorSize)
		var syncErr error
		if truncErr == nil {
			if err := appendFileSyncFn(f); err != nil {
				syncErr = fmt.Errorf("rollback log sync: %w", err)
			} else if err := appendDirSyncFn(dirFD); err != nil {
				syncErr = fmt.Errorf("rollback log dir sync: %w", err)
			}
		}
		cerr := appendCloseFn(f)
		if truncErr != nil {
			return false, errors.Join(werr, fmt.Errorf("rollback log truncate: %w", truncErr), cerr)
		}
		if syncErr != nil {
			return false, errors.Join(werr, syncErr, cerr)
		}
		return true, errors.Join(werr, cerr)
	}
	if cerr := appendCloseFn(f); cerr != nil {
		// Write, file sync, and directory fsync all succeeded; the record is committed in the log.
		return false, cerr
	}
	return true, nil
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
