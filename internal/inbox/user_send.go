package inbox

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
)

const (
	UserSendQueued     = "queued"
	UserSendDispatched = "dispatched"
	UserSendUncertain  = "uncertain"

	userSendPruneAge = 7 * 24 * time.Hour
)

// ErrUserSendConflict is returned when an already-recorded client_msg_id is reused for different text.
var ErrUserSendConflict = errors.New("client_msg_id already used for different message text")

// PageSendMaxSkew bounds how old a /manager page send record may be relative to the transcript row claiming it.
const PageSendMaxSkew = 30 * time.Minute

// PageDevice identifies the paired device that authenticated a /manager page send, plus the optional transcript byte
// offset recorded right before pasting into the manager pane (independent of text).
type PageDevice struct {
	ID           string
	Label        string
	ManagerScope bool
	BeforeOffset *int64
}

// UserSendRecord records an authenticated message submitted from the Manager web/app composer.
type UserSendRecord struct {
	ClientMsgID    string   `json:"client_msg_id"`
	ConversationID string   `json:"conversation_id,omitempty"`
	TextSHA256     string   `json:"text_sha256"`
	TextSum        string   `json:"text_sum"`
	NormSum        string   `json:"norm_sum,omitempty"`
	Picture        bool     `json:"picture,omitempty"` // it names a picture file (stays on approval card per #652)
	Via            string   `json:"via"`
	State          string   `json:"state"`
	At             int64    `json:"at"`
	DeviceID       string   `json:"device_id,omitempty"`
	DeviceLabel    string   `json:"device_label,omitempty"`
	ManagerScope   bool     `json:"manager_scope,omitempty"`
	BeforeOffset   *int64   `json:"before_offset,omitempty"`
	ClaimedUUID    string   `json:"claimed_uuid,omitempty"`
	ClaimKeys      []string `json:"claim_keys,omitempty"`   // legacy pre-token holds preserved across upgrades
	ClaimTokens    []string `json:"claim_tokens,omitempty"` // unique per-attempt reservation tokens owning ClaimedUUID
	LegacyHold     bool     `json:"legacy_hold,omitempty"`  // true when ClaimedUUID originated before ClaimTokens existed
}

// CanonicalUserText explicitly canonicalizes line endings (CRLF/CR -> LF) and removes trailing newlines before hashing
// or verifying TextSHA256 so /manager delivery and Claude transcript storage share one exact digest definition.
func CanonicalUserText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimRight(s, "\n")
}

// NormalizeUserText strips pasted-content and image placeholders before hashing, matching typedgo normalization.
func NormalizeUserText(s string) string {
	cleaned := imageMarker.ReplaceAllString(pasted.ReplaceAllString(s, " "), " ")
	return TextSum(cleaned)
}

// Claude Code turns a pasted picture path into the picture itself, leaving none of the sent text to match.
var pictureFile = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|webp|bmp)\b`)

func userSendsPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "user-sends-"+config.ServerKey(socket)+".json"), nil
}

func userSendsFloorPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "user-sends-"+config.ServerKey(socket)+".floor.json"), nil
}

type userSendFloor struct {
	Any     map[string]int64 `json:"any,omitempty"`
	Picture map[string]int64 `json:"picture,omitempty"`
}

func readUserSendFloor(path string) (userSendFloor, error) {
	f := userSendFloor{Any: map[string]int64{}, Picture: map[string]int64{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if len(data) == 0 {
		return f, nil
	}
	// Try structured format first; fall back to legacy flat map[string]int64 written by an earlier revision.
	var structured struct {
		Any     map[string]int64 `json:"any"`
		Picture map[string]int64 `json:"picture"`
	}
	if err := json.Unmarshal(data, &structured); err == nil && (structured.Any != nil || structured.Picture != nil) {
		if structured.Any != nil {
			f.Any = structured.Any
		}
		if structured.Picture != nil {
			f.Picture = structured.Picture
		}
		return f, nil
	}
	var legacy map[string]int64
	if err := json.Unmarshal(data, &legacy); err != nil {
		return f, fmt.Errorf("user send floor %s: %w", path, err)
	}
	if legacy != nil {
		f.Any = legacy
		// Legacy floor didn't distinguish picture vs text sends; fail closed on picture checks too.
		f.Picture = make(map[string]int64, len(legacy))
		for k, v := range legacy {
			f.Picture[k] = v
		}
	}
	return f, nil
}

func readUserSends(path string) ([]UserSendRecord, error) {
	all := []UserSendRecord{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("user sends %s: %w", path, err)
	}
	// Preserve legacy spent bindings across upgrades: any existing record that already holds ClaimedUUID
	// without ClaimTokens (whether it has legacy ClaimKeys or neither) retains a LegacyHold so a refused
	// duplicate attempt adding and removing its own token can never clear the spent ClaimedUUID.
	for i := range all {
		if all[i].ClaimedUUID != "" && len(all[i].ClaimTokens) == 0 {
			all[i].LegacyHold = true
		}
	}
	return all, nil
}

func newClaimToken() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// BeginUserSend atomically records clientMsgID as queued under flock, returning (existing, false, nil) if already recorded.
// Records created without device/manager-scope provenance stay refused for no-card hand-on.
func BeginUserSend(socket, clientMsgID, conversationID, text, via string, now time.Time) (UserSendRecord, bool, error) {
	return BeginUserSendWithDevice(socket, clientMsgID, conversationID, text, via, PageDevice{}, now)
}

// BeginUserSendWithDevice records clientMsgID together with the paired device provenance verified by /v1/manager/send.
func BeginUserSendWithDevice(socket, clientMsgID, conversationID, text, via string, device PageDevice, now time.Time) (UserSendRecord, bool, error) {
	clientMsgID = strings.TrimSpace(clientMsgID)
	if clientMsgID == "" {
		return UserSendRecord{}, false, errors.New("client_msg_id is required")
	}
	p, err := userSendsPath(socket)
	if err != nil {
		return UserSendRecord{}, false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return UserSendRecord{}, false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return UserSendRecord{}, false, err
	}
	exact := ExactSum(CanonicalUserText(text))
	if i := slices.IndexFunc(all, func(r UserSendRecord) bool { return r.ClientMsgID == clientMsgID }); i >= 0 {
		if all[i].TextSHA256 != "" && all[i].TextSHA256 != exact {
			return UserSendRecord{}, false, ErrUserSendConflict
		}
		return all[i], false, nil
	}
	cutoff := now.Add(-userSendPruneAge).Unix()
	kept := make([]UserSendRecord, 0, len(all)+1)
	var pruned []UserSendRecord
	for _, r := range all {
		if r.At >= cutoff {
			kept = append(kept, r)
		} else {
			pruned = append(pruned, r)
		}
	}
	// Record durable per-conversation floor for every pruned record so expired web sends (including uncertain, picture,
	// or claimed ones) can never fall through to terminal provenance while fresh terminal text and screenshots are not
	// blocked by stale records.
	if len(pruned) > 0 {
		fp, ferr := userSendsFloorPath(socket)
		if ferr != nil {
			return UserSendRecord{}, false, ferr
		}
		floor, ferr := readUserSendFloor(fp)
		if ferr != nil {
			return UserSendRecord{}, false, ferr
		}
		for _, r := range pruned {
			if r.At > floor.Any[r.ConversationID] {
				floor.Any[r.ConversationID] = r.At
			}
			if r.Picture && r.At > floor.Picture[r.ConversationID] {
				floor.Picture[r.ConversationID] = r.At
			}
		}
		if ferr := writeJSON(fp, floor); ferr != nil {
			return UserSendRecord{}, false, ferr
		}
	}
	var beforeOff *int64
	if device.BeforeOffset != nil {
		v := *device.BeforeOffset
		beforeOff = &v
	}
	rec := UserSendRecord{
		ClientMsgID:    clientMsgID,
		ConversationID: conversationID,
		TextSHA256:     exact,
		TextSum:        TextSum(text),
		NormSum:        NormalizeUserText(text),
		Picture:        pictureFile.MatchString(text),
		Via:            via,
		State:          UserSendQueued,
		At:             now.Unix(),
		DeviceID:       strings.TrimSpace(device.ID),
		DeviceLabel:    strings.TrimSpace(device.Label),
		ManagerScope:   device.ManagerScope,
		BeforeOffset:   beforeOff,
	}
	kept = append(kept, rec)
	if err := writeJSON(p, kept); err != nil {
		return UserSendRecord{}, false, err
	}
	return rec, true, nil
}

// FinishUserSend updates the state of a recorded user send (dispatched or uncertain) or deletes it when remove=true.
func FinishUserSend(socket, clientMsgID, state string, remove bool) error {
	p, err := userSendsPath(socket)
	if err != nil {
		return err
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(r UserSendRecord) bool { return r.ClientMsgID == clientMsgID })
	if i < 0 {
		return nil
	}
	if remove {
		all = slices.Delete(all, i, i+1)
	} else {
		all[i].State = state
	}
	return writeJSON(p, all)
}

// IsAppUserSend reports whether text matches a non-terminal app/web composer send in the same conversation so typed
// --go/--command gates require an explicit hand_on card rather than trusting pasted composer prompts.
func IsAppUserSend(socket, conversationID, text string) (bool, error) {
	exact, collapsed, norm := ExactSum(CanonicalUserText(text)), TextSum(text), NormalizeUserText(text)
	return anyUserSend(socket, conversationID, func(r UserSendRecord) bool {
		return r.TextSHA256 == exact || r.TextSum == collapsed || (norm != "" && r.NormSum == norm)
	})
}

// PageMatchInput describes the transcript row being verified against /manager page sends.
type PageMatchInput struct {
	ConversationID  string
	RawText         string
	CleanedText     string
	BaseUUID        string
	MsgAt           time.Time
	HasImage        bool
	Offset          int64             // byte offset of this row in the transcript (-1 if unknown)
	PrevHumanOffset int64             // byte offset of the immediately preceding human row (-1 if none)
	PriorHumans     []HumanRowSummary // earlier human rows in the transcript before Offset
}

// ClaimPageUserSend resolves whether a transcript row originated from an authenticated /manager web composer send and
// returns a unique per-attempt claimToken that owns the reservation.
//
// Fail-closed design:
//   - Earlier human rows (PriorHumans) account for previously delivered non-picture page sends in FIFO order so earlier
//     conversational web messages don't wedge later terminal commands, while also supporting multiple asynchronous web
//     sends that sampled the same BeforeOffset before Claude wrote the first row.
//   - Pass 0: if the row carries an image block/marker and any web picture record exists (same/empty conversation or
//     within the delivery window), refuse immediately so captioned web images never fall through to terminal provenance.
//   - Pass 1: if any record is already bound to BaseUUID, ONLY that record is used (a newer identical send cannot shadow
//     it), and a brand-new unique claimToken is appended to ClaimTokens so a failed duplicate retry can NEVER release a
//     previous caller's binding.
//   - Pass 2: consider EVERY unclaimed, unaccounted web send record that was not submitted strictly after in.Offset
//     (never silently discarding records from a different conversation or with missing BeforeOffset). Any matching or
//     in-window unaccounted web send MUST unambiguously match an eligible exact canonical record or fail closed — it
//     NEVER falls through to terminal provenance.
//   - Pass 3: already-claimed matching records refuse as replay rather than falling through.
//   - Pass 4: only when zero unaccounted web sends and zero matching/replayed records exist does it return (nil, "", nil)
//     for genuine terminal provenance.
func ClaimPageUserSend(socket string, in PageMatchInput) (*UserSendRecord, string, error) {
	p, err := userSendsPath(socket)
	if err != nil {
		return nil, "", err
	}
	lock, err := lockPath(p)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return nil, "", err
	}

	exactCanon := ExactSum(CanonicalUserText(in.RawText))
	collapsedRaw, normRaw := TextSum(in.RawText), NormalizeUserText(in.RawText)
	collapsedClean, normClean := TextSum(in.CleanedText), NormalizeUserText(in.CleanedText)
	maxSkew := int64(PageSendMaxSkew / time.Second)

	// Account for earlier unclaimed non-picture page sends ONLY with positive delivery evidence:
	// - r.BeforeOffset MUST be present and <= row.Offset (an offset-less record NEVER gets accounted away by an
	//   older terminal row that happened to share the same digest, which would let a rewritten web row fall through),
	// - when both timestamps are known, row.At MUST fall in [r.At-60s, r.At+PageSendMaxSkew].
	accounted := make([]bool, len(all))
	for _, row := range in.PriorHumans {
		for i, r := range all {
			if accounted[i] || r.ClaimedUUID != "" || r.Picture {
				continue
			}
			if r.BeforeOffset == nil || *r.BeforeOffset > row.Offset {
				continue
			}
			if !row.At.IsZero() && r.At > 0 {
				diff := row.At.Unix() - r.At
				if diff < -60 || diff > maxSkew {
					continue
				}
			}
			if r.Via != "page" || !r.ManagerScope || strings.TrimSpace(r.DeviceID) == "" {
				continue
			}
			if in.ConversationID == "" || r.ConversationID != in.ConversationID {
				continue
			}
			if r.State != UserSendDispatched && r.State != UserSendQueued {
				continue
			}
			if r.TextSHA256 != "" && r.TextSHA256 == row.TextSHA256 {
				accounted[i] = true
				break
			}
		}
	}

	withinSkew := func(r UserSendRecord) bool {
		if in.MsgAt.IsZero() || r.At <= 0 {
			return true
		}
		diff := in.MsgAt.Unix() - r.At
		return diff >= -60 && diff <= maxSkew
	}
	pruneAgeSec := int64(userSendPruneAge / time.Second)
	isExpiredForMsg := func(r UserSendRecord) bool {
		if in.MsgAt.IsZero() || r.At <= 0 {
			return false
		}
		return in.MsgAt.Unix()-r.At > pruneAgeSec
	}

	// Pass 0: fail closed on captioned or uncaptioned web images when a web picture send exists within the delivery
	// window (and not submitted strictly after in.Offset), without blocking later genuine terminal screenshots.
	if in.HasImage {
		for _, r := range slices.Backward(all) {
			if !r.Picture {
				continue
			}
			if r.BeforeOffset != nil && in.Offset >= 0 && *r.BeforeOffset > in.Offset {
				continue
			}
			if !withinSkew(r) {
				continue
			}
			return nil, "", errors.New("a web image/picture was sent from /manager and stays on a hand-on approval card")
		}
	}

	// Pass 1: strict UUID binding — a transcript UUID already bound to a record never switches to another record,
	// and each attempt gets its own unique claimToken.
	if in.BaseUUID != "" {
		for i := range all {
			if all[i].ClaimedUUID != in.BaseUUID {
				continue
			}
			r := all[i]
			exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
			if why := pageRecordRefusal(r, in, exactMatch, false); why != "" {
				return nil, "", errors.New(why)
			}
			tok, err := newClaimToken()
			if err != nil {
				return nil, "", err
			}
			all[i].ClaimTokens = append(all[i].ClaimTokens, tok)
			if err := writeJSON(p, all); err != nil {
				return nil, "", err
			}
			rec := all[i]
			return &rec, tok, nil
		}
	}

	// Pass 2: evaluate ALL unclaimed, unaccounted web sends that were not submitted strictly after in.Offset.
	// Never discard different-conversation or missing-offset records silently.
	var eligibleOffset, eligibleOther []int
	candidateCount := 0
	looseCandidate := false
	refusal := ""
	for i, r := range all {
		if r.ClaimedUUID != "" || accounted[i] {
			continue
		}
		if r.BeforeOffset != nil && in.Offset >= 0 && *r.BeforeOffset > in.Offset {
			continue
		}
		// Treat records older than userSendPruneAge relative to in.MsgAt as expired (matching pruned-floor semantics)
		// so stale unclaimed web records never block identical fresh terminal text while waiting for another web send
		// to trigger pruning. Also ignore out-of-window records from a different conversation.
		if isExpiredForMsg(r) {
			continue
		}
		inWin := withinSkew(r)
		if !inWin && in.ConversationID != "" && r.ConversationID != "" && r.ConversationID != in.ConversationID {
			continue
		}
		exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
		looseMatch := exactMatch ||
			r.TextSum == collapsedRaw || r.TextSum == collapsedClean ||
			(normRaw != "" && r.NormSum == normRaw) ||
			(normClean != "" && r.NormSum == normClean)
		if !looseMatch && !inWin {
			continue
		}
		candidateCount++
		if looseMatch {
			looseCandidate = true
		}
		if why := pageRecordRefusal(r, in, exactMatch, true); why == "" {
			if r.BeforeOffset != nil && in.Offset >= 0 {
				eligibleOffset = append(eligibleOffset, i)
			} else {
				eligibleOther = append(eligibleOther, i)
			}
		} else if refusal == "" || looseMatch {
			refusal = why
		}
	}
	if len(eligibleOffset) > 0 || len(eligibleOther) > 0 {
		var idx int
		if len(eligibleOffset) > 0 {
			idx = eligibleOffset[0]
		} else {
			idx = eligibleOther[0]
		}
		tok, err := newClaimToken()
		if err != nil {
			return nil, "", err
		}
		all[idx].ClaimedUUID = in.BaseUUID
		all[idx].ClaimTokens = []string{tok}
		if err := writeJSON(p, all); err != nil {
			return nil, "", err
		}
		rec := all[idx]
		return &rec, tok, nil
	}

	// Pass 3: already-claimed matching records refuse as replay within the same conversation and delivery window,
	// without colliding with fresh terminal input from another conversation or a later turn outside the window.
	if !looseCandidate {
		for i := len(all) - 1; i >= 0; i-- {
			r := all[i]
			if r.ClaimedUUID == "" || r.ClaimedUUID == in.BaseUUID {
				continue
			}
			if in.ConversationID != "" && r.ConversationID != "" && r.ConversationID != in.ConversationID {
				continue
			}
			if !withinSkew(r) {
				continue
			}
			exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
			looseMatch := exactMatch ||
				r.TextSum == collapsedRaw || r.TextSum == collapsedClean ||
				(normRaw != "" && r.NormSum == normRaw) ||
				(normClean != "" && r.NormSum == normClean)
			if looseMatch {
				return nil, "", errors.New("this /manager message was already used for a send (replay refused)")
			}
		}
	}
	if candidateCount > 0 {
		if refusal == "" {
			refusal = "an unaccounted /manager page message could not be unambiguously matched to this turn"
		}
		return nil, "", errors.New(refusal)
	}

	// Pass 4 guard: fail closed if web provenance history covering this message's timestamp was ever pruned.
	fp, ferr := userSendsFloorPath(socket)
	if ferr != nil {
		return nil, "", ferr
	}
	floor, ferr := readUserSendFloor(fp)
	if ferr != nil {
		return nil, "", ferr
	}
	for _, key := range []string{in.ConversationID, ""} {
		if fAt, ok := floor.Any[key]; ok && fAt > 0 {
			if in.MsgAt.IsZero() || in.MsgAt.Unix() <= fAt+maxSkew {
				return nil, "", errors.New("web provenance history for this conversation was pruned; cannot verify terminal origin")
			}
		}
	}

	return nil, "", nil
}

func pageRecordRefusal(r UserSendRecord, in PageMatchInput, exactMatch, checkSkew bool) string {
	switch {
	case r.Picture:
		return "this /manager message carries a web image/picture and stays on a hand-on approval card"
	case r.Via != "page":
		return fmt.Sprintf("this web message came via %q, not /manager page", r.Via)
	case !r.ManagerScope || strings.TrimSpace(r.DeviceID) == "":
		return "this /manager message has no paired device with manager scope"
	case in.ConversationID == "" || r.ConversationID != in.ConversationID:
		return "this /manager message is not bound to the current conversation"
	case r.State != UserSendDispatched && r.State != UserSendQueued:
		return fmt.Sprintf("this /manager message delivery state is %q, not dispatched or queued", r.State)
	case r.ClaimedUUID != "" && r.ClaimedUUID != in.BaseUUID:
		return "this /manager message was already used for a send (replay refused)"
	case !exactMatch:
		return "this /manager message text changed or does not match an unaccounted web send"
	}
	if checkSkew && !in.MsgAt.IsZero() && r.At > 0 {
		diff := in.MsgAt.Unix() - r.At
		maxSkew := int64(PageSendMaxSkew / time.Second)
		if diff < -60 || diff > maxSkew {
			return "this /manager message is outside the allowed delivery window"
		}
	}
	return ""
}

// UnclaimPageUserSend releases ONLY this attempt's unique claimToken from clientMsgID when delivery or ClaimGo failed.
// ClaimedUUID is cleared ONLY when claimToken was present and no other callers' tokens remain on the binding, so a
// failed duplicate attempt or failed concurrent batch send can NEVER reopen a spent page authorization.
func UnclaimPageUserSend(socket, clientMsgID, baseUUID, claimToken string) error {
	if strings.TrimSpace(clientMsgID) == "" || strings.TrimSpace(claimToken) == "" {
		return nil
	}
	p, err := userSendsPath(socket)
	if err != nil {
		return err
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(r UserSendRecord) bool {
		return r.ClientMsgID == clientMsgID && r.ClaimedUUID == baseUUID
	})
	if i < 0 {
		return nil
	}
	before := len(all[i].ClaimTokens)
	all[i].ClaimTokens = slices.DeleteFunc(all[i].ClaimTokens, func(t string) bool { return t == claimToken })
	if len(all[i].ClaimTokens) == before {
		return nil
	}
	if len(all[i].ClaimTokens) == 0 && len(all[i].ClaimKeys) == 0 && !all[i].LegacyHold {
		all[i].ClaimedUUID = ""
	}
	return writeJSON(p, all)
}

// CommitSnapshot captures the manager's prompt counter and recorded web sends at verification time so WithCommitOrder
// can serialize card closure against concurrent /manager web submissions and terminal UserPromptSubmit hooks.
type CommitSnapshot struct {
	Prompts      int
	UserSendKeys map[string]bool
}

// CommitBounds identifies the verified transcript row being committed so WithCommitOrder also rejects any newer
// /manager page submission recorded after this row (even if recorded before SnapshotCommitOrder without a transcript row yet).
type CommitBounds struct {
	Offset           int64
	MsgAt            time.Time
	ClaimedPageMsgID string
}

// SnapshotCommitOrder records the current manager prompt count and web sends for convID atomically under the same
// strict lock order (user-sends -> manager.Box) used by WithCommitOrder.
func SnapshotCommitOrder(socket, convID string, mgrBox Box) (CommitSnapshot, error) {
	p, err := userSendsPath(socket)
	if err != nil {
		return CommitSnapshot{}, err
	}
	uLock, err := lockPath(p)
	if err != nil {
		return CommitSnapshot{}, err
	}
	defer func() { _ = uLock.Close() }()
	bLock, err := mgrBox.lock()
	if err != nil {
		return CommitSnapshot{}, err
	}
	defer func() { _ = bLock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return CommitSnapshot{}, err
	}
	st, err := mgrBox.read()
	if err != nil {
		return CommitSnapshot{}, err
	}
	keys := make(map[string]bool, len(all))
	for _, r := range all {
		if convID == "" || r.ConversationID == "" || r.ConversationID == convID {
			keys[r.ClientMsgID] = true
		}
	}
	return CommitSnapshot{Prompts: st.Prompts, UserSendKeys: keys}, nil
}

// WithCommitOrder holds both the user-sends lock and manager inbox lock (in strict order: user-sends -> manager.Box)
// across fn (which acquires the todo list lock and commits atomically), serializing card closure against concurrent
// /manager page submissions and terminal UserPromptSubmit hooks. verifyNoNewerInput re-reads both locked files to
// confirm no newer user input arrived after snap or after bounds.
func WithCommitOrder(socket, convID string, mgrBox Box, snap CommitSnapshot, bounds CommitBounds, fn func(verifyNoNewerInput func() error) error) error {
	p, err := userSendsPath(socket)
	if err != nil {
		return err
	}
	uLock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = uLock.Close() }()
	bLock, err := mgrBox.lock()
	if err != nil {
		return err
	}
	defer func() { _ = bLock.Close() }()

	verifyNoNewerInput := func() error {
		all, err := readUserSends(p)
		if err != nil {
			return err
		}
		for _, r := range all {
			if convID != "" && r.ConversationID != "" && r.ConversationID != convID {
				continue
			}
			if !snap.UserSendKeys[r.ClientMsgID] {
				return errors.New("--chat: a newer /manager page message arrived before closing the card: the card stays open")
			}
			if bounds.ClaimedPageMsgID != "" && r.ClientMsgID == bounds.ClaimedPageMsgID {
				continue
			}
			if r.BeforeOffset != nil && bounds.Offset >= 0 && *r.BeforeOffset > bounds.Offset {
				return errors.New("--chat: a newer /manager page message was recorded after this turn before closing the card: the card stays open")
			}
			if r.ClaimedUUID == "" && !bounds.MsgAt.IsZero() && r.At > bounds.MsgAt.Unix() {
				return errors.New("--chat: a newer /manager page message was submitted after this turn before closing the card: the card stays open")
			}
		}
		st, err := mgrBox.read()
		if err != nil {
			return err
		}
		if st.Prompts != snap.Prompts {
			return errors.New("--chat: a newer user prompt arrived before closing the card: the card stays open")
		}
		return nil
	}
	return fn(verifyNoNewerInput)
}

// sentPicture reports whether a web composer picture send in conversationID could have produced a picture-only message
// at msgAt/msgOffset (consulting both active records within PageSendMaxSkew and the durable pruned picture floor).
// Missing timestamps fail closed; fresh terminal screenshots outside the delivery window of older picture sends pass.
func sentPictureAt(socket, conversationID string, msgAt time.Time, msgOffset int64) (bool, error) {
	p, err := userSendsPath(socket)
	if err != nil {
		return false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return false, err
	}
	maxSkew := int64(PageSendMaxSkew / time.Second)
	for _, r := range slices.Backward(all) {
		if !r.Picture {
			continue
		}
		if conversationID != "" && r.ConversationID != "" && r.ConversationID != conversationID {
			continue
		}
		if r.BeforeOffset != nil && msgOffset >= 0 && *r.BeforeOffset > msgOffset {
			continue
		}
		if !msgAt.IsZero() && r.At > 0 {
			diff := msgAt.Unix() - r.At
			if diff >= -60 && diff <= maxSkew {
				return true, nil
			}
			continue
		}
		// Unknown timestamp: fail closed.
		return true, nil
	}
	fp, err := userSendsFloorPath(socket)
	if err != nil {
		return false, err
	}
	floor, err := readUserSendFloor(fp)
	if err != nil {
		return false, err
	}
	for _, key := range []string{conversationID, ""} {
		if pAt, ok := floor.Picture[key]; ok && pAt > 0 {
			if msgAt.IsZero() || msgAt.Unix() <= pAt+maxSkew {
				return true, nil
			}
		}
	}
	return false, nil
}

// sentPicture reports a web composer picture send in conversationID when the screenshot row has no timestamp.
func sentPicture(socket, conversationID string) (bool, error) {
	return sentPictureAt(socket, conversationID, time.Time{}, -1)
}

func anyUserSend(socket, conversationID string, match func(UserSendRecord) bool) (bool, error) {
	p, err := userSendsPath(socket)
	if err != nil {
		return false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return false, err
	}
	for _, r := range slices.Backward(all) {
		if conversationID != "" && r.ConversationID != "" && r.ConversationID != conversationID {
			continue
		}
		if match(r) {
			return true, nil
		}
	}
	return false, nil
}
