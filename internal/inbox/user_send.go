package inbox

import (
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
	ClaimKeys      []string `json:"claim_keys,omitempty"`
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
	return all, nil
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
	for _, r := range all {
		if r.At >= cutoff {
			kept = append(kept, r)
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
	ClaimKey        string // BaseUUID for --go, BaseUUID+" "+boss for --command
	MsgAt           time.Time
	HasImage        bool
	Offset          int64 // byte offset of this row in the transcript (-1 if unknown)
	PrevHumanOffset int64 // byte offset of the immediately preceding human row (-1 if none)
}

// ClaimPageUserSend resolves whether a transcript row originated from an authenticated /manager web composer send.
//
// Fail-closed design:
//  0. If the transcript row carries an image block/marker and any web picture send exists in this conversation (or with
//     missing conversation ID), refuse immediately so captioned web images never fall through to terminal provenance.
//  1. If a record is already bound to BaseUUID, ONLY that record is used (a newer identical send cannot shadow it),
//     and ClaimKey is added to its ClaimKeys slice.
//  2. If any page record has BeforeOffset strictly between PrevHumanOffset and Offset (bound independently of text),
//     the row MUST match an eligible exact canonical digest among those records or fail closed (never falls through).
//  3. Otherwise, any digest-matching record in this conversation (or with missing conversation ID) must pass all checks
//     (exact canonical digest, via=="page", !Picture, ManagerScope && DeviceID != "", conversation match, dispatched|queued,
//     within PageSendMaxSkew, unclaimed) or fail closed — stale/changed/unscoped/replayed page records never fall through.
func ClaimPageUserSend(socket string, in PageMatchInput) (*UserSendRecord, error) {
	p, err := userSendsPath(socket)
	if err != nil {
		return nil, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return nil, err
	}

	exactCanon := ExactSum(CanonicalUserText(in.RawText))
	collapsedRaw, normRaw := TextSum(in.RawText), NormalizeUserText(in.RawText)
	collapsedClean, normClean := TextSum(in.CleanedText), NormalizeUserText(in.CleanedText)
	claimKey := in.ClaimKey
	if claimKey == "" {
		claimKey = in.BaseUUID
	}

	// Pass 0: fail closed on captioned or uncaptioned web images in the same conversation (or unbound conversation).
	if in.HasImage {
		for _, r := range slices.Backward(all) {
			if !r.Picture {
				continue
			}
			if in.ConversationID == "" || r.ConversationID == "" || r.ConversationID == in.ConversationID {
				return nil, errors.New("a web image/picture was sent from /manager in this conversation and stays on a hand-on approval card")
			}
		}
	}

	// Pass 1: strict UUID binding — a transcript UUID already bound to a record never switches to another record.
	if in.BaseUUID != "" {
		for i := range all {
			if all[i].ClaimedUUID != in.BaseUUID {
				continue
			}
			r := all[i]
			exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
			if why := pageRecordRefusal(r, in, exactMatch, false); why != "" {
				return nil, errors.New(why)
			}
			if !slices.Contains(all[i].ClaimKeys, claimKey) {
				all[i].ClaimKeys = append(all[i].ClaimKeys, claimKey)
				if err := writeJSON(p, all); err != nil {
					return nil, err
				}
			}
			rec := all[i]
			return &rec, nil
		}
	}

	// Pass 2: offset-bound page sends (independent of text) — records dispatched after the previous human turn and at/before
	// this transcript row bind directly to this row and never fall through to terminal provenance.
	if in.Offset >= 0 {
		var boundIdx []int
		for i := range all {
			r := all[i]
			if r.BeforeOffset == nil {
				continue
			}
			if in.ConversationID != "" && r.ConversationID != "" && r.ConversationID != in.ConversationID {
				continue
			}
			if *r.BeforeOffset > in.PrevHumanOffset && *r.BeforeOffset <= in.Offset {
				boundIdx = append(boundIdx, i)
			}
		}
		if len(boundIdx) > 0 {
			var eligible []int
			refusal := ""
			for _, i := range boundIdx {
				r := all[i]
				exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
				if why := pageRecordRefusal(r, in, exactMatch, true); why == "" {
					eligible = append(eligible, i)
				} else if refusal == "" {
					refusal = why
				}
			}
			if len(eligible) == 0 {
				if refusal == "" {
					refusal = "this /manager page message could not be verified"
				}
				return nil, errors.New(refusal)
			}
			// Pick the earliest unclaimed offset-bound record matching this exact text (FIFO order for queued sends).
			idx := eligible[0]
			all[idx].ClaimedUUID = in.BaseUUID
			all[idx].ClaimKeys = []string{claimKey}
			if err := writeJSON(p, all); err != nil {
				return nil, err
			}
			rec := all[idx]
			return &rec, nil
		}
	}

	// Pass 3: digest-matched records (legacy records without BeforeOffset, or replay/stale/unscoped protection).
	// Never falls through to terminal provenance when a matching page record exists in this conversation.
	refusal := ""
	for i := len(all) - 1; i >= 0; i-- {
		r := all[i]
		if in.ConversationID != "" && r.ConversationID != "" && r.ConversationID != in.ConversationID {
			continue
		}
		exactMatch := r.TextSHA256 != "" && r.TextSHA256 == exactCanon
		looseMatch := exactMatch ||
			r.TextSum == collapsedRaw || r.TextSum == collapsedClean ||
			(normRaw != "" && r.NormSum == normRaw) ||
			(normClean != "" && r.NormSum == normClean)
		if !looseMatch {
			continue
		}
		// If this record has a BeforeOffset strictly at or before PrevHumanOffset, it belonged to an earlier turn:
		// never authorize a later turn with it — refuse as replay/stale instead of falling through.
		if r.BeforeOffset != nil && in.Offset >= 0 && *r.BeforeOffset <= in.PrevHumanOffset {
			if refusal == "" {
				if r.ClaimedUUID != "" {
					refusal = "this /manager message was already used for a send (replay refused)"
				} else {
					refusal = "this /manager message belonged to an earlier turn (replay refused)"
				}
			}
			continue
		}
		if why := pageRecordRefusal(r, in, exactMatch, true); why == "" {
			all[i].ClaimedUUID = in.BaseUUID
			all[i].ClaimKeys = []string{claimKey}
			if err := writeJSON(p, all); err != nil {
				return nil, err
			}
			rec := all[i]
			return &rec, nil
		} else if refusal == "" {
			refusal = why
		}
	}
	if refusal != "" {
		return nil, errors.New(refusal)
	}
	return nil, nil
}

func pageRecordRefusal(r UserSendRecord, in PageMatchInput, exactMatch, checkSkew bool) string {
	switch {
	case !exactMatch:
		return "this /manager message text changed since it was sent"
	case r.Via != "page":
		return fmt.Sprintf("this web message came via %q, not /manager page", r.Via)
	case r.Picture:
		return "this /manager message carries a web image/picture and stays on a hand-on approval card"
	case !r.ManagerScope || strings.TrimSpace(r.DeviceID) == "":
		return "this /manager message has no paired device with manager scope"
	case in.ConversationID == "" || r.ConversationID != in.ConversationID:
		return "this /manager message is not bound to the current conversation"
	case r.State != UserSendDispatched && r.State != UserSendQueued:
		return fmt.Sprintf("this /manager message delivery state is %q, not dispatched or queued", r.State)
	case r.ClaimedUUID != "" && r.ClaimedUUID != in.BaseUUID:
		return "this /manager message was already used for a send (replay refused)"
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

// UnclaimPageUserSend removes claimKey from clientMsgID when delivery failed before reaching its boss.
// ClaimedUUID is cleared ONLY when no other in-flight or completed claim keys remain on the binding (so a failed
// concurrent batch send never reopens a page authorization already used by another boss).
func UnclaimPageUserSend(socket, clientMsgID, baseUUID, claimKey string) error {
	if strings.TrimSpace(clientMsgID) == "" {
		return nil
	}
	if claimKey == "" {
		claimKey = baseUUID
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
	all[i].ClaimKeys = slices.DeleteFunc(all[i].ClaimKeys, func(k string) bool { return k == claimKey })
	if len(all[i].ClaimKeys) == 0 {
		all[i].ClaimedUUID = ""
	}
	return writeJSON(p, all)
}

// sentPicture reports a web composer send in the conversation that may have become a picture-only message.
func sentPicture(socket, conversationID string) (bool, error) {
	return anyUserSend(socket, conversationID, func(r UserSendRecord) bool { return r.Picture })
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
