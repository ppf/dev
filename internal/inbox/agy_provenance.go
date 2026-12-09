package inbox

import (
	"bufio"
	"bytes"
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
)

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
	if after != "" && strings.TrimSpace(after) != "" && !strings.HasPrefix(after, "\n<") {
		return "", false
	}
	return rest[:idx], true
}

type agyTurnEntry struct {
	row             agyRow
	uuid            string
	rawText         string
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
		// A last line without its newline is still being written.
		if errors.Is(err, io.EOF) {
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
			hasImg := hasAgyMedia(row.Media) ||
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
				rawOK:           rawOK,
				hasImage:        hasImg,
				at:              at,
				offset:          lineStart,
				prevHumanOffset: lastHumanOffset,
			}
			if row.Source == "USER_EXPLICIT" && row.StepIndex != nil && rawOK && !devPrompt(rawText) {
				lastHumanOffset = lineStart
				allHumans = append(allHumans, HumanRowSummary{
					UUID:       uuid,
					Offset:     lineStart,
					At:         at,
					TextSHA256: ExactSum(CanonicalUserText(rawText)),
					HasImage:   hasImg,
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
	case devPrompt(last.rawText):
		return Go{}, "the latest message here is one dev typed, not the user's"
	case last.hasImage:
		return Go{}, "the user's latest message carries an image, which stays on a hand-on approval card"
	}
	// Strip <pasted_content> blocks and image markers before checking quoted words.
	cleaned := pasted.ReplaceAllString(last.rawText, "\x00")
	cleaned = imageMarker.ReplaceAllString(cleaned, "\x00")
	cleaned = strings.ReplaceAll(cleaned, "[image]", "\x00")
	typed := strings.TrimSpace(cleaned)
	switch {
	case strings.Trim(typed, "\x00 \t\n") == "":
		return Go{}, "the user's latest message is pasted text, not typed"
	case !holds(fold(typed), fold(words)):
		return Go{}, fmt.Sprintf("%q is not in the user's latest message", words)
	}
	return Go{
		UUID:            last.uuid,
		Text:            strings.ReplaceAll(typed, "\x00", " "),
		RawText:         last.rawText,
		At:              last.at,
		HasImage:        last.hasImage,
		Offset:          last.offset,
		PrevHumanOffset: last.prevHumanOffset,
	}, ""
}
