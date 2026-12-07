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

// UserSendRecord records an authenticated message submitted from the Manager web/app composer.
type UserSendRecord struct {
	ClientMsgID    string `json:"client_msg_id"`
	ConversationID string `json:"conversation_id,omitempty"`
	TextSHA256     string `json:"text_sha256"`
	TextSum        string `json:"text_sum"`
	NormSum        string `json:"norm_sum,omitempty"`
	Picture        bool   `json:"picture,omitempty"` // it names a picture file
	Via            string `json:"via"`
	State          string `json:"state"`
	At             int64  `json:"at"`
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
func BeginUserSend(socket, clientMsgID, conversationID, text, via string, now time.Time) (UserSendRecord, bool, error) {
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

// sentPicture reports a web composer send in the conversation that may have become a picture-only message.
func sentPicture(socket, conversationID string) (bool, error) {
	cutoff := time.Now().Add(-userSendPruneAge).Unix()
	return anyUserSend(socket, conversationID, func(r UserSendRecord) bool { return r.Picture && r.At >= cutoff })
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
