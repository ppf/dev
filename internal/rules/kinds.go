package rules

import (
	"bytes"
	"cmp"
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
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	// KindsDirName is the subdirectory under <config dir>/decisions storing custom kind definition files.
	KindsDirName = "_kinds"
	// MaxDailyCustomKindDecisions is the hard daily cap on rule-settled decisions per custom kind.
	MaxDailyCustomKindDecisions = 5
	// KindActionApprove records user approval of a custom question kind.
	KindActionApprove Action = "approve"
	// KindActionDisable records user disabling of a custom question kind.
	KindActionDisable Action = "disable"
	// StateDisabled marks a custom question kind that the user disabled; re-enabling requires fresh approval.
	StateDisabled State = "disabled"
)

// PausedByKind is the Via of a pause that came from disabling the rule's custom kind, not from feedback.
const PausedByKind = "disable-kind"

func kindDisabledReason(name string) string { return "kind disabled: " + name }

const (
	kindApprovalsFileName = "kind-approvals.jsonl"
	kindProposalsDirName  = "kind-proposals"
)

// AlwaysUserKinds are the decision kinds that must always go to the user and can never be registered as custom kinds.
var AlwaysUserKinds = []string{
	"people",
	"money",
	"access_secrets",
	"irreversible",
	"new_scope",
	"taste",
	"permission",
}

// ForbiddenCustomKinds are the names that dev unconditionally refuses as custom question kinds:
// every always-user kind plus generic "other" (and Polish "inne").
var ForbiddenCustomKinds = []string{
	"people",
	"money",
	"access_secrets",
	"irreversible",
	"new_scope",
	"taste",
	"permission",
	"other",
	"inne",
}

// KindSections is the ordered list of required H2 headings in every custom kind definition file.
var KindSections = []string{
	"Co obejmuje",
	"Czego nie obejmuje",
	"Z jakich decyzji powstał",
}

var (
	// ErrKindNotFound reports that no matching custom kind exists.
	ErrKindNotFound = errors.New("custom kind not found")
	// ErrKindForbidden reports an attempt to define or use a forbidden always-user or generic kind.
	ErrKindForbidden = errors.New("forbidden custom kind")
	// ErrKindNotApproved reports that a custom kind is not approved/active.
	ErrKindNotApproved = errors.New("custom kind is not approved")
	// ErrNoKindProposal reports that no evidence-backed proposal exists for a new custom kind.
	ErrNoKindProposal = errors.New("no pending custom kind proposal")
	// ErrKindFileExists reports a kind file with other text and no approval in a new custom kind's place.
	ErrKindFileExists = errors.New("custom kind file already exists")
)

// IsBuiltinType reports whether kind is one of the built-in rule types.
func IsBuiltinType(kind string) bool {
	return slices.Contains(Types, kind)
}

// IsForbiddenCustomKind reports whether kind is in the always-user list or generic "other"/"inne".
func IsForbiddenCustomKind(kind string) bool {
	lower := strings.ToLower(strings.TrimSpace(kind))
	return slices.Contains(ForbiddenCustomKinds, lower)
}

// ValidateKindName validates a custom question kind slug and refuses always-user kinds,
// generic "other"/"inne", and built-in rule types.
func ValidateKindName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty kind name", ErrInvalid)
	}
	if IsForbiddenCustomKind(name) {
		return fmt.Errorf("%w: %q is an always-user or generic kind and cannot be a custom kind", ErrKindForbidden, name)
	}
	if IsBuiltinType(name) {
		return fmt.Errorf("%w: %q is already a built-in rule type", ErrInvalid, name)
	}
	if len(name) < 2 || len(name) > 48 {
		return fmt.Errorf("%w: custom kind %q must be 2 to 48 characters", ErrInvalid, name)
	}
	if name[0] < 'a' || name[0] > 'z' {
		return fmt.Errorf("%w: custom kind %q must start with a lowercase ASCII letter", ErrInvalid, name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return fmt.Errorf("%w: custom kind %q may contain only lowercase letters, digits, and '_'", ErrInvalid, name)
		}
	}
	return nil
}

// ParsedKind holds the validated fields and exact content of a custom kind definition file.
type ParsedKind struct {
	Kind     string    `json:"kind"`
	Projects []string  `json:"projects"`
	Name     string    `json:"name"`
	Summary  string    `json:"summary"`
	Sections []Section `json:"sections"`
	SHA256   string    `json:"sha256"`
	Text     string    `json:"text"`
}

// KindRecord is one line in <state dir>/rules/kind-approvals.jsonl.
type KindRecord struct {
	At     time.Time `json:"at"`
	Action Action    `json:"action"`
	Kind   string    `json:"kind"`
	SHA256 string    `json:"sha256"`
	Text   string    `json:"text"`
	Via    string    `json:"via"`
}

// KindProposal is an inactive, evidence-backed proposal for a new custom question kind
// together with its first rule, awaiting separate user approvals in a terminal (#730).
type KindProposal struct {
	Kind       string           `json:"kind"`
	Projects   []string         `json:"projects"`
	KindSHA256 string           `json:"kind_sha256"`
	KindText   string           `json:"kind_text"`
	RuleScope  string           `json:"rule_scope"`
	RuleNumber int              `json:"rule_number"`
	RuleSHA256 string           `json:"rule_sha256"`
	RuleText   string           `json:"rule_text"`
	Pick       string           `json:"pick,omitempty"` // the pick the evidence was checked for; empty: the recommended option
	ProposedAt time.Time        `json:"proposed_at"`
	ProposedBy string           `json:"proposed_by"`
	Evidence   *EvidenceSummary `json:"evidence"`
}

// Kind is the combined, read-time view of a custom kind definition file and its approval state.
type Kind struct {
	Kind           string        `json:"kind"`
	Projects       []string      `json:"projects,omitempty"`
	Name           string        `json:"name,omitempty"`
	Summary        string        `json:"summary,omitempty"`
	State          State         `json:"state"`
	Reason         string        `json:"reason,omitempty"`
	Path           string        `json:"path,omitempty"`
	SHA256         string        `json:"sha256,omitempty"`
	Text           string        `json:"text,omitempty"`
	MaxPerDay      int           `json:"max_per_day"`
	ApprovedAt     *time.Time    `json:"approved_at,omitempty"`
	ApprovedVia    string        `json:"approved_via,omitempty"`
	ApprovedSHA256 string        `json:"approved_sha256,omitempty"`
	ApprovedText   string        `json:"approved_text,omitempty"`
	DisabledAt     *time.Time    `json:"disabled_at,omitempty"`
	DisabledVia    string        `json:"disabled_via,omitempty"`
	Proposal       *KindProposal `json:"proposal,omitempty"`

	// lastDisabled is the kind's latest disable, kept once it is approved again: no older rule approval counts.
	lastDisabled time.Time
}

// Usable reports whether this custom kind is approved and active.
func (k Kind) Usable() bool { return k.State == StateActive }

// stopped reports whether the kind's latest disable stopped a rule approved at approvedAt.
func (k Kind) stopped(approvedAt time.Time) bool {
	return !k.lastDisabled.IsZero() && !approvedAt.After(k.lastDisabled)
}

// AppliesTo reports whether this custom kind covers project.
func (k Kind) AppliesTo(project string) bool {
	if project == "" {
		return false
	}
	for _, p := range k.Projects {
		if p == AllScope || p == project {
			return true
		}
	}
	return false
}

// ParseKind validates raw custom kind definition bytes against the format, length,
// control-character, secret, and guardrail rules.
func ParseKind(raw []byte) (ParsedKind, error) {
	if !utf8.Valid(raw) {
		return ParsedKind{}, errors.New("custom kind file is not valid UTF-8")
	}
	if count := utf8.RuneCount(raw); count > MaxChars {
		return ParsedKind{}, fmt.Errorf("custom kind file has %d characters, maximum is %d", count, MaxChars)
	}
	text := string(raw)
	if err := checkRuleSecrets(text); err != nil {
		return ParsedKind{}, err
	}
	if err := checkControlChars(text); err != nil {
		return ParsedKind{}, err
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	kindName, projects, bodyStart, err := parseKindFrontmatter(lines)
	if err != nil {
		return ParsedKind{}, err
	}
	name, summary, sections, err := parseBody(lines[bodyStart:], KindSections)
	if err != nil {
		return ParsedKind{}, err
	}
	return ParsedKind{
		Kind:     kindName,
		Projects: projects,
		Name:     name,
		Summary:  summary,
		Sections: sections,
		SHA256:   SHA256Hex(raw),
		Text:     text,
	}, nil
}

func parseKindFrontmatter(lines []string) (kindName string, projects []string, bodyStart int, err error) {
	if len(lines) == 0 || lines[0] != "---" {
		return "", nil, 0, errors.New("missing frontmatter (file must start with '---')")
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return "", nil, 0, errors.New("unterminated frontmatter (missing closing '---')")
	}

	seen := map[string]bool{}
	var rawProjects string
	for i := 1; i < end; i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return "", nil, 0, fmt.Errorf("frontmatter line %d: expected 'key: value'", i+1)
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if key == "" {
			return "", nil, 0, fmt.Errorf("frontmatter line %d: empty key", i+1)
		}
		if seen[key] {
			return "", nil, 0, fmt.Errorf("duplicate frontmatter key %q", key)
		}
		seen[key] = true
		switch key {
		case "kind":
			kindName = val
		case "projects":
			rawProjects = val
		default:
			return "", nil, 0, fmt.Errorf("unknown frontmatter key %q (only kind and projects are allowed)", key)
		}
	}

	if kindName == "" {
		return "", nil, 0, errors.New("missing frontmatter key \"kind\"")
	}
	if err := ValidateKindName(kindName); err != nil {
		return "", nil, 0, err
	}
	if rawProjects == "" {
		return "", nil, 0, errors.New("missing frontmatter key \"projects\"")
	}
	parts := strings.Split(rawProjects, ",")
	seenProj := make(map[string]bool, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			return "", nil, 0, errors.New("empty project entry in \"projects\"")
		}
		if err := ValidateScope(p); err != nil {
			return "", nil, 0, fmt.Errorf("invalid project %q in \"projects\": %v", p, err)
		}
		if seenProj[p] {
			return "", nil, 0, fmt.Errorf("duplicate project %q in \"projects\"", p)
		}
		seenProj[p] = true
		projects = append(projects, p)
	}
	if len(projects) > 1 && slices.Contains(projects, AllScope) {
		return "", nil, 0, fmt.Errorf("%q cannot be combined with specific projects", AllScope)
	}
	return kindName, projects, end + 1, nil
}

// KindApprovalsPath returns the path to kind-approvals.jsonl alongside ApprovalsPath.
func (s *Store) KindApprovalsPath() string {
	return filepath.Join(filepath.Dir(s.ApprovalsPath), kindApprovalsFileName)
}

// KindsDir returns the directory for custom kind definition files (<Dir>/_kinds).
func (s *Store) KindsDir() string {
	return filepath.Join(s.Dir, KindsDirName)
}

// KindProposalsDir returns the directory storing staged custom-kind proposals beside ApprovalsPath.
func (s *Store) KindProposalsDir() string {
	return filepath.Join(filepath.Dir(s.ApprovalsPath), kindProposalsDirName)
}

type kindApprovalState struct {
	last         KindRecord
	lastApprove  *KindRecord
	lastDisabled time.Time
}

// LoadKinds reads every custom kind file under <s.Dir>/_kinds and computes its state against
// kind-approvals.jsonl. Fails closed if kind-approvals.jsonl is unreadable or damaged.
func (s *Store) LoadKinds() ([]Kind, error) {
	var kinds []Kind
	var loadErr error
	err := s.WithReadLock(func(v *ReadView) error {
		kinds, loadErr = v.LoadKinds()
		return nil
	})
	if err != nil {
		diskKinds, serr := scanKinds(s.Dir)
		if serr != nil {
			return nil, err
		}
		for i := range diskKinds {
			if diskKinds[i].State != StateInvalid {
				diskKinds[i].State = StateInvalid
				diskKinds[i].Reason = err.Error()
			}
		}
		sortKinds(diskKinds)
		return diskKinds, err
	}
	return kinds, loadErr
}

func (s *Store) loadKindsAt(dirFD int) ([]Kind, error) {
	diskKinds, err := scanKinds(s.Dir)
	if err != nil {
		return nil, err
	}

	var records []KindRecord
	var approvalsErr error
	if dirFD >= 0 {
		records, approvalsErr = readKindApprovalsAt(dirFD, kindApprovalsFileName, s.KindApprovalsPath())
	}
	if approvalsErr != nil {
		for i := range diskKinds {
			if diskKinds[i].State != StateInvalid {
				diskKinds[i].State = StateInvalid
				diskKinds[i].Reason = approvalsErr.Error()
			}
		}
		sortKinds(diskKinds)
		return diskKinds, approvalsErr
	}

	proposals, _ := s.loadKindProposalsAt(dirFD)
	loaded := applyKindHistoryAll(s.Dir, diskKinds, records)
	if len(proposals) > 0 {
		byName := make(map[string]int, len(loaded))
		for i := range loaded {
			byName[loaded[i].Kind] = i
		}
		for kindName, kp := range proposals {
			cp := kp
			if idx, ok := byName[kindName]; ok {
				loaded[idx].Proposal = &cp
				continue
			}
			pk := Kind{
				Kind:      kindName,
				Projects:  kp.Projects,
				State:     StateWaiting,
				Path:      filepath.Join(s.Dir, KindsDirName, kindName+".md"),
				SHA256:    kp.KindSHA256,
				Text:      kp.KindText,
				MaxPerDay: MaxDailyCustomKindDecisions,
				Proposal:  &cp,
			}
			if parsed, perr := ParseKind([]byte(kp.KindText)); perr == nil {
				pk.Name = parsed.Name
				pk.Summary = parsed.Summary
			}
			loaded = append(loaded, pk)
		}
		sortKinds(loaded)
	}
	return loaded, nil
}

func applyKindHistoryAll(rulesDir string, diskKinds []Kind, records []KindRecord) []Kind {
	history := buildKindApprovalHistory(records)
	seen := make(map[string]bool, len(diskKinds))
	for i := range diskKinds {
		k := &diskKinds[i]
		k.MaxPerDay = MaxDailyCustomKindDecisions
		if k.Kind != "" {
			seen[k.Kind] = true
			if h, ok := history[k.Kind]; ok {
				applyKindApprovalHistory(k, h)
			}
		}
		if k.State == "" {
			k.State = StateWaiting
		}
	}

	for kindName, h := range history {
		if seen[kindName] || h.last.Action != KindActionApprove {
			continue
		}
		at := h.last.At
		dk := Kind{
			Kind:           kindName,
			State:          StateDeleted,
			Path:           filepath.Join(rulesDir, KindsDirName, kindName+".md"),
			MaxPerDay:      MaxDailyCustomKindDecisions,
			ApprovedAt:     &at,
			ApprovedVia:    h.last.Via,
			ApprovedSHA256: h.last.SHA256,
			ApprovedText:   h.last.Text,
		}
		if p, err := ParseKind([]byte(h.last.Text)); err == nil {
			dk.Name = p.Name
			dk.Summary = p.Summary
			dk.Projects = p.Projects
		}
		diskKinds = append(diskKinds, dk)
	}

	sortKinds(diskKinds)
	return diskKinds
}

// ListKinds returns all custom kinds, or when project != "" only kinds covering project.
func (s *Store) ListKinds(project string) ([]Kind, error) {
	all, err := s.LoadKinds()
	if project == "" {
		return all, err
	}
	var out []Kind
	for _, k := range all {
		if k.AppliesTo(project) {
			out = append(out, k)
		}
	}
	return out, err
}

// FindKind looks up a custom kind by exact name.
func (s *Store) FindKind(name string) (Kind, bool, error) {
	all, err := s.LoadKinds()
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

// ProposeKind validates and stages an inactive proposal for a new custom question kind together
// with its first rule and 5+ verified qualifying cases outside existing kinds (#730).
// Nothing takes effect until the user separately approves the kind and then its first rule in a terminal.
func (s *Store) ProposeKind(p KindProposal) (KindProposal, error) {
	if err := ValidateKindName(p.Kind); err != nil {
		return KindProposal{}, err
	}
	parsedKind, err := ParseKind([]byte(p.KindText))
	if err != nil {
		return KindProposal{}, fmt.Errorf("%w: custom kind text: %v", ErrInvalid, err)
	}
	if parsedKind.Kind != p.Kind {
		return KindProposal{}, fmt.Errorf("%w: kind frontmatter %q does not match %q", ErrInvalid, parsedKind.Kind, p.Kind)
	}
	if err := ValidateScope(p.RuleScope); err != nil {
		return KindProposal{}, fmt.Errorf("%w: rule scope: %v", ErrInvalid, err)
	}
	if p.RuleNumber < 1 {
		return KindProposal{}, fmt.Errorf("%w: first rule number must be 1 or more", ErrInvalid)
	}
	if p.RuleScope == AllScope {
		if !slices.Contains(parsedKind.Projects, AllScope) {
			return KindProposal{}, fmt.Errorf("%w: rule scope %q requires kind projects to be %q", ErrInvalid, AllScope, AllScope)
		}
	} else if !slices.Contains(parsedKind.Projects, AllScope) && !slices.Contains(parsedKind.Projects, p.RuleScope) {
		return KindProposal{}, fmt.Errorf("%w: first rule scope %q is outside kind projects (%s)", ErrInvalid, p.RuleScope, strings.Join(parsedKind.Projects, ", "))
	}

	parsedRule, err := ParseWithTypes([]byte(p.RuleText), []string{p.Kind})
	if err != nil {
		return KindProposal{}, fmt.Errorf("%w: first rule text: %v", ErrInvalid, err)
	}
	if parsedRule.Type != p.Kind {
		return KindProposal{}, fmt.Errorf("%w: first rule type %q must match proposed kind %q", ErrInvalid, parsedRule.Type, p.Kind)
	}
	if parsedRule.Pick != PickRecommended {
		return KindProposal{}, fmt.Errorf("%w: first rule pick must be %q", ErrInvalid, PickRecommended)
	}

	if err := validateKindProposalEvidence(p.Evidence); err != nil {
		return KindProposal{}, err
	}
	if strings.TrimSpace(p.ProposedBy) == "" {
		p.ProposedBy = "manager"
	}

	var saved KindProposal
	err = s.withWriteLock(func(dirFD int, _ string) error {
		kindRecs, err := readKindApprovalsAt(dirFD, kindApprovalsFileName, s.KindApprovalsPath())
		if err != nil {
			return err
		}
		history := buildKindApprovalHistory(kindRecs)
		if h, ok := history[p.Kind]; ok && h.last.Action == KindActionApprove {
			return fmt.Errorf("%w: custom kind %q is already approved", ErrAlreadyApproved, p.Kind)
		}

		diskKinds, err := scanKinds(s.Dir)
		if err != nil {
			return err
		}
		if history[p.Kind].lastApprove == nil {
			if err := s.CheckNewKindFile(p.Kind, parsedKind.SHA256); err != nil {
				return err
			}
		}
		diskRules, err := scanRules(s.Dir, append(validKindNames(diskKinds), p.Kind))
		if err != nil {
			return err
		}
		for _, r := range diskRules {
			if r.Number == p.RuleNumber && (r.Scope != p.RuleScope || r.SHA256 != parsedRule.SHA256) {
				return fmt.Errorf("%w: rule #%d already exists (%s/%d.md)", ErrInvalid, p.RuleNumber, r.Scope, r.Number)
			}
		}

		p.Projects = slices.Clone(parsedKind.Projects)
		p.KindSHA256 = parsedKind.SHA256
		p.KindText = parsedKind.Text
		p.RuleSHA256 = parsedRule.SHA256
		p.RuleText = parsedRule.Text
		p.ProposedAt = s.now()

		if err := writeKindProposalAt(dirFD, p); err != nil {
			return err
		}
		saved = p
		return nil
	})
	return saved, err
}

// CheckNewKindFile refuses a never-approved kind whose file is already on disk with other text.
// It opens the path the approval writes, so a name in another case counts where the file system says so.
func (s *Store) CheckNewKindFile(name, sha256 string) error {
	path := filepath.Join(s.KindsDir(), name+".md")
	raw, err := readRegularFileAt(unix.AT_FDCWD, path)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err == nil && SHA256Hex(raw) == sha256 {
		// A rename keeps the other case, and scanKinds would not find the approved kind under it.
		files, err := os.ReadDir(s.KindsDir())
		if err != nil {
			return err
		}
		if slices.ContainsFunc(files, func(f fs.DirEntry) bool { return f.Name() == name+".md" }) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s has no approval of its own: move it away and try again (to use its text, pass the moved file as --kind-file to dev rules propose-kind)", ErrKindFileExists, path)
}

// DiscardKindProposal removes a staged custom-kind proposal without activating anything.
func (s *Store) DiscardKindProposal(name string) error {
	if err := ValidateKindName(name); err != nil {
		return err
	}
	return s.withWriteLock(func(dirFD int, _ string) error {
		_, ok, err := readKindProposalAt(dirFD, name)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %q", ErrNoKindProposal, name)
		}
		return removeKindProposalAt(dirFD, name)
	})
}

func validateKindProposalEvidence(ev *EvidenceSummary) error {
	if ev == nil {
		return fmt.Errorf("%w: proposing a new custom kind requires %d qualifying cases outside existing kinds", ErrInvalid, RequiredBroadenCases)
	}
	if ev.UserAnswers < 0 || ev.AgreeRatings < 0 || ev.UserAnswers+ev.AgreeRatings != ev.Total {
		return fmt.Errorf("%w: invalid custom kind evidence counts", ErrInvalid)
	}
	if ev.Total < RequiredBroadenCases || len(ev.Refs) < RequiredBroadenCases {
		return fmt.Errorf("%w: proposing a new custom kind requires %d qualifying cases outside existing kinds (have %s)", ErrInvalid, RequiredBroadenCases, ev.Breakdown())
	}
	return nil
}

// ApproveKind records user approval of custom kind name pinned to expectedSHA256.
// For a brand-new kind (never previously approved), an evidence-backed KindProposal with 5+
// qualifying cases and its first rule is required; approving the kind writes the kind file and
// the waiting (unapproved) first rule to disk, leaving the first rule to be approved separately.
// For a previously approved kind (changed or disabled), approving re-approves the on-disk file.
func (s *Store) ApproveKind(name, expectedSHA256, via string) (KindRecord, error) {
	if err := ValidateKindName(name); err != nil {
		return KindRecord{}, err
	}
	if !isValidSHA256Hex(expectedSHA256) {
		return KindRecord{}, fmt.Errorf("%w: invalid expected sha256 %q", ErrInvalid, expectedSHA256)
	}
	if strings.TrimSpace(via) == "" {
		return KindRecord{}, fmt.Errorf("%w: approval source (via) is required", ErrInvalid)
	}

	var rec KindRecord
	err := s.withWriteLock(func(dirFD int, _ string) error {
		records, err := readKindApprovalsAt(dirFD, kindApprovalsFileName, s.KindApprovalsPath())
		if err != nil {
			return err
		}
		history := buildKindApprovalHistory(records)
		h, hasHist := history[name]

		// Brand-new custom kind: must have an evidence-backed staged proposal linking 5+ cases and its first rule.
		if !hasHist || h.lastApprove == nil {
			kp, ok, err := readKindProposalAt(dirFD, name)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: custom kind %q requires a staged proposal with %d qualifying cases (use: dev rules propose-kind %s)", ErrNoKindProposal, name, RequiredBroadenCases, name)
			}
			if err := validateKindProposalEvidence(kp.Evidence); err != nil {
				return err
			}
			if kp.KindSHA256 != expectedSHA256 {
				return fmt.Errorf("%w: proposed custom kind %q modified since it was shown", ErrChanged, name)
			}
			if SHA256Hex([]byte(kp.KindText)) != kp.KindSHA256 || SHA256Hex([]byte(kp.RuleText)) != kp.RuleSHA256 {
				return fmt.Errorf("%w: proposed custom kind %q sha256 mismatch", ErrInvalid, name)
			}
			parsedKind, err := ParseKind([]byte(kp.KindText))
			if err != nil || parsedKind.Kind != name {
				return fmt.Errorf("%w: proposed custom kind %q is invalid: %v", ErrInvalid, name, err)
			}
			parsedRule, err := ParseWithTypes([]byte(kp.RuleText), []string{name})
			if err != nil || parsedRule.Type != name {
				return fmt.Errorf("%w: proposed first rule for %q is invalid: %v", ErrInvalid, name, err)
			}

			diskKinds, err := scanKinds(s.Dir)
			if err != nil {
				return err
			}
			if err := s.CheckNewKindFile(name, kp.KindSHA256); err != nil {
				return err
			}
			diskRules, err := scanRules(s.Dir, append(validKindNames(diskKinds), name))
			if err != nil {
				return err
			}
			for _, r := range diskRules {
				if r.Number == kp.RuleNumber && (r.Scope != kp.RuleScope || r.SHA256 != kp.RuleSHA256) {
					return fmt.Errorf("%w: first rule #%d collides with existing %s/%d.md", ErrInvalid, kp.RuleNumber, r.Scope, r.Number)
				}
			}

			kindRB, err := writeKindFileSafeCreate(s.Dir, name, []byte(kp.KindText))
			if err != nil {
				return err
			}
			defer kindRB.close()
			ruleRB, err := writeRuleFileSafeCreate(s.Dir, kp.RuleScope, kp.RuleNumber, []byte(kp.RuleText))
			if err != nil {
				if rbErr := kindRB.rollback(); rbErr != nil {
					return fmt.Errorf("write first rule file: %w (rollback failed: %w)", err, rbErr)
				}
				return err
			}
			defer ruleRB.close()

			record := KindRecord{
				At:     s.now(),
				Action: KindActionApprove,
				Kind:   name,
				SHA256: kp.KindSHA256,
				Text:   kp.KindText,
				Via:    via,
			}
			logClean, err := appendJSONLineTrackedAt(dirFD, kindApprovalsFileName, record)
			if err != nil {
				if logClean {
					if rbErr := errors.Join(ruleRB.rollback(), kindRB.rollback()); rbErr != nil {
						return fmt.Errorf("append kind approval record: %w (rollback failed: %w)", err, rbErr)
					}
					return fmt.Errorf("append kind approval record: %w", err)
				}
				return fmt.Errorf("append kind approval record (log may already contain record; kept kind and rule files): %w", err)
			}
			rec = record
			return removeKindProposalAt(dirFD, name)
		}

		// Previously approved kind (re-approval after edit or disable): approve on-disk bytes.
		diskKinds, err := scanKinds(s.Dir)
		if err != nil {
			return err
		}
		var target *Kind
		for i := range diskKinds {
			if diskKinds[i].Kind == name {
				target = &diskKinds[i]
				break
			}
		}
		if target == nil {
			return fmt.Errorf("%w: %s/%s.md", ErrKindNotFound, KindsDirName, name)
		}
		if target.State == StateInvalid {
			return fmt.Errorf("%w: %s", ErrInvalid, target.Reason)
		}
		if target.SHA256 != expectedSHA256 {
			return fmt.Errorf("%w: custom kind %q modified since it was shown", ErrChanged, name)
		}
		if h.last.Action == KindActionApprove && h.last.SHA256 == target.SHA256 {
			return fmt.Errorf("%w: custom kind %q", ErrAlreadyApproved, name)
		}

		rec = KindRecord{
			At:     s.now(),
			Action: KindActionApprove,
			Kind:   name,
			SHA256: target.SHA256,
			Text:   target.Text,
			Via:    via,
		}
		if err := appendJSONLineAt(dirFD, kindApprovalsFileName, rec); err != nil {
			return err
		}
		_ = removeKindProposalAt(dirFD, name)
		return nil
	})
	return rec, err
}

// DisableKind disables custom kind name and immediately pauses all currently active rules of that kind.
// Re-enabling requires fresh user approval of the kind and each stopped rule. On an already disabled kind it only
// completes the rule pauses an interrupted disable left out.
func (s *Store) DisableKind(name, via string) (KindRecord, []Rule, error) {
	if err := ValidateKindName(name); err != nil {
		return KindRecord{}, nil, err
	}
	if strings.TrimSpace(via) == "" {
		return KindRecord{}, nil, fmt.Errorf("%w: disable source (via) is required", ErrInvalid)
	}

	var krec KindRecord
	var stopped []Rule
	err := s.withWriteLock(func(dirFD int, rulesBase string) error {
		kindRecs, err := readKindApprovalsAt(dirFD, kindApprovalsFileName, s.KindApprovalsPath())
		if err != nil {
			return err
		}
		history := buildKindApprovalHistory(kindRecs)
		h, ok := history[name]
		notApproved := fmt.Errorf("%w: custom kind %q is not approved", ErrKindNotApproved, name)
		if !ok {
			return notApproved
		}

		// Check rule approvals before mutating either log so a damaged approvals file fails cleanly.
		ruleRecs, err := readApprovalsAt(dirFD, rulesBase, s.ApprovalsPath)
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
		ruleHistory := buildApprovalHistory(ruleRecs)

		// Pause every currently approved rule whose approved snapshot belongs to this kind.
		// Always parse the approved snapshot (rh.last.Text) rather than the current disk file so an
		// unapproved edit changing the disk file's type cannot hide an outstanding approval from disable.
		ruleByKey := make(map[ruleKey]Rule, len(diskRules))
		for _, r := range diskRules {
			if r.Number > 0 && r.Scope != "" {
				ruleByKey[ruleKey{scope: r.Scope, number: r.Number}] = r
			}
		}

		allowedTypes := append(slices.Clone(extraTypes), name)
		now := s.now()
		disabledAt := now
		var keysToPause []ruleKey
		for key, rh := range ruleHistory {
			if rh.last.Action != ActionApprove {
				continue
			}
			parsed, perr := ParseWithTypes([]byte(rh.last.Text), allowedTypes)
			if perr != nil || parsed.Type != name {
				continue
			}
			keysToPause = append(keysToPause, key)
			// A clock that stepped back must not date the disable before an approval it stops.
			if rh.last.At.After(disabledAt) {
				disabledAt = rh.last.At
			}
		}
		slices.SortFunc(keysToPause, func(a, b ruleKey) int {
			return cmp.Or(cmp.Compare(a.number, b.number), strings.Compare(a.scope, b.scope))
		})

		if h.last.Action == KindActionDisable {
			if len(keysToPause) == 0 {
				return notApproved
			}
			krec = h.last
		} else {
			krec = KindRecord{
				At:     disabledAt,
				Action: KindActionDisable,
				Kind:   name,
				SHA256: h.last.SHA256,
				Text:   h.last.Text,
				Via:    via,
			}
			if err := appendJSONLineAt(dirFD, kindApprovalsFileName, krec); err != nil {
				return err
			}
		}

		reason := kindDisabledReason(name)
		for _, key := range keysToPause {
			rh := ruleHistory[key]
			pauseRec := Record{
				At:     now,
				Action: ActionPause,
				Scope:  key.scope,
				Number: key.number,
				SHA256: rh.last.SHA256,
				Text:   rh.last.Text,
				Via:    PausedByKind,
				Reason: reason,
			}
			if err := appendJSONLineAt(dirFD, rulesBase, pauseRec); err != nil {
				return fmt.Errorf("custom kind %q is disabled, but the pause of rule #%d (%s) was not recorded (disable it again to finish): %w", name, key.number, key.scope, err)
			}
			r := ruleByKey[key]
			r.Number = key.number
			r.Scope = key.scope
			r.Type = name
			if parsed, perr := ParseWithTypes([]byte(rh.last.Text), allowedTypes); perr == nil && r.Name == "" {
				r.Name = parsed.Name
			}
			r.State = StatePaused
			r.PausedAt = &now
			r.PausedVia = PausedByKind
			r.PausedReason = reason
			stopped = append(stopped, r)
		}
		return nil
	})
	return krec, stopped, err
}

func scanKinds(root string) ([]Kind, error) {
	rootFD, err := openRealDir(root)
	if err != nil {
		return nil, fmt.Errorf("read rules directory: %w", err)
	}
	if rootFD < 0 {
		return nil, nil
	}
	defer func() { _ = unix.Close(rootFD) }()

	kindsFD, err := unix.Openat(rootFD, KindsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return []Kind{{
				Kind:      KindsDirName,
				Path:      filepath.Join(root, KindsDirName),
				State:     StateInvalid,
				Reason:    fmt.Sprintf("%s must be a real directory, not a symlink", KindsDirName),
				MaxPerDay: MaxDailyCustomKindDecisions,
			}}, nil
		}
		return nil, fmt.Errorf("open kinds directory: %w", err)
	}
	defer func() { _ = unix.Close(kindsFD) }()

	kindsPath := filepath.Join(root, KindsDirName)
	files, err := readDirFromFD(kindsFD, kindsPath)
	if err != nil {
		return nil, fmt.Errorf("read kinds directory %s: %w", kindsPath, err)
	}

	var out []Kind
	for _, f := range files {
		fname := f.Name()
		if strings.HasPrefix(fname, ".") || !strings.HasSuffix(fname, ".md") {
			continue
		}
		fileKind := strings.TrimSuffix(fname, ".md")
		filePath := filepath.Join(kindsPath, fname)
		k := Kind{
			Kind:      fileKind,
			Path:      filePath,
			MaxPerDay: MaxDailyCustomKindDecisions,
		}
		if err := ValidateKindName(fileKind); err != nil {
			k.State = StateInvalid
			k.Reason = err.Error()
			out = append(out, k)
			continue
		}
		raw, readErr := readRegularFileAt(kindsFD, fname)
		if readErr != nil {
			k.State = StateInvalid
			k.Reason = readErr.Error()
			out = append(out, k)
			continue
		}
		k.SHA256 = SHA256Hex(raw)
		parsed, parseErr := ParseKind(raw)
		if parseErr != nil {
			k.State = StateInvalid
			k.Reason = parseErr.Error()
			if !errors.Is(parseErr, ErrSecret) {
				k.Text = string(raw)
			}
			out = append(out, k)
			continue
		}
		if parsed.Kind != fileKind {
			k.State = StateInvalid
			k.Reason = fmt.Sprintf("frontmatter kind %q does not match filename %q", parsed.Kind, fname)
			k.Text = parsed.Text
			out = append(out, k)
			continue
		}
		k.Projects = parsed.Projects
		k.Name = parsed.Name
		k.Summary = parsed.Summary
		k.Text = parsed.Text
		out = append(out, k)
	}
	return out, nil
}

func validKindNames(kinds []Kind) []string {
	var out []string
	for _, k := range kinds {
		if k.State != StateInvalid && k.Kind != "" && !IsForbiddenCustomKind(k.Kind) {
			out = append(out, k.Kind)
		}
	}
	return out
}

func buildKindApprovalHistory(records []KindRecord) map[string]kindApprovalState {
	m := make(map[string]kindApprovalState)
	for _, rec := range records {
		h := m[rec.Kind]
		h.last = rec
		if rec.Action == KindActionApprove {
			cp := rec
			h.lastApprove = &cp
		} else {
			h.lastDisabled = rec.At
		}
		m[rec.Kind] = h
	}
	return m
}

func applyKindApprovalHistory(k *Kind, h kindApprovalState) {
	k.lastDisabled = h.lastDisabled
	if h.lastApprove != nil {
		at := h.lastApprove.At
		k.ApprovedAt = &at
		k.ApprovedVia = h.lastApprove.Via
		k.ApprovedSHA256 = h.lastApprove.SHA256
		k.ApprovedText = h.lastApprove.Text
	}
	if h.last.Action == KindActionDisable {
		at := h.last.At
		k.DisabledAt = &at
		k.DisabledVia = h.last.Via
	}
	if k.State == StateInvalid {
		return
	}
	switch h.last.Action {
	case KindActionDisable:
		k.State = StateDisabled
	case KindActionApprove:
		if k.SHA256 == h.last.SHA256 {
			k.State = StateActive
		} else {
			k.State = StateChanged
		}
	}
}

func sortKinds(list []Kind) {
	slices.SortFunc(list, func(a, b Kind) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Path, b.Path))
	})
}

func readKindApprovalsAt(dirFD int, base, displayPath string) ([]KindRecord, error) {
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

	var records []KindRecord
	outstanding := make(map[string]string)
	rest := data
	lineNum := 0
	for len(rest) > 0 {
		lineNum++
		line, after, _ := bytes.Cut(rest, []byte{'\n'})
		rest = after
		if len(bytes.TrimSpace(line)) == 0 {
			return nil, fmt.Errorf("%w: %s:%d: empty line", ErrApprovals, displayPath, lineNum)
		}
		var rec KindRecord
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			return nil, fmt.Errorf("%w: %s:%d: %v", ErrApprovals, displayPath, lineNum, err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: %s:%d: trailing data after JSON object", ErrApprovals, displayPath, lineNum)
		}
		if err := validateKindRecord(rec); err != nil {
			return nil, fmt.Errorf("%w: %s:%d: %v", ErrApprovals, displayPath, lineNum, err)
		}
		switch rec.Action {
		case KindActionApprove:
			outstanding[rec.Kind] = rec.SHA256
		case KindActionDisable:
			wantSHA, ok := outstanding[rec.Kind]
			if !ok {
				return nil, fmt.Errorf("%w: %s:%d: disable for kind %q has no preceding outstanding approval", ErrApprovals, displayPath, lineNum, rec.Kind)
			}
			if rec.SHA256 != wantSHA {
				return nil, fmt.Errorf("%w: %s:%d: disable sha256 for kind %q does not match outstanding approval", ErrApprovals, displayPath, lineNum, rec.Kind)
			}
			delete(outstanding, rec.Kind)
		}
		records = append(records, rec)
	}
	return records, nil
}

func validateKindRecord(rec KindRecord) error {
	if rec.At.IsZero() {
		return errors.New("missing timestamp (at)")
	}
	if rec.Action != KindActionApprove && rec.Action != KindActionDisable {
		return fmt.Errorf("invalid action %q", rec.Action)
	}
	if err := ValidateKindName(rec.Kind); err != nil {
		return err
	}
	if strings.TrimSpace(rec.Via) == "" {
		return errors.New("missing via")
	}
	if !isValidSHA256Hex(rec.SHA256) {
		return fmt.Errorf("invalid sha256 %q", rec.SHA256)
	}
	if rec.Text == "" {
		return errors.New("missing kind text")
	}
	if SHA256Hex([]byte(rec.Text)) != rec.SHA256 {
		return errors.New("sha256 does not match text")
	}
	return nil
}

func kindProposalFileName(kindName string) string {
	return kindName + ".json"
}

func (s *Store) loadKindProposalsAt(dirFD int) (map[string]KindProposal, error) {
	if dirFD < 0 {
		return nil, nil
	}
	pfd, err := unix.Openat(dirFD, kindProposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open kind proposals directory: %w", err)
	}
	defer func() { _ = unix.Close(pfd) }()

	entries, err := readDirFromFD(pfd, s.KindProposalsDir())
	if err != nil {
		return nil, err
	}
	out := make(map[string]KindProposal)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := readRegularFileAt(pfd, name)
		if err != nil {
			continue
		}
		var kp KindProposal
		if json.Unmarshal(raw, &kp) != nil {
			continue
		}
		if ValidateKindName(kp.Kind) != nil || ValidateScope(kp.RuleScope) != nil || kp.RuleNumber < 1 {
			continue
		}
		if !isValidSHA256Hex(kp.KindSHA256) || SHA256Hex([]byte(kp.KindText)) != kp.KindSHA256 {
			continue
		}
		if !isValidSHA256Hex(kp.RuleSHA256) || SHA256Hex([]byte(kp.RuleText)) != kp.RuleSHA256 {
			continue
		}
		if validateKindProposalEvidence(kp.Evidence) != nil {
			continue
		}
		out[kp.Kind] = kp
	}
	return out, nil
}

func openOrCreateKindProposalsDirAt(dirFD int) (int, error) {
	pfd, err := unix.Openat(dirFD, kindProposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		return pfd, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return -1, fmt.Errorf("open kind proposals directory: %w", err)
	}
	if err := unix.Mkdirat(dirFD, kindProposalsDirName, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, fmt.Errorf("create kind proposals directory: %w", err)
	}
	pfd, err = unix.Openat(dirFD, kindProposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open kind proposals directory: %w", err)
	}
	return pfd, nil
}

func writeKindProposalAt(dirFD int, p KindProposal) error {
	pfd, err := openOrCreateKindProposalsDirAt(dirFD)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pfd) }()

	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	fname := kindProposalFileName(p.Kind)
	tmpName := "." + fname + ".tmp"
	_ = unix.Unlinkat(pfd, tmpName, 0)

	fd, err := unix.Openat(pfd, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create kind proposal temp file: %w", err)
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

func readKindProposalAt(dirFD int, kindName string) (KindProposal, bool, error) {
	pfd, err := unix.Openat(dirFD, kindProposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return KindProposal{}, false, nil
	}
	if err != nil {
		return KindProposal{}, false, fmt.Errorf("open kind proposals directory: %w", err)
	}
	defer func() { _ = unix.Close(pfd) }()

	raw, err := readRegularFileAt(pfd, kindProposalFileName(kindName))
	if errors.Is(err, unix.ENOENT) || errors.Is(err, fs.ErrNotExist) {
		return KindProposal{}, false, nil
	}
	if err != nil {
		return KindProposal{}, false, err
	}
	var kp KindProposal
	if err := json.Unmarshal(raw, &kp); err != nil {
		return KindProposal{}, false, fmt.Errorf("corrupt kind proposal file: %w", err)
	}
	return kp, true, nil
}

func removeKindProposalAt(dirFD int, kindName string) error {
	pfd, err := unix.Openat(dirFD, kindProposalsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pfd) }()
	err = unix.Unlinkat(pfd, kindProposalFileName(kindName), 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	return unix.Fsync(pfd)
}
