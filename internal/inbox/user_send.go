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
	"slices"
	"strings"
	"time"
	"unicode"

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
	ClientMsgID     string   `json:"client_msg_id"`
	ConversationID  string   `json:"conversation_id,omitempty"`
	TextSHA256      string   `json:"text_sha256"`
	DeliveredSHA256 string   `json:"delivered_sha256,omitempty"` // canonical SHA-256 of delivered prompt when image paths were appended
	TextSum         string   `json:"text_sum"`
	NormSum         string   `json:"norm_sum,omitempty"`
	ImageHashes     []string `json:"image_hashes,omitempty"` // ordered SHA-256 hex digests of uploaded image bytes
	Picture         bool     `json:"picture,omitempty"`      // carries uploaded picture(s) or image file path(s); always keeps approval card (#652/#765)
	Via             string   `json:"via"`
	State           string   `json:"state"`
	At              int64    `json:"at"`
	DeviceID        string   `json:"device_id,omitempty"`
	DeviceLabel     string   `json:"device_label,omitempty"`
	ManagerScope    bool     `json:"manager_scope,omitempty"`
	BeforeOffset    *int64   `json:"before_offset,omitempty"`
	ClaimedUUID     string   `json:"claimed_uuid,omitempty"`
	ClaimKeys       []string `json:"claim_keys,omitempty"`   // legacy pre-token holds preserved across upgrades
	ClaimTokens     []string `json:"claim_tokens,omitempty"` // unique per-attempt reservation tokens owning ClaimedUUID
	LegacyHold      bool     `json:"legacy_hold,omitempty"`  // true when ClaimedUUID originated before ClaimTokens existed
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

// containsImagePath reports whether text actually parses as containing local image file path(s)
// (absolute, ~/, ./, ../, or file://, including quoted and multi-path forms), ignoring incidental prose
// like "Is report.png ready?" or HTTP(S) URLs.
func containsImagePath(text string) bool {
	for _, tok := range splitPathTokens(text) {
		if isImageFilePath(tok) {
			return true
		}
	}
	return false
}

func splitPathTokens(s string) []string {
	var tokens []string
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		// Skip leading unquoted grouping punctuation so ('/tmp/a.png') still extracts '/tmp/a.png'.
		for i < n && (s[i] == '(' || s[i] == '[' || s[i] == '<') {
			i++
		}
		if i >= n {
			break
		}
		if s[i] == '\'' || s[i] == '"' {
			q := s[i]
			// Only enter quoted mode when a matching closing quote exists on the same line.
			closeIdx := findClosingQuote(s, i+1, q)
			if closeIdx > i {
				tokens = append(tokens, s[i+1:closeIdx])
				i = closeIdx + 1
				continue
			}
		}
		var b strings.Builder
		for i < n {
			ch := s[i]
			if ch == '\\' && i+1 < n && (s[i+1] == ' ' || s[i+1] == '\t') {
				b.WriteByte(s[i+1])
				i += 2
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
				break
			}
			b.WriteByte(ch)
			i++
		}
		tok := strings.TrimRightFunc(b.String(), func(r rune) bool {
			return strings.ContainsRune(".,;:!?)]>", r) || unicode.IsSpace(r)
		})
		if tok != "" {
			tokens = append(tokens, tok)
		}
	}
	return tokens
}

func findClosingQuote(s string, start int, q byte) int {
	for i := start; i < len(s); i++ {
		if s[i] == '\n' || s[i] == '\r' {
			return -1
		}
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == q {
			i++
			continue
		}
		if s[i] == q {
			return i
		}
	}
	return -1
}

var imageFileExts = []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp"}

func isImageFilePath(tok string) bool {
	if tok == "" {
		return false
	}
	low := strings.ToLower(tok)
	var rest string
	switch {
	case strings.HasPrefix(low, "file://"):
		rest = tok[len("file://"):]
	case strings.HasPrefix(tok, "/"):
		rest = tok[1:]
	case strings.HasPrefix(tok, "~/"):
		rest = tok[2:]
	case strings.HasPrefix(tok, "./"):
		rest = tok[2:]
	case strings.HasPrefix(tok, "../"):
		rest = tok[3:]
	default:
		return false
	}
	if rest == "" {
		return false
	}
	lowRest := strings.ToLower(rest)
	for _, ext := range imageFileExts {
		if strings.HasSuffix(lowRest, ext) {
			base := rest[:len(rest)-len(ext)]
			if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
				base = base[idx+1:]
			}
			return len(base) > 0
		}
	}
	return false
}

func userSendsPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "user-sends-"+config.ServerKey(socket)+".json"), nil
}

func webPictureConvsPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "web-picture-convs-"+config.ServerKey(socket)+".json"), nil
}

func readWebPictureConvs(path string) (map[string]int64, error) {
	convs := map[string]int64{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return convs, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &convs); err != nil {
		return nil, fmt.Errorf("web picture convs %s: %w", path, err)
	}
	if convs == nil {
		convs = map[string]int64{}
	}
	return convs, nil
}

func hasWebPictureConv(convs map[string]int64, conversationID string) bool {
	if len(convs) == 0 {
		return false
	}
	if conversationID == "" {
		return true
	}
	return convs[conversationID] > 0 || convs[""] > 0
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
	return BeginUserSendFull(socket, clientMsgID, conversationID, text, text, nil, via, device, now)
}

// BeginUserSendFull records clientMsgID together with optional uploaded image digests and delivered prompt text.
// Any message carrying uploaded image(s) or parsed image file path(s) is marked Picture=true so it always keeps the approval card.
func BeginUserSendFull(socket, clientMsgID, conversationID, text, deliveredText string, imageHashes []string, via string, device PageDevice, now time.Time) (UserSendRecord, bool, error) {
	clientMsgID = strings.TrimSpace(clientMsgID)
	if clientMsgID == "" {
		return UserSendRecord{}, false, errors.New("client_msg_id is required")
	}
	p, err := userSendsPath(socket)
	if err != nil {
		return UserSendRecord{}, false, err
	}
	convPath, err := webPictureConvsPath(socket)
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
	var normHashes []string
	if len(imageHashes) > 0 {
		normHashes = slices.Clone(imageHashes)
	}
	if i := slices.IndexFunc(all, func(r UserSendRecord) bool { return r.ClientMsgID == clientMsgID }); i >= 0 {
		if (all[i].TextSHA256 != "" && all[i].TextSHA256 != exact) || !slices.Equal(all[i].ImageHashes, normHashes) {
			return UserSendRecord{}, false, ErrUserSendConflict
		}
		return all[i], false, nil
	}
	cutoff := now.Add(-userSendPruneAge).Unix()
	kept := make([]UserSendRecord, 0, len(all)+1)
	var prunedPicConvs map[string]int64
	for _, r := range all {
		if r.At >= cutoff {
			kept = append(kept, r)
		} else if r.Picture {
			// Retain conversation-level web-picture provenance independently of the 7-day send-record prune
			// so a rejected later send can never erase an older web picture's mark (review-645 finding 1).
			if prunedPicConvs == nil {
				prunedPicConvs = map[string]int64{}
			}
			at := r.At
			if at <= 0 {
				at = now.Unix()
			}
			if prev := prunedPicConvs[r.ConversationID]; at > prev {
				prunedPicConvs[r.ConversationID] = at
			}
		}
	}
	if len(prunedPicConvs) > 0 {
		convs, cerr := readWebPictureConvs(convPath)
		if cerr != nil {
			return UserSendRecord{}, false, cerr
		}
		changed := false
		for cid, at := range prunedPicConvs {
			if at > convs[cid] {
				convs[cid] = at
				changed = true
			}
		}
		if changed {
			if err := writeJSON(convPath, convs); err != nil {
				return UserSendRecord{}, false, err
			}
		}
	}
	var beforeOff *int64
	if device.BeforeOffset != nil {
		v := *device.BeforeOffset
		beforeOff = &v
	}
	var textSum, normSum, deliveredSHA string
	if strings.TrimSpace(text) != "" {
		textSum = TextSum(text)
		normSum = NormalizeUserText(text)
	}
	if deliveredText != "" && CanonicalUserText(deliveredText) != CanonicalUserText(text) {
		deliveredSHA = ExactSum(CanonicalUserText(deliveredText))
	}
	rec := UserSendRecord{
		ClientMsgID:     clientMsgID,
		ConversationID:  conversationID,
		TextSHA256:      exact,
		DeliveredSHA256: deliveredSHA,
		TextSum:         textSum,
		NormSum:         normSum,
		ImageHashes:     normHashes,
		Picture:         len(normHashes) > 0 || containsImagePath(text),
		Via:             via,
		State:           UserSendQueued,
		At:              now.Unix(),
		DeviceID:        strings.TrimSpace(device.ID),
		DeviceLabel:     strings.TrimSpace(device.Label),
		ManagerScope:    device.ManagerScope,
		BeforeOffset:    beforeOff,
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
	convPath, err := webPictureConvsPath(socket)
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
		if all[i].Picture {
			convs, cerr := readWebPictureConvs(convPath)
			if cerr != nil {
				return cerr
			}
			at := all[i].At
			if at <= 0 {
				at = time.Now().Unix()
			}
			if at > convs[all[i].ConversationID] {
				convs[all[i].ConversationID] = at
				if err := writeJSON(convPath, convs); err != nil {
					return err
				}
			}
		}
	}
	return writeJSON(p, all)
}

// IsAppUserSend reports whether text matches a non-terminal app/web composer send in the same conversation so typed
// --go/--command gates require an explicit hand_on card rather than trusting pasted composer prompts.
func IsAppUserSend(socket, conversationID, text string) (bool, error) {
	exact, collapsed, norm := ExactSum(CanonicalUserText(text)), TextSum(text), NormalizeUserText(text)
	return anyUserSend(socket, conversationID, func(r UserSendRecord) bool {
		return (r.TextSHA256 != "" && r.TextSHA256 == exact) ||
			(r.DeliveredSHA256 != "" && r.DeliveredSHA256 == exact) ||
			(r.TextSum != "" && r.TextSum == collapsed) ||
			(r.NormSum != "" && norm != "" && r.NormSum == norm)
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
	convPath, err := webPictureConvsPath(socket)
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
	convs, err := readWebPictureConvs(convPath)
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

	// Pass 0: fail closed on captioned or uncaptioned web images when any web picture send exists in this conversation
	// (including durable conversation tombstones past 7 days), with missing conversation, or within the delivery window.
	if in.HasImage {
		if hasWebPictureConv(convs, in.ConversationID) {
			return nil, "", errors.New("a web image/picture was sent from /manager and stays on a hand-on approval card")
		}
		for _, r := range slices.Backward(all) {
			if !r.Picture {
				continue
			}
			if in.ConversationID == "" || r.ConversationID == "" || r.ConversationID == in.ConversationID || withinSkew(r) {
				return nil, "", errors.New("a web image/picture was sent from /manager and stays on a hand-on approval card")
			}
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
		exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
		looseMatch := exactMatch ||
			(r.DeliveredSHA256 != "" && r.DeliveredSHA256 == exactCanon) ||
			(r.TextSum != "" && (r.TextSum == collapsedRaw || r.TextSum == collapsedClean)) ||
			(r.NormSum != "" && ((normRaw != "" && r.NormSum == normRaw) || (normClean != "" && r.NormSum == normClean)))
		inWin := withinSkew(r)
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

	// Pass 3: already-claimed matching records refuse as replay (prefer this specific message when no unclaimed record
	// matched the digest, while still failing closed on any unaccounted candidate below).
	if !looseCandidate {
		for i := len(all) - 1; i >= 0; i-- {
			r := all[i]
			if r.ClaimedUUID == "" || r.ClaimedUUID == in.BaseUUID {
				continue
			}
			exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
			looseMatch := exactMatch ||
				(r.DeliveredSHA256 != "" && r.DeliveredSHA256 == exactCanon) ||
				(r.TextSum != "" && (r.TextSum == collapsedRaw || r.TextSum == collapsedClean)) ||
				(r.NormSum != "" && ((normRaw != "" && r.NormSum == normRaw) || (normClean != "" && r.NormSum == normClean)))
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

// sentPicture reports a web composer send in the conversation that may have become a picture-only message,
// checking both durable per-conversation tombstones (surviving the 7-day retry-log prune) and active send records.
func sentPicture(socket, conversationID string) (bool, error) {
	p, err := userSendsPath(socket)
	if err != nil {
		return false, err
	}
	convPath, err := webPictureConvsPath(socket)
	if err != nil {
		return false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	convs, err := readWebPictureConvs(convPath)
	if err != nil {
		return false, err
	}
	if hasWebPictureConv(convs, conversationID) {
		return true, nil
	}
	all, err := readUserSends(p)
	if err != nil {
		return false, err
	}
	for _, r := range slices.Backward(all) {
		if conversationID != "" && r.ConversationID != "" && r.ConversationID != conversationID {
			continue
		}
		if r.Picture {
			return true, nil
		}
	}
	return false, nil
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
