package serve

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LiveDialogOption mirrors a selectable choice of an active terminal dialog.
type LiveDialogOption struct {
	Num      int    `json:"num"`
	Label    string `json:"label"`
	Desc     string `json:"desc,omitempty"`
	Checkbox bool   `json:"checkbox,omitempty"`
	Checked  bool   `json:"checked,omitempty"`
}

// LiveDialog is a read-only representation of an active terminal permission/question dialog verified on screen.
type LiveDialog struct {
	Session         string             `json:"session"`
	Project         string             `json:"project,omitempty"`
	Tool            string             `json:"tool"`
	Nonce           string             `json:"nonce,omitempty"`
	Key             string             `json:"key,omitempty"`
	Title           string             `json:"title,omitempty"`
	What            string             `json:"what,omitempty"`
	Command         string             `json:"command,omitempty"`
	File            string             `json:"file,omitempty"`
	URL             string             `json:"url,omitempty"`
	Truncated       bool               `json:"truncated,omitempty"`
	Options         []LiveDialogOption `json:"options,omitempty"`
	Multi           bool               `json:"multi,omitempty"`
	Tabs            []string           `json:"tabs,omitempty"`
	HasDontAskAgain bool               `json:"has_dont_ask_again,omitempty"`
	ReadOnly        bool               `json:"read_only"`
	GotoCmd         string             `json:"goto_cmd"`
}

// ManagerState summarizes the live manager session and open user decisions.
type ManagerState struct {
	Running       bool   `json:"running"`
	Agent         string `json:"agent,omitempty"`
	Model         string `json:"model,omitempty"`
	State         string `json:"state,omitempty"`
	ResetAt       string `json:"reset_at,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	OpenQuestions int    `json:"open_questions"`
	UrgentDialogs int    `json:"urgent_dialogs"`
	ActiveBosses  int    `json:"active_bosses"`
	StreamVersion string `json:"stream_version,omitempty"`
}

// ManagerSession describes one manager conversation transcript epoch (current or archived).
type ManagerSession struct {
	SessionID      string `json:"session_id"`
	Agent          string `json:"agent"`
	TranscriptPath string `json:"transcript_path"`
	ArchivedAt     int64  `json:"archived_at,omitempty"`
}

// ManagerMessage is a normalized server-filtered turn/event in the manager chat stream.
type ManagerMessage struct {
	ID          string `json:"id"`
	SessionID   string `json:"session_id"`
	Timestamp   int64  `json:"timestamp,omitempty"`
	Role        string `json:"role"` // user | manager | system
	Kind        string `json:"kind"` // chat | inbox_pill | divider
	Text        string `json:"text"`
	Via         string `json:"via,omitempty"`
	ToolSummary string `json:"tool_summary,omitempty"`
	endOffset   int64
}

// ManagerFeed is a paginated delta response for GET /v1/manager/messages.
type ManagerFeed struct {
	Messages   []ManagerMessage `json:"messages"`
	NextCursor string           `json:"next_cursor,omitempty"`
	HasMore    bool             `json:"has_more"`
	SessionID  string           `json:"session_id,omitempty"`
}

// ManagerSendResult reports delivery status for POST /v1/manager/send.
type ManagerSendResult struct {
	ClientMsgID string `json:"client_msg_id"`
	State       string `json:"state"` // queued | dispatched | uncertain
	Via         string `json:"via"`
}

const maxFeedReadBytes = 2 << 20

// parseCursor parses "<session_id>:<offset>". Empty/malformed returns ("", -1).
func parseCursor(cursor string) (string, int64) {
	if cursor == "" {
		return "", -1
	}
	idx := strings.LastIndexByte(cursor, ':')
	if idx <= 0 {
		return "", -1
	}
	off, err := strconv.ParseInt(cursor[idx+1:], 10, 64)
	if err != nil || off < 0 {
		return "", -1
	}
	return cursor[:idx], off
}

func makeCursor(sessionID string, offset int64) string {
	return sessionID + ":" + strconv.FormatInt(offset, 10)
}

// ReadManagerFeed reads and normalizes manager messages across ordered sessions starting at cursor (or tail of
// latest session when cursor is empty), filtering raw tool outputs and scrubbing homeDir.
func ReadManagerFeed(sessions []ManagerSession, cursor string, limit int, homeDir string) (ManagerFeed, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	if len(sessions) == 0 {
		return ManagerFeed{Messages: []ManagerMessage{}}, nil
	}

	var homeRe *regexp.Regexp
	if homeDir != "" {
		homeRe = regexp.MustCompile(regexp.QuoteMeta(filepath.Clean(homeDir)) + `(/|$|[^\w.-])`)
	}
	scrub := func(s string) string {
		if homeRe != nil {
			s = homeRe.ReplaceAllString(s, "~$1")
		}
		return s
	}

	cSess, cOff := parseCursor(cursor)
	startIdx := len(sessions) - 1
	if cSess != "" {
		if idx := slices.IndexFunc(sessions, func(s ManagerSession) bool { return s.SessionID == cSess }); idx >= 0 {
			startIdx = idx
		} else {
			cOff = -1
		}
	}

	var out []ManagerMessage
	seenUUID := map[string]bool{}
	var lastCursor string
	var lastSess string

	for idx := startIdx; idx < len(sessions); idx++ {
		sess := sessions[idx]
		lastSess = sess.SessionID
		if idx > startIdx {
			out = append(out, ManagerMessage{
				ID:        "divider:" + sess.SessionID,
				SessionID: sess.SessionID,
				Timestamp: sess.ArchivedAt,
				Role:      "system",
				Kind:      "divider",
				Text:      "— New conversation (" + sess.SessionID + ") —",
			})
		}
		if sess.TranscriptPath == "" {
			lastCursor = makeCursor(sess.SessionID, 0)
			continue
		}
		fromOff := int64(-1)
		if idx == startIdx {
			fromOff = cOff
		}
		msgs, nextOff, err := readSessionDelta(sess.Agent, sess.SessionID, sess.TranscriptPath, fromOff, seenUUID, scrub)
		if err != nil {
			if os.IsNotExist(err) {
				lastCursor = makeCursor(sess.SessionID, 0)
				continue
			}
			return ManagerFeed{}, err
		}
		out = append(out, msgs...)
		lastCursor = makeCursor(sess.SessionID, nextOff)
	}

	hasMore := false
	if cursor == "" && len(out) > limit {
		hasMore = true
		out = out[len(out)-limit:]
	} else if len(out) > limit {
		hasMore = true
		out = out[:limit]
		last := out[len(out)-1]
		if last.Kind == "divider" && last.endOffset == 0 {
			if len(out) > 1 {
				out = out[:len(out)-1]
				last = out[len(out)-1]
				if last.endOffset > 0 {
					lastCursor = makeCursor(last.SessionID, last.endOffset)
				}
			} else {
				lastCursor = makeCursor(last.SessionID, 0)
			}
		} else if last.endOffset > 0 {
			lastCursor = makeCursor(last.SessionID, last.endOffset)
		}
	}
	if out == nil {
		out = []ManagerMessage{}
	}
	return ManagerFeed{
		Messages:   out,
		NextCursor: lastCursor,
		HasMore:    hasMore,
		SessionID:  lastSess,
	}, nil
}

// ComputeStreamVersion returns a lightweight version string for SSE manager invalidation ticks from file mtimes/sizes,
// dialog identities, and question counts without decoding transcripts.
func ComputeStreamVersion(sessions []ManagerSession, openQuestions int, dialogs []LiveDialog, activeBosses int, state string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d|%d|%d|%s|", openQuestions, len(dialogs), activeBosses, state)
	for _, d := range dialogs {
		_, _ = fmt.Fprintf(h, "d:%s:%s:%s|", d.Session, d.Nonce, d.Key)
	}
	for _, s := range sessions {
		if info, err := os.Stat(s.TranscriptPath); err == nil {
			_, _ = fmt.Fprintf(h, "%s:%d:%d|", s.SessionID, info.Size(), info.ModTime().UnixNano())
		} else {
			_, _ = fmt.Fprintf(h, "%s:missing|", s.SessionID)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func readSessionDelta(agentKind, sessionID, path string, fromOff int64, seen map[string]bool, scrub func(string) string) ([]ManagerMessage, int64, error) {
	if agentKind == "" {
		agentKind = detectTranscriptAgent(path)
	}
	if agentKind == "agy" {
		return readAgySessionDelta(sessionID, path, fromOff, seen, scrub)
	}
	return readClaudeSessionDelta(sessionID, path, fromOff, seen, scrub)
}

func detectTranscriptAgent(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "claude"
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	head := buf[:n]
	if bytes.Contains(head, []byte(`"USER_INPUT"`)) || bytes.Contains(head, []byte(`"PLANNER_RESPONSE"`)) || bytes.Contains(head, []byte(`"step_index"`)) {
		return "agy"
	}
	return "claude"
}

func readJSONLDelta(path string, fromOff int64, parse func(line []byte, endOffset int64) (ManagerMessage, bool)) ([]ManagerMessage, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := info.Size()
	tailRead := fromOff < 0
	if tailRead {
		// Initial load reads only tail up to maxFeedReadBytes
		fromOff = max(0, size-maxFeedReadBytes)
	} else if fromOff > size {
		fromOff = size
	}
	if _, err := f.Seek(fromOff, io.SeekStart); err != nil {
		return nil, 0, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, err
	}
	if tailRead && fromOff > 0 {
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			fromOff += int64(nl) + 1
			data = data[nl+1:]
		}
	}
	// Only advance offset through the last complete newline-terminated JSON line.
	lastNL := bytes.LastIndexByte(data, '\n')
	if lastNL < 0 {
		return nil, fromOff, nil
	}
	complete := data[:lastNL+1]
	nextOff := fromOff + int64(len(complete))

	var out []ManagerMessage
	for pos := 0; pos < len(complete); {
		relNL := bytes.IndexByte(complete[pos:], '\n')
		var line []byte
		var nextPos int
		if relNL < 0 {
			line = complete[pos:]
			nextPos = len(complete)
		} else {
			line = complete[pos : pos+relNL]
			nextPos = pos + relNL + 1
		}
		pos = nextPos
		endOffset := fromOff + int64(nextPos)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if msg, ok := parse(line, endOffset); ok {
			out = append(out, msg)
		}
	}
	return out, nextOff, nil
}

func formatToolSummary(toolCount int) string {
	switch toolCount {
	case 0:
		return ""
	case 1:
		return "1 tool call"
	default:
		return fmt.Sprintf("%d tool calls", toolCount)
	}
}

func lineHashID(line []byte) string {
	sum := sha256.Sum256(line)
	return hex.EncodeToString(sum[:8])
}

func readClaudeSessionDelta(sessionID, path string, fromOff int64, seen map[string]bool, scrub func(string) string) ([]ManagerMessage, int64, error) {
	return readJSONLDelta(path, fromOff, func(line []byte, endOffset int64) (ManagerMessage, bool) {
		if !bytes.Contains(line, []byte(`"type":"assistant"`)) && !bytes.Contains(line, []byte(`"type":"user"`)) {
			return ManagerMessage{}, false
		}
		var row struct {
			Type             string `json:"type"`
			UUID             string `json:"uuid"`
			IsSidechain      bool   `json:"isSidechain"`
			IsMeta           bool   `json:"isMeta"`
			IsCompactSummary bool   `json:"isCompactSummary"`
			Timestamp        string `json:"timestamp"`
			Origin           *struct {
				Kind string `json:"kind"`
			} `json:"origin"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return ManagerMessage{}, false
		}
		if row.IsSidechain || (row.Type != "assistant" && row.Type != "user") {
			return ManagerMessage{}, false
		}
		if row.UUID != "" {
			if seen[row.UUID] {
				return ManagerMessage{}, false
			}
			seen[row.UUID] = true
		}
		var ts int64
		if row.Timestamp != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, row.Timestamp); perr == nil {
				ts = parsed.Unix()
			}
		}
		id := row.UUID
		if id == "" {
			id = lineHashID(line)
		}
		if row.IsCompactSummary {
			return ManagerMessage{
				ID:        id,
				SessionID: sessionID,
				Timestamp: ts,
				Role:      "system",
				Kind:      "divider",
				Text:      "— Context compacted —",
				endOffset: endOffset,
			}, true
		}
		text, toolCount, hasToolResult := extractSafeMessageText(row.Message.Content)
		if hasToolResult && strings.TrimSpace(text) == "" {
			return ManagerMessage{}, false
		}
		if row.Type == "user" {
			if row.IsMeta {
				return ManagerMessage{}, false
			}
			trimmed := strings.TrimSpace(text)
			if trimmed == "" {
				return ManagerMessage{}, false
			}
			if isInboxBurst(trimmed) {
				pill := summarizeInboxBurst(trimmed)
				if pill != "" {
					return ManagerMessage{
						ID:        id,
						SessionID: sessionID,
						Timestamp: ts,
						Role:      "system",
						Kind:      "inbox_pill",
						Text:      scrub(pill),
						endOffset: endOffset,
					}, true
				}
				return ManagerMessage{}, false
			}
			if row.Origin != nil && (row.Origin.Kind == "task-notification" || row.Origin.Kind == "peer") {
				return ManagerMessage{
					ID:        id,
					SessionID: sessionID,
					Timestamp: ts,
					Role:      "system",
					Kind:      "inbox_pill",
					Text:      scrub(firstLineClip(trimmed, 160)),
					endOffset: endOffset,
				}, true
			}
			return ManagerMessage{
				ID:        id,
				SessionID: sessionID,
				Timestamp: ts,
				Role:      "user",
				Kind:      "chat",
				Text:      scrub(trimmed),
				endOffset: endOffset,
			}, true
		}

		// Assistant row: server filters tool inputs/outputs and only exposes concise tool count.
		trimmed := strings.TrimSpace(text)
		toolSummary := formatToolSummary(toolCount)
		if trimmed == "" && toolSummary == "" {
			return ManagerMessage{}, false
		}
		return ManagerMessage{
			ID:          id,
			SessionID:   sessionID,
			Timestamp:   ts,
			Role:        "manager",
			Kind:        "chat",
			Text:        scrub(trimmed),
			ToolSummary: toolSummary,
			endOffset:   endOffset,
		}, true
	})
}

var (
	agyAdditionalMetadataRe = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`)
	agySettingsChangeRe     = regexp.MustCompile(`(?s)<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>`)
)

func stripAgyUserTags(s string) string {
	if _, after, ok := strings.Cut(s, "<USER_REQUEST>"); ok {
		if inner, _, closed := strings.Cut(after, "</USER_REQUEST>"); closed {
			return strings.TrimSpace(inner)
		}
		if before, _, cut := strings.Cut(after, "<truncated "); cut {
			return strings.TrimSpace(before)
		}
		s = after
	}
	s = agyAdditionalMetadataRe.ReplaceAllString(s, "")
	s = agySettingsChangeRe.ReplaceAllString(s, "")
	if before, _, cut := strings.Cut(s, "<truncated "); cut {
		s = before
	}
	return strings.TrimSpace(s)
}

func readAgySessionDelta(sessionID, path string, fromOff int64, seen map[string]bool, scrub func(string) string) ([]ManagerMessage, int64, error) {
	return readJSONLDelta(path, fromOff, func(line []byte, endOffset int64) (ManagerMessage, bool) {
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) && !bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
			return ManagerMessage{}, false
		}
		var row struct {
			StepIndex *int              `json:"step_index"`
			Source    string            `json:"source"`
			Type      string            `json:"type"`
			CreatedAt string            `json:"created_at"`
			Content   string            `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return ManagerMessage{}, false
		}
		if row.Type != "USER_INPUT" && (row.Type != "PLANNER_RESPONSE" || row.Source != "MODEL") {
			return ManagerMessage{}, false
		}
		id := ""
		if row.StepIndex != nil {
			id = fmt.Sprintf("%s:%d", sessionID, *row.StepIndex)
			if seen[id] {
				return ManagerMessage{}, false
			}
			seen[id] = true
		} else {
			id = lineHashID(line)
		}
		var ts int64
		if row.CreatedAt != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, row.CreatedAt); perr == nil {
				ts = parsed.Unix()
			}
		}
		if row.Type == "USER_INPUT" {
			trimmed := stripAgyUserTags(row.Content)
			if trimmed == "" {
				return ManagerMessage{}, false
			}
			if isInboxBurst(trimmed) {
				pill := summarizeInboxBurst(trimmed)
				if pill != "" {
					return ManagerMessage{
						ID:        id,
						SessionID: sessionID,
						Timestamp: ts,
						Role:      "system",
						Kind:      "inbox_pill",
						Text:      scrub(pill),
						endOffset: endOffset,
					}, true
				}
				return ManagerMessage{}, false
			}
			return ManagerMessage{
				ID:        id,
				SessionID: sessionID,
				Timestamp: ts,
				Role:      "user",
				Kind:      "chat",
				Text:      scrub(trimmed),
				endOffset: endOffset,
			}, true
		}
		trimmed := strings.TrimSpace(row.Content)
		toolSummary := formatToolSummary(len(row.ToolCalls))
		if trimmed == "" && toolSummary == "" {
			return ManagerMessage{}, false
		}
		return ManagerMessage{
			ID:          id,
			SessionID:   sessionID,
			Timestamp:   ts,
			Role:        "manager",
			Kind:        "chat",
			Text:        scrub(trimmed),
			ToolSummary: toolSummary,
			endOffset:   endOffset,
		}, true
	})
}

func extractSafeMessageText(raw json.RawMessage) (text string, toolCount int, hasToolResult bool) {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str, 0, false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", 0, false
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "tool_use":
			toolCount++
		case "tool_result":
			hasToolResult = true
		}
	}
	return strings.Join(parts, "\n\n"), toolCount, hasToolResult
}

func isInboxBurst(s string) bool {
	return strings.HasPrefix(s, "[dev boss inbox]") || strings.HasPrefix(s, "<system-reminder>")
}

func summarizeInboxBurst(s string) string {
	if strings.HasPrefix(s, "<system-reminder>") {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	var items []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || l == "[dev boss inbox]" || strings.HasPrefix(l, "---") {
			continue
		}
		items = append(items, strings.TrimPrefix(l, "- "))
	}
	if len(items) == 0 {
		return "Boss inbox update"
	}
	if len(items) == 1 {
		return firstLineClip(items[0], 140)
	}
	return fmt.Sprintf("Boss inbox: %s (+%d more)", firstLineClip(items[0], 100), len(items)-1)
}

func firstLineClip(s string, maxLen int) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l != "" {
			r := []rune(l)
			if len(r) > maxLen {
				return string(r[:maxLen-1]) + "…"
			}
			return l
		}
	}
	return ""
}
