package auto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

// Kind identifiers for Auto Mode V2 permission and question targets.
const (
	KindPermission = "permission"
	KindQuestion   = "question"
)

// Allowed one-time permission decision values (never permanent / allow always).
const (
	DecisionAllowOnce = "allow_once"
	DecisionDeny      = "deny"
)

// PermissionOption is the structured option metadata of a live permission dialog.
type PermissionOption struct {
	Num       int    `json:"num"`
	Label     string `json:"label"`
	Desc      string `json:"desc,omitempty"`
	Permanent bool   `json:"permanent,omitempty"`
	Keeps     string `json:"keeps,omitempty"`
}

// AllowedPermOption is a gate-approved non-permanent option returned to a bot.
type AllowedPermOption struct {
	Num      int    `json:"num"`
	Label    string `json:"label"`
	Decision string `json:"decision"`
}

// PermissionQuestionOption mirrors one selectable choice in a held question or OpenCode form.
type PermissionQuestionOption struct {
	Label       string `json:"label"`
	Desc        string `json:"desc,omitempty"`
	Preview     string `json:"preview,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// PermissionQuestion mirrors one question in a held Claude AskUserQuestion or OpenCode form.
type PermissionQuestion struct {
	Question string                     `json:"question"`
	Header   string                     `json:"header,omitempty"`
	Multi    bool                       `json:"multi,omitempty"`
	Options  []PermissionQuestionOption `json:"options,omitempty"`
	NoText   bool                       `json:"no_text,omitempty"`
}

// PermissionDialog is the structured view of a live permission prompt or held question evaluated by the V2 gate.
type PermissionDialog struct {
	Session       string               `json:"session"`
	Project       string               `json:"project"`
	Boss          string               `json:"boss,omitempty"`
	Agent         string               `json:"agent,omitempty"`
	Tool          string               `json:"tool"`
	Nonce         string               `json:"nonce"`
	Key           string               `json:"key"`
	Title         string               `json:"title,omitempty"`
	Command       string               `json:"command,omitempty"`
	CommandSHA256 string               `json:"command_sha256,omitempty"`
	File          string               `json:"file,omitempty"`
	URL           string               `json:"url,omitempty"`
	Cwd           string               `json:"cwd,omitempty"`
	Head          string               `json:"head,omitempty"`
	Body          string               `json:"body,omitempty"`
	Note          string               `json:"note,omitempty"`
	Tabs          []string             `json:"tabs,omitempty"`
	OpenedAt      int64                `json:"opened_at,omitempty"`
	DeniesAt      int64                `json:"denies_at,omitempty"`
	ReadOnly      bool                 `json:"read_only"`
	NoRight       bool                 `json:"no_right,omitempty"`
	Cut           bool                 `json:"cut,omitempty"`
	Answered      bool                 `json:"answered,omitempty"`
	Unseen        bool                 `json:"unseen,omitempty"`
	Held          bool                 `json:"held,omitempty"`
	GotoCmd       string               `json:"goto_cmd,omitempty"`
	Options       []PermissionOption   `json:"options,omitempty"`
	Questions     []PermissionQuestion `json:"questions,omitempty"`
}

// Kind returns KindQuestion when the dialog carries questions, else KindPermission.
func (d PermissionDialog) Kind() string {
	if len(d.Questions) > 0 {
		return KindQuestion
	}
	return KindPermission
}

// PermissionPick answers one question of a held AskUserQuestion or OpenCode form.
type PermissionPick struct {
	Options []int  `json:"options"`
	Text    string `json:"text,omitempty"`
}

// PermissionDecideRequest is the input to Store.DecidePermission.
type PermissionDecideRequest struct {
	Kind          string           `json:"kind,omitempty"`
	Session       string           `json:"session"`
	Nonce         string           `json:"nonce"`
	Key           string           `json:"key"`
	CommandSHA256 string           `json:"command_sha256,omitempty"`
	Option        int              `json:"option,omitempty"`
	Decision      string           `json:"decision,omitempty"`
	Picks         []PermissionPick `json:"picks,omitempty"`
	Reason        string           `json:"reason"`
	BotID         string           `json:"bot_id,omitempty"`
	RequestID     string           `json:"request_id"`
}

// PermissionExecResult reports the outcome of executing a permission or question reply in dev serve.
type PermissionExecResult struct {
	Committed     bool
	Result        string
	Tool          string
	CommandSHA256 string
	Option        int
	Pick          string
	Action        string
}

// PermissionDecideResult is returned by Store.DecidePermission.
type PermissionDecideResult struct {
	Receipt    Receipt `json:"receipt"`
	Idempotent bool    `json:"idempotent,omitempty"`
}

// PermissionEscalateRequest is the input to Store.EscalatePermission.
type PermissionEscalateRequest struct {
	Kind          string `json:"kind,omitempty"`
	Session       string `json:"session"`
	Nonce         string `json:"nonce"`
	Key           string `json:"key"`
	CommandSHA256 string `json:"command_sha256,omitempty"`
	Tool          string `json:"tool,omitempty"`
	BotID         string `json:"bot_id,omitempty"`
	Reason        string `json:"reason"`
}

// CheckProjectPermission verifies per-project [project.auto_mode] enabled && permission.
func CheckProjectPermission(p config.Project) error {
	if !p.AutoModeEnabled() {
		return GateError{Code: GateProjectDisabled, Message: fmt.Sprintf("auto_mode is disabled for project %q", p.Name)}
	}
	if !p.AutoMode.Permission {
		return GateError{Code: GatePermissionDisabled, Message: fmt.Sprintf("auto_mode.permission is disabled for project %q", p.Name)}
	}
	return nil
}

// IsPermanentOption reports whether an option grants lasting or mode-changing permission (hard-blocked in Auto Mode).
func IsPermanentOption(o PermissionOption) bool {
	if o.Permanent || o.Keeps != "" {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(o.Label))
	if low == "" {
		return true
	}
	return strings.Contains(low, "always") ||
		strings.Contains(low, "don't ask") ||
		strings.Contains(low, "do not ask") ||
		strings.Contains(low, "for this session") ||
		strings.Contains(low, "for this project") ||
		strings.Contains(low, "switch to ") ||
		strings.HasPrefix(low, "yes, allow") ||
		strings.HasPrefix(low, "yes, and ")
}

// ClassifyPermissionOption classifies a structured option into DecisionAllowOnce, DecisionDeny, or returns a GateError.
// Permanent options and unknown/unrecognized labels are fail-closed refused.
func ClassifyPermissionOption(o PermissionOption) (string, error) {
	if IsPermanentOption(o) {
		return "", GateError{Code: GatePermanentOption, Message: "permanent or mode-switching options are blocked in Auto Mode"}
	}
	low := strings.ToLower(strings.TrimSpace(o.Label))
	desc := strings.TrimSpace(o.Desc)
	switch {
	case desc == "" && (low == "yes" || low == "allow once"):
		return DecisionAllowOnce, nil
	case desc == "" && (low == "no" || low == "deny" || low == "reject"):
		return DecisionDeny, nil
	case strings.HasPrefix(low, "no, and tell claude"):
		return DecisionDeny, nil
	default:
		return "", GateError{Code: GateInvalidChoice, Message: "option is not a one-time allow_once or deny choice"}
	}
}

// AllowedPermissionOptions returns the non-permanent one-time options of d eligible for Auto Mode.
func AllowedPermissionOptions(d PermissionDialog) []AllowedPermOption {
	if len(d.Questions) > 0 {
		return nil
	}
	out := make([]AllowedPermOption, 0, len(d.Options))
	for _, o := range d.Options {
		dec, err := ClassifyPermissionOption(o)
		if err != nil {
			continue
		}
		out = append(out, AllowedPermOption{Num: o.Num, Label: o.Label, Decision: dec})
	}
	return out
}

// ResolvePermissionOption validates optionNum and/or decision against d's structured options.
// Any permanent option is hard-blocked with GatePermanentOption.
func ResolvePermissionOption(d PermissionDialog, optionNum int, decision string) (PermissionOption, string, error) {
	decision = strings.ToLower(strings.TrimSpace(decision))
	if decision != "" && decision != DecisionAllowOnce && decision != DecisionDeny {
		return PermissionOption{}, "", GateError{Code: GateInvalidChoice, Message: fmt.Sprintf("decision %q must be %q or %q", decision, DecisionAllowOnce, DecisionDeny)}
	}
	if optionNum > 0 {
		for _, o := range d.Options {
			if o.Num != optionNum {
				continue
			}
			gotDec, err := ClassifyPermissionOption(o)
			if err != nil {
				return PermissionOption{}, "", err
			}
			if decision != "" && gotDec != decision {
				return PermissionOption{}, "", GateError{Code: GateInvalidChoice, Message: fmt.Sprintf("option %d is %q, not %q", optionNum, gotDec, decision)}
			}
			return o, gotDec, nil
		}
		return PermissionOption{}, "", GateError{Code: GateInvalidChoice, Message: fmt.Sprintf("option %d does not exist on dialog", optionNum)}
	}
	if decision == "" {
		return PermissionOption{}, "", GateError{Code: GateInvalidChoice, Message: "option or decision (allow_once|deny) is required"}
	}
	var matched []PermissionOption
	for _, o := range d.Options {
		gotDec, err := ClassifyPermissionOption(o)
		if err == nil && gotDec == decision {
			matched = append(matched, o)
		}
	}
	if len(matched) != 1 {
		return PermissionOption{}, "", GateError{Code: GateInvalidChoice, Message: fmt.Sprintf("dialog does not have a unique one-time %q option", decision)}
	}
	return matched[0], decision, nil
}

// CheckPermissionDialog enforces ReadOnly/Answered/Cut/NoRight, unseen/invisible characters on all fields,
// and at least one non-permanent one-time option for permission dialogs.
func CheckPermissionDialog(d PermissionDialog) error {
	if d.ReadOnly || d.Answered || d.Cut || d.NoRight {
		return GateError{Code: GateReadOnly, Message: "read-only dialog requires manual user approval"}
	}
	if d.Session == "" || d.Nonce == "" || d.Key == "" {
		return GateError{Code: GateReadOnly, Message: "incomplete dialog identity requires manual user approval"}
	}
	if d.Unseen {
		return GateError{Code: GateInvisibleChars, Message: "invisible or bidirectional control character detected"}
	}
	fields := []string{
		d.Session, d.Project, d.Boss, d.Agent, d.Tool, d.Nonce, d.Key,
		d.Title, d.Command, d.CommandSHA256, d.File, d.URL, d.Cwd,
		d.Head, d.Body, d.Note, d.GotoCmd,
	}
	fields = append(fields, d.Tabs...)
	for _, o := range d.Options {
		fields = append(fields, o.Label, o.Desc, o.Keeps)
	}
	for _, q := range d.Questions {
		fields = append(fields, q.Question, q.Header)
		for _, o := range q.Options {
			fields = append(fields, o.Label, o.Desc, o.Preview)
		}
	}
	if err := CheckInvisible(fields...); err != nil {
		return err
	}
	if len(d.Questions) > 0 {
		if inbox.RelaysPermission(d.Title, d.Head) {
			return GateError{Code: GateReadOnly, Message: "permission-relaying question requires manual user approval"}
		}
		for _, q := range d.Questions {
			if inbox.RelaysPermission(q.Question, q.Header) {
				return GateError{Code: GateReadOnly, Message: "permission-relaying question requires manual user approval"}
			}
		}
	}
	if len(d.Questions) == 0 && len(AllowedPermissionOptions(d)) == 0 {
		return GateError{Code: GatePermanentOption, Message: "dialog has no one-time allow_once or deny option"}
	}
	return nil
}

// CheckPendingPermissionGate runs the full deterministic gate before exposing a permission dialog or question to a bot.
func CheckPendingPermissionGate(st State, p config.Project, botID string, d PermissionDialog, now time.Time) error {
	if err := CheckStateActive(st, botID, now); err != nil {
		return err
	}
	if err := CheckProjectPermission(p); err != nil {
		return err
	}
	if d.Project != p.Name {
		return GateError{Code: GateProjectDisabled, Message: "dialog project does not match target project"}
	}
	if st.Consecutive >= p.AutoMode.EffectiveMaxConsecutive() {
		return GateError{Code: GateMaxConsecutive, Message: fmt.Sprintf("max_consecutive limit (%d) reached; waiting for manual user answer", p.AutoMode.EffectiveMaxConsecutive())}
	}
	return CheckPermissionDialog(d)
}

// CheckPermissionDecisionGate runs the deterministic gate on state, project, escalation, and bot inputs before executing.
func CheckPermissionDecisionGate(st State, p config.Project, req PermissionDecideRequest, now time.Time) error {
	if err := CheckStateActive(st, req.BotID, now); err != nil {
		return err
	}
	if err := CheckProjectPermission(p); err != nil {
		return err
	}
	if st.Consecutive >= p.AutoMode.EffectiveMaxConsecutive() {
		return GateError{Code: GateMaxConsecutive, Message: fmt.Sprintf("max_consecutive limit (%d) reached; waiting for manual user answer", p.AutoMode.EffectiveMaxConsecutive())}
	}
	if st.IsDialogEscalated(p.Name, req.Nonce, req.Key) {
		return GateError{Code: GateEscalated, Message: "dialog was already escalated"}
	}
	fields := []string{
		req.Kind, req.Session, req.Nonce, req.Key, req.CommandSHA256,
		req.Decision, req.Reason, req.BotID, req.RequestID,
	}
	for _, pk := range req.Picks {
		fields = append(fields, pk.Text)
	}
	if err := CheckInvisible(fields...); err != nil {
		return err
	}
	kind := normalizePermKind(req)
	switch kind {
	case KindPermission:
		if len(req.Picks) > 0 {
			return GateError{Code: GateInvalidChoice, Message: "permission dialog does not accept question picks"}
		}
		if req.Option <= 0 && strings.TrimSpace(req.Decision) == "" {
			return GateError{Code: GateInvalidChoice, Message: "option or decision (allow_once|deny) is required"}
		}
		if d := strings.ToLower(strings.TrimSpace(req.Decision)); d != "" && d != DecisionAllowOnce && d != DecisionDeny {
			return GateError{Code: GateInvalidChoice, Message: fmt.Sprintf("decision %q must be %q or %q", req.Decision, DecisionAllowOnce, DecisionDeny)}
		}
	case KindQuestion:
		if len(req.Picks) == 0 {
			return GateError{Code: GateInvalidChoice, Message: "question reply requires non-empty picks"}
		}
	default:
		return GateError{Code: GateInvalidChoice, Message: fmt.Sprintf("unknown kind %q", req.Kind)}
	}
	return nil
}

func normalizePermKind(req PermissionDecideRequest) string {
	k := strings.ToLower(strings.TrimSpace(req.Kind))
	if k != "" {
		return k
	}
	if len(req.Picks) > 0 {
		return KindQuestion
	}
	return KindPermission
}

var (
	pendingStopMu    sync.Mutex
	pendingStopCache = map[string]map[string]string{} // statePath+"\x00"+project -> dialogKey -> gateSig
)

func pendingDialogKey(d PermissionDialog) string {
	if d.Nonce != "" && d.Key != "" {
		return d.Nonce + "\x00" + d.Key
	}
	return d.Session + "\x00" + d.Nonce + "\x00" + d.Key
}

func permGateStopSig(err error) string {
	var ge GateError
	if errors.As(err, &ge) && ge.Code != "" {
		return ge.Code
	}
	return err.Error()
}

// FilterPendingPermissions filters live dialogs/questions through the escalation list and deterministic permission gate,
// logging gate-stopped entries to auto-mode-audit.jsonl only when a dialog's gate outcome changes (without dialog content).
func (s Store) FilterPendingPermissions(p config.Project, botID string, dialogs []PermissionDialog, now time.Time) ([]PermissionDialog, error) {
	if now.IsZero() {
		now = s.currentTime()
	}
	var allowed []PermissionDialog
	cacheKey := s.StatePath() + "\x00" + p.Name
	liveStops := make(map[string]string, len(dialogs))
	err := s.locked(func() error {
		st, err := s.readLocked()
		if err != nil {
			return err
		}
		pendingStopMu.Lock()
		prev := pendingStopCache[cacheKey]
		pendingStopMu.Unlock()

		for _, d := range dialogs {
			if st.IsDialogEscalated(p.Name, d.Nonce, d.Key) {
				continue
			}
			gerr := CheckPendingPermissionGate(st, p, botID, d, now)
			if gerr == nil {
				gerr = s.checkLimits(st, p)
			}
			if gerr != nil {
				dk := pendingDialogKey(d)
				sig := permGateStopSig(gerr)
				liveStops[dk] = sig
				if prev[dk] != sig {
					s.logPermGateStopLocked(p.Name, d.Kind(), d.Session, d.Nonce, d.Key, d.Tool, d.CommandSHA256, botID, "", "", "pending", gerr, now)
				}
				continue
			}
			allowed = append(allowed, d)
		}

		pendingStopMu.Lock()
		if len(liveStops) == 0 {
			delete(pendingStopCache, cacheKey)
		} else {
			pendingStopCache[cacheKey] = liveStops
		}
		pendingStopMu.Unlock()
		return nil
	})
	return allowed, err
}

// EscalatePermission pins (project, session, nonce, key) on the persistent dialog escalation list so it does not loop back.
func (s Store) EscalatePermission(p config.Project, req PermissionEscalateRequest, now time.Time) error {
	req.Session = strings.TrimSpace(req.Session)
	req.Nonce = strings.TrimSpace(req.Nonce)
	req.Key = strings.TrimSpace(req.Key)
	req.BotID = strings.TrimSpace(req.BotID)
	req.Reason = todo.Clean(req.Reason)
	if req.Session == "" || req.Nonce == "" || req.Key == "" {
		return errors.New("session, nonce, and key are required")
	}
	if req.Reason == "" {
		return errors.New("reason is required")
	}
	if err := CheckInvisible(req.Kind, req.Session, req.Nonce, req.Key, req.CommandSHA256, req.Tool, req.BotID, req.Reason); err != nil {
		return err
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = KindPermission
	}
	if now.IsZero() {
		now = time.Now()
	}
	return s.locked(func() error {
		st, err := s.readLocked()
		if err != nil {
			return err
		}
		if err := CheckStateActive(st, req.BotID, now); err != nil {
			s.logPermGateStopLocked(p.Name, kind, req.Session, req.Nonce, req.Key, req.Tool, req.CommandSHA256, req.BotID, "", "", "escalate", err, now)
			return err
		}
		if err := CheckProjectPermission(p); err != nil {
			s.logPermGateStopLocked(p.Name, kind, req.Session, req.Nonce, req.Key, req.Tool, req.CommandSHA256, req.BotID, "", "", "escalate", err, now)
			return err
		}
		if st.IsDialogEscalated(p.Name, req.Nonce, req.Key) {
			return nil
		}
		st.DialogEscalations = append(st.DialogEscalations, DialogEscalation{
			Project:       p.Name,
			Session:       req.Session,
			Nonce:         req.Nonce,
			Key:           req.Key,
			CommandSHA256: req.CommandSHA256,
			Tool:          req.Tool,
			Kind:          kind,
			BotID:         req.BotID,
			Reason:        safeReason(req.Reason),
			At:            now.UTC(),
		})
		st.UpdatedAt = now.UTC()
		if err := s.writeLocked(st); err != nil {
			return err
		}
		return s.appendAuditLocked(AuditEntry{
			At:            now,
			Outcome:       AuditOutcomeEscalated,
			Kind:          kind,
			Project:       p.Name,
			Session:       req.Session,
			Nonce:         req.Nonce,
			Key:           req.Key,
			Tool:          req.Tool,
			CommandSHA256: req.CommandSHA256,
			BotID:         req.BotID,
			GateCode:      GateEscalated,
			Reason:        safeReason(req.Reason),
			Source:        "escalate",
		})
	})
}

var requestInFlight sync.Map // statePath+"\x00"+requestID -> *sync.Mutex

func (s Store) lockRequest(requestID string) func() {
	key := s.StatePath() + "\x00" + requestID
	muAny, _ := requestInFlight.LoadOrStore(key, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// CheckActive verifies global Auto Mode state right now (safe to call from inside dev serve execution callbacks).
func (s Store) CheckActive(botID string, now time.Time) error {
	if now.IsZero() {
		now = s.currentTime()
	}
	st, err := s.Read()
	if err != nil {
		return err
	}
	return CheckStateActive(st, botID, now)
}

// DecidePermission atomically enforces --request-id idempotency, shared max_consecutive reservation,
// deterministic permission gate, TOCTOU active check inside execute, receipt persistence, and audit logging.
// It releases auto-mode.lock during execute so dev auto off / TOCTOU checks never deadlock with answers.log flock.
func (s Store) DecidePermission(
	p config.Project,
	req PermissionDecideRequest,
	execute func(botID string, checkActive func() error) (PermissionExecResult, error),
	now time.Time,
) (PermissionDecideResult, error) {
	if err := openbot.CheckRequestID(req.RequestID); err != nil {
		return PermissionDecideResult{}, err
	}
	req.Session = strings.TrimSpace(req.Session)
	req.Nonce = strings.TrimSpace(req.Nonce)
	req.Key = strings.TrimSpace(req.Key)
	req.BotID = strings.TrimSpace(req.BotID)
	req.Kind = normalizePermKind(req)
	if req.Session == "" || req.Nonce == "" || req.Key == "" {
		return PermissionDecideResult{}, errors.New("session, nonce, and key are required")
	}
	if strings.TrimSpace(req.Reason) == "" {
		return PermissionDecideResult{}, errors.New("reason is required")
	}
	if now.IsZero() {
		now = s.currentTime()
	}

	unlockReq := s.lockRequest(req.RequestID)
	defer unlockReq()

	var (
		replayed                bool
		replayRes               PermissionDecideResult
		resolvedBotID           string
		fp                      string
		reservedEpoch           uint64
		reservedActivationEpoch uint64
	)

	// Phase 1: check idempotency, check gate, and atomically reserve a shared consecutive slot.
	if err := s.locked(func() error {
		st, err := s.readLocked()
		if err != nil {
			return err
		}
		if req.BotID == "" {
			return errors.New("bot_id is required")
		}
		resolvedBotID = req.BotID
		fp = permissionDecideFingerprint(p.Name, req)
		if prev, ok := st.Requests[req.RequestID]; ok {
			if prev.Fingerprint != fp {
				return ErrRequestIDConflict
			}
			replayed = true
			replayRes = PermissionDecideResult{Receipt: prev, Idempotent: true}
			return nil
		}
		err = CheckPermissionDecisionGate(st, p, req, now)
		if err == nil {
			err = s.checkLimits(st, p)
		}
		if err != nil {
			s.logPermGateStopLocked(p.Name, req.Kind, req.Session, req.Nonce, req.Key, "", req.CommandSHA256, req.BotID, "", req.RequestID, "decide", err, now)
			return err
		}
		st.Consecutive++
		reservedEpoch = st.Epoch
		reservedActivationEpoch = st.ActivationEpoch
		st.UpdatedAt = now.UTC()
		return s.writeLocked(st)
	}); err != nil {
		return PermissionDecideResult{}, err
	}
	if replayed {
		return replayRes, nil
	}

	// Phase 2: execute via dev serve's single execution path with live TOCTOU active check.
	checkActive := func() error {
		checkNow := s.currentTime()
		st, err := s.Read()
		if err != nil {
			return err
		}
		if err := CheckStateActive(st, resolvedBotID, checkNow); err != nil {
			return err
		}
		if st.ActivationEpoch != reservedActivationEpoch {
			return GateError{Code: GateDisabled, Message: "auto mode was toggled while decision was in flight"}
		}
		if st.IsDialogEscalated(p.Name, req.Nonce, req.Key) {
			return GateError{Code: GateEscalated, Message: "dialog was already escalated"}
		}
		freshProj := p
		if s.loadProject != nil {
			var perr error
			freshProj, perr = s.loadProject(p.Name)
			if perr != nil {
				if errors.Is(perr, todo.ErrUnknownBotProject) {
					return GateError{Code: GateProjectDisabled, Message: perr.Error()}
				}
				return perr
			}
		}
		if err := CheckProjectPermission(freshProj); err != nil {
			return err
		}
		return s.checkLimits(st, freshProj)
	}
	execRes, execErr := execute(resolvedBotID, checkActive)

	resolveCommittedMeta := func() (action, cmdSHA, outcome, result, errMsg string) {
		action = execRes.Action
		if action == "" {
			if req.Kind == KindQuestion {
				action = ActionQuestionAnswer
			} else if req.Decision == DecisionDeny {
				action = ActionPermissionDeny
			} else {
				action = ActionPermissionAllowOnce
			}
		}
		cmdSHA = execRes.CommandSHA256
		if cmdSHA == "" {
			cmdSHA = req.CommandSHA256
		}
		outcome = AuditOutcomeDecided
		result = execRes.Result
		if execErr != nil {
			outcome = AuditOutcomeDeliveredUnconfirmed
			errMsg = safeReason(execErr.Error())
			if result == "" {
				result = AuditOutcomeDeliveredUnconfirmed
			}
		}
		return action, cmdSHA, outcome, result, errMsg
	}

	// Phase 3: commit receipt + audit on any committed delivery (even if unconfirmed), or rollback slot if nothing was sent.
	var out PermissionDecideResult
	err := s.locked(func() error {
		commitNow := s.currentTime()
		st, err := s.readLocked()
		if err != nil {
			if execRes.Committed {
				action, cmdSHA, outcome, _, _ := resolveCommittedMeta()
				combinedErr := errors.Join(execErr, err)
				_ = s.appendAuditLocked(AuditEntry{
					At:            commitNow,
					Outcome:       outcome,
					Kind:          req.Kind,
					Project:       p.Name,
					Session:       req.Session,
					Nonce:         req.Nonce,
					Key:           req.Key,
					Tool:          execRes.Tool,
					CommandSHA256: cmdSHA,
					BotID:         resolvedBotID,
					Action:        action,
					Reason:        safeReason(req.Reason),
					Error:         safeReason(combinedErr.Error()),
					Pick:          safeReason(execRes.Pick),
					RequestID:     req.RequestID,
					Source:        "decide",
				})
				return combinedErr
			}
			return err
		}
		if !execRes.Committed {
			if st.Epoch == reservedEpoch && st.Consecutive > 0 {
				st.Consecutive--
				st.UpdatedAt = commitNow.UTC()
				_ = s.writeLocked(st)
			}
			if execErr != nil {
				var ge GateError
				if errors.As(execErr, &ge) {
					s.logPermGateStopLocked(p.Name, req.Kind, req.Session, req.Nonce, req.Key, execRes.Tool, req.CommandSHA256, resolvedBotID, execRes.Action, req.RequestID, "decide", execErr, commitNow)
				}
			}
			return execErr
		}

		action, cmdSHA, outcome, result, errMsg := resolveCommittedMeta()
		rec := Receipt{
			RequestID:   req.RequestID,
			Fingerprint: fp,
			Kind:        req.Kind,
			Project:     p.Name,
			Session:     req.Session,
			Nonce:       req.Nonce,
			Key:         req.Key,
			Tool:        execRes.Tool,
			Option:      execRes.Option,
			Pick:        safeReason(execRes.Pick),
			Reason:      safeReason(req.Reason),
			BotID:       resolvedBotID,
			Action:      action,
			Result:      result,
			Error:       errMsg,
			At:          commitNow.UTC(),
		}
		if st.Requests == nil {
			st.Requests = make(map[string]Receipt)
		}
		st.Requests[req.RequestID] = rec
		st.UpdatedAt = commitNow.UTC()
		writeErr := s.writeLocked(st)
		auditErrMsg := errMsg
		if writeErr != nil {
			if execErr != nil {
				auditErrMsg = safeReason(errors.Join(execErr, writeErr).Error())
			} else {
				auditErrMsg = safeReason(writeErr.Error())
			}
		}
		_ = s.appendAuditLocked(AuditEntry{
			At:            commitNow,
			Outcome:       outcome,
			Kind:          req.Kind,
			Project:       p.Name,
			Session:       req.Session,
			Nonce:         req.Nonce,
			Key:           req.Key,
			Tool:          execRes.Tool,
			CommandSHA256: cmdSHA,
			BotID:         resolvedBotID,
			Action:        action,
			Reason:        safeReason(req.Reason),
			Error:         auditErrMsg,
			Pick:          safeReason(execRes.Pick),
			RequestID:     req.RequestID,
			Source:        "decide",
		})
		if execErr != nil {
			return errors.Join(execErr, writeErr)
		}
		if writeErr != nil {
			return writeErr
		}
		out = PermissionDecideResult{Receipt: rec}
		return nil
	})
	return out, err
}

func (s Store) logPermGateStopLocked(project, kind, session, nonce, key, tool, cmdSHA, botID, action, requestID, source string, err error, now time.Time) {
	var ge GateError
	code, msg := "", err.Error()
	if errors.As(err, &ge) {
		code, msg = ge.Code, ge.Message
	}
	_ = s.appendAuditLocked(sanitizeStoppedEntry(AuditEntry{
		At:            now,
		Outcome:       AuditOutcomeStopped,
		Kind:          kind,
		Project:       project,
		Session:       session,
		Nonce:         nonce,
		Key:           key,
		Tool:          tool,
		CommandSHA256: cmdSHA,
		BotID:         botID,
		Action:        action,
		GateCode:      code,
		Reason:        msg,
		RequestID:     requestID,
		Source:        source,
	}))
}

func permissionDecideFingerprint(project string, req PermissionDecideRequest) string {
	raw, _ := json.Marshal(struct {
		Kind          string           `json:"kind"`
		Project       string           `json:"project"`
		Session       string           `json:"session"`
		Nonce         string           `json:"nonce"`
		Key           string           `json:"key"`
		CommandSHA256 string           `json:"command_sha256"`
		Option        int              `json:"option"`
		Decision      string           `json:"decision"`
		Picks         []PermissionPick `json:"picks"`
		Reason        string           `json:"reason"`
		BotID         string           `json:"bot_id"`
	}{
		Kind:          req.Kind,
		Project:       project,
		Session:       req.Session,
		Nonce:         req.Nonce,
		Key:           req.Key,
		CommandSHA256: req.CommandSHA256,
		Option:        req.Option,
		Decision:      strings.ToLower(strings.TrimSpace(req.Decision)),
		Picks:         req.Picks,
		Reason:        req.Reason,
		BotID:         req.BotID,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
