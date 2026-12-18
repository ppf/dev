// Package ratingbatch manages immutable batches of proposed decision ratings
// confirmed in a bot chat: pending queue listing with secret
// screening, canonical batch hashing, 24 h expiry, one state-wide append-only
// hash-chained log under a single lock, history reconciliation, and user-only undo.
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
	"github.com/ppf/dev/internal/secrets"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

// AllowedProject is the only project whose decisions bots may rate in batches.
const AllowedProject = "dev"

// checkSignature is nil for a well-formed bot signature as stored: --by names the bot in history and opens nothing.
func checkSignature(by string) error {
	clean, err := todo.CheckBotBy(by)
	if err != nil {
		return InvalidInput{err}
	}
	if clean != by {
		return InvalidInput{fmt.Errorf("--by %q is not in its clean form %q", by, clean)}
	}
	return nil
}

// Lifecycle statuses of a rating batch.
const (
	StatusProposed = "proposed"
	StatusApplying = "applying"
	StatusApplied  = "applied"
	StatusExpired  = "expired"
	StatusUndoing  = "undoing"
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

// UncertainApply signals that apply hit an I/O, policy, or history error after or during writes;
// Output carries the per-item report so the caller can inspect committed vs unknown items (CLI exit 1).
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
	// CheckProjectAllowed, when non-nil, re-verifies under the batch lock that the project is still opted in.
	CheckProjectAllowed func(project string) error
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

// ApplyItemResult records the outcome of applying one rating from a batch.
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
	Committed     *bool             `json:"committed"` // true, false, or null on uncertain I/O failure
	Summary       ApplySummary      `json:"summary"`
	Results       []ApplyItemResult `json:"results"`
	RemainingRefs []string          `json:"remaining_refs"`
	UndoCommand   string            `json:"undo_command"`
	Error         string            `json:"error,omitempty"`
}

// StatusItemView reconciles one frozen batch item with live journal/handoff history.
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
	Undone                 bool   `json:"undone"`
	SupersededByPersonal   bool   `json:"superseded_by_personal"`
	CurrentEffectiveRating string `json:"current_effective_rating,omitempty"`
	CurrentUnverified      bool   `json:"current_unverified,omitempty"`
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
	AppliedBy        string           `json:"applied_by,omitempty"`
	ApplyRequestID   string           `json:"apply_request_id,omitempty"`
	UserReply        string           `json:"user_reply,omitempty"`
	ConfirmReply     string           `json:"confirm_reply,omitempty"`
	UndoneAt         *time.Time       `json:"undone_at,omitempty"`
	UndoReason       string           `json:"undo_reason,omitempty"`
	Items            []StatusItemView `json:"items"`
	RemainingUnrated int              `json:"remaining_unrated"`
}

// UndoItemResult reports the undo outcome of one decision or handoff from a batch.
type UndoItemResult struct {
	Ref     string `json:"ref"`
	Status  string `json:"status"`
	UndoSeq uint64 `json:"undo_seq,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// UndoOutput is the JSON payload of `dev todo decisions undo`.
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

// BatchItem is one frozen item inside a rating batch.
type BatchItem struct {
	Ref             string `json:"ref"`
	SourceKind      string `json:"source_kind"`
	StateHash       string `json:"state_hash"`
	Group           string `json:"group"`
	ProposedVerdict string `json:"proposed_verdict,omitempty"`
	ProposedWhyNot  string `json:"proposed_why_not,omitempty"`
	ProposedPick    string `json:"proposed_pick,omitempty"`
	Rationale       string `json:"rationale"`
}

// ApplyTarget records one ref selected for apply and its approval mode.
type ApplyTarget struct {
	Ref  string `json:"ref"`
	Mode string `json:"mode"`
}

// ApplyRecord stores the write-ahead and completed apply receipt reconstructed from the append-only log.
type ApplyRecord struct {
	By            string                   `json:"by"`
	RequestID     string                   `json:"request_id"`
	PayloadHash   string                   `json:"payload_hash"`
	Selection     normalizedApplySelection `json:"selection"`
	StartedAt     int64                    `json:"started_at"`
	CompletedAt   int64                    `json:"completed_at,omitempty"`
	UserReply     string                   `json:"user_reply"`
	ConfirmReply  string                   `json:"confirm_reply"`
	Targets       []ApplyTarget            `json:"targets"`
	Summary       ApplySummary             `json:"summary"`
	Results       []ApplyItemResult        `json:"results,omitempty"`
	RemainingRefs []string                 `json:"remaining_refs,omitempty"`
}

// Batch is one frozen rating batch reconstructed from rating-batches/log.jsonl.
type Batch struct {
	ID                 string
	ServerKey          string
	BatchHash          string
	Project            string
	By                 string
	ProposeRequestID   string
	ProposePayloadHash string
	Status             string
	CreatedAt          int64
	ExpiresAt          int64
	Items              []BatchItem
	Apply              *ApplyRecord
	UndoneAt           int64
	UndoReason         string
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

// DecisionContainsSecret screens every string field on a DecisionRecord that could leave for the bot.
func DecisionContainsSecret(rec todo.DecisionRecord) bool {
	if ContainsSecret(
		rec.Project, rec.Kind, rec.Type, rec.Question, rec.Pick,
		rec.Who, rec.OnBehalfOf, rec.Via, rec.Agent, rec.Model,
		rec.Knew, rec.Why, rec.Quote, rec.Basis, rec.Unless, rec.Obvious,
	) {
		return true
	}
	if rec.Rule != nil && ContainsSecret(rec.Rule.SHA256) {
		return true
	}
	for _, opt := range rec.Options {
		if ContainsSecret(opt.Label, opt.Detail) {
			return true
		}
	}
	return false
}

// HandoffContainsSecret screens every string field on a Handoff that could leave for the bot.
func HandoffContainsSecret(h inbox.Handoff) bool {
	return ContainsSecret(
		h.ID, h.Kind, h.Boss, h.Session, h.Source, h.Delivery,
		h.Line, h.Brief, h.Go, h.Why,
	)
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
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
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

// checkReplyText validates user/confirm reply text while preserving raw leading/trailing whitespace and newlines.
func checkReplyText(field, raw string, maxRunes int) (string, error) {
	if strings.ContainsFunc(raw, func(r rune) bool {
		return r != '\n' && isUnsafeDisplayRune(r)
	}) {
		return "", fmt.Errorf("%s cannot contain control, line-separator, or bidi format characters", field)
	}
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	if n := utf8.RuneCountInString(raw); n > maxRunes {
		return "", fmt.Errorf("%s is %d characters, at most %d", field, n, maxRunes)
	}
	return raw, nil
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

// ValidProjectForBatch enforces the contract's exact "dev"-only project scope.
func ValidProjectForBatch(project string) error {
	if project != AllowedProject {
		return Refused{
			Code: CodeForbiddenProject,
			Err:  fmt.Errorf("project %q is not allowed for bot decision ratings (only %q)", project, AllowedProject),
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

// ParseBatchID validates a rating batch id (rb<n>).
func ParseBatchID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if !strings.HasPrefix(id, "rb") {
		return "", fmt.Errorf("invalid batch id %q (want rb<n>)", raw)
	}
	n, err := strconv.Atoi(id[2:])
	if err != nil || n < 1 || strconv.Itoa(n) != id[2:] {
		return "", fmt.Errorf("invalid batch id %q (want rb<n>)", raw)
	}
	return id, nil
}
