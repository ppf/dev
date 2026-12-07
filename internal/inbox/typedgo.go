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
	"slices"
	"strings"
)

// Go is the user's latest message in the manager's transcript, typed by them, which a --kind work send quotes (--go or
// --command).
type Go struct {
	UUID string
	Text string // its typed words, pasted blocks left out
}

// entry is the part of a Claude Code transcript line the typed go reads: Origin and PromptSource mark a prompt's
// sender (human typed, peer, plugin, task-notification), ToolUseResult.answers an AskUserQuestion pick.
type entry struct {
	Type          string `json:"type"`
	UUID          string `json:"uuid"`
	PromptID      string `json:"promptId"`
	SessionID     string `json:"sessionId"`
	IsSidechain   bool   `json:"isSidechain"`
	IsMeta        bool   `json:"isMeta"`
	TurnCompanion bool   `json:"turnCompanion"`
	HookText      bool   `json:"hookText"`
	PromptSource  string `json:"promptSource"`
	Origin        *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Message       struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	imagePaths []string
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

var (
	pasted      = regexp.MustCompile(`(?s)<pasted_content[ >].*?</pasted_content[^>]*>`)
	imageMarker = regexp.MustCompile(`\[Image #\d+\]`)
	// A URL, whose query's "?" is no question
	url = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://\S+`)
)

// midTurn reads a queued command, including peer messages when checking the latest picture.
func midTurn(line []byte, screenshot bool) (e entry, found bool, err error) {
	var a struct {
		UUID        string `json:"uuid"`
		SessionID   string `json:"sessionId"`
		IsSidechain bool   `json:"isSidechain"`
		Attachment  struct {
			Type        string          `json:"type"`
			Prompt      json.RawMessage `json:"prompt"`
			CommandMode string          `json:"commandMode"`
			SourceUUID  string          `json:"source_uuid"`
			ImagePaths  []string        `json:"inlinedImagePaths"`
			Origin      *struct {
				Kind string `json:"kind"`
			} `json:"origin"`
		} `json:"attachment"`
	}
	if err := json.Unmarshal(line, &a); err != nil {
		return entry{}, false, err
	}
	if a.IsSidechain || a.Attachment.Type != "queued_command" {
		return entry{}, false, nil
	}
	var kind string
	if a.Attachment.Origin != nil {
		kind = a.Attachment.Origin.Kind
	}
	// Others' messages withdraw none of the user's words; one of a kind dev doesn't know might be theirs
	switch {
	case !screenshot && (kind == "peer" || kind == "task-notification"):
		return entry{}, false, nil
	case kind == "human" && a.Attachment.CommandMode != "prompt", !screenshot && kind != "human":
		return entry{}, false, fmt.Errorf("a message of a kind dev doesn't know came mid-turn (%q, %q)", kind, a.Attachment.CommandMode)
	}
	if a.UUID == "" {
		return entry{}, false, errors.New("a queued message without its uuid")
	}
	e = entry{Type: "user", UUID: a.UUID, SessionID: a.SessionID, PromptSource: "queued", Origin: a.Attachment.Origin}
	if screenshot {
		e.PromptID, e.imagePaths = a.Attachment.SourceUUID, a.Attachment.ImagePaths
		if e.PromptID != "" {
			e.UUID = e.PromptID
		}
	}
	e.Message.Content = a.Attachment.Prompt
	return e, true, nil
}

// asks reports line a main-session assistant message calling AskUserQuestion.
func asks(line []byte) bool {
	type block struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	var e struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Message     struct {
			Content []block `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.IsSidechain {
		return false
	}
	return slices.Contains(e.Message.Content, block{Type: "tool_use", Name: "AskUserQuestion"})
}

// devPrompt reports text one dev types into a coordinator's pane itself: an inbox batch, a clear's prompt, a wake.
func devPrompt(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, "[dev ") || t == ResumePrompt || strings.HasPrefix(t, "Your planned wait ")
}

// withdraws matches words that may take back an order, in a newer message the walk back to it would pass.
var withdraws = regexp.MustCompile(`(^|[^\pL])(stop|czekaj|poczekaj|wstrzymaj|anuluj|cofnij|zostaw|nie rób|nie wysyłaj|nie przekazuj|jednak nie|nie teraz|wait|hold|cancel|don't|do not|never mind|drop it)([^\pL]|$)`)

// askAgain ends every refusal of a typed go.
const askAgain = `: ask with the hand-on question ("Hand it on" / "Drop it")`

// LatestGo is the user's latest message in the transcript at path (one typed mid-turn too) when they typed it themselves and it holds words:
// refused when the latest message is anyone else's (an inbox batch, another session's, a plugin's, a task's end, a
// hook's text, one dev typed, one dev can't read or doesn't know), a pick, an accepted suggestion, only pasted text,
// doesn't hold words, or an AskUserQuestion was asked after it (even dismissed, it asked instead). An earlier message
// of the turn counts past newer typed ones that only lack the words; mid-turn inbox batches stay unseen.
func LatestGo(path, words string) (Go, error) {
	return latestTyped(path, words, false)
}

// LatestCommand is LatestGo for a plain command (--command), refused also on a "?" outside a URL.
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
	turn, base, err := readTurn(path, flag)
	if err != nil {
		return Go{}, err
	}
	// Newest first: an earlier message of the turn counts only past newer ones that merely lack the words
	var first error
	for i := len(turn) - 1; i >= base; i-- {
		g, why, missing := judgeTyped(turn[i], words, command)
		if why == "" {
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

func readTurn(path, flag string) ([]entry, int, error) {
	screenshot := flag == "--screenshot"
	if path == "" {
		return nil, 0, errors.New(flag + ": the manager's transcript is unknown" + askAgain)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: reading the manager's transcript: %w%s", flag, err, askAgain)
	}
	defer func() { _ = f.Close() }()
	// Latest turn's opener plus the user's mid-turn messages (others' withdraw none of the user's words); base is the
	// oldest one a go may come from, past a question asked or a line dev can't read
	var turn []entry
	var broken error
	asked := false
	base := 0
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		// A last line without its newline is still being written
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, fmt.Errorf("%s: reading the manager's transcript: %w%s", flag, err, askAgain)
		}
		if bytes.Contains(line, []byte(`"type":"user"`)) {
			var e entry
			if uerr := json.Unmarshal(line, &e); uerr != nil {
				broken, base = uerr, len(turn)
			} else if e.message() {
				turn, asked, broken, base = []entry{e}, false, nil, 0
			} else if screenshot && len(turn) != 0 {
				turn[len(turn)-1].addImagePaths(e)
			}
		}
		if bytes.Contains(line, []byte(`"queued_command"`)) {
			if e, found, merr := midTurn(line, screenshot); merr != nil {
				broken, base = merr, len(turn)
			} else if found {
				turn, asked, broken = append(turn, e), false, nil
			}
		}
		if bytes.Contains(line, []byte(`"name":"AskUserQuestion"`)) && asks(line) {
			asked, base = true, len(turn)
		}
	}
	if broken != nil {
		return nil, 0, fmt.Errorf("%s: a message in the manager's transcript can't be read: %w%s", flag, broken, askAgain)
	}
	if len(turn) == 0 {
		return nil, 0, errors.New(flag + ": the user has said nothing here yet" + askAgain)
	}
	if asked {
		return nil, 0, errors.New(flag + ": a question was asked after the user's latest message" + askAgain)
	}
	if base == len(turn) {
		return nil, 0, errors.New(flag + ": a line dev can't read came after the user's latest message" + askAgain)
	}
	return turn, base, nil
}

// judgeTyped is last as a go (a command) holding words: why it isn't one, "" when it is; missing reports it a message
// the user typed that only lacks the words.
func judgeTyped(last entry, words string, command bool) (g Go, why string, missing bool) {
	text := last.text()
	if why = typedRefusal(last, text); why != "" {
		return Go{}, why, false
	}
	// A pasted block or image splits the typed words: no phrase across one
	typed := strings.TrimSpace(imageMarker.ReplaceAllString(pasted.ReplaceAllString(text, "\x00"), "\x00"))
	switch {
	case strings.Trim(typed, "\x00 \t\n") == "":
		why = "the user's latest message is pasted text, not typed"
	case command && strings.ContainsAny(url.ReplaceAllString(typed, ""), "?？"):
		why = "the user's latest message holds a question, not a plain command"
	case strings.HasSuffix(strings.TrimRight(typed, "\x00 \t\n"), "?"):
		why = "the user's latest message is a question, not a go"
	case !holds(fold(typed), fold(words)):
		why, missing = fmt.Sprintf("%q is not in the user's latest message", words), true
	default:
		return Go{UUID: last.UUID, Text: strings.ReplaceAll(typed, "\x00", " ")}, "", false
	}
	return Go{}, why, missing
}

func typedRefusal(last entry, text string) (why string) {
	switch {
	case last.UUID == "":
		why = "the user's latest message has no uuid dev can claim"
	case last.pick():
		why = "the user's latest words here are a pick, not a typed message"
	case last.HookText:
		why = "the latest message here is a hook's text (an inbox batch), not the user's"
	case last.Origin == nil:
		why = "the latest message here is of a kind dev doesn't know"
	case last.Origin.Kind == "peer":
		why = "the latest message here is another session's (an inbox batch or a relayed message), not the user's"
	case last.Origin.Kind == "plugin":
		why = "the latest message here is a plugin's prompt, not the user's"
	case last.Origin.Kind != "human":
		why = fmt.Sprintf("the latest message here is a %s, not the user's", last.Origin.Kind)
	case last.PromptSource != "typed" && last.PromptSource != "queued":
		why = fmt.Sprintf("the user's latest message came as %q, not typed", last.PromptSource)
	case devPrompt(text):
		why = "the latest message here is one dev typed, not the user's"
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
