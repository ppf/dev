// Package auto implements Auto Mode V1 state, TTL, escalation list, consecutive fuse, deterministic gate, and audit log.
package auto

import (
	"errors"
	"fmt"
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
	ActionTodoAnswer          = "todo_answer"
	ActionMergeGreenPR        = "merge_green_pr"
	ActionMailSelfOnly        = "mail_self_only"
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
	GateMaxConsecutive       = "max_consecutive"
	GateActionNotAllowed     = "action_not_allowed"
	GateMailRecipientNotSelf = "mail_recipient_not_self"
	GateMailCCBCCNotEmpty    = "mail_cc_bcc_not_empty"
	GateEscalated            = "escalated"
	GateRevMismatch          = "rev_mismatch"
	GateDialogChanged        = "dialog_changed"
	GateInvalidChoice        = "invalid_choice"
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

// CheckCardItem applies the card-level deterministic checks: no HandOn, no ClearOffer, and no invisible characters on any field.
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
	return CheckInvisible(fields...)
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
	return nil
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
	}
	botFields := []string{req.Pick, req.Reason, req.BotID, req.Action, req.Mail.To}
	botFields = append(botFields, req.Mail.CC...)
	botFields = append(botFields, req.Mail.BCC...)
	return CheckInvisible(botFields...)
}
