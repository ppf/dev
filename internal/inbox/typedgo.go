package inbox

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
)

// Provenance channels recorded for no-card work handoffs (--go / --command).
const (
	SourceTyped      = "typed"
	SourcePage       = "page"
	SourceSuggestion = "suggestion"
)

// Go is the user's latest message in the manager's transcript that passed dev's provenance gate (--go or --command).
//
// Hard exclusions enforced by dev in code:
//   - Provenance: must be a non-sidechain human user message (typed/queued, authenticated /manager page send, or
//     suggestion_accepted immediately following the manager's own assistant text message with nothing in between).
//     Rejects peer (inbox batches/relayed messages), plugin, task-notification, hookText, AskUserQuestion picks,
//     dev-typed system prompts, unknown origins, and unreadable rows.
//   - Paste/image hygiene: <pasted_content> blocks and [Image #N] markers are stripped before checking quoted words;
//     pasted-only and image-only messages are refused.
//   - Walk-back safety: newer messages with withdrawal words or an AskUserQuestion after the message block walk-back;
//     accepted suggestions never match via walk-back.
//   - One-shot ClaimGo, page replay binding, and auto-fallback to mandatory cards (3/20 or 2 consecutive false starts).
//
// Semantic exclusions (cost, access/secrets, sending to people, hard-to-reverse steps, large/multi-message scope like
// #194, and non-orders like conditions/prohibitions/quotes/consent challenges) are judged by the manager via its rules.
// HumanRowSummary summarizes an earlier human user row in the transcript so ClaimPageUserSend can distinguish
// previously consumed /manager web sends from unaccounted-for pending web sends without falling through.
type HumanRowSummary struct {
	UUID               string
	Offset             int64
	At                 time.Time
	TextSHA256         string
	StrippedTextSHA256 string
	HasImage           bool
	PageNonce          string
}

type Go struct {
	UUID            string            // transcript UUID (or "<uuid> <boss>" when claimed per-boss for --command)
	Text            string            // user's own words, pasted blocks and image markers removed
	RawText         string            // raw message text as written in the transcript (for exact page UserSendRecord matching)
	Source          string            // SourceTyped, SourcePage, or SourceSuggestion
	At              time.Time         // transcript row timestamp (zero when absent/unparseable)
	HasImage        bool              // true when the message includes an image block, [Image #N] marker, or image companion row
	Offset          int64             // byte offset of this row in the transcript file (-1 if unknown)
	PrevHumanOffset int64             // byte offset of the immediately preceding human user row (-1 if none)
	PriorHumans     []HumanRowSummary // earlier human user rows in this transcript before Offset
	PageMsgID       string            // authenticated /manager client_msg_id when Source == SourcePage
	PageDevice      string            // paired device identifier when Source == SourcePage
	PageNonce       string            // per-delivery correlation nonce embedded by /manager for agy turns
}

// entry is the part of a Claude Code transcript line the provenance gate reads: Origin and PromptSource mark a prompt's
// sender (human typed/queued/suggestion_accepted, peer, plugin, task-notification), ToolUseResult.answers an
// AskUserQuestion pick.
type entry struct {
	Type         string `json:"type"`
	UUID         string `json:"uuid"`
	SessionID    string `json:"sessionId"`
	Timestamp    string `json:"timestamp"`
	IsSidechain  bool   `json:"isSidechain"`
	IsMeta       bool   `json:"isMeta"`
	HookText     bool   `json:"hookText"`
	PromptSource string `json:"promptSource"`
	Origin       *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Message       struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`

	// afterManagerText is set by readTurn when this user message immediately followed a main-session assistant text
	// reply with no intervening peer/hook/plugin/task/pick/tool/AskUserQuestion row.
	afterManagerText bool
	offset           int64
	prevHumanOffset  int64
	companionImage   bool
}

func (e entry) at() time.Time {
	if e.Timestamp == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, e.Timestamp); err == nil {
		return t
	}
	return time.Time{}
}

// pick reports e an AskUserQuestion pick: a tool result holding the user's answers.
func (e entry) pick() bool {
	var r struct {
		Answers json.RawMessage `json:"answers"`
	}
	return len(e.ToolUseResult) > 0 && e.ToolUseResult[0] == '{' && json.Unmarshal(e.ToolUseResult, &r) == nil && r.Answers != nil
}

// message reports e something said to the session: a prompt from anyone, a hook's text, a pick or a user line dev
// doesn't know (refused); not a tool result or a prompt's companion row (an image, a skill's text).
func (e entry) message() bool {
	if e.Type != "user" || e.IsSidechain {
		return false
	}
	if e.Origin != nil || e.HookText || e.pick() {
		return true
	}
	return !e.IsMeta && len(e.ToolUseResult) == 0 && !bytes.Contains(e.Message.Content, []byte(`"type":"tool_result"`))
}

// text is e's message text, its text blocks joined.
func (e entry) text() string {
	var s string
	if json.Unmarshal(e.Message.Content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(e.Message.Content, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// hasImage reports whether e carries an image content block, an [Image #N] marker, or a companion image row.
func (e entry) hasImage() bool {
	if e.companionImage || imageMarker.MatchString(e.text()) {
		return true
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) == nil {
		for _, b := range blocks {
			if b.Type == "image" {
				return true
			}
		}
	}
	return false
}

var (
	pasted      = regexp.MustCompile(`(?s)<pasted_content[ >].*?</pasted_content[^>]*>`)
	imageMarker = regexp.MustCompile(`\[Image #\d+\]`)
)

// midTurn reads a queued_command attachment (a message sent mid-turn) as e.
// queued is true for any non-sidechain queued_command attachment (including peer/task-notification, which clear
// preceding-manager-proposal state for accepted suggestions); human is true only when the user typed it.
func midTurn(line []byte) (e entry, queued, human bool, err error) {
	var a struct {
		UUID        string `json:"uuid"`
		SessionID   string `json:"sessionId"`
		Timestamp   string `json:"timestamp"`
		IsSidechain bool   `json:"isSidechain"`
		Attachment  struct {
			Type        string          `json:"type"`
			Prompt      json.RawMessage `json:"prompt"`
			CommandMode string          `json:"commandMode"`
			Origin      *struct {
				Kind string `json:"kind"`
			} `json:"origin"`
		} `json:"attachment"`
	}
	if err := json.Unmarshal(line, &a); err != nil {
		return entry{}, false, false, err
	}
	if a.IsSidechain || a.Attachment.Type != "queued_command" {
		return entry{}, false, false, nil
	}
	var kind string
	if a.Attachment.Origin != nil {
		kind = a.Attachment.Origin.Kind
	}
	// Others' messages withdraw none of the user's words, but they do interrupt a manager proposal before a suggestion.
	switch {
	case kind == "peer" || kind == "task-notification":
		return entry{}, true, false, nil
	case kind != "human" || a.Attachment.CommandMode != "prompt":
		return entry{}, true, false, fmt.Errorf("a message of a kind dev doesn't know came mid-turn (%q, %q)", kind, a.Attachment.CommandMode)
	}
	if a.UUID == "" {
		return entry{}, true, false, errors.New("a queued message without its uuid")
	}
	e = entry{Type: "user", UUID: a.UUID, SessionID: a.SessionID, Timestamp: a.Timestamp, PromptSource: "queued", Origin: a.Attachment.Origin}
	e.Message.Content = a.Attachment.Prompt
	return e, true, true, nil
}

// assistantRow classifies a main-session assistant transcript line:
//   - isAssistant: true for non-sidechain assistant entries
//   - asked: true when it calls AskUserQuestion
//   - proposalText: true when it emits assistant text without calling any tool (a manager reply the user can accept a suggestion on)
func assistantRow(line []byte) (isAssistant, asked, proposalText bool) {
	var e struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Message     struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.IsSidechain {
		return false, false, false
	}
	var plain string
	if json.Unmarshal(e.Message.Content, &plain) == nil {
		return true, false, strings.TrimSpace(plain) != ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return true, false, false
	}
	hasText, hasTool := false, false
	for _, b := range blocks {
		switch b.Type {
		case "tool_use":
			hasTool = true
			if b.Name == "AskUserQuestion" {
				asked = true
			}
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				hasText = true
			}
		}
	}
	return true, asked, hasText && !hasTool && !asked
}

// devPrompt reports text one dev types into a coordinator's pane itself: an inbox batch, a clear's prompt, a resume, a wake.
func devPrompt(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, "[dev ") || t == ResumePrompt || t == OutagePrompt || strings.HasPrefix(t, "Your planned wait ")
}

// devTyped reports exactly the texts dev types into a coordinator's pane. Narrower than devPrompt, which refuses a
// doubtful go: a message of the user's lost here may be the one that withdraws a pick.
func devTyped(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, Header) || strings.HasPrefix(t, "[dev agent clear] ") || t == ResumePrompt || t == OutagePrompt ||
		strings.HasPrefix(t, "Your planned wait until ") && strings.HasSuffix(t, wakeEnd)
}

// withdraws matches words that may take back an order or challenge prior consent, in a newer mid-turn message that
// walk-back to an earlier message would pass. Note: this only blocks walk-back within a turn; it never stops a running task.
var withdraws = regexp.MustCompile(`(^|[^\pL])(stop|czekaj|poczekaj|wstrzymaj|anuluj|cofnij|zostaw|nie rób|nie wysyłaj|nie przekazuj|jednak nie|nie teraz|gdzie ja na to pozwoliłem|gdzie ja na to pozwolilem|kiedy ja na to pozwoliłem|kiedy ja na to pozwolilem|wait|hold|cancel|don't|do not|never mind|nevermind|drop it|scratch that|when did i approve)([^\pL]|$)`)

// PutUpCard is what the manager does when work needs the user's go.
const PutUpCard = "put up a hand-on card (dev todo ask 'Hand on to <boss>: <what>?' --hand-on <boss> --brief-file <file>)"

// askAgain ends every refusal of a typed go.
const askAgain = ": " + PutUpCard

// LatestGo verifies human provenance for --go on the latest turn in the transcript at path (one typed mid-turn too,
// or an accepted suggestion immediately following a manager text reply): dev enforces provenance, paste/image stripping,
// quote presence, and walk-back withdrawal safety, while semantic intent (including orders with questions beside them)
// is judged by the manager.
func LatestGo(path, words string) (Go, error) {
	return latestTyped(path, words, false)
}

// LatestCommand verifies human provenance for --command (per-boss batch orders), using the same provenance gate as LatestGo.
func LatestCommand(path, words string) (Go, error) {
	return latestTyped(path, words, true)
}

func latestTyped(path, words string, command bool) (Go, error) {
	flag := "--go"
	if command {
		flag = "--command"
	}
	if fold(words) == "" {
		return Go{}, errors.New(flag + ": no words quoted" + askAgain)
	}
	turn, base, allHumans, err := readTurn(path, flag)
	if err != nil {
		return Go{}, err
	}
	// Newest first: an earlier message of the turn counts only past newer typed/queued ones that merely lack the words.
	// Accepted suggestions count only as the latest message itself, never via walk-back.
	var first error
	for i := len(turn) - 1; i >= base; i-- {
		allowSuggestion := i == len(turn)-1
		g, why, missing := judgeTyped(turn[i], words, allowSuggestion)
		if why == "" {
			for _, h := range allHumans {
				if h.Offset < g.Offset {
					g.PriorHumans = append(g.PriorHumans, h)
				}
			}
			return g, nil
		}
		if first == nil {
			first = errors.New(flag + ": " + why + askAgain)
		}
		if missing && i > base && withdraws.MatchString(fold(turn[i].text())) {
			return Go{}, errors.New(flag + ": a newer message of the user's may withdraw it" + askAgain)
		}
		if !missing {
			break
		}
	}
	return Go{}, first
}

// readTurn is the latest turn's messages in the transcript at path, flag's name in its refusals, the index of the
// oldest one a go may come from, and summaries of all human rows seen in the transcript.
func readTurn(path, flag string) ([]entry, int, []HumanRowSummary, error) {
	return readTurnWithTail(path, flag, askAgain)
}

func readTurnWithTail(path, flag, tail string) ([]entry, int, []HumanRowSummary, error) {
	if path == "" {
		return nil, 0, nil, errors.New(flag + ": the manager's transcript is unknown" + tail)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("%s: reading the manager's transcript: %w%s", flag, err, tail)
	}
	defer func() { _ = f.Close() }()
	// Latest turn's opener plus the user's mid-turn messages (others' withdraw none of the user's words); base is the
	// oldest one a go may come from, past a question asked or a line dev can't read. prevManagerText tracks whether the
	// immediately preceding main-session event was the manager's own assistant text reply (required for suggestion_accepted).
	var turn []entry
	var allHumans []HumanRowSummary
	var broken error
	asked := false
	base := 0
	prevManagerText := false
	agyTranscript := false
	var curOffset int64
	lastHumanOffset := int64(-1)
	r := bufio.NewReader(f)
	for {
		lineStart := curOffset
		line, err := r.ReadBytes('\n')
		// A last line without its newline is still being written
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, nil, fmt.Errorf("%s: reading the manager's transcript: %w%s", flag, err, tail)
		}
		curOffset += int64(len(line))
		if bytes.Contains(line, []byte(`"type":"USER_INPUT"`)) || bytes.Contains(line, []byte(`"type":"PLANNER_RESPONSE"`)) {
			agyTranscript = true
		}
		if bytes.Contains(line, []byte(`"type":"user"`)) {
			var e entry
			if uerr := json.Unmarshal(line, &e); uerr != nil {
				broken, base, prevManagerText = uerr, len(turn), false
			} else if e.message() {
				e.afterManagerText = prevManagerText
				e.offset = lineStart
				e.prevHumanOffset = lastHumanOffset
				if e.Origin != nil && e.Origin.Kind == "human" && !e.HookText {
					lastHumanOffset = lineStart
					et := e.text()
					allHumans = append(allHumans, HumanRowSummary{
						UUID:               e.UUID,
						Offset:             lineStart,
						At:                 e.at(),
						TextSHA256:         ExactSum(CanonicalUserText(et)),
						StrippedTextSHA256: ExactSum(canonicalTextWithoutImages(et)),
						HasImage:           e.hasImage() || ContainsImagePath(et),
					})
				}
				turn, asked, broken, base, prevManagerText = []entry{e}, false, nil, 0, false
			} else if e.Type == "user" && !e.IsSidechain {
				// Tool result or companion row inside an ongoing turn: not a fresh manager proposal.
				if e.IsMeta && len(turn) > 0 && bytes.Contains(line, []byte(`[Image:`)) {
					turn[len(turn)-1].companionImage = true
					if len(allHumans) > 0 && allHumans[len(allHumans)-1].Offset == turn[len(turn)-1].offset {
						allHumans[len(allHumans)-1].HasImage = true
					}
				}
				prevManagerText = false
			}
		}
		if bytes.Contains(line, []byte(`"queued_command"`)) {
			if e, queued, human, merr := midTurn(line); merr != nil {
				broken, base, prevManagerText = merr, len(turn), false
			} else if queued {
				prevManagerText = false
				// Any subsequent queued interruption invalidates an accepted suggestion already saved in turn.
				for i := range turn {
					if turn[i].PromptSource == "suggestion_accepted" {
						turn[i].afterManagerText = false
					}
				}
				if human {
					e.offset = lineStart
					e.prevHumanOffset = lastHumanOffset
					lastHumanOffset = lineStart
					et := e.text()
					allHumans = append(allHumans, HumanRowSummary{
						UUID:               e.UUID,
						Offset:             lineStart,
						At:                 e.at(),
						TextSHA256:         ExactSum(CanonicalUserText(et)),
						StrippedTextSHA256: ExactSum(canonicalTextWithoutImages(et)),
						HasImage:           e.hasImage() || ContainsImagePath(et),
					})
					turn, asked, broken = append(turn, e), false, nil
				}
			}
		}
		if bytes.Contains(line, []byte(`"type":"assistant"`)) || bytes.Contains(line, []byte(`"name":"AskUserQuestion"`)) {
			if isAsst, isAsk, isProposal := assistantRow(line); isAsst {
				if isAsk {
					asked, base, prevManagerText = true, len(turn), false
				} else if isProposal {
					prevManagerText = true
				} else {
					prevManagerText = false
				}
			}
		}
	}
	if broken != nil {
		return nil, 0, nil, fmt.Errorf("%s: a message in the manager's transcript can't be read: %w%s", flag, broken, tail)
	}
	if len(turn) == 0 {
		if agyTranscript {
			return nil, 0, nil, errors.New(flag + ": agy transcript provenance cannot be verified like Claude's yet" + tail)
		}
		return nil, 0, nil, errors.New(flag + ": the user has said nothing here yet" + tail)
	}
	if asked {
		return nil, 0, nil, errors.New(flag + ": a question was asked after the user's latest message" + tail)
	}
	if base == len(turn) {
		return nil, 0, nil, errors.New(flag + ": a line dev can't read came after the user's latest message" + tail)
	}
	return turn, base, allHumans, nil
}

// judgeTyped evaluates last under dev's provenance gate: why it is refused, "" when it passes; missing reports a
// typed/queued user message that only lacks the quoted words (never true for suggestion_accepted so walk-back stops).
func judgeTyped(last entry, words string, allowSuggestion bool) (g Go, why string, missing bool) {
	text := last.text()
	if why = typedRefusal(last, text, allowSuggestion); why != "" {
		return Go{}, why, false
	}
	// A pasted block, image marker, or local image path splits the typed words: no phrase across one,
	// and quotes must come strictly from user-typed text, never image filenames/paths.
	cleaned := pasted.ReplaceAllString(text, " \x00 ")
	cleaned = imageMarker.ReplaceAllString(cleaned, " \x00 ")
	cleaned = strings.ReplaceAll(cleaned, "[image]", " \x00 ")
	cleaned = RedactImagePaths(cleaned, " \x00 ")
	typed := strings.TrimSpace(cleaned)
	switch {
	case strings.Trim(typed, "\x00 \t\n") == "":
		if last.hasImage() || ContainsImagePath(text) {
			why = "the user's latest message carries an image without typed text, which stays on a hand-on approval card"
		} else {
			why = "the user's latest message is pasted text, not typed"
		}
	case !holds(fold(typed), fold(words)):
		why = fmt.Sprintf("%q is not in the user's latest message", words)
		missing = last.PromptSource != "suggestion_accepted"
	default:
		src := SourceTyped
		if last.PromptSource == "suggestion_accepted" {
			src = SourceSuggestion
		}
		return Go{
			UUID:            last.UUID,
			Text:            strings.TrimSpace(strings.ReplaceAll(typed, "\x00", " ")),
			RawText:         text,
			Source:          src,
			At:              last.at(),
			HasImage:        last.hasImage(),
			Offset:          last.offset,
			PrevHumanOffset: last.prevHumanOffset,
		}, "", false
	}
	return Go{}, why, missing
}

// typedRefusal is why last fails dev's human-provenance gate, "" when it passes.
// Source-independent hard exclusions (UUID, pick, HookText, devPrompt, origin) are always enforced BEFORE
// selecting between typed/queued and suggestion_accepted channels.
func typedRefusal(last entry, text string, allowSuggestion bool) (why string) {
	switch {
	case last.UUID == "":
		why = "the user's latest message has no uuid dev can claim"
	case last.pick():
		why = "the user's latest words here are a pick, not a typed message"
	case last.HookText:
		why = "the latest message here is a hook's text (an inbox batch), not the user's"
	case devPrompt(text):
		why = "the latest message here is one dev typed, not the user's"
	case last.Origin == nil:
		why = "the latest message here is of a kind dev doesn't know"
	case last.Origin.Kind == "peer":
		why = "the latest message here is another session's (an inbox batch or a relayed message), not the user's"
	case last.Origin.Kind == "plugin":
		why = "the latest message here is a plugin's prompt, not the user's"
	case last.Origin.Kind != "human":
		why = fmt.Sprintf("the latest message here is a %s, not the user's", last.Origin.Kind)
	case last.PromptSource == "suggestion_accepted":
		switch {
		case !allowSuggestion:
			why = fmt.Sprintf("the user's latest message came as %q, not typed", last.PromptSource)
		case !last.afterManagerText:
			why = "the accepted suggestion did not immediately follow a manager message"
		}
	case last.PromptSource != "typed" && last.PromptSource != "queued":
		why = fmt.Sprintf("the user's latest message came as %q, not typed", last.PromptSource)
	}
	return why
}

// Quotes reports whether text holds words as whole words, case, whitespace and quotes aside, as a go's match does.
func Quotes(text, words string) bool {
	return holds(fold(text), fold(words))
}

// holds reports words in text as whole words: "tak" is not in "takeover".
func holds(text, words string) bool {
	return regexp.MustCompile(`(^|[^\pL\pN])` + regexp.QuoteMeta(words) + `([^\pL\pN]|$)`).MatchString(text)
}

// fold is s in lower case with whitespace and quotes around words collapsed, for a quote's match.
func fold(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.Trim(s, ` "'„”“`)), " "))
}
