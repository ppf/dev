package rules

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	// DirectionNarrow marks a rule revision that narrows when the rule applies (allowed after 1 disagree).
	DirectionNarrow = "narrow"
	// DirectionBroaden marks a rule revision that broadens when the rule applies (requires 5 cases).
	DirectionBroaden = "broaden"
	// RequiredBroadenCases is the minimum streak of qualifying user answers / 'agree' ratings
	// required to propose broadening a rule.
	RequiredBroadenCases = 5
)

const proposalsDirName = "proposals"

var (
	// ErrNoProposal reports that no pending revision proposal exists for a rule.
	ErrNoProposal = errors.New("no pending revision proposal")
)

// EvidenceSummary records the verified 5-in-a-row evidence breakdown attached to a broadening proposal.
type EvidenceSummary struct {
	Total        int      `json:"total"`
	UserAnswers  int      `json:"user_answers"`
	AgreeRatings int      `json:"agree_ratings"`
	Refs         []string `json:"refs,omitempty"`
}

// Breakdown formats the evidence split for display.
func (e EvidenceSummary) Breakdown() string {
	ansWord := "user answers"
	if e.UserAnswers == 1 {
		ansWord = "user answer"
	}
	agreeWord := "agree ratings"
	if e.AgreeRatings == 1 {
		agreeWord = "agree rating"
	}
	return fmt.Sprintf("%d/%d (%d %s + %d %s)", e.Total, RequiredBroadenCases, e.UserAnswers, ansWord, e.AgreeRatings, agreeWord)
}

// RevisionProposal is an inactive, staged revision to a rule awaiting explicit user approval in terminal.
type RevisionProposal struct {
	Scope          string           `json:"scope"`
	Number         int              `json:"number"`
	Direction      string           `json:"direction"` // DirectionNarrow or DirectionBroaden
	BaseSHA256     string           `json:"base_sha256"`
	ProposedSHA256 string           `json:"proposed_sha256"`
	ProposedText   string           `json:"proposed_text"`
	ProposedAt     time.Time        `json:"proposed_at"`
	ProposedBy     string           `json:"proposed_by"`
	DecisionRef    string           `json:"decision_ref,omitempty"` // disagree/overrule ref for narrow
	WhyNot         string           `json:"why_not,omitempty"`      // user's disagree reason
	Evidence       *EvidenceSummary `json:"evidence,omitempty"`     // 5-case breakdown for broaden
}

// ProposalsDir returns the directory storing staged revision proposals beside ApprovalsPath.
func (s *Store) ProposalsDir() string {
	return filepath.Join(filepath.Dir(s.ApprovalsPath), proposalsDirName)
}

func proposalFileName(scope string, number int) string {
	return fmt.Sprintf("%s-%d.json", scope, number)
}

// ProposeRevision validates and stages an inactive revision proposal for (p.Scope, p.Number).
// Narrowing requires at least 1 disagree/overrule reference (explicit or from the rule's pause record);
// broadening requires at least 5 verified qualifying cases. The rule stays inactive until explicit user approval.
func (s *Store) ProposeRevision(p RevisionProposal) (RevisionProposal, error) {
	if err := ValidateScope(p.Scope); err != nil {
		return RevisionProposal{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if p.Number < 1 {
		return RevisionProposal{}, fmt.Errorf("%w: rule number must be 1 or more", ErrInvalid)
	}
	if p.Direction != DirectionNarrow && p.Direction != DirectionBroaden {
		return RevisionProposal{}, fmt.Errorf("%w: direction must be %q or %q", ErrInvalid, DirectionNarrow, DirectionBroaden)
	}
	if strings.TrimSpace(p.ProposedBy) == "" {
		p.ProposedBy = "manager"
	}

	var saved RevisionProposal
	err := s.withWriteLock(func(dirFD int, rulesBase string) error {
		records, err := readApprovalsAt(dirFD, rulesBase, s.ApprovalsPath)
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
			if diskRules[i].Number == p.Number && diskRules[i].Scope == p.Scope {
				target = &diskRules[i]
				break
			}
		}
		if target == nil {
			return fmt.Errorf("%w: %s/%d.md", ErrNotFound, p.Scope, p.Number)
		}
		if target.State == StateInvalid {
			return fmt.Errorf("%w: %s", ErrInvalid, target.Reason)
		}

		parsed, err := ParseWithTypes([]byte(p.ProposedText), extraTypes)
		if err != nil {
			return fmt.Errorf("%w: proposed rule text: %v", ErrInvalid, err)
		}
		if target.Type != "" && parsed.Type != target.Type {
			return fmt.Errorf("%w: proposed revision cannot change rule type from %q to %q (create a new rule instead)", ErrInvalid, target.Type, parsed.Type)
		}
		if !IsBuiltinType(parsed.Type) && p.Scope != AllScope {
			for _, k := range diskKinds {
				if k.Kind == parsed.Type && !k.AppliesTo(p.Scope) {
					return fmt.Errorf("%w: rule scope %q is outside custom kind %q projects (%s)", ErrInvalid, p.Scope, k.Kind, strings.Join(k.Projects, ", "))
				}
			}
		}

		history := buildApprovalHistory(records)
		key := ruleKey{scope: p.Scope, number: p.Number}
		h, hasHist := history[key]

		baseText := target.Text
		baseSHA := target.SHA256
		if hasHist && h.lastApprove != nil {
			if target.SHA256 != h.lastApprove.SHA256 {
				return fmt.Errorf("%w: rule #%d (%s) has an unapproved edit: the user approves or reverts it first", ErrChanged, p.Number, p.Scope)
			}
			baseText = h.lastApprove.Text
			baseSHA = h.lastApprove.SHA256
		}
		if parsed.SHA256 == baseSHA && parsed.Text == baseText {
			return fmt.Errorf("%w: proposed revision makes no changes to rule #%d (%s)", ErrInvalid, p.Number, p.Scope)
		}

		switch p.Direction {
		case DirectionNarrow:
			if strings.TrimSpace(p.DecisionRef) == "" && hasHist && h.last.Action == ActionPause && h.last.DecisionRef != "" {
				p.DecisionRef = h.last.DecisionRef
				if strings.TrimSpace(p.WhyNot) == "" {
					p.WhyNot = h.last.Reason
				}
			}
			if strings.TrimSpace(p.DecisionRef) == "" {
				return fmt.Errorf("%w: narrowing requires at least 1 disagree rating or overrule (--decision <project>:<seq> or a paused rule)", ErrInvalid)
			}
			p.Evidence = nil
		case DirectionBroaden:
			if p.Evidence == nil {
				return fmt.Errorf("%w: broadening requires %d qualifying cases in a row", ErrInvalid, RequiredBroadenCases)
			}
			if p.Evidence.UserAnswers < 0 || p.Evidence.AgreeRatings < 0 ||
				p.Evidence.UserAnswers+p.Evidence.AgreeRatings != p.Evidence.Total {
				return fmt.Errorf("%w: invalid broadening evidence counts", ErrInvalid)
			}
			if p.Evidence.Total < RequiredBroadenCases {
				return fmt.Errorf("%w: broadening requires %d qualifying cases in a row (have %s)", ErrInvalid, RequiredBroadenCases, p.Evidence.Breakdown())
			}
		}

		p.BaseSHA256 = baseSHA
		p.ProposedSHA256 = parsed.SHA256
		p.ProposedText = parsed.Text
		p.ProposedAt = s.now()

		if err := writeProposalAt(dirFD, p); err != nil {
			return err
		}
		saved = p
		return nil
	})
	return saved, err
}

// ApproveProposal atomically applies a staged revision proposal to disk and records user approval,
// pinned to expectedProposedSHA256. Refuses if the proposal changed, is missing, is invalid, or
// references an unapproved custom kind.
func (s *Store) ApproveProposal(scope string, number int, expectedProposedSHA256, via string) (Record, error) {
	if err := ValidateScope(scope); err != nil {
		return Record{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if number < 1 {
		return Record{}, fmt.Errorf("%w: rule number must be 1 or more", ErrInvalid)
	}
	if !isValidSHA256Hex(expectedProposedSHA256) {
		return Record{}, fmt.Errorf("%w: invalid expected sha256 %q", ErrInvalid, expectedProposedSHA256)
	}
	if strings.TrimSpace(via) == "" {
		return Record{}, fmt.Errorf("%w: approval source (via) is required", ErrInvalid)
	}

	var rec Record
	err := s.withWriteLock(func(dirFD int, rulesBase string) error {
		if _, err := readApprovalsAt(dirFD, rulesBase, s.ApprovalsPath); err != nil {
			return err
		}
		prop, ok, err := readProposalAt(dirFD, scope, number)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: rule #%d (%s)", ErrNoProposal, number, scope)
		}
		if prop.ProposedSHA256 != expectedProposedSHA256 {
			return fmt.Errorf("%w: proposed revision for rule #%d (%s) changed since it was shown", ErrChanged, number, scope)
		}
		if SHA256Hex([]byte(prop.ProposedText)) != prop.ProposedSHA256 {
			return fmt.Errorf("%w: proposed revision sha256 mismatch", ErrInvalid)
		}

		// Load and verify custom kinds (and ensure any custom kind used by the proposed rule is active).
		diskKinds, err := scanKinds(s.Dir)
		if err != nil {
			return err
		}
		kindRecs, err := readKindApprovalsAt(dirFD, kindApprovalsFileName, s.KindApprovalsPath())
		if err != nil {
			return err
		}
		loadedKinds := applyKindHistoryAll(s.Dir, diskKinds, kindRecs)
		extraTypes := validKindNames(diskKinds)

		parsed, err := ParseWithTypes([]byte(prop.ProposedText), extraTypes)
		if err != nil {
			return fmt.Errorf("%w: proposed rule text: %v", ErrInvalid, err)
		}
		at := s.now()
		if _, err := ensureCustomKindApproved(parsed.Type, scope, loadedKinds, at); err != nil {
			return err
		}

		// Ensure no duplicate rule numbers across scopes on disk.
		diskRules, err := scanRules(s.Dir, extraTypes)
		if err != nil {
			return err
		}
		unchanged := false
		for _, r := range diskRules {
			if r.Number == number && r.Scope != scope {
				return fmt.Errorf("%w: duplicate rule number %d", ErrInvalid, number)
			}
			if r.Number == number {
				unchanged = r.SHA256 == prop.BaseSHA256
			}
		}
		if !unchanged {
			return fmt.Errorf("%w: rule #%d (%s) changed or was removed since the revision was proposed: discard it and propose again", ErrChanged, number, scope)
		}

		ruleRB, err := writeRuleFileSafe(s.Dir, scope, number, []byte(prop.ProposedText))
		if err != nil {
			return err
		}
		defer ruleRB.close()

		record := Record{
			At:     at,
			Action: ActionApprove,
			Scope:  scope,
			Number: number,
			SHA256: prop.ProposedSHA256,
			Text:   prop.ProposedText,
			Via:    via,
		}
		logClean, err := appendJSONLineTrackedAt(dirFD, rulesBase, record)
		if err != nil {
			if logClean {
				if rbErr := ruleRB.rollback(); rbErr != nil {
					return fmt.Errorf("append approval record: %w (rollback failed: %w)", err, rbErr)
				}
				return fmt.Errorf("append approval record: %w", err)
			}
			return fmt.Errorf("append approval record (log may already contain record; kept rule file): %w", err)
		}
		rec = record
		return removeProposalAt(dirFD, scope, number)
	})
	return rec, err
}

// DiscardProposal removes a pending revision proposal for (scope, number) without activating anything.
func (s *Store) DiscardProposal(scope string, number int) error {
	if err := ValidateScope(scope); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if number < 1 {
		return fmt.Errorf("%w: rule number must be 1 or more", ErrInvalid)
	}
	return s.withWriteLock(func(dirFD int, _ string) error {
		_, ok, err := readProposalAt(dirFD, scope, number)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: rule #%d (%s)", ErrNoProposal, number, scope)
		}
		return removeProposalAt(dirFD, scope, number)
	})
}

func (s *Store) loadProposalsAt(dirFD int) (map[ruleKey]RevisionProposal, error) {
	if dirFD < 0 {
		return nil, nil
	}
	pfd, err := unix.Openat(dirFD, proposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open proposals directory: %w", err)
	}
	defer func() { _ = unix.Close(pfd) }()

	entries, err := readDirFromFD(pfd, s.ProposalsDir())
	if err != nil {
		return nil, err
	}
	out := make(map[ruleKey]RevisionProposal)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := readRegularFileAt(pfd, name)
		if err != nil {
			continue
		}
		var p RevisionProposal
		if json.Unmarshal(raw, &p) != nil {
			continue
		}
		if p.Number < 1 || ValidateScope(p.Scope) != nil {
			continue
		}
		if !isValidSHA256Hex(p.ProposedSHA256) || SHA256Hex([]byte(p.ProposedText)) != p.ProposedSHA256 {
			continue
		}
		out[ruleKey{scope: p.Scope, number: p.Number}] = p
	}
	return out, nil
}

func openOrCreateProposalsDirAt(dirFD int) (int, error) {
	pfd, err := unix.Openat(dirFD, proposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		return pfd, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return -1, fmt.Errorf("open proposals directory: %w", err)
	}
	if err := unix.Mkdirat(dirFD, proposalsDirName, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, fmt.Errorf("create proposals directory: %w", err)
	}
	pfd, err = unix.Openat(dirFD, proposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open proposals directory: %w", err)
	}
	return pfd, nil
}

func writeProposalAt(dirFD int, p RevisionProposal) error {
	pfd, err := openOrCreateProposalsDirAt(dirFD)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pfd) }()

	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	fname := proposalFileName(p.Scope, p.Number)
	tmpName := "." + fname + ".tmp"
	_ = unix.Unlinkat(pfd, tmpName, 0)

	fd, err := unix.Openat(pfd, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create proposal temp file: %w", err)
	}
	f := os.NewFile(uintptr(fd), tmpName)
	_, werr := f.Write(raw)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = unix.Unlinkat(pfd, tmpName, 0)
		return err
	}
	if err := unix.Renameat(pfd, tmpName, pfd, fname); err != nil {
		_ = unix.Unlinkat(pfd, tmpName, 0)
		return err
	}
	return unix.Fsync(pfd)
}

func readProposalAt(dirFD int, scope string, number int) (RevisionProposal, bool, error) {
	pfd, err := unix.Openat(dirFD, proposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return RevisionProposal{}, false, nil
	}
	if err != nil {
		return RevisionProposal{}, false, fmt.Errorf("open proposals directory: %w", err)
	}
	defer func() { _ = unix.Close(pfd) }()

	raw, err := readRegularFileAt(pfd, proposalFileName(scope, number))
	if errors.Is(err, unix.ENOENT) || errors.Is(err, fs.ErrNotExist) {
		return RevisionProposal{}, false, nil
	}
	if err != nil {
		return RevisionProposal{}, false, err
	}
	var p RevisionProposal
	if err := json.Unmarshal(raw, &p); err != nil {
		return RevisionProposal{}, false, fmt.Errorf("corrupt proposal file: %w", err)
	}
	return p, true, nil
}

func removeProposalAt(dirFD int, scope string, number int) error {
	pfd, err := unix.Openat(dirFD, proposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pfd) }()
	err = unix.Unlinkat(pfd, proposalFileName(scope, number), 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	return unix.Fsync(pfd)
}

func ensureRealSubdirAt(rootFD int, name string) (int, error) {
	fd, err := unix.Openat(rootFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		return fd, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return -1, fmt.Errorf("open directory %s: %w", name, err)
	}
	if err := unix.Mkdirat(rootFD, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, fmt.Errorf("create directory %s: %w", name, err)
	}
	fd, err = unix.Openat(rootFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open directory %s: %w", name, err)
	}
	return fd, nil
}

var errRollbackConflict = errors.New("rollback conflict")

type fileIdentity struct {
	dev    uint64
	ino    uint64
	size   int64
	sha256 string
}

type fileRollback struct {
	dirFile   *os.File
	subdir    string
	fname     string
	existed   bool
	data      []byte
	mode      fs.FileMode
	installed fileIdentity
	done      bool
}

func (rb *fileRollback) close() {
	if rb != nil && rb.dirFile != nil {
		_ = rb.dirFile.Close()
		rb.dirFile = nil
	}
}

func (rb *fileRollback) rollback() error {
	if rb == nil || rb.done {
		return nil
	}
	if rb.dirFile == nil {
		return fmt.Errorf("rollback %s/%s: directory handle is closed", rb.subdir, rb.fname)
	}
	subFD := int(rb.dirFile.Fd())
	defer runtime.KeepAlive(rb.dirFile)

	absent, err := verifyInstalledFileAt(subFD, rb.subdir, rb.fname, rb.installed)
	if err != nil {
		return err
	}
	if !rb.existed {
		if absent {
			rb.done = true
			return nil
		}
		if err := unix.Unlinkat(subFD, rb.fname, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove %s/%s: %w", rb.subdir, rb.fname, err)
		}
		if err := unix.Fsync(subFD); err != nil {
			return err
		}
		rb.done = true
		return nil
	}
	if absent {
		return fmt.Errorf("%w: %s/%s was removed by another writer before rollback", errRollbackConflict, rb.subdir, rb.fname)
	}
	if _, _, err := writeTempAndRenameAt(subFD, rb.fname, rb.data, rb.mode); err != nil {
		return err
	}
	rb.done = true
	return nil
}

func verifyInstalledFileAt(subFD int, subdir, fname string, want fileIdentity) (bool, error) {
	fd, err := unix.Openat(subFD, fname, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return true, nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return false, fmt.Errorf("%w: %s/%s was replaced by a symlink before rollback", errRollbackConflict, subdir, fname)
		}
		return false, fmt.Errorf("open %s/%s: %w", subdir, fname, err)
	}
	f := os.NewFile(uintptr(fd), fname)
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, fmt.Errorf("stat %s/%s: %w", subdir, fname, err)
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
		return false, fmt.Errorf("%w: %s/%s is no longer a regular file", errRollbackConflict, subdir, fname)
	}
	if uint64(st.Dev) != want.dev || uint64(st.Ino) != want.ino {
		return false, fmt.Errorf("%w: %s/%s was replaced by another writer before rollback", errRollbackConflict, subdir, fname)
	}
	if st.Size != want.size {
		return false, fmt.Errorf("%w: %s/%s was modified by another writer before rollback", errRollbackConflict, subdir, fname)
	}
	data, err := io.ReadAll(io.LimitReader(f, want.size+1))
	if err != nil {
		return false, fmt.Errorf("read %s/%s: %w", subdir, fname, err)
	}
	if int64(len(data)) != want.size || SHA256Hex(data) != want.sha256 {
		return false, fmt.Errorf("%w: %s/%s contents changed before rollback", errRollbackConflict, subdir, fname)
	}
	return false, nil
}

func snapshotRegularFileAt(subFD int, fname string) (bool, []byte, fs.FileMode, error) {
	fd, err := unix.Openat(subFD, fname, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil, 0, nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return false, nil, 0, fmt.Errorf("%s must be a regular file, not a symlink", fname)
		}
		return false, nil, 0, fmt.Errorf("open %s: %w", fname, err)
	}
	f := os.NewFile(uintptr(fd), fname)
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return false, nil, 0, fmt.Errorf("stat %s: %w", fname, err)
	}
	if !st.Mode().IsRegular() {
		return false, nil, 0, fmt.Errorf("%s must be a regular file", fname)
	}
	const maxBytes = MaxChars*utf8.UTFMax + 1
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return false, nil, 0, fmt.Errorf("read %s: %w", fname, err)
	}
	if len(data) >= maxBytes {
		return false, nil, 0, fmt.Errorf("%s exceeds maximum length of %d characters", fname, MaxChars)
	}
	return true, data, st.Mode().Perm(), nil
}

func writeTempAndRenameAt(subFD int, fname string, content []byte, mode fs.FileMode) (bool, fileIdentity, error) {
	tmpName := "." + fname + ".tmp"
	_ = unix.Unlinkat(subFD, tmpName, 0)
	fd, err := unix.Openat(subFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return false, fileIdentity{}, fmt.Errorf("create temp file %s: %w", tmpName, err)
	}
	f := os.NewFile(uintptr(fd), tmpName)
	var id fileIdentity
	_, werr := f.Write(content)
	if werr == nil {
		werr = f.Chmod(mode)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if werr == nil {
		var st unix.Stat_t
		if serr := unix.Fstat(int(f.Fd()), &st); serr != nil {
			werr = serr
		} else {
			id = fileIdentity{
				dev:    uint64(st.Dev),
				ino:    uint64(st.Ino),
				size:   int64(len(content)),
				sha256: SHA256Hex(content),
			}
		}
	}
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = unix.Unlinkat(subFD, tmpName, 0)
		return false, fileIdentity{}, err
	}
	if err := unix.Renameat(subFD, tmpName, subFD, fname); err != nil {
		_ = unix.Unlinkat(subFD, tmpName, 0)
		return false, fileIdentity{}, err
	}
	return true, id, unix.Fsync(subFD)
}

func openSubdirSafe(root, subdir string, createDirs bool) (int, error) {
	if createDirs {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return -1, fmt.Errorf("create rules directory %s: %w", root, err)
		}
	}
	rootFD, err := openRealDir(root)
	if err != nil {
		return -1, err
	}
	if rootFD < 0 {
		return -1, fmt.Errorf("%w: rules directory %s does not exist", ErrNotFound, root)
	}
	defer func() { _ = unix.Close(rootFD) }()

	if createDirs {
		return ensureRealSubdirAt(rootFD, subdir)
	}
	subFD, err := unix.Openat(rootFD, subdir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open directory %s: %w", subdir, err)
	}
	return subFD, nil
}

func writeFileInSubdirSafe(root, subdir, fname string, content []byte, createDirs bool) (fileRollback, error) {
	subFD, err := openSubdirSafe(root, subdir, createDirs)
	if err != nil {
		return fileRollback{}, err
	}
	dirFile := os.NewFile(uintptr(subFD), subdir)

	existed, priorData, priorMode, err := snapshotRegularFileAt(subFD, fname)
	if err != nil {
		_ = dirFile.Close()
		return fileRollback{}, err
	}
	rb := fileRollback{
		dirFile: dirFile,
		subdir:  subdir,
		fname:   fname,
		existed: existed,
		data:    priorData,
		mode:    priorMode,
	}
	renamed, id, err := writeTempAndRenameAt(subFD, fname, content, 0o600)
	if err != nil {
		if renamed {
			rb.installed = id
			if rbErr := rb.rollback(); rbErr != nil {
				rb.close()
				return fileRollback{}, fmt.Errorf("sync %s/%s: %w (rollback failed: %w)", subdir, fname, err, rbErr)
			}
		}
		rb.close()
		return fileRollback{}, err
	}
	rb.installed = id
	return rb, nil
}

func writeRuleFileSafe(root, scope string, number int, content []byte) (fileRollback, error) {
	return writeFileInSubdirSafe(root, scope, fmt.Sprintf("%d.md", number), content, false)
}

func writeRuleFileSafeCreate(root, scope string, number int, content []byte) (fileRollback, error) {
	return writeFileInSubdirSafe(root, scope, fmt.Sprintf("%d.md", number), content, true)
}

func writeKindFileSafeCreate(root, kindName string, content []byte) (fileRollback, error) {
	return writeFileInSubdirSafe(root, KindsDirName, kindName+".md", content, true)
}
