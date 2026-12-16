// Package ratingbatch manages immutable batches of proposed decision ratings
// for OpenBot chat confirmation (item #1185): pending queue listing with secret
// screening, canonical batch hashing, 24 h expiry, write-ahead idempotent apply,
// live-history reconciliation, and user-only batch undo.
package ratingbatch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/secrets"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

// AllowedBot is the only bot name permitted for batch decision ratings under the binding contract.
const AllowedBot = "Audytor Decyzji"

// Lifecycle statuses of a rating batch.
const (
	StatusProposed = "proposed"
	StatusApplying = "applying"
	StatusApplied  = "applied"
	StatusExpired  = "expired"
	StatusUndone   = "undone"
)

// Proposal groups enforced by dev.
const (
	GroupGreen  = "green"
	GroupYellow = "yellow"
	GroupRed    = "red"
)

// Canonical item source kinds.
const (
	SourceBossDecision         = "boss_decision"
	SourceManagerDecision      = "manager_decision"
	SourceManagerRelayedAnswer = "manager_relayed_answer"
	SourceHandoff              = "handoff"
)

// Approval modes stored on each chat rating.
const (
	ModeBatch      = "batch"
	ModeIndividual = "individual"
)

// Limits and defaults.
const (
	DefaultTTL           = 24 * time.Hour
	ExpiredRetention     = 90 * 24 * time.Hour
	MaxItems             = 200
	MaxRationaleRunes    = 300
	MaxWhyNotRunes       = 500
	MaxPickRunes         = 300
	MaxUserReplyRunes    = 500
	MaxConfirmReplyRunes = 200
	backlogAge           = 7 * 24 * time.Hour
)

// Machine-readable error codes shared with cmd/bot.go.
const (
	CodeRequestIDConflict = "request_id_conflict"
	CodeForbiddenBot      = "forbidden_bot"
	CodeForbiddenProject  = "forbidden_project"
)

// InvalidInput signals malformed flags or JSON input (CLI exit 2).
type InvalidInput struct{ Err error }

func (e InvalidInput) Error() string { return e.Err.Error() }
func (e InvalidInput) Unwrap() error { return e.Err }

// Refused signals a policy, gate, integrity, expiry, or conflict refusal (CLI exit 3).
type Refused struct {
	Code string
	Err  error
}

func (e Refused) Error() string { return e.Err.Error() }
func (e Refused) Unwrap() error { return e.Err }

// UncertainApply signals that apply hit an I/O or unknown error mid-batch;
// Output carries the full per-item report so the caller can inspect committed vs unknown items (CLI exit 1).
type UncertainApply struct {
	Output ApplyOutput
	Err    error
}

func (e UncertainApply) Error() string { return e.Err.Error() }
func (e UncertainApply) Unwrap() error { return e.Err }

// PendingCounts summarizes the pending unrated queue.
type PendingCounts struct {
	Total                int `json:"total"`
	BossDecision         int `json:"boss_decision"`
	ManagerDecision      int `json:"manager_decision"`
	ManagerRelayedAnswer int `json:"manager_relayed_answer"`
	Handoff              int `json:"handoff"`
	OlderThan7d          int `json:"older_than_7d"`
	SkippedSecrets       int `json:"skipped_secrets"`
}

// PendingItem is one rateable unrated decision or no-card handoff returned by `dev bot decisions pending`.
type PendingItem struct {
	Ref         string                `json:"ref"`
	SourceKind  string                `json:"source_kind"`
	HandoffKind string                `json:"handoff_kind,omitempty"`
	Project     string                `json:"project"`
	Boss        string                `json:"boss,omitempty"`
	At          time.Time             `json:"at"`
	OlderThan7d bool                  `json:"older_than_7d"`
	StateHash   string                `json:"state_hash"`
	Who         string                `json:"who,omitempty"`
	Item        int                   `json:"item,omitempty"`
	Type        string                `json:"type,omitempty"`
	Question    string                `json:"question,omitempty"`
	Options     []todo.DecisionOption `json:"options,omitempty"`
	Pick        string                `json:"pick,omitempty"`
	Knew        string                `json:"knew,omitempty"`
	Why         string                `json:"why,omitempty"`
	Quote       string                `json:"quote,omitempty"`
	Basis       string                `json:"basis,omitempty"`
	Unless      string                `json:"unless,omitempty"`
	Rule        *todo.RuleRef         `json:"rule,omitempty"`
	Line        string                `json:"line,omitempty"`
	Brief       string                `json:"brief,omitempty"`
	Go          string                `json:"go,omitempty"`
	Source      string                `json:"source,omitempty"`
	Delivery    string                `json:"delivery,omitempty"`
}

// PendingOutput is the JSON payload of `dev bot decisions pending`.
type PendingOutput struct {
	Project           string        `json:"project"`
	GeneratedAt       time.Time     `json:"generated_at"`
	Counts            PendingCounts `json:"counts"`
	SkippedSecretRefs []string      `json:"skipped_secret_refs"`
	Items             []PendingItem `json:"items"`
}

// ProposeItemInput is one item inside `dev bot decisions propose --input`.
type ProposeItemInput struct {
	Ref             string `json:"ref"`
	Group           string `json:"group"`
	ProposedVerdict string `json:"proposed_verdict,omitempty"`
	ProposedWhyNot  string `json:"proposed_why_not,omitempty"`
	ProposedPick    string `json:"proposed_pick,omitempty"`
	Rationale       string `json:"rationale"`
}

// ProposePayload is the JSON schema of `dev bot decisions propose --input`.
type ProposePayload struct {
	Items []ProposeItemInput `json:"items"`
}

// ProposeRequest is the caller-validated request to Store.Propose.
type ProposeRequest struct {
	Project   string
	By        string
	RequestID string
	Items     []ProposeItemInput
}

// BatchCounts counts frozen items by group.
type BatchCounts struct {
	Total  int `json:"total"`
	Green  int `json:"green"`
	Yellow int `json:"yellow"`
	Red    int `json:"red"`
}

// ProposeOutput is the JSON payload of `dev bot decisions propose`.
type ProposeOutput struct {
	BatchID   string      `json:"batch_id"`
	BatchHash string      `json:"batch_hash"`
	Project   string      `json:"project"`
	By        string      `json:"by"`
	Status    string      `json:"status"`
	CreatedAt time.Time   `json:"created_at"`
	ExpiresAt time.Time   `json:"expires_at"`
	Counts    BatchCounts `json:"counts"`
	Again     bool        `json:"again"`
	Committed bool        `json:"committed"`
}

// ApplyPayload is the JSON schema of `dev bot decisions apply --input`.
type ApplyPayload struct {
	ApproveGreen     bool     `json:"approve_green,omitempty"`
	ApproveGreenRefs []string `json:"approve_green_refs,omitempty"`
	Exclude          []string `json:"exclude,omitempty"`
	ApproveRed       []string `json:"approve_red,omitempty"`
	ConfirmedRefs    []string `json:"confirmed_refs"`
	UserReply        string   `json:"user_reply"`
	ConfirmReply     string   `json:"confirm_reply"`
}

// ApplyRequest is the caller-validated request to Store.Apply.
type ApplyRequest struct {
	BatchID   string
	BatchHash string
	By        string
	RequestID string
	Payload   ApplyPayload
	// CheckProjectAllowed, when non-nil, re-verifies that batch.Project is still opted in before any write.
	CheckProjectAllowed func(project string) error
}

// ApplySummary summarizes per-item apply outcomes and live remaining queue.
type ApplySummary struct {
	Requested               int `json:"requested"`
	Applied                 int `json:"applied"`
	SkippedPersonalRating   int `json:"skipped_personal_rating"`
	SkippedOverruled        int `json:"skipped_overruled"`
	SkippedAlreadyRated     int `json:"skipped_already_rated"`
	SkippedChanged          int `json:"skipped_changed"`
	Errors                  int `json:"errors"`
	Unknown                 int `json:"unknown"`
	RemainingUnrated        int `json:"remaining_unrated"`
	RemainingSkippedSecrets int `json:"remaining_skipped_secrets"`
}

// ApplyItemResult records the outcome for one confirmed ref during apply.
type ApplyItemResult struct {
	Ref            string `json:"ref"`
	Verdict        string `json:"verdict"`
	Mode           string `json:"mode"`
	Status         string `json:"status"`
	RatingSeq      uint64 `json:"rating_seq,omitempty"`
	AlreadyPresent bool   `json:"already_present,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// ApplyOutput is the JSON payload of `dev bot decisions apply`.
type ApplyOutput struct {
	BatchID       string            `json:"batch_id"`
	BatchHash     string            `json:"batch_hash"`
	Project       string            `json:"project"`
	Status        string            `json:"status"`
	Again         bool              `json:"again"`
	Committed     *bool             `json:"committed"`
	Summary       ApplySummary      `json:"summary"`
	Results       []ApplyItemResult `json:"results"`
	RemainingRefs []string          `json:"remaining_refs"`
	UndoCommand   string            `json:"undo_command"`
	Error         string            `json:"error,omitempty"`
}

// StatusItemView reconciles one frozen batch item against live disk history.
type StatusItemView struct {
	Ref                    string `json:"ref"`
	SourceKind             string `json:"source_kind"`
	Group                  string `json:"group"`
	ProposedVerdict        string `json:"proposed_verdict,omitempty"`
	SelectedForApply       bool   `json:"selected_for_apply"`
	ApplyMode              string `json:"apply_mode,omitempty"`
	ApplyStatus            string `json:"apply_status,omitempty"`
	InHistory              bool   `json:"in_history"`
	RatingSeq              uint64 `json:"rating_seq,omitempty"`
	CurrentEffectiveRating string `json:"current_effective_rating,omitempty"`
	CurrentUnverified      bool   `json:"current_unverified,omitempty"`
	SupersededByPersonal   bool   `json:"superseded_by_personal,omitempty"`
	Undone                 bool   `json:"undone,omitempty"`
}

// StatusOutput is the JSON payload of `dev bot decisions status` and `dev todo decisions batch`.
type StatusOutput struct {
	BatchID          string           `json:"batch_id"`
	BatchHash        string           `json:"batch_hash"`
	Project          string           `json:"project"`
	By               string           `json:"by"`
	Status           string           `json:"status"`
	CreatedAt        time.Time        `json:"created_at"`
	ExpiresAt        time.Time        `json:"expires_at"`
	Counts           BatchCounts      `json:"counts"`
	ApplyRequestID   string           `json:"apply_request_id,omitempty"`
	UserReply        string           `json:"user_reply,omitempty"`
	ConfirmReply     string           `json:"confirm_reply,omitempty"`
	UndoneAt         *time.Time       `json:"undone_at,omitempty"`
	UndoReason       string           `json:"undo_reason,omitempty"`
	Items            []StatusItemView `json:"items"`
	RemainingUnrated int              `json:"remaining_unrated"`
}

// UndoItemResult reports the undo outcome for one ref in a batch.
type UndoItemResult struct {
	Ref     string `json:"ref"`
	Status  string `json:"status"`
	UndoSeq uint64 `json:"undo_seq,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// UndoOutput is the result of `dev todo decisions undo <batch-id>`.
type UndoOutput struct {
	BatchID            string           `json:"batch_id"`
	Project            string           `json:"project"`
	Status             string           `json:"status"`
	UndoneAt           time.Time        `json:"undone_at"`
	UndoReason         string           `json:"undo_reason,omitempty"`
	UndoneCount        int              `json:"undone_count"`
	KeptPersonalCount  int              `json:"kept_personal_count"`
	AlreadyUndoneCount int              `json:"already_undone_count"`
	Items              []UndoItemResult `json:"items"`
}

// BatchItem is one frozen proposal inside a persisted Batch.
type BatchItem struct {
	Ref             string `json:"ref"`
	SourceKind      string `json:"source_kind"`
	Group           string `json:"group"`
	ProposedVerdict string `json:"proposed_verdict,omitempty"`
	ProposedWhyNot  string `json:"proposed_why_not,omitempty"`
	ProposedPick    string `json:"proposed_pick,omitempty"`
	Rationale       string `json:"rationale"`
	StateHash       string `json:"state_hash"`
	ItemAt          int64  `json:"item_at"`
}

// ApplyTarget records one confirmed ref and its approval mode in the write-ahead record.
type ApplyTarget struct {
	Ref  string `json:"ref"`
	Mode string `json:"mode"`
}

// ApplyRecord persists the write-ahead and final state of applying a batch.
type ApplyRecord struct {
	RequestID     string            `json:"request_id"`
	PayloadHash   string            `json:"payload_hash"`
	StartedAt     int64             `json:"started_at"`
	CompletedAt   int64             `json:"completed_at,omitempty"`
	UserReply     string            `json:"user_reply"`
	ConfirmReply  string            `json:"confirm_reply"`
	Targets       []ApplyTarget     `json:"targets"`
	Summary       ApplySummary      `json:"summary"`
	Results       []ApplyItemResult `json:"results,omitempty"`
	RemainingRefs []string          `json:"remaining_refs,omitempty"`
}

// Batch is one frozen rating batch persisted in rating-batches/<serverKey>.json.
type Batch struct {
	ID                 string       `json:"id"`
	BatchHash          string       `json:"batch_hash"`
	Project            string       `json:"project"`
	By                 string       `json:"by"`
	ProposeRequestID   string       `json:"propose_request_id"`
	ProposePayloadHash string       `json:"propose_payload_hash"`
	Status             string       `json:"status"`
	CreatedAt          int64        `json:"created_at"`
	ExpiresAt          int64        `json:"expires_at"`
	Items              []BatchItem  `json:"items"`
	Apply              *ApplyRecord `json:"apply,omitempty"`
	UndoneAt           int64        `json:"undone_at,omitempty"`
	UndoReason         string       `json:"undo_reason,omitempty"`
}

type batchFile struct {
	Next    int     `json:"next"`
	Batches []Batch `json:"batches"`
}

// ComputeBatchHash returns the canonical SHA-256 hash ("sha256:<64-hex>") over b's immutable fields.
func ComputeBatchHash(b Batch) string {
	items := slices.Clone(b.Items)
	slices.SortFunc(items, func(a, c BatchItem) int {
		return strings.Compare(a.Ref, c.Ref)
	})
	canonical := struct {
		Version   int         `json:"v"`
		ID        string      `json:"id"`
		Project   string      `json:"project"`
		By        string      `json:"by"`
		CreatedAt int64       `json:"created_at"`
		ExpiresAt int64       `json:"expires_at"`
		Items     []BatchItem `json:"items"`
	}{
		Version:   1,
		ID:        b.ID,
		Project:   b.Project,
		By:        b.By,
		CreatedAt: b.CreatedAt,
		ExpiresAt: b.ExpiresAt,
		Items:     items,
	}
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ContainsSecret reports whether any text matches either internal/secrets or todo.HasSecretInText.
func ContainsSecret(texts ...string) bool {
	for _, t := range texts {
		if t == "" {
			continue
		}
		if _, found := secrets.Check(t); found {
			return true
		}
		if todo.HasSecretInText(t) {
			return true
		}
	}
	return false
}

func decisionContainsSecret(rec todo.DecisionRecord) bool {
	if ContainsSecret(rec.Question, rec.Pick, rec.Knew, rec.Why, rec.Quote, rec.Basis, rec.Unless, rec.Obvious) {
		return true
	}
	for _, opt := range rec.Options {
		if ContainsSecret(opt.Label, opt.Detail) {
			return true
		}
	}
	return false
}

func handoffContainsSecret(h inbox.Handoff) bool {
	return ContainsSecret(h.Line, h.Brief, h.Go, h.Why)
}

func classifyDecisionSourceKind(rec todo.DecisionRecord) string {
	if rec.Kind == "answer" {
		return SourceManagerRelayedAnswer
	}
	if rec.Who == sidebar.Manager {
		return SourceManagerDecision
	}
	return SourceBossDecision
}

// parseRef validates and canonicalizes a decision or handoff reference for project.
// Returns (canonicalRef, isHandoff, decisionSeq, handoffID, error).
func parseRef(project, raw string) (ref string, isHandoff bool, seq uint64, handoffID string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, 0, "", errors.New("empty ref")
	}
	if idx := strings.LastIndex(trimmed, ":"); idx >= 0 {
		proj, seqStr := trimmed[:idx], trimmed[idx+1:]
		if proj != project {
			return "", false, 0, "", fmt.Errorf("ref %q does not belong to project %q", raw, project)
		}
		n, perr := strconv.ParseUint(seqStr, 10, 64)
		if perr != nil || n == 0 || strconv.FormatUint(n, 10) != seqStr {
			return "", false, 0, "", fmt.Errorf("invalid decision ref %q", raw)
		}
		return fmt.Sprintf("%s:%d", project, n), false, n, "", nil
	}
	norm := inbox.NormalizeHandoffID(trimmed)
	if norm == "" {
		return "", false, 0, "", fmt.Errorf("invalid ref %q (want %s:<seq> or H<n>)", raw, project)
	}
	return norm, true, 0, norm, nil
}

func batchCounts(items []BatchItem) BatchCounts {
	var c BatchCounts
	c.Total = len(items)
	for _, it := range items {
		switch it.Group {
		case GroupGreen:
			c.Green++
		case GroupYellow:
			c.Yellow++
		case GroupRed:
			c.Red++
		}
	}
	return c
}

func isUnsafeDisplayRune(r rune) bool {
	if unicode.IsControl(r) {
		return true
	}
	return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

func checkSingleLineText(field, raw string, maxRunes int, required bool) (string, error) {
	if strings.ContainsFunc(raw, isUnsafeDisplayRune) {
		return "", fmt.Errorf("%s cannot contain control, line-separator, or bidi format characters", field)
	}
	clean := todo.Clean(raw)
	n := utf8.RuneCountInString(clean)
	if required && n == 0 {
		return "", fmt.Errorf("%s is required", field)
	}
	if n > maxRunes {
		return "", fmt.Errorf("%s is %d characters, at most %d", field, n, maxRunes)
	}
	return clean, nil
}

func checkReplyText(field, raw string, maxRunes int) (string, error) {
	if strings.ContainsFunc(raw, func(r rune) bool {
		return r != '\n' && isUnsafeDisplayRune(r)
	}) {
		return "", fmt.Errorf("%s cannot contain control, line-separator, or bidi format characters", field)
	}
	clean := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(clean)
	if n == 0 {
		return "", fmt.Errorf("%s is required", field)
	}
	if n > maxRunes {
		return "", fmt.Errorf("%s is %d characters, at most %d", field, n, maxRunes)
	}
	return clean, nil
}

// SanitizeDisplayLine strips line/paragraph separators, control chars, and bidi overrides for safe single-line output.
func SanitizeDisplayLine(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isUnsafeDisplayRune(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return todo.Clean(b.String())
}

func validateBatchFileData(path string, data []byte) (batchFile, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return batchFile{}, fmt.Errorf("rating-batches %s: expected JSON object", path)
	}
	var raw struct {
		Next    *int     `json:"next"`
		Batches *[]Batch `json:"batches"`
	}
	if err := decodeStrictJSON(data, &raw); err != nil {
		return batchFile{}, fmt.Errorf("rating-batches %s: %w", path, err)
	}
	if raw.Next == nil || *raw.Next < 0 || raw.Batches == nil {
		return batchFile{}, fmt.Errorf("rating-batches %s: missing required next or batches field", path)
	}
	f := batchFile{Next: *raw.Next, Batches: *raw.Batches}
	seenID := make(map[string]bool, len(f.Batches))
	seenReq := make(map[string]bool, len(f.Batches)*2)
	for i, b := range f.Batches {
		normID, err := ParseBatchID(b.ID)
		if err != nil || normID != b.ID {
			return batchFile{}, fmt.Errorf("rating-batches %s: batches[%d]: invalid batch id %q", path, i, b.ID)
		}
		idNum, _ := strconv.Atoi(b.ID[2:])
		if idNum > f.Next {
			return batchFile{}, fmt.Errorf("rating-batches %s: batch %s exceeds next=%d", path, b.ID, f.Next)
		}
		if seenID[b.ID] {
			return batchFile{}, fmt.Errorf("rating-batches %s: duplicate batch id %s", path, b.ID)
		}
		seenID[b.ID] = true
		if err := validProjectForBatch(b.Project); err != nil {
			return batchFile{}, fmt.Errorf("rating-batches %s: batch %s: %w", path, b.ID, err)
		}
		if strings.TrimSpace(b.By) == "" || strings.ContainsFunc(b.By, isUnsafeDisplayRune) || strings.TrimSpace(b.ProposeRequestID) == "" {
			return batchFile{}, fmt.Errorf("rating-batches %s: batch %s missing or invalid by or propose_request_id", path, b.ID)
		}
		if seenReq[b.ProposeRequestID] {
			return batchFile{}, fmt.Errorf("rating-batches %s: duplicate request_id %q", path, b.ProposeRequestID)
		}
		seenReq[b.ProposeRequestID] = true
		if b.CreatedAt <= 0 || b.ExpiresAt <= b.CreatedAt || len(b.Items) == 0 {
			return batchFile{}, fmt.Errorf("rating-batches %s: batch %s has invalid timestamps or empty items", path, b.ID)
		}
		switch b.Status {
		case StatusProposed, StatusApplying, StatusApplied, StatusUndone:
		default:
			return batchFile{}, fmt.Errorf("rating-batches %s: batch %s has invalid status %q", path, b.ID, b.Status)
		}
		if ComputeBatchHash(b) != b.BatchHash {
			return batchFile{}, Refused{
				Err: fmt.Errorf("rating-batches %s: batch %s failed integrity check", path, b.ID),
			}
		}
		if b.Status == StatusApplying || b.Status == StatusApplied {
			if b.Apply == nil || b.Apply.RequestID == "" || b.Apply.PayloadHash == "" || len(b.Apply.Targets) == 0 {
				return batchFile{}, fmt.Errorf("rating-batches %s: batch %s (%s) missing apply record", path, b.ID, b.Status)
			}
		}
		if b.Apply != nil && b.Apply.RequestID != "" {
			if seenReq[b.Apply.RequestID] {
				return batchFile{}, fmt.Errorf("rating-batches %s: duplicate request_id %q", path, b.Apply.RequestID)
			}
			seenReq[b.Apply.RequestID] = true
		}
	}
	return f, nil
}

func validProjectForBatch(project string) error {
	if !openbot.ValidProjectName(project) || openbot.SameProjectDir(project, sidebar.Manager) {
		return Refused{
			Code: CodeForbiddenProject,
			Err:  fmt.Errorf("project %q is not allowed for bot decision ratings", project),
		}
	}
	return nil
}

// ParseProposePayload strictly decodes `dev bot decisions propose --input` JSON.
func ParseProposePayload(data []byte) (ProposePayload, error) {
	var p ProposePayload
	if err := decodeStrictJSON(data, &p); err != nil {
		return ProposePayload{}, InvalidInput{err}
	}
	return p, nil
}

// ParseApplyPayload strictly decodes `dev bot decisions apply --input` JSON.
func ParseApplyPayload(data []byte) (ApplyPayload, error) {
	var p ApplyPayload
	if err := decodeStrictJSON(data, &p); err != nil {
		return ApplyPayload{}, InvalidInput{err}
	}
	return p, nil
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON input: %w", err)
	}
	if dec.More() {
		return errors.New("invalid JSON input: trailing data")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON input: trailing data")
	}
	return nil
}
