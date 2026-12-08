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
	"syscall"
	"time"

	"github.com/ppf/dev/internal/config"
)

// Action is an entry type in approvals.jsonl.
type Action string

const (
	ActionApprove  Action = "approve"
	ActionWithdraw Action = "withdraw"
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
	// StatePaused is reserved for R1b/R2 (reversal or "Nie zgadzam się"). Never produced here.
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
	At     time.Time `json:"at"`
	Action Action    `json:"action"`
	Scope  string    `json:"scope"`
	Number int       `json:"number"`
	SHA256 string    `json:"sha256"`
	Text   string    `json:"text"`
	Via    string    `json:"via"`
}

// Rule is the combined, read-time view of a rule file and its approval state.
type Rule struct {
	Number         int        `json:"number"`
	Scope          string     `json:"scope"`
	Name           string     `json:"name,omitempty"`
	Type           string     `json:"type,omitempty"`
	Pick           string     `json:"pick,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	State          State      `json:"state"`
	Reason         string     `json:"reason,omitempty"`
	Path           string     `json:"path,omitempty"`
	SHA256         string     `json:"sha256,omitempty"`
	Text           string     `json:"text,omitempty"`
	ApprovedAt     *time.Time `json:"approved_at,omitempty"`
	ApprovedVia    string     `json:"approved_via,omitempty"`
	ApprovedSHA256 string     `json:"approved_sha256,omitempty"`
	ApprovedText   string     `json:"approved_text,omitempty"`
	WithdrawnAt    *time.Time `json:"withdrawn_at,omitempty"`
	WithdrawnVia   string     `json:"withdrawn_via,omitempty"`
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

func (s *Store) lockPath() string {
	return filepath.Join(filepath.Dir(s.ApprovalsPath), "approvals.lock")
}

type ruleKey struct {
	scope  string
	number int
}

type approvalState struct {
	last        Record
	lastApprove *Record
}

// Load reads every rule file under s.Dir and computes its state against s.ApprovalsPath.
// If the approvals file is unreadable or damaged, Load fails closed: every returned rule is
// marked invalid (never active) and a wrapped ErrApprovals is returned.
func (s *Store) Load() ([]Rule, error) {
	diskRules, err := scanRules(s.Dir)
	if err != nil {
		return nil, err
	}

	records, approvalsErr := s.readApprovals()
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
		}
		if r.State == "" {
			r.State = StateWaiting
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
		if p, err := Parse([]byte(h.last.Text)); err == nil {
			dr.Name = p.Name
			dr.Type = p.Type
			dr.Pick = p.Pick
			dr.Summary = p.Summary
		}
		diskRules = append(diskRules, dr)
	}

	sortRules(diskRules)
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
	err := s.withWriteLock(func() error {
		records, err := readApprovalsUnlocked(s.ApprovalsPath)
		if err != nil {
			return err
		}
		diskRules, err := scanRules(s.Dir)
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

		history := buildApprovalHistory(records)
		key := ruleKey{scope: scope, number: number}
		if h, ok := history[key]; ok && h.last.Action == ActionApprove && h.last.SHA256 == target.SHA256 {
			return fmt.Errorf("%w: rule #%d (%s)", ErrAlreadyApproved, number, scope)
		}

		rec = Record{
			At:     s.now(),
			Action: ActionApprove,
			Scope:  scope,
			Number: number,
			SHA256: target.SHA256,
			Text:   target.Text,
			Via:    via,
		}
		return appendRecordLocked(s.ApprovalsPath, rec)
	})
	return rec, err
}

// Withdraw records a withdrawal of the current approval for (scope, number), attributed to via.
// When expectedSHA256 is non-empty, it must match the last approved sha256.
func (s *Store) Withdraw(scope string, number int, expectedSHA256, via string) (Record, error) {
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
	err := s.withWriteLock(func() error {
		records, err := readApprovalsUnlocked(s.ApprovalsPath)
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
		return appendRecordLocked(s.ApprovalsPath, rec)
	})
	return rec, err
}

func scanRules(root string) ([]Rule, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read rules directory %s: %w", root, err)
	}

	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve rules directory %s: %w", root, err)
	}

	var out []Rule
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		entryPath := filepath.Join(root, name)
		info, err := os.Lstat(entryPath)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", entryPath, err)
		}
		// Top-level .md files have no scope directory.
		if !info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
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

		if info.Mode()&fs.ModeSymlink != 0 {
			// Check whether the symlink points to a directory with .md files; never follow links out of the folder.
			resolved, rerr := filepath.EvalSymlinks(entryPath)
			outside := rerr != nil || !isWithin(resolvedRoot, resolved)
			if st, serr := os.Stat(entryPath); serr == nil && st.IsDir() {
				if sub, derr := os.ReadDir(entryPath); derr == nil {
					for _, f := range sub {
						if strings.HasPrefix(f.Name(), ".") || !strings.HasSuffix(f.Name(), ".md") {
							continue
						}
						n, _ := ParseNumber(f.Name())
						reason := fmt.Sprintf("scope %q is a symlink, not a directory inside %s", name, root)
						if outside {
							reason = fmt.Sprintf("scope %q is a symlink outside %s", name, root)
						}
						out = append(out, Rule{
							Number: n,
							Scope:  name,
							Path:   filepath.Join(entryPath, f.Name()),
							State:  StateInvalid,
							Reason: reason,
						})
					}
				}
			} else if strings.HasSuffix(name, ".md") {
				n, _ := ParseNumber(name)
				out = append(out, Rule{
					Number: n,
					Path:   entryPath,
					State:  StateInvalid,
					Reason: "rule file must be a regular file inside a scope directory, not a symlink",
				})
			}
			continue
		}

		scopeErr := ValidateScope(name)
		files, err := os.ReadDir(entryPath)
		if err != nil {
			return nil, fmt.Errorf("read scope directory %s: %w", entryPath, err)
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
			raw, readErr := readRegularFile(root, name, fname)
			if readErr != nil {
				r.State = StateInvalid
				r.Reason = readErr.Error()
				out = append(out, r)
				continue
			}
			r.SHA256 = SHA256Hex(raw)
			r.Text = string(raw)
			parsed, parseErr := Parse(raw)
			if parseErr != nil {
				r.State = StateInvalid
				r.Reason = parseErr.Error()
				out = append(out, r)
				continue
			}
			r.Name = parsed.Name
			r.Type = parsed.Type
			r.Pick = parsed.Pick
			r.Summary = parsed.Summary
			out = append(out, r)
		}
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
	if r.State == StateInvalid {
		return
	}
	switch h.last.Action {
	case ActionWithdraw:
		r.State = StateWithdrawn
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

func (s *Store) readApprovals() ([]Record, error) {
	// Acquire a shared lock when the lock file exists, without creating directories on read.
	if lock, err := os.Open(s.lockPath()); err == nil {
		defer func() { _ = lock.Close() }()
		if ferr := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); ferr != nil {
			return nil, fmt.Errorf("%w: lock approvals: %v", ErrApprovals, ferr)
		}
		defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: open approvals lock: %v", ErrApprovals, err)
	}
	return readApprovalsUnlocked(s.ApprovalsPath)
}

func readApprovalsUnlocked(path string) ([]Record, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrApprovals, path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrApprovals, err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != '\n' {
		return nil, fmt.Errorf("%w: %s has an incomplete trailing line", ErrApprovals, path)
	}

	var records []Record
	rest := data
	lineNum := 0
	for len(rest) > 0 {
		lineNum++
		line, after, _ := bytes.Cut(rest, []byte{'\n'})
		rest = after
		if len(bytes.TrimSpace(line)) == 0 {
			return nil, fmt.Errorf("%w: %s:%d: empty line", ErrApprovals, path, lineNum)
		}
		var rec Record
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			return nil, fmt.Errorf("%w: %s:%d: %v", ErrApprovals, path, lineNum, err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: %s:%d: trailing data after JSON object", ErrApprovals, path, lineNum)
		}
		if err := validateRecord(rec); err != nil {
			return nil, fmt.Errorf("%w: %s:%d: %v", ErrApprovals, path, lineNum, err)
		}
		records = append(records, rec)
	}
	return records, nil
}

func validateRecord(rec Record) error {
	if rec.At.IsZero() {
		return errors.New("missing timestamp (at)")
	}
	if rec.Action != ActionApprove && rec.Action != ActionWithdraw {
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
	switch rec.Action {
	case ActionApprove:
		if !isValidSHA256Hex(rec.SHA256) {
			return fmt.Errorf("invalid sha256 %q", rec.SHA256)
		}
		if rec.Text == "" {
			return errors.New("missing approved text")
		}
		if SHA256Hex([]byte(rec.Text)) != rec.SHA256 {
			return errors.New("sha256 does not match text")
		}
	case ActionWithdraw:
		if rec.SHA256 != "" || rec.Text != "" {
			if !isValidSHA256Hex(rec.SHA256) {
				return fmt.Errorf("invalid sha256 %q", rec.SHA256)
			}
			if SHA256Hex([]byte(rec.Text)) != rec.SHA256 {
				return errors.New("sha256 does not match text")
			}
		}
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

func (s *Store) withWriteLock(fn func() error) error {
	dir := filepath.Dir(s.ApprovalsPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create approvals directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod approvals directory: %w", err)
	}
	lock, err := os.OpenFile(s.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open approvals lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock approvals: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func appendRecordLocked(path string, rec Record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	_, werr := f.Write(line)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
