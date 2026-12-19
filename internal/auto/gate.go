// Package auto implements Auto Mode V1 state, TTL, escalation list, consecutive fuse, deterministic gate, and audit log.
package auto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/todo"
)

// The actions a card names, see config.KnownAutoModeActions.
const (
	ActionWorkOrder     = config.AutoModeActionWorkOrder
	ActionMergeGreenPR  = config.AutoModeActionMergeGreenPR
	ActionRelease       = config.AutoModeActionRelease
	ActionMailSelfOnly  = config.AutoModeActionMailSelfOnly
	ActionMailAnalysis  = config.AutoModeActionMailAnalysis
	ActionDiagramUpdate = config.AutoModeActionDiagramUpdate
	ActionDraftPrepare  = config.AutoModeActionDraftPrepare
)

// Machine-readable deterministic gate refusal codes.
const (
	GateDisabled             = "disabled"
	GateExpired              = "expired"
	GateBotMismatch          = "bot_mismatch"
	GateProjectDisabled      = "project_disabled"
	GateTodoDisabled         = "todo_disabled"
	GateHandOn               = "hand_on"
	GateClearOffer           = "clear_offer"
	GateInvisibleChars       = "invisible_chars"
	GateRestrictedType       = "restricted_type"
	GateNoRecommended        = "no_recommended_option"
	GateMaxConsecutive       = "max_consecutive"
	GateActionNotAllowed     = "action_not_allowed"
	GateMailRecipientNotSelf = "mail_recipient_not_self"
	GateMailCCBCCNotEmpty    = "mail_cc_bcc_not_empty"
	GateEscalated            = "escalated"
	GateRevMismatch          = "rev_mismatch"
	GateLimitsChanged        = "limits_changed"
	GateNoAction             = "no_action"
	GateActionUnclear        = "action_unclear"
	GateGitHub               = "github_not_green"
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

// CheckCardItem applies the checks no project setting lifts: no HandOn, no ClearOffer, no invisible characters, an action
// and type Auto Mode may settle (todo.CheckAutoAction), and a single recommended option (matching SettleWithRule).
func CheckCardItem(it todo.Item) error {
	if it.HandOn != nil || isHandOnAsk(it) {
		return GateError{Code: GateHandOn, Message: "hand-on cards require manual user approval"}
	}
	if it.ClearOffer {
		return GateError{Code: GateClearOffer, Message: "clear-offer cards require manual user approval"}
	}
	fields := []string{
		it.Text, it.Details, it.Link, it.On, it.Obvious, it.Type,
		it.Result, it.Priority, it.Answer, it.DoneBy, it.Key, it.UID, it.Action,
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
	if it.Action == "" {
		return GateError{Code: GateNoAction, Message: "the boss named no action on the card"}
	}
	if err := todo.CheckAutoAction(it.Type, it.Action); err != nil {
		return GateError{Code: GateRestrictedType, Message: err.Error()}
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

// CheckCardForProject checks the action the card names against the project's allow_actions and the card's own words.
func CheckCardForProject(p config.Project, it todo.Item) error {
	if !slices.Contains(p.AutoMode.AllowActions, it.Action) {
		return GateError{Code: GateActionNotAllowed, Message: fmt.Sprintf("action %q is not in allow_actions for project %q", it.Action, p.Name)}
	}
	if err := checkCardWords(it); err != nil {
		return err
	}
	switch it.Action {
	case ActionMailSelfOnly:
		return CheckCardMailSelfOnly(p.AutoMode.SelfEmails, it, nil)
	case ActionMergeGreenPR, ActionRelease:
		_, err := cardTarget(it)
		return err
	}
	return nil
}

// CheckCardDecision is the whole check of a decision on card it, run under the list lock as the last step before the write.
func CheckCardDecision(p config.Project, it todo.Item, req DecideRequest, now time.Time) error {
	if err := CheckCardItem(it); err != nil {
		return err
	}
	if req.Action != it.Action {
		return GateError{Code: GateActionNotAllowed, Message: fmt.Sprintf("the card names action %q, got %q", it.Action, req.Action)}
	}
	if err := CheckCardForProject(p, it); err != nil {
		return err
	}
	switch it.Action {
	case ActionMailSelfOnly:
		return CheckCardMailSelfOnly(p.AutoMode.SelfEmails, it, &req.Mail)
	case ActionMergeGreenPR, ActionRelease:
		target, err := cardTarget(it)
		if err != nil {
			return err
		}
		return req.GitHub.check(target, now)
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

// CheckStateActive verifies that Auto Mode is on and its time isn't over.
func CheckStateActive(st State, now time.Time) error {
	if !st.Enabled {
		return GateError{Code: GateDisabled, Message: "auto mode is disabled"}
	}
	if st.Until.IsZero() || !now.Before(st.Until) {
		return GateError{Code: GateExpired, Message: "auto mode has expired"}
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

// CheckPendingGate runs the full deterministic gate before handing out a to do card.
func CheckPendingGate(st State, p config.Project, it todo.Item, now time.Time) error {
	if err := CheckStateActive(st, now); err != nil {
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

// CheckDecisionGate runs the deterministic gate before committing a decision (card-level checks run again under list lock).
func CheckDecisionGate(st State, p config.Project, req DecideRequest, now time.Time) error {
	if err := CheckStateActive(st, now); err != nil {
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
	botFields := []string{req.Pick, req.Reason, req.Action, req.Mail.To}
	botFields = append(botFields, req.Mail.CC...)
	botFields = append(botFields, req.Mail.BCC...)
	return CheckInvisible(botFields...)
}
