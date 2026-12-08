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

// PageSendMaxSkew bounds how old a /manager page send record may be relative to the transcript row claiming it,
// preventing stale records from authorizing later replays or blocking fresh terminal messages with the same words.
const PageSendMaxSkew = 30 * time.Minute

// PageDevice identifies the paired device that authenticated a /manager page send.
type PageDevice struct {
	ID           string
	Label        string
	ManagerScope bool
}

// UserSendRecord records an authenticated message submitted from the Manager web/app composer.
type UserSendRecord struct {
	ClientMsgID    string `json:"client_msg_id"`
	ConversationID string `json:"conversation_id,omitempty"`
	TextSHA256     string `json:"text_sha256"`
	TextSum        string `json:"text_sum"`
	NormSum        string `json:"norm_sum,omitempty"`
	Picture        bool   `json:"picture,omitempty"` // it names a picture file (stays on approval card per #652)
	Via            string `json:"via"`
	State          string `json:"state"`
	At             int64  `json:"at"`
	DeviceID       string `json:"device_id,omitempty"`
	DeviceLabel    string `json:"device_label,omitempty"`
	ManagerScope   bool   `json:"manager_scope,omitempty"`
	ClaimedUUID    string `json:"claimed_uuid,omitempty"`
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
	exact := ExactSum(text)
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
	exact, collapsed, norm := ExactSum(text), TextSum(text), NormalizeUserText(text)
	return anyUserSend(socket, conversationID, func(r UserSendRecord) bool {
		return r.TextSHA256 == exact || r.TextSum == collapsed || (norm != "" && r.NormSum == norm)
	})
}

// ClaimPageUserSend resolves whether a transcript row (rawText, cleanedText, msgUUID, msgAt) originated from an
// authenticated /manager web composer send in conversationID.
//   - No matching record in conversationID within PageSendMaxSkew: returns (nil, false, nil) so the gate treats it as terminal-typed.
//   - Authenticated, exact-matching, non-picture, dispatched/queued page record (unclaimed or already bound to msgUUID):
//     atomically binds ClaimedUUID = msgUUID and returns (rec, claimedNow, nil), where claimedNow is true iff this call
//     transitioned ClaimedUUID from "" to msgUUID (so a failed delivery can unclaim it safely without disturbing multi-boss --command).
//   - Otherwise (missing manager scope or device ID, web image/picture send per #652, uncertain delivery, changed text,
//     conversation mismatch, or replay on a different transcript UUID): returns a descriptive refusal error.
func ClaimPageUserSend(socket, conversationID, rawText, cleanedText, msgUUID string, msgAt time.Time) (*UserSendRecord, bool, error) {
	p, err := userSendsPath(socket)
	if err != nil {
		return nil, false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readUserSends(p)
	if err != nil {
		return nil, false, err
	}
	exactRaw := ExactSum(rawText)
	exactTrim := ExactSum(strings.TrimRight(rawText, "\r\n"))
	collapsedRaw, normRaw := TextSum(rawText), NormalizeUserText(rawText)
	collapsedClean, normClean := TextSum(cleanedText), NormalizeUserText(cleanedText)
	maxSkew := int64(PageSendMaxSkew / time.Second)

	refusal := ""
	for i := len(all) - 1; i >= 0; i-- {
		r := all[i]
		if conversationID != "" && r.ConversationID != "" && r.ConversationID != conversationID {
			continue
		}
		if !msgAt.IsZero() && r.At > 0 {
			diff := msgAt.Unix() - r.At
			if diff < -60 || diff > maxSkew {
				continue
			}
		}
		exactMatch := r.TextSHA256 != "" && (r.TextSHA256 == exactRaw || r.TextSHA256 == exactTrim)
		looseMatch := exactMatch ||
			r.TextSum == collapsedRaw || r.TextSum == collapsedClean ||
			(normRaw != "" && r.NormSum == normRaw) ||
			(normClean != "" && r.NormSum == normClean)
		if !looseMatch {
			continue
		}
		why := pageRecordRefusal(r, conversationID, msgUUID, exactMatch)
		if why == "" {
			claimedNow := false
			if r.ClaimedUUID == "" {
				all[i].ClaimedUUID = msgUUID
				if err := writeJSON(p, all); err != nil {
					return nil, false, err
				}
				claimedNow = true
			}
			rec := all[i]
			return &rec, claimedNow, nil
		}
		if refusal == "" {
			refusal = why
		}
	}
	if refusal != "" {
		return nil, false, errors.New(refusal)
	}
	return nil, false, nil
}

func pageRecordRefusal(r UserSendRecord, conversationID, msgUUID string, exactMatch bool) string {
	switch {
	case !exactMatch:
		return "this /manager message text changed since it was sent"
	case r.Via != "page":
		return fmt.Sprintf("this web message came via %q, not /manager page", r.Via)
	case r.Picture:
		return "this /manager message carries a web image/picture and stays on a hand-on approval card"
	case !r.ManagerScope || strings.TrimSpace(r.DeviceID) == "":
		return "this /manager message has no paired device with manager scope"
	case conversationID == "" || r.ConversationID != conversationID:
		return "this /manager message is not bound to the current conversation"
	case r.State != UserSendDispatched && r.State != UserSendQueued:
		return fmt.Sprintf("this /manager message delivery state is %q, not dispatched or queued", r.State)
	case r.ClaimedUUID != "" && r.ClaimedUUID != msgUUID:
		return "this /manager message was already used for a send (replay refused)"
	}
	return ""
}

// UnclaimPageUserSend releases ClaimedUUID on clientMsgID when delivery failed before reaching the boss.
func UnclaimPageUserSend(socket, clientMsgID, msgUUID string) error {
	if strings.TrimSpace(clientMsgID) == "" {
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
		return r.ClientMsgID == clientMsgID && r.ClaimedUUID == msgUUID
	})
	if i < 0 {
		return nil
	}
	all[i].ClaimedUUID = ""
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
