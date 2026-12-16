package inbox

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const (
	agyUserReqOpen  = "<USER_REQUEST>\n"
	agyUserReqClose = "\n</USER_REQUEST>"

	agyPageMarkerPrefix = "\n<!-- dev-page:"
	agyPageMarkerSuffix = " -->"
	agyPageNonceBytes   = 16
	agyPageNonceHexLen  = agyPageNonceBytes * 2

	// agyImageMarkerPrefix/Suffix wrap a per-send random token that keeps picture-only /manager sends
	// out of agy's path-only media tray without ever carrying a dev-page nonce or approval text.
	agyImageMarkerPrefix = "<!-- dev-images:"
	agyImageMarkerSuffix = " -->"
	agyImageTokenBytes   = 16
	agyImageTokenHexLen  = agyImageTokenBytes * 2
)

// NewPageNonce generates a fresh 128-bit cryptographic correlation nonce (32 lowercase hex chars)
// embedded in /manager deliveries to agy so only the exact delivered turn can claim SourcePage.
func NewPageNonce() (string, error) {
	var b [agyPageNonceBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// AppendAgyPageMarker appends a per-delivery correlation marker to text delivered from /manager to agy.
func AppendAgyPageMarker(text, nonce string) string {
	nonce = strings.TrimSpace(nonce)
	if !isValidPageNonce(nonce) {
		return text
	}
	return strings.TrimRight(text, "\r\n") + agyPageMarkerPrefix + nonce + agyPageMarkerSuffix
}

// StripAgyPageMarker extracts an optional trailing per-delivery correlation marker from an agy USER_REQUEST body,
// returning the clean user text and the 32-hex nonce (or the original string and "" if absent/malformed).
func StripAgyPageMarker(s string) (string, string) {
	trimmed := strings.TrimRight(s, "\r\n")
	markerLen := len(agyPageMarkerPrefix) + agyPageNonceHexLen + len(agyPageMarkerSuffix)
	if len(trimmed) < markerLen || !strings.HasSuffix(trimmed, agyPageMarkerSuffix) {
		return s, ""
	}
	start := len(trimmed) - markerLen
	if !strings.HasPrefix(trimmed[start:], agyPageMarkerPrefix) {
		return s, ""
	}
	nonce := trimmed[start+len(agyPageMarkerPrefix) : len(trimmed)-len(agyPageMarkerSuffix)]
	if !isValidPageNonce(nonce) {
		return s, ""
	}
	return trimmed[:start], nonce
}

// NewAgyImageToken generates a fresh 128-bit random token (32 lowercase hex chars) embedded in
// picture-only /manager deliveries to agy so only that exact send confirms delivery. It is separate
// from PageNonce and never authorizes SourcePage, user words, or approvals.
func NewAgyImageToken() (string, error) {
	var b [agyImageTokenBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// AppendAgyImageMarker appends a per-send non-authorizing image submission marker for /manager deliveries to agy.
func AppendAgyImageMarker(text, token string) string {
	token = strings.TrimSpace(token)
	if !isValidHexToken(token, agyImageTokenHexLen) {
		return text
	}
	return strings.TrimRight(text, "\r\n") + "\n" + agyImageMarkerPrefix + token + agyImageMarkerSuffix
}

func parseAgyImageMarkerLine(line string) (string, bool) {
	line = strings.TrimSpace(line)
	wantLen := len(agyImageMarkerPrefix) + agyImageTokenHexLen + len(agyImageMarkerSuffix)
	if len(line) != wantLen || !strings.HasPrefix(line, agyImageMarkerPrefix) || !strings.HasSuffix(line, agyImageMarkerSuffix) {
		return "", false
	}
	tok := line[len(agyImageMarkerPrefix) : len(line)-len(agyImageMarkerSuffix)]
	if !isValidHexToken(tok, agyImageTokenHexLen) {
		return "", false
	}
	return tok, true
}

// StripAgyImageMarker removes an optional trailing per-send agy image submission marker ONLY when the
// message matches a dev-built image-only send: either a standalone marker accompanied by real media
// (hasMedia=true), or a trailing marker line after 1..4 generated web screenshot paths. Ordinary user
// text or slash commands ending with the marker stay untouched. Returns (cleanBody, token) where token
// is empty when nothing was stripped. Call only when StripAgyPageMarker found no nonce.
func StripAgyImageMarker(s string, hasMedia bool) (string, string) {
	trimmed := strings.TrimRight(s, "\r\n")
	if tok, ok := parseAgyImageMarkerLine(trimmed); ok {
		if hasMedia {
			return "", tok
		}
		return s, ""
	}
	if idx := strings.LastIndexByte(trimmed, '\n'); idx >= 0 {
		if tok, ok := parseAgyImageMarkerLine(trimmed[idx+1:]); ok {
			body := trimmed[:idx]
			if isGeneratedWebPicturePathList(body) {
				return body, tok
			}
		}
	}
	return s, ""
}

// isGeneratedWebPicturePathList reports whether body consists solely of 1..4 newline-separated
// local web screenshot paths of the exact form dev generates via WebPicturePaths.
func isGeneratedWebPicturePathList(body string) bool {
	trimmed := strings.Trim(body, "\r\n")
	if trimmed == "" {
		return false
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) > 4 {
		return false
	}
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.Contains(line, "\t") {
			return false
		}
		if _, ok := webScreenshotIDFromPath(line); !ok {
			return false
		}
		if strings.Count(line, "screenshots/web-") != 1 {
			return false
		}
	}
	return true
}

// AgyDeliveryExpect identifies the exact /manager message being confirmed in an agy transcript.
type AgyDeliveryExpect struct {
	PageNonce  string   // non-empty for non-slash text and text+image sends
	ImageToken string   // non-empty for picture-only sends (per-send non-authorizing random token)
	ImagePaths []string // non-empty for picture-only or slash+image sends (ordered exact paths)
	SlashText  string   // non-empty for slash commands
}

// HasUniqueToken reports whether expect carries a per-send random correlation secret (PageNonce or
// ImageToken) that cannot appear in rows written before this send.
func (e AgyDeliveryExpect) HasUniqueToken() bool {
	return e.PageNonce != "" || e.ImageToken != ""
}

// MatchAgyTranscript scans complete JSONL rows in path starting at fromOff and reports whether a new
// USER_EXPLICIT USER_INPUT row matches expect, plus whether any other complete row was appended after fromOff.
func MatchAgyTranscript(path string, fromOff int64, expect AgyDeliveryExpect) (matched, sawOtherRow bool, err error) {
	if path == "" || fromOff < 0 {
		return false, false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, false, err
	}
	if info.Size() <= fromOff {
		return false, false, nil
	}
	if _, err := f.Seek(fromOff, io.SeekStart); err != nil {
		return false, false, err
	}
	r := bufio.NewReader(f)
	wantPaths := CanonicalUserText(strings.Join(expect.ImagePaths, "\n"))
	wantSlash := CanonicalUserText(expect.SlashText)
	wantSlashWithPaths := ""
	if expect.SlashText != "" && len(expect.ImagePaths) > 0 {
		wantSlashWithPaths = CanonicalUserText(expect.SlashText + "\n\n" + strings.Join(expect.ImagePaths, "\n"))
	}
	for {
		line, rerr := r.ReadBytes('\n')
		if errors.Is(rerr, io.EOF) {
			break // ignore incomplete trailing line
		}
		if rerr != nil {
			return false, sawOtherRow, rerr
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row agyRow
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		if row.Type != "USER_INPUT" || row.Source != "USER_EXPLICIT" {
			if row.Type != "" {
				sawOtherRow = true
			}
			continue
		}
		raw, ok := unwrapAgyUserRequest(row.Content)
		if !ok {
			sawOtherRow = true
			continue
		}
		body, nonce := StripAgyPageMarker(raw)
		switch {
		case expect.PageNonce != "":
			if nonce != "" && subtle.ConstantTimeCompare([]byte(nonce), []byte(expect.PageNonce)) == 1 {
				return true, sawOtherRow, nil
			}
		case expect.SlashText != "" && len(expect.ImagePaths) > 0:
			if nonce != "" {
				break
			}
			if CanonicalUserText(body) == wantSlashWithPaths {
				return true, sawOtherRow, nil
			}
			if CanonicalUserText(body) == wantSlash && countAgyMedia(row.Media) == len(expect.ImagePaths) {
				return true, sawOtherRow, nil
			}
		case len(expect.ImagePaths) > 0:
			if nonce != "" {
				break
			}
			mediaN := countAgyMedia(row.Media)
			stripped, imgTok := StripAgyImageMarker(body, mediaN > 0)
			if expect.ImageToken != "" {
				if imgTok == "" || subtle.ConstantTimeCompare([]byte(imgTok), []byte(expect.ImageToken)) != 1 {
					break
				}
				if CanonicalUserText(stripped) == wantPaths {
					return true, sawOtherRow, nil
				}
				if strings.TrimSpace(stripped) == "" && mediaN == len(expect.ImagePaths) {
					return true, sawOtherRow, nil
				}
				break
			}
			if CanonicalUserText(stripped) == wantPaths {
				return true, sawOtherRow, nil
			}
		case expect.SlashText != "":
			if nonce == "" && CanonicalUserText(body) == wantSlash {
				return true, sawOtherRow, nil
			}
		}
		sawOtherRow = true
	}
	return false, sawOtherRow, nil
}

func countAgyMedia(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte("{}")) {
		return 0
	}
	var items []json.RawMessage
	if json.Unmarshal(trimmed, &items) == nil {
		n := 0
		for _, item := range items {
			t := bytes.TrimSpace(item)
			if len(t) > 0 && !bytes.Equal(t, []byte("null")) {
				n++
			}
		}
		return n
	}
	return 1
}

func isValidPageNonce(s string) bool {
	return isValidHexToken(s, agyPageNonceHexLen)
}

func isValidHexToken(s string, wantLen int) bool {
	if len(s) != wantLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// agyRow is the subset of an Antigravity (agy) transcript_full.jsonl line needed for fail-closed provenance.
type agyRow struct {
	StepIndex *int            `json:"step_index"`
	Source    string          `json:"source"`
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	CreatedAt string          `json:"created_at"`
	Content   string          `json:"content"`
	Media     json.RawMessage `json:"media"`
	ToolCalls []struct {
		Name string `json:"name"`
	} `json:"tool_calls"`
}

func (r agyRow) at() time.Time {
	if r.CreatedAt == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, r.CreatedAt); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil {
		return t
	}
	return time.Time{}
}

func hasAgyMedia(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 &&
		!bytes.Equal(trimmed, []byte("null")) &&
		!bytes.Equal(trimmed, []byte("[]")) &&
		!bytes.Equal(trimmed, []byte("{}"))
}

// unwrapAgyUserRequest extracts the exact user text from agy's outer <USER_REQUEST>\n...\n</USER_REQUEST> framing
// without arbitrary whitespace trimming (so CanonicalUserText/TextSHA256 matches /manager's UserSendRecord).
// It preserves literal closing tags inside the user body and strictly validates that any trailing suffix consists
// solely of complete recognized <ADDITIONAL_METADATA> / <USER_SETTINGS_CHANGE> blocks.
// Returns ok=false if the framing is absent or malformed.
func unwrapAgyUserRequest(content string) (string, bool) {
	if !strings.HasPrefix(content, agyUserReqOpen) {
		return "", false
	}
	rest := content[len(agyUserReqOpen):]
	idx := strings.LastIndex(rest, agyUserReqClose)
	if idx < 0 {
		return "", false
	}
	after := rest[idx+len(agyUserReqClose):]
	if !validAgyRequestSuffix(after) {
		return "", false
	}
	return rest[:idx], true
}

func validAgyRequestSuffix(after string) bool {
	s := after
	for s != "" {
		if strings.HasPrefix(s, "\n") {
			s = s[1:]
			if s == "" {
				return false
			}
		}
		var closeTag string
		switch {
		case strings.HasPrefix(s, "<ADDITIONAL_METADATA>"):
			s = s[len("<ADDITIONAL_METADATA>"):]
			closeTag = "</ADDITIONAL_METADATA>"
		case strings.HasPrefix(s, "<USER_SETTINGS_CHANGE>"):
			s = s[len("<USER_SETTINGS_CHANGE>"):]
			closeTag = "</USER_SETTINGS_CHANGE>"
		default:
			return false
		}
		end := strings.Index(s, closeTag)
		if end < 0 {
			return false
		}
		inner := s[:end]
		if strings.Contains(inner, "</USER_REQUEST>") ||
			strings.Contains(inner, "<ADDITIONAL_METADATA>") ||
			strings.Contains(inner, "</ADDITIONAL_METADATA>") ||
			strings.Contains(inner, "<USER_SETTINGS_CHANGE>") ||
			strings.Contains(inner, "</USER_SETTINGS_CHANGE>") {
			return false
		}
		s = s[end+len(closeTag):]
	}
	return true
}

type agyTurnEntry struct {
	row             agyRow
	uuid            string
	rawText         string
	pageNonce       string
	rawOK           bool
	hasImage        bool
	at              time.Time
	offset          int64
	prevHumanOffset int64
}

// LatestAgyGo verifies the latest USER_INPUT turn in an agy transcript_full.jsonl for --go.
// Callers MUST additionally require an authenticated /manager UserSendRecord (ClaimPageUserSend rec != nil),
// because agy does not distinguish terminal typing from pastes or [dev boss inbox] in transcript_full.jsonl.
func LatestAgyGo(path, convID, words string) (Go, error) {
	return latestAgy(path, convID, words, false)
}

// LatestAgyCommand verifies the latest USER_INPUT turn in an agy transcript_full.jsonl for --command.
// Callers MUST additionally require an authenticated /manager UserSendRecord (ClaimPageUserSend rec != nil).
func LatestAgyCommand(path, convID, words string) (Go, error) {
	return latestAgy(path, convID, words, true)
}

// LatestAgyChatAnswer verifies the latest USER_INPUT turn in an agy transcript_full.jsonl for --chat.
// Callers MUST additionally require an authenticated /manager UserSendRecord (ClaimPageUserSend with
// RequirePageCorrelation: true and rec != nil), because agy does not distinguish terminal typing from pastes
// or [dev boss inbox] in transcript_full.jsonl.
func LatestAgyChatAnswer(path, convID, quoted string) (Go, error) {
	if fold(quoted) == "" {
		return Go{}, errors.New("--chat: no words quoted" + chatStaysOpen)
	}
	latest, allHumans, err := readAgyTurnWithTail(path, convID, "--chat", chatStaysOpen)
	if err != nil {
		return Go{}, err
	}
	g, why := judgeAgyChat(latest, quoted)
	if why != "" {
		return Go{}, errors.New("--chat: " + why + chatStaysOpen)
	}
	for _, h := range allHumans {
		if h.Offset < g.Offset {
			g.PriorHumans = append(g.PriorHumans, h)
		}
	}
	return g, nil
}

func latestAgy(path, convID, words string, command bool) (Go, error) {
	flag := "--go"
	if command {
		flag = "--command"
	}
	if fold(words) == "" {
		return Go{}, errors.New(flag + ": no words quoted" + askAgain)
	}
	latest, allHumans, err := readAgyTurnWithTail(path, convID, flag, askAgain)
	if err != nil {
		return Go{}, err
	}
	g, why := judgeAgy(latest, words)
	if why != "" {
		return Go{}, errors.New(flag + ": " + why + askAgain)
	}
	for _, h := range allHumans {
		if h.Offset < g.Offset {
			g.PriorHumans = append(g.PriorHumans, h)
		}
	}
	return g, nil
}

// readAgyTurnWithTail scans an agy transcript_full.jsonl fail-closed and returns the latest USER_INPUT entry
// together with summaries of all valid human USER_INPUT rows (for FIFO /manager UserSendRecord accounting).
func readAgyTurnWithTail(path, convID, flag, tail string) (agyTurnEntry, []HumanRowSummary, error) {
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return agyTurnEntry{}, nil, errors.New(flag + ": the manager's conversation id is unknown" + tail)
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return agyTurnEntry{}, nil, errors.New(flag + ": the manager's transcript is unknown" + tail)
	}
	f, err := os.Open(path)
	if err != nil {
		return agyTurnEntry{}, nil, fmt.Errorf("%s: reading the manager's transcript: %w%s", flag, err, tail)
	}
	defer func() { _ = f.Close() }()

	var latest *agyTurnEntry
	var allHumans []HumanRowSummary
	asked := false
	var curOffset int64
	lastHumanOffset := int64(-1)
	r := bufio.NewReader(f)
	for {
		lineStart := curOffset
		line, err := r.ReadBytes('\n')
		// Fail closed if the transcript ends in a nonblank incomplete row (truncated/in-flight write).
		if errors.Is(err, io.EOF) {
			if len(bytes.TrimSpace(line)) > 0 {
				return agyTurnEntry{}, nil, errors.New(flag + ": the manager's transcript ends in an incomplete row" + tail)
			}
			break
		}
		if err != nil {
			return agyTurnEntry{}, nil, fmt.Errorf("%s: reading the manager's transcript: %w%s", flag, err, tail)
		}
		curOffset += int64(len(line))
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row agyRow
		if uerr := json.Unmarshal(line, &row); uerr != nil {
			return agyTurnEntry{}, nil, fmt.Errorf("%s: a message in the manager's transcript can't be read: %w%s", flag, uerr, tail)
		}
		switch row.Type {
		case "SYSTEM_MESSAGE":
			// Hook-injected SYSTEM_SDK context is never user input and never resets the turn.
			continue
		case "PLANNER_RESPONSE":
			for _, tc := range row.ToolCalls {
				if tc.Name == "ask_question" {
					asked = true
					break
				}
			}
		case "USER_INPUT":
			rawText, rawOK := unwrapAgyUserRequest(row.Content)
			hasMedia := hasAgyMedia(row.Media)
			var pageNonce string
			if rawOK {
				rawText, pageNonce = StripAgyPageMarker(rawText)
				if pageNonce == "" {
					rawText, _ = StripAgyImageMarker(rawText, hasMedia)
				}
			}
			hasImg := hasMedia ||
				(rawOK && (strings.Contains(rawText, "[image]") || imageMarker.MatchString(rawText) || ContainsImagePath(rawText)))
			at := row.at()
			var uuid string
			if row.StepIndex != nil {
				uuid = fmt.Sprintf("%s:step:%d", convID, *row.StepIndex)
			}
			entry := agyTurnEntry{
				row:             row,
				uuid:            uuid,
				rawText:         rawText,
				pageNonce:       pageNonce,
				rawOK:           rawOK,
				hasImage:        hasImg,
				at:              at,
				offset:          lineStart,
				prevHumanOffset: lastHumanOffset,
			}
			if row.Source == "USER_EXPLICIT" && row.StepIndex != nil && rawOK && !devPrompt(rawText) {
				lastHumanOffset = lineStart
				allHumans = append(allHumans, HumanRowSummary{
					UUID:               uuid,
					Offset:             lineStart,
					At:                 at,
					TextSHA256:         ExactSum(CanonicalUserText(rawText)),
					StrippedTextSHA256: ExactSum(canonicalTextWithoutImages(rawText)),
					HasImage:           hasImg,
					PageNonce:          pageNonce,
				})
			}
			// Each new USER_INPUT starts a fresh turn (no walk-back across turns on agy).
			latest = &entry
			asked = false
		}
	}
	if latest == nil {
		return agyTurnEntry{}, nil, errors.New(flag + ": the user has said nothing here yet" + tail)
	}
	if asked {
		return agyTurnEntry{}, nil, errors.New(flag + ": a question was asked after the user's latest message" + tail)
	}
	return *latest, allHumans, nil
}

func judgeAgy(last agyTurnEntry, words string) (Go, string) {
	switch {
	case last.row.Source != "USER_EXPLICIT":
		return Go{}, fmt.Sprintf("the latest message here came from %q, not USER_EXPLICIT", last.row.Source)
	case last.row.StepIndex == nil || last.uuid == "":
		return Go{}, "the user's latest message has no step_index dev can claim"
	case !last.rawOK:
		return Go{}, "the user's latest message has unexpected agy transcript framing"
	case last.at.IsZero():
		return Go{}, "the user's latest message has no valid created_at timestamp"
	case last.offset < 0:
		return Go{}, "the user's latest message has no valid transcript offset"
	case devPrompt(last.rawText):
		return Go{}, "the latest message here is one dev typed, not the user's"
	}
	// Strip <pasted_content> blocks, image markers, and local image paths before checking quoted words.
	// Quotes must come strictly from user-typed text, never image filenames/paths.
	cleaned := pasted.ReplaceAllString(last.rawText, " \x00 ")
	cleaned = imageMarker.ReplaceAllString(cleaned, " \x00 ")
	cleaned = strings.ReplaceAll(cleaned, "[image]", " \x00 ")
	cleaned = RedactImagePaths(cleaned, " \x00 ")
	typed := strings.TrimSpace(cleaned)
	switch {
	case strings.Trim(typed, "\x00 \t\n") == "":
		if last.hasImage {
			return Go{}, "the user's latest message carries an image without typed text, which stays on a hand-on approval card"
		}
		return Go{}, "the user's latest message is pasted text, not typed"
	case !holds(fold(typed), fold(words)):
		return Go{}, fmt.Sprintf("%q is not in the user's latest message", words)
	}
	return Go{
		UUID:            last.uuid,
		Text:            strings.TrimSpace(strings.ReplaceAll(typed, "\x00", " ")),
		RawText:         last.rawText,
		At:              last.at,
		HasImage:        last.hasImage,
		Offset:          last.offset,
		PrevHumanOffset: last.prevHumanOffset,
		PageNonce:       last.pageNonce,
	}, ""
}

func judgeAgyChat(last agyTurnEntry, quoted string) (Go, string) {
	switch {
	case last.row.Source != "USER_EXPLICIT":
		return Go{}, fmt.Sprintf("the latest message here came from %q, not USER_EXPLICIT", last.row.Source)
	case last.row.StepIndex == nil || last.uuid == "":
		return Go{}, "the user's latest message has no step_index dev can claim"
	case !last.rawOK:
		return Go{}, "the user's latest message has unexpected agy transcript framing"
	case last.at.IsZero():
		return Go{}, "the user's latest message has no valid created_at timestamp"
	case last.offset < 0:
		return Go{}, "the user's latest message has no valid transcript offset"
	case devPrompt(last.rawText):
		return Go{}, "the latest message here is one dev typed, not the user's"
	case last.hasImage:
		return Go{}, "messages with images cannot close a card"
	}
	sanitized := sanitizeChatText(last.rawText)
	if strings.Trim(sanitized, "\x00 \t\n") == "" {
		return Go{}, "the user's latest message is pasted or quoted text, not typed"
	}
	if !holds(fold(sanitized), fold(quoted)) {
		return Go{}, fmt.Sprintf("%q is not in the user's latest message", quoted)
	}
	return Go{
		UUID:            last.uuid,
		Text:            strings.TrimSpace(strings.ReplaceAll(sanitized, "\x00", " ")),
		RawText:         last.rawText,
		At:              last.at,
		HasImage:        false,
		Offset:          last.offset,
		PrevHumanOffset: last.prevHumanOffset,
		PageNonce:       last.pageNonce,
	}, ""
}
