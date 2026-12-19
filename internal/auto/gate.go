// Package auto implements Auto Mode V1 state, TTL, escalation list, consecutive fuse, deterministic gate, and audit log.
package auto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/todo"
)

// Known Auto Mode action identifiers.
const (
	ActionTodoAnswer          = config.AutoModeActionTodoAnswer
	ActionMergeGreenPR        = config.AutoModeActionMergeGreenPR
	ActionMailSelfOnly        = config.AutoModeActionMailSelfOnly
	ActionPermissionAllowOnce = "permission_allow_once"
	ActionPermissionDeny      = "permission_deny"
	ActionQuestionAnswer      = "question_answer"
)

// Machine-readable deterministic gate refusal codes.
const (
	GateDisabled             = "disabled"
	GateExpired              = "expired"
	GateBotMismatch          = "bot_mismatch"
	GateProjectDisabled      = "project_disabled"
	GateTodoDisabled         = "todo_disabled"
	GatePermissionDisabled   = "permission_disabled"
	GateHandOn               = "hand_on"
	GateClearOffer           = "clear_offer"
	GateReadOnly             = "read_only"
	GatePermanentOption      = "permanent_option"
	GateInvisibleChars       = "invisible_chars"
	GateRestrictedType       = "restricted_type"
	GateNoRecommended        = "no_recommended_option"
	GateMaxConsecutive       = "max_consecutive"
	GateActionNotAllowed     = "action_not_allowed"
	GateMailRecipientNotSelf = "mail_recipient_not_self"
	GateMailCCBCCNotEmpty    = "mail_cc_bcc_not_empty"
	GateEscalated            = "escalated"
	GateRevMismatch          = "rev_mismatch"
	GateDialogChanged        = "dialog_changed"
	GateInvalidChoice        = "invalid_choice"
	GateLimitsChanged        = "limits_changed"
)

// ErrRequestIDConflict is returned when a --request-id is reused with different decision parameters.
var ErrRequestIDConflict = errors.New("request_id already used with different decision parameters")

// GateError reports a deterministic Auto Mode gate stop with a machine-readable code and safe message.
type GateError struct {
	Code    string
	Message string
}

func (e GateError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Message
}

// MailTarget carries recipient metadata checked by the mail_self_only gate.
type MailTarget struct {
	To  string   `json:"to,omitempty"`
	CC  []string `json:"cc,omitempty"`
	BCC []string `json:"bcc,omitempty"`
}

func (m MailTarget) hasAny() bool {
	return m.To != "" || len(m.CC) > 0 || len(m.BCC) > 0
}

var (
	emailAddrRe = regexp.MustCompile(`(?i)\b[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}\b`)
	mailCardRe  = regexp.MustCompile(`(?i)\b(send|reply|forward|compose|wyślij|wysłać|odpisz)\b.{0,40}\b(e-?mail|mail\w*)\b|\b(e-?mail|mail\w*)\b.{0,40}\b(send|reply|forward|to|wyślij|wysłać|do)\b`)
	mailCCBCCRe = regexp.MustCompile(`(?im)\b(?:cc|bcc)\s*:\s*([^\n,;]+)`)
	mergeWordRe = regexp.MustCompile(`(?i)\b(merge|squash|scal\w*)\b`)
	prWordRe    = regexp.MustCompile(`(?i)\b(prs?|pull\s+requests?)\b|#\d+`)
)

// CheckInvisible fails with GateInvisibleChars if any string contains characters herd.MarkUnseen flags.
func CheckInvisible(fields ...string) error {
	for _, s := range fields {
		if s == "" {
			continue
		}
		if _, found := herd.MarkUnseen(s); found {
			return GateError{Code: GateInvisibleChars, Message: "invisible or bidirectional control character detected"}
		}
	}
	return nil
}

// CheckCardItem applies the card-level deterministic checks: no HandOn, no ClearOffer, no invisible characters,
// non-restricted decision type, and a single recommended option (matching SettleWithRule).
func CheckCardItem(it todo.Item) error {
	if it.HandOn != nil || isHandOnAsk(it) {
		return GateError{Code: GateHandOn, Message: "hand-on cards require manual user approval"}
	}
	if it.ClearOffer {
		return GateError{Code: GateClearOffer, Message: "clear-offer cards require manual user approval"}
	}
	fields := []string{
		it.Text, it.Details, it.Link, it.On, it.Obvious, it.Type,
		it.Result, it.Priority, it.Answer, it.DoneBy, it.Key, it.UID,
	}
	fields = append(fields, it.Options...)
	fields = append(fields, it.Context...)
	fields = append(fields, it.Was...)
	fields = append(fields, it.Dropped...)
	if it.Origin != nil {
		fields = append(fields, it.Origin.Kind, it.Origin.Name)
	}
	if it.ClosedBy != nil {
		fields = append(fields, it.ClosedBy.Kind, it.ClosedBy.Name)
	}
	if it.Earlier != nil {
		fields = append(fields, it.Earlier.Question, it.Earlier.Pick)
	}
	if it.Doing != nil {
		fields = append(fields, it.Doing.Text)
		fields = append(fields, it.Doing.Done...)
		fields = append(fields, it.Doing.Next...)
	}
	if it.Session != nil {
		fields = append(fields, it.Session.Name)
	}
	if err := CheckInvisible(fields...); err != nil {
		return err
	}
	if todo.IsBossRestrictedType(it.Type) {
		return GateError{Code: GateRestrictedType, Message: "card type cannot be settled by Auto Mode"}
	}
	if it.Type == "" {
		return GateError{Code: GateRestrictedType, Message: "card has no decision type"}
	}
	if recommendedCount(it.Options) != 1 {
		return GateError{Code: GateNoRecommended, Message: "card must have exactly one recommended option"}
	}
	if it.Obvious == "" && len(it.Options) < 2 {
		return GateError{Code: GateNoRecommended, Message: "unmarked card must have at least two options"}
	}
	return nil
}

func recommendedCount(options []string) int {
	n := 0
	for _, o := range options {
		if todo.Split(o).Recommended {
			n++
		}
	}
	return n
}

func cardSearchFields(it todo.Item) []string {
	fields := make([]string, 0, 3+len(it.Context)+len(it.Options))
	fields = append(fields, it.Text, it.Details, it.Link)
	fields = append(fields, it.Context...)
	fields = append(fields, it.Options...)
	return fields
}

func extractCardEmails(it todo.Item) []string {
	var emails []string
	for _, s := range cardSearchFields(it) {
		for _, m := range emailAddrRe.FindAllString(s, -1) {
			if !slices.Contains(emails, m) {
				emails = append(emails, m)
			}
		}
	}
	return emails
}

func isMailCard(it todo.Item) bool {
	if len(extractCardEmails(it)) > 0 || strings.Contains(strings.ToLower(it.Link), "mailto:") {
		return true
	}
	for _, s := range cardSearchFields(it) {
		if mailCardRe.MatchString(s) {
			return true
		}
	}
	return false
}

func hasCardCCOrBCC(it todo.Item) bool {
	for _, s := range cardSearchFields(it) {
		for _, m := range mailCCBCCRe.FindAllStringSubmatch(s, -1) {
			val := strings.ToLower(strings.TrimSpace(m[1]))
			switch val {
			case "", "none", "-", "brak", "empty", "[]":
				continue
			default:
				return true
			}
		}
	}
	return false
}

func isMergePRCard(it todo.Item) bool {
	hasMerge := false
	hasPR := strings.Contains(strings.ToLower(it.Link), "/pull/") || it.DoneOn == "merged"
	fields := make([]string, 0, 2+len(it.Context)+1)
	fields = append(fields, it.Text, it.Details)
	fields = append(fields, it.Context...)
	for _, o := range it.Options {
		if todo.Split(o).Recommended {
			fields = append(fields, o)
		}
	}
	for _, s := range fields {
		if mergeWordRe.MatchString(s) {
			hasMerge = true
		}
		if prWordRe.MatchString(s) {
			hasPR = true
		}
	}
	return hasMerge && hasPR
}

// RequiredCardAction returns the Auto Mode action identifier required to settle card it.
func RequiredCardAction(it todo.Item) string {
	if isMailCard(it) {
		return ActionMailSelfOnly
	}
	if isMergePRCard(it) {
		return ActionMergeGreenPR
	}
	return ActionTodoAnswer
}

// CheckCardMailSelfOnly verifies that a mail card has empty CC/BCC, names only selfEmails recipients,
// and (when mail is non-nil) matches the bot-supplied mail target.
func CheckCardMailSelfOnly(selfEmails []string, it todo.Item, mail *MailTarget) error {
	if hasCardCCOrBCC(it) {
		return GateError{Code: GateMailCCBCCNotEmpty, Message: "mail_self_only card cannot specify CC or BCC"}
	}
	emails := extractCardEmails(it)
	if len(emails) == 0 {
		return GateError{Code: GateMailRecipientNotSelf, Message: "mail_self_only card must name a recipient in project self_emails"}
	}
	for _, e := range emails {
		if !slices.Contains(selfEmails, e) {
			return GateError{Code: GateMailRecipientNotSelf, Message: "mail_self_only card recipient is not in project self_emails"}
		}
	}
	if mail != nil {
		if err := CheckMailSelfOnly(selfEmails, *mail); err != nil {
			return err
		}
		if !slices.Contains(emails, mail.To) {
			return GateError{Code: GateMailRecipientNotSelf, Message: "mail_to must match a recipient named on the card"}
		}
	}
	return nil
}

// CheckCardForProject binds the card's required action and mail recipients to project allow_actions and self_emails.
func CheckCardForProject(p config.Project, it todo.Item) error {
	want := RequiredCardAction(it)
	if !slices.Contains(p.AutoMode.AllowActions, want) {
		return GateError{Code: GateActionNotAllowed, Message: fmt.Sprintf("card requires action %q, which is not in allow_actions for project %q", want, p.Name)}
	}
	if isMailCard(it) && isMergePRCard(it) && !slices.Contains(p.AutoMode.AllowActions, ActionMergeGreenPR) {
		return GateError{Code: GateActionNotAllowed, Message: fmt.Sprintf("card requires action %q, which is not in allow_actions for project %q", ActionMergeGreenPR, p.Name)}
	}
	if want == ActionMailSelfOnly {
		return CheckCardMailSelfOnly(p.AutoMode.SelfEmails, it, nil)
	}
	return nil
}

// CheckCardDecision runs card-level checks and binds req.Action and req.Mail to card it under the list lock.
func CheckCardDecision(p config.Project, it todo.Item, req DecideRequest) error {
	if err := CheckCardItem(it); err != nil {
		return err
	}
	want := RequiredCardAction(it)
	if req.Action != want {
		return GateError{Code: GateActionNotAllowed, Message: fmt.Sprintf("card requires action %q, got %q", want, req.Action)}
	}
	if err := CheckCardForProject(p, it); err != nil {
		return err
	}
	if want == ActionMailSelfOnly {
		return CheckCardMailSelfOnly(p.AutoMode.SelfEmails, it, &req.Mail)
	}
	if req.Mail.hasAny() {
		return GateError{Code: GateActionNotAllowed, Message: "mail target flags are only allowed for mail_self_only cards"}
	}
	return nil
}

func isHandOnAsk(it todo.Item) bool {
	if len(it.Options) == 0 {
		return false
	}
	labels := make([]string, len(it.Options))
	for i, o := range it.Options {
		labels[i] = todo.Split(o).Label
	}
	return inbox.IsHandOn(it.Text, labels)
}

// CheckMailSelfOnly enforces hard exact match of recipient in selfEmails and strictly empty CC/BCC.
func CheckMailSelfOnly(selfEmails []string, mail MailTarget) error {
	if len(mail.CC) > 0 || len(mail.BCC) > 0 {
		return GateError{Code: GateMailCCBCCNotEmpty, Message: "mail_self_only requires empty CC and BCC"}
	}
	if err := CheckInvisible(mail.To); err != nil {
		return err
	}
	if mail.To == "" || !slices.Contains(selfEmails, mail.To) {
		return GateError{Code: GateMailRecipientNotSelf, Message: "mail_self_only requires an exact match in project self_emails"}
	}
	return nil
}

// CheckStateActive verifies global Auto Mode state (enabled, unexpired TTL, optional bot_id pin).
func CheckStateActive(st State, botID string, now time.Time) error {
	if !st.Enabled {
		return GateError{Code: GateDisabled, Message: "auto mode is disabled"}
	}
	if st.Until.IsZero() || !now.Before(st.Until) {
		return GateError{Code: GateExpired, Message: "auto mode has expired"}
	}
	if st.BotID != "" && strings.TrimSpace(botID) != st.BotID {
		return GateError{Code: GateBotMismatch, Message: fmt.Sprintf("auto mode is pinned to bot %q", st.BotID)}
	}
	return nil
}

// limitsHash identifies a project's [project.auto_mode] settings.
func limitsHash(am *config.AutoModeConfig) string {
	raw, _ := json.Marshal(am)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// checkLimits refuses a project whose [project.auto_mode] isn't the one read when Auto Mode was turned on: a change
// takes effect only when the user turns it on again.
func (s Store) checkLimits(st State, p config.Project) error {
	if s.loadProjects == nil || p.AutoMode != nil && st.Limits[p.Name] == limitsHash(p.AutoMode) {
		return nil
	}
	return GateError{Code: GateLimitsChanged, Message: fmt.Sprintf("auto_mode settings of project %q changed since Auto Mode was turned on: the user turns it on again to use them", p.Name)}
}

// currentProject is p as projects.toml has it now.
func (s Store) currentProject(p config.Project) (config.Project, error) {
	if s.loadProjects == nil {
		return p, nil
	}
	projects, err := s.loadProjects()
	if err != nil {
		return p, err
	}
	cur, ok := config.Find(projects, p.Name)
	if !ok {
		return p, GateError{Code: GateProjectDisabled, Message: fmt.Sprintf("project %q is no longer configured", p.Name)}
	}
	return cur, nil
}

// CheckProjectTodo verifies per-project [project.auto_mode] flags and non-empty allow_actions.
func CheckProjectTodo(p config.Project) error {
	if !p.AutoModeEnabled() {
		return GateError{Code: GateProjectDisabled, Message: fmt.Sprintf("auto_mode is disabled for project %q", p.Name)}
	}
	if !p.AutoMode.Todo {
		return GateError{Code: GateTodoDisabled, Message: fmt.Sprintf("auto_mode.todo is disabled for project %q", p.Name)}
	}
	if len(p.AutoMode.AllowActions) == 0 {
		return GateError{Code: GateActionNotAllowed, Message: fmt.Sprintf("auto_mode.allow_actions is empty for project %q", p.Name)}
	}
	return nil
}

// CheckPendingGate runs the full deterministic gate before handing a todo card to a bot.
func CheckPendingGate(st State, p config.Project, botID string, it todo.Item, now time.Time) error {
	if err := CheckStateActive(st, botID, now); err != nil {
		return err
	}
	if err := CheckProjectTodo(p); err != nil {
		return err
	}
	if st.Consecutive >= p.AutoMode.EffectiveMaxConsecutive() {
		return GateError{Code: GateMaxConsecutive, Message: fmt.Sprintf("max_consecutive limit (%d) reached; waiting for manual user answer", p.AutoMode.EffectiveMaxConsecutive())}
	}
	if err := CheckCardItem(it); err != nil {
		return err
	}
	return CheckCardForProject(p, it)
}

// CheckDecisionGate runs the deterministic gate before committing a bot decision (card-level checks run again under list lock).
func CheckDecisionGate(st State, p config.Project, req DecideRequest, now time.Time) error {
	if err := CheckStateActive(st, req.BotID, now); err != nil {
		return err
	}
	if err := CheckProjectTodo(p); err != nil {
		return err
	}
	if st.Consecutive >= p.AutoMode.EffectiveMaxConsecutive() {
		return GateError{Code: GateMaxConsecutive, Message: fmt.Sprintf("max_consecutive limit (%d) reached; waiting for manual user answer", p.AutoMode.EffectiveMaxConsecutive())}
	}
	if st.IsEscalated(p.Name, req.ItemID, req.AskKey, req.Rev) {
		return GateError{Code: GateEscalated, Message: "card was already escalated at this revision"}
	}
	if req.Action == "" || !slices.Contains(p.AutoMode.AllowActions, req.Action) {
		return GateError{Code: GateActionNotAllowed, Message: fmt.Sprintf("action %q is not in allow_actions for project %q", req.Action, p.Name)}
	}
	if req.Action == ActionMailSelfOnly {
		if err := CheckMailSelfOnly(p.AutoMode.SelfEmails, req.Mail); err != nil {
			return err
		}
	} else if req.Mail.hasAny() {
		return GateError{Code: GateActionNotAllowed, Message: "mail target flags are only allowed with action mail_self_only"}
	}
	botFields := []string{req.Pick, req.Reason, req.BotID, req.Action, req.Mail.To}
	botFields = append(botFields, req.Mail.CC...)
	botFields = append(botFields, req.Mail.BCC...)
	return CheckInvisible(botFields...)
}
