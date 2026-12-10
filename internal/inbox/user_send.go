package inbox

import (
	"crypto/rand"
	"crypto/subtle"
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
	ID           string `json:"id,omitempty"`
	Label        string `json:"label,omitempty"`
	ManagerScope bool   `json:"manager_scope,omitempty"`
	BeforeOffset *int64 `json:"before_offset,omitempty"`
	PageNonce    string `json:"page_nonce,omitempty"`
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
	PageNonce       string   `json:"page_nonce,omitempty"` // per-delivery correlation nonce for agy turns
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

// canonicalTextWithoutImages strips inline image markers ([Image #N], [image]) and parsed local image file paths
// before canonicalizing user text so authenticated /manager text+image sends can still match when Claude or agy
// rewrites appended image paths into markers or media attachments.
func canonicalTextWithoutImages(s string) string {
	cleaned := imageMarker.ReplaceAllString(s, "")
	cleaned = strings.ReplaceAll(cleaned, "[image]", "")
	cleaned = RedactImagePaths(cleaned, "")
	return strings.Trim(CanonicalUserText(cleaned), " \t\n")
}

func pageRecordHasUserText(r UserSendRecord) bool {
	return r.TextSum != "" && r.TextSHA256 != "" && r.TextSHA256 != ExactSum("")
}

func pageRecordExactMatch(r UserSendRecord, in PageMatchInput, exactCanon, exactStripped string) bool {
	if !r.Picture {
		return r.TextSHA256 != "" && r.TextSHA256 == exactCanon
	}
	if !in.AllowPageTextWithImage || !pageRecordHasUserText(r) {
		return false
	}
	if r.TextSHA256 != "" && r.TextSHA256 == exactCanon {
		return true
	}
	if r.DeliveredSHA256 != "" && r.DeliveredSHA256 == exactCanon {
		return true
	}
	return exactStripped != "" && exactStripped != ExactSum("") && r.TextSHA256 != "" && r.TextSHA256 == exactStripped
}

// NormalizeUserText strips pasted-content and image placeholders before hashing, matching typedgo normalization.
func NormalizeUserText(s string) string {
	cleaned := imageMarker.ReplaceAllString(pasted.ReplaceAllString(s, " "), " ")
	return TextSum(cleaned)
}

type pathSpan struct {
	start int
	end   int
	value string
}

// ContainsImagePath reports whether text actually parses as containing local image file path(s)
// (absolute, ~/, ./, ../, or file://, including quoted and multi-path forms), ignoring incidental prose
// like "Is report.png ready?" or HTTP(S) URLs.
func ContainsImagePath(text string) bool {
	for _, sp := range splitPathSpans(text) {
		if isImageFilePath(sp.value) {
			return true
		}
	}
	return false
}

// RedactImagePaths replaces every parsed local image file path token in text with replacement,
// preserving surrounding punctuation and ordinary prose such as "Is report.png ready?".
func RedactImagePaths(text, replacement string) string {
	spans := splitPathSpans(text)
	var b strings.Builder
	last := 0
	changed := false
	for _, sp := range spans {
		if !isImageFilePath(sp.value) {
			continue
		}
		if !changed {
			b.Grow(len(text))
			changed = true
		}
		b.WriteString(text[last:sp.start])
		b.WriteString(replacement)
		last = sp.end
	}
	if !changed {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

func splitPathSpans(s string) []pathSpan {
	var spans []pathSpan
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
				spans = append(spans, pathSpan{start: i, end: closeIdx + 1, value: s[i+1 : closeIdx]})
				i = closeIdx + 1
				continue
			}
		}
		tokStart := i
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
		rawEnd := i
		// Trim trailing punctuation from both the span end and the parsed value so surrounding punctuation stays intact on redaction.
		for rawEnd > tokStart {
			r := rune(s[rawEnd-1])
			if strings.ContainsRune(".,;:!?)]>", r) || unicode.IsSpace(r) {
				rawEnd--
			} else {
				break
			}
		}
		tok := strings.TrimRightFunc(b.String(), func(r rune) bool {
			return strings.ContainsRune(".,;:!?)]>", r) || unicode.IsSpace(r)
		})
		if tok != "" && rawEnd > tokStart {
			spans = append(spans, pathSpan{start: tokStart, end: rawEnd, value: tok})
		}
	}
	return spans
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

func webPictureConvsPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "web-picture-convs-"+config.ServerKey(socket)+".json"), nil
}

// webPictureEntry retains durable per-message digests and offset for a /manager picture send
// independently of the 7-day retry-log prune, so path-form captioned web pictures can never
// fall through to cardless terminal provenance after pruning.
type webPictureEntry struct {
	ConversationID  string `json:"conversation_id,omitempty"`
	TextSHA256      string `json:"text_sha256,omitempty"`
	DeliveredSHA256 string `json:"delivered_sha256,omitempty"`
	TextSum         string `json:"text_sum,omitempty"`
	NormSum         string `json:"norm_sum,omitempty"`
	BeforeOffset    *int64 `json:"before_offset,omitempty"`
	At              int64  `json:"at,omitempty"`
}

type webPictureStore struct {
	Convs    map[string]int64  `json:"convs,omitempty"`
	Messages []webPictureEntry `json:"messages,omitempty"`
}

func readWebPictureStore(path string) (webPictureStore, error) {
	st := webPictureStore{Convs: map[string]int64{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return webPictureStore{}, err
	}
	// Accept both structured {"convs":...,"messages":...} and legacy map[string]int64 files.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return webPictureStore{}, fmt.Errorf("web picture convs %s: %w", path, err)
	}
	if _, hasConvs := raw["convs"]; hasConvs || raw["messages"] != nil {
		if err := json.Unmarshal(data, &st); err != nil {
			return webPictureStore{}, fmt.Errorf("web picture convs %s: %w", path, err)
		}
	} else {
		var legacy map[string]int64
		if err := json.Unmarshal(data, &legacy); err != nil {
			return webPictureStore{}, fmt.Errorf("web picture convs %s: %w", path, err)
		}
		st.Convs = legacy
	}
	if st.Convs == nil {
		st.Convs = map[string]int64{}
	}
	return st, nil
}

func recordWebPicture(st *webPictureStore, r UserSendRecord, fallbackAt int64) bool {
	if st.Convs == nil {
		st.Convs = map[string]int64{}
	}
	changed := false
	at := r.At
	if at <= 0 {
		at = fallbackAt
	}
	if at > st.Convs[r.ConversationID] {
		st.Convs[r.ConversationID] = at
		changed = true
	}
	var off *int64
	if r.BeforeOffset != nil {
		v := *r.BeforeOffset
		off = &v
	}
	entry := webPictureEntry{
		ConversationID:  r.ConversationID,
		TextSHA256:      r.TextSHA256,
		DeliveredSHA256: r.DeliveredSHA256,
		TextSum:         r.TextSum,
		NormSum:         r.NormSum,
		BeforeOffset:    off,
		At:              at,
	}
	sameOff := func(a, b *int64) bool {
		if a == nil && b == nil {
			return true
		}
		return a != nil && b != nil && *a == *b
	}
	exists := slices.ContainsFunc(st.Messages, func(m webPictureEntry) bool {
		return m.ConversationID == entry.ConversationID &&
			m.TextSHA256 == entry.TextSHA256 &&
			m.DeliveredSHA256 == entry.DeliveredSHA256 &&
			m.TextSum == entry.TextSum &&
			m.NormSum == entry.NormSum &&
			sameOff(m.BeforeOffset, entry.BeforeOffset) &&
			m.At == entry.At
	})
	if !exists {
		st.Messages = append(st.Messages, entry)
		changed = true
	}
	return changed
}

func matchesDurableWebPicture(m webPictureEntry, in PageMatchInput, exactCanon, collapsedRaw, normRaw, collapsedClean, normClean string) bool {
	if in.ConversationID != "" && m.ConversationID != "" && m.ConversationID != in.ConversationID {
		return false
	}
	if m.BeforeOffset != nil && in.Offset >= 0 && *m.BeforeOffset > in.Offset {
		return false
	}
	// When the transcript row itself carries no inline image block/marker (HasImage=false), a durable entry
	// from an earlier pruned picture send must ONLY match if this row still carries the delivered picture path
	// (matching DeliveredSHA256) or still contains a parsed local image path — never blocking a fresh text-only
	// terminal or /manager message that merely repeats an old caption's words.
	if m.DeliveredSHA256 != "" && m.DeliveredSHA256 == exactCanon {
		return true
	}
	if !in.HasImage && !ContainsImagePath(in.RawText) {
		return false
	}
	return (m.TextSHA256 != "" && m.TextSHA256 == exactCanon) ||
		(m.TextSum != "" && (m.TextSum == collapsedRaw || m.TextSum == collapsedClean)) ||
		(m.NormSum != "" && ((normRaw != "" && m.NormSum == normRaw) || (normClean != "" && m.NormSum == normClean)))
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

// LookupUserSend checks whether clientMsgID is already recorded in user-sends for socket.
// When found, it verifies that text and imageHashes match; a mismatch returns (UserSendRecord{}, true, ErrUserSendConflict).
func LookupUserSend(socket, clientMsgID, text string, imageHashes []string) (UserSendRecord, bool, error) {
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
	return matchUserSend(all, clientMsgID, text, imageHashes)
}

func matchUserSend(all []UserSendRecord, clientMsgID, text string, imageHashes []string) (UserSendRecord, bool, error) {
	i := slices.IndexFunc(all, func(r UserSendRecord) bool { return r.ClientMsgID == clientMsgID })
	if i < 0 {
		return UserSendRecord{}, false, nil
	}
	exact := ExactSum(CanonicalUserText(text))
	var normHashes []string
	if len(imageHashes) > 0 {
		normHashes = slices.Clone(imageHashes)
	}
	if (all[i].TextSHA256 != "" && all[i].TextSHA256 != exact) || !slices.Equal(all[i].ImageHashes, normHashes) {
		return UserSendRecord{}, true, ErrUserSendConflict
	}
	return all[i], true, nil
}

// RecentUserSend reports whether any /manager web send on socket occurred within window of now.
func RecentUserSend(socket string, now time.Time, window time.Duration) (bool, error) {
	if socket == "" {
		return false, nil
	}
	p, err := userSendsPath(socket)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return false, nil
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
	cutoff := now.Add(-window).Unix()
	for _, r := range all {
		if r.At >= cutoff {
			return true, nil
		}
	}
	return false, nil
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
	var pruned, prunedPics []UserSendRecord
	for _, r := range all {
		if r.At >= cutoff {
			kept = append(kept, r)
		} else {
			pruned = append(pruned, r)
			if r.Picture {
				// Retain durable conversation and per-message picture provenance independently of the 7-day
				// retry-log prune so neither inline nor path-form web pictures lose their approval card (#652/#765).
				prunedPics = append(prunedPics, r)
			}
		}
	}
	// Record durable per-conversation floor for every pruned record so expired web sends (including uncertain, picture,
	// or claimed ones) can never fall through to terminal provenance while fresh text-only terminal messages are not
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
	if len(prunedPics) > 0 {
		picStore, cerr := readWebPictureStore(convPath)
		if cerr != nil {
			return UserSendRecord{}, false, cerr
		}
		changed := false
		for _, r := range prunedPics {
			if recordWebPicture(&picStore, r, now.Unix()) {
				changed = true
			}
		}
		if changed {
			if err := writeJSON(convPath, picStore); err != nil {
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
		Picture:         len(normHashes) > 0 || ContainsImagePath(text),
		Via:             via,
		State:           UserSendQueued,
		At:              now.Unix(),
		DeviceID:        strings.TrimSpace(device.ID),
		DeviceLabel:     strings.TrimSpace(device.Label),
		ManagerScope:    device.ManagerScope,
		BeforeOffset:    beforeOff,
		PageNonce:       strings.TrimSpace(device.PageNonce),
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
			picStore, cerr := readWebPictureStore(convPath)
			if cerr != nil {
				return cerr
			}
			if recordWebPicture(&picStore, all[i], time.Now().Unix()) {
				if err := writeJSON(convPath, picStore); err != nil {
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
	ConversationID         string
	RawText                string
	CleanedText            string
	BaseUUID               string
	MsgAt                  time.Time
	HasImage               bool
	Offset                 int64             // byte offset of this row in the transcript (-1 if unknown)
	PrevHumanOffset        int64             // byte offset of the immediately preceding human row (-1 if none)
	PriorHumans            []HumanRowSummary // earlier human rows in the transcript before Offset
	PageNonce              string            // per-delivery correlation nonce extracted from the transcript row (agy)
	RequirePageCorrelation bool              // require per-delivery nonce, non-missing offset, and valid timestamps (agy)
	AllowPageTextWithImage bool              // opt-in (--go/--command): allow authenticated /manager text+image sends; false for --chat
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
	picStore, err := readWebPictureStore(convPath)
	if err != nil {
		return nil, "", err
	}

	exactCanon := ExactSum(CanonicalUserText(in.RawText))
	exactStripped := ExactSum(canonicalTextWithoutImages(in.RawText))
	collapsedRaw, normRaw := TextSum(in.RawText), NormalizeUserText(in.RawText)
	collapsedClean, normClean := TextSum(in.CleanedText), NormalizeUserText(in.CleanedText)
	maxSkew := int64(PageSendMaxSkew / time.Second)

	// Account for earlier unclaimed page sends (including text+image sends with non-empty user text) ONLY with positive
	// delivery evidence:
	// - r.BeforeOffset MUST be present and <= row.Offset (an offset-less record NEVER gets accounted away by an
	//   older terminal row that happened to share the same digest, which would let a rewritten web row fall through),
	// - when both timestamps are known, row.At MUST fall in [r.At-60s, r.At+PageSendMaxSkew],
	// - for picture sends, the prior transcript row must carry an image (or exact DeliveredSHA256) and non-empty user text.
	accounted := make([]bool, len(all))
	for _, row := range in.PriorHumans {
		for i, r := range all {
			if accounted[i] || r.ClaimedUUID != "" {
				continue
			}
			if r.Picture && (!pageRecordHasUserText(r) || (!row.HasImage && (r.DeliveredSHA256 == "" || r.DeliveredSHA256 != row.TextSHA256))) {
				continue
			}
			if r.BeforeOffset == nil || *r.BeforeOffset > row.Offset {
				continue
			}
			if r.PageNonce != "" || row.PageNonce != "" {
				if r.PageNonce == "" || row.PageNonce == "" ||
					subtle.ConstantTimeCompare([]byte(r.PageNonce), []byte(row.PageNonce)) != 1 {
					continue
				}
			}
			if in.RequirePageCorrelation && (row.At.IsZero() || r.At <= 0) {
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
			rowMatches := (r.TextSHA256 != "" && r.TextSHA256 == row.TextSHA256) ||
				(r.Picture && r.DeliveredSHA256 != "" && r.DeliveredSHA256 == row.TextSHA256) ||
				(r.Picture && row.StrippedTextSHA256 != "" && row.StrippedTextSHA256 != ExactSum("") && r.TextSHA256 != "" && r.TextSHA256 == row.StrippedTextSHA256)
			if rowMatches {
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

	// Fail-closed guard for web pictures (consulting durable per-message and per-conversation provenance that survives
	// the 7-day retry-log prune). When AllowPageTextWithImage is false (--chat), this runs first (Pass 0). When
	// AllowPageTextWithImage is true (--go/--command), Pass 1 and Pass 2 run first so an authenticated text+image
	// /manager send can match its exact UserSendRecord; if it fails to match, this guard still fails closed.
	checkWebPictureRefusal := func() error {
		if in.HasImage {
			if hasWebPictureConv(picStore.Convs, in.ConversationID) {
				return errors.New("a web image/picture was sent from /manager and stays on a hand-on approval card")
			}
			for _, r := range slices.Backward(all) {
				if !r.Picture {
					continue
				}
				if in.ConversationID == "" || r.ConversationID == "" || r.ConversationID == in.ConversationID || withinSkew(r) {
					return errors.New("a web image/picture was sent from /manager and stays on a hand-on approval card")
				}
			}
		}
		for _, m := range slices.Backward(picStore.Messages) {
			if matchesDurableWebPicture(m, in, exactCanon, collapsedRaw, normRaw, collapsedClean, normClean) {
				return errors.New("this /manager message carries a web image/picture and stays on a hand-on approval card")
			}
		}
		if hasWebPictureConv(picStore.Convs, in.ConversationID) && ContainsImagePath(in.RawText) {
			return errors.New("this /manager message carries a web image/picture and stays on a hand-on approval card")
		}
		return nil
	}
	if !in.AllowPageTextWithImage {
		if err := checkWebPictureRefusal(); err != nil {
			return nil, "", err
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
			exactMatch := pageRecordExactMatch(r, in, exactCanon, exactStripped)
			if why := pageRecordRefusal(r, in, exactMatch, in.RequirePageCorrelation); why != "" {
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
		exactMatch := pageRecordExactMatch(r, in, exactCanon, exactStripped)
		looseMatch := exactMatch ||
			(r.TextSHA256 != "" && r.TextSHA256 == exactCanon) ||
			(r.DeliveredSHA256 != "" && r.DeliveredSHA256 == exactCanon) ||
			(r.TextSum != "" && (r.TextSum == collapsedRaw || r.TextSum == collapsedClean)) ||
			(r.NormSum != "" && ((normRaw != "" && r.NormSum == normRaw) || (normClean != "" && r.NormSum == normClean)))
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
			} else if !in.RequirePageCorrelation {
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
			exactMatch := pageRecordExactMatch(r, in, exactCanon, exactStripped)
			nonceMatch := r.PageNonce != "" && in.PageNonce != "" &&
				subtle.ConstantTimeCompare([]byte(r.PageNonce), []byte(in.PageNonce)) == 1
			looseMatch := exactMatch || nonceMatch ||
				(r.TextSHA256 != "" && r.TextSHA256 == exactCanon) ||
				(r.DeliveredSHA256 != "" && r.DeliveredSHA256 == exactCanon) ||
				(r.TextSum != "" && (r.TextSum == collapsedRaw || r.TextSum == collapsedClean)) ||
				(r.NormSum != "" && ((normRaw != "" && r.NormSum == normRaw) || (normClean != "" && r.NormSum == normClean)))
			if looseMatch {
				return nil, "", errors.New("this /manager message was already used for a send (replay refused)")
			}
		}
	}
	if in.AllowPageTextWithImage {
		if err := checkWebPictureRefusal(); err != nil {
			return nil, "", err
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
	case r.Picture && (!in.AllowPageTextWithImage || !pageRecordHasUserText(r)):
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
	if in.RequirePageCorrelation {
		switch {
		case in.Offset < 0 || r.BeforeOffset == nil:
			return "this /manager message has no transcript offset evidence"
		case *r.BeforeOffset > in.Offset:
			return "this /manager message was recorded after this transcript turn"
		case in.MsgAt.IsZero() || r.At <= 0:
			return "this /manager message has no valid timestamp evidence"
		case strings.TrimSpace(in.PageNonce) == "" || strings.TrimSpace(r.PageNonce) == "" ||
			subtle.ConstantTimeCompare([]byte(r.PageNonce), []byte(in.PageNonce)) != 1:
			return "this /manager message is not correlated to this turn"
		}
	} else if r.Picture {
		switch {
		case in.Offset < 0 || r.BeforeOffset == nil:
			return "this /manager message has no transcript offset evidence"
		case *r.BeforeOffset > in.Offset:
			return "this /manager message was recorded after this transcript turn"
		}
	} else if r.BeforeOffset != nil && in.Offset >= 0 && *r.BeforeOffset > in.Offset {
		return "this /manager message was recorded after this transcript turn"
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

// sentPicture reports a web composer send in the conversation that may have become a picture-only message,
// checking durable per-conversation tombstones (surviving the 7-day retry-log prune), active send records,
// and the durable pruned picture floor (failing closed on any store/floor read error).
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
	picStore, err := readWebPictureStore(convPath)
	if err != nil {
		return false, err
	}
	if hasWebPictureConv(picStore.Convs, conversationID) {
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

// OfflineUserSend holds an authenticated /manager web send persisted while the manager session was
// offline, so a later successful manager start delivers it once with its original provenance without
// requiring the client to resubmit.
type OfflineUserSend struct {
	ClientMsgID string     `json:"client_msg_id"`
	Text        string     `json:"text,omitempty"`
	ImagePaths  []string   `json:"image_paths,omitempty"`
	ImageHashes []string   `json:"image_hashes,omitempty"`
	Via         string     `json:"via"`
	Device      PageDevice `json:"device,omitempty"`
	At          int64      `json:"at"`
}

func offlineUserSendsPath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "offline-user-sends-"+config.ServerKey(socket)+".json"), nil
}

func readOfflineUserSends(path string) ([]OfflineUserSend, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []OfflineUserSend
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("offline user sends %s: %w", path, err)
	}
	return all, nil
}

// QueueOfflineUserSend durably appends msg to the offline /manager queue on socket, deduplicated by
// ClientMsgID. Returns added=false if ClientMsgID is already queued.
func QueueOfflineUserSend(socket string, msg OfflineUserSend) (bool, error) {
	msg.ClientMsgID = strings.TrimSpace(msg.ClientMsgID)
	if msg.ClientMsgID == "" {
		return false, errors.New("client_msg_id is required")
	}
	p, err := offlineUserSendsPath(socket)
	if err != nil {
		return false, err
	}
	lock, err := lockPath(p)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readOfflineUserSends(p)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(all, func(r OfflineUserSend) bool { return r.ClientMsgID == msg.ClientMsgID }) {
		return false, nil
	}
	all = append(all, msg)
	if err := writeJSON(p, all); err != nil {
		return false, err
	}
	return true, nil
}

// OfflineUserSendCount reports how many offline /manager web sends are queued on socket.
func OfflineUserSendCount(socket string) (int, error) {
	if strings.TrimSpace(socket) == "" {
		return 0, nil
	}
	p, err := offlineUserSendsPath(socket)
	if err != nil {
		return 0, err
	}
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	lock, err := lockPath(p)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readOfflineUserSends(p)
	if err != nil {
		return 0, err
	}
	return len(all), nil
}

// PeekOfflineUserSends returns a copy of all queued offline /manager sends on socket in FIFO order.
func PeekOfflineUserSends(socket string) ([]OfflineUserSend, error) {
	if strings.TrimSpace(socket) == "" {
		return nil, nil
	}
	p, err := offlineUserSendsPath(socket)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	lock, err := lockPath(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	return readOfflineUserSends(p)
}

// RemoveOfflineUserSend removes clientMsgID from the offline /manager queue on socket once delivered.
func RemoveOfflineUserSend(socket, clientMsgID string) error {
	if strings.TrimSpace(socket) == "" || strings.TrimSpace(clientMsgID) == "" {
		return nil
	}
	p, err := offlineUserSendsPath(socket)
	if err != nil {
		return err
	}
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	lock, err := lockPath(p)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := readOfflineUserSends(p)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(r OfflineUserSend) bool { return r.ClientMsgID == clientMsgID })
	if i < 0 {
		return nil
	}
	all = slices.Delete(all, i, i+1)
	if len(all) == 0 {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeJSON(p, all)
}

// BindUserSendDelivery binds an existing queued UserSendRecord (recorded while the manager was offline)
// to the live manager session's conversationID, transcript BeforeOffset, optional agy PageNonce,
// DeliveredSHA256, and delivery timestamp right before pasting, preserving its original ClientMsgID,
// text/image hashes, and device provenance.
func BindUserSendDelivery(socket, clientMsgID, conversationID, deliveredText string, device PageDevice, now time.Time) error {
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
	all[i].ConversationID = conversationID
	all[i].At = now.Unix()
	if device.BeforeOffset != nil {
		off := *device.BeforeOffset
		all[i].BeforeOffset = &off
	} else {
		all[i].BeforeOffset = nil
	}
	if nonce := strings.TrimSpace(device.PageNonce); nonce != "" {
		all[i].PageNonce = nonce
	}
	if deliveredText != "" {
		dsha := ExactSum(CanonicalUserText(deliveredText))
		if dsha != all[i].TextSHA256 {
			all[i].DeliveredSHA256 = dsha
		}
	}
	return writeJSON(p, all)
}
