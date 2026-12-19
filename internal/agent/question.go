package agent

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/ppf/dev/internal/tmux"
)

// OptQuestion is the pane option holding the Question a Claude pane's dialog asks.
const OptQuestion = "@agent_question"

// AskUserQuestion is Claude's question tool.
const AskUserQuestion = "AskUserQuestion"

// OpenCodeAsk is OpenCode's question tool: a Question of it has the Questions its form asks.
const OpenCodeAsk = "question"

// maxDetail bounds each text kept (a command, a question, an option's description): the option is read on
// every boss refresh, and tmux caps a command's size.
const maxDetail = 300

// Question is what a Claude PermissionRequest (or PreToolUse of AskUserQuestion) hook says a dialog asks:
// AskUserQuestion's questions, or the tool a permission prompt is for with its command, file or URL.
// It says what the dialog asks, not whether it's still open: an auto-approved tool reports it too.
type Question struct {
	Tool        string `json:"tool"`
	Nonce       string `json:"nonce,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
	Command     string `json:"command,omitempty"`
	File        string `json:"file,omitempty"`
	URL         string `json:"url,omitempty"`
	Description string `json:"description,omitempty"`
	Questions   []Ask  `json:"questions,omitempty"`
	// Taken is another call of the pane, which the user took to the terminal while this one waits on the manager page
	Taken string `json:"taken,omitempty"`
}

// Ask is one of AskUserQuestion's questions.
type Ask struct {
	Question    string   `json:"question"`
	Header      string   `json:"header"`
	Options     []Choice `json:"options"`
	MultiSelect bool     `json:"multiSelect"`
}

// Choice is an Ask option.
type Choice struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// Recommended reports c marked as the recommended option. AskUserQuestion has no such field: it is a label
// convention, "(Recommended)" in the label (as in "Restart it (Recommended)").
func (c Choice) Recommended() bool {
	return strings.Contains(c.Label, "(Recommended)")
}

// HookQuestion reads the Question from a PermissionRequest or PreToolUse hook's input; ok=false for other
// events, a PreToolUse of another tool, or input without a tool. Only the fields a dialog shows are kept:
// a Write's content can be huge.
func HookQuestion(input []byte) (Question, bool) {
	var e struct {
		Event     string `json:"hook_event_name"`
		Tool      string `json:"tool_name"`
		ToolUseID string `json:"tool_use_id"`
		Input     struct {
			Command     string `json:"command"`
			File        string `json:"file_path"`
			URL         string `json:"url"`
			Description string `json:"description"`
			Questions   []Ask  `json:"questions"`
		} `json:"tool_input"`
	}
	if json.Unmarshal(input, &e) != nil || e.Event != "PermissionRequest" && e.Event != "PreToolUse" || e.Tool == "" {
		return Question{}, false
	}
	if e.Event == "PreToolUse" && e.Tool != AskUserQuestion {
		return Question{}, false
	}
	truncated := len([]rune(e.Input.Command)) > maxDetail ||
		len([]rune(e.Input.File)) > maxDetail ||
		len([]rune(e.Input.URL)) > maxDetail ||
		len([]rune(e.Input.Description)) > maxDetail
	for i := range e.Input.Questions {
		a := &e.Input.Questions[i]
		if len([]rune(a.Question)) > maxDetail {
			truncated = true
		}
		a.Question = cut(a.Question)
		for k := range a.Options {
			if len([]rune(a.Options[k].Label)) > maxDetail || len([]rune(a.Options[k].Description)) > maxDetail {
				truncated = true
			}
			a.Options[k].Label, a.Options[k].Description = cut(a.Options[k].Label), cut(a.Options[k].Description)
		}
	}
	return Question{
		Tool:        e.Tool,
		Nonce:       strings.TrimSpace(e.ToolUseID),
		Truncated:   truncated,
		Command:     cut(e.Input.Command),
		File:        cut(e.Input.File),
		URL:         cut(e.Input.URL),
		Description: cut(e.Input.Description),
		Questions:   e.Input.Questions,
	}, true
}

// EnsureNonce sets a random per-dialog nonce on q when the hook payload carried no tool_use_id.
func (q *Question) EnsureNonce() {
	if q == nil || q.Nonce != "" {
		return
	}
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	q.Nonce = hex.EncodeToString(buf[:])
}

// Pick is the answer the user picked or typed for one AskUserQuestion question, with its options' labels.
type Pick struct {
	Question string
	Answer   string
	Labels   []string
}

// Typed reports an answer typed under Other: none of p's options' labels, when it has any.
func (p Pick) Typed() bool {
	return p.Answer != "" && len(p.Labels) > 0 && !slices.ContainsFunc(p.Labels, func(l string) bool { return strings.TrimSpace(l) == p.Answer })
}

// String is p as the user's words: "<question> picked <answer>".
func (p Pick) String() string { return p.Question + " picked " + p.Answer }

// HookPick is the user's picks in a PostToolUse hook's input of AskUserQuestion, one per question in order (Answer ""
// for one left unanswered); none for other input or no answer at all (a dismissed dialog).
func HookPick(input []byte) []Pick {
	var e struct {
		Event string `json:"hook_event_name"`
		Tool  string `json:"tool_name"`
		Input struct {
			Questions []Ask             `json:"questions"`
			Answers   map[string]string `json:"answers"`
		} `json:"tool_input"`
	}
	if json.Unmarshal(input, &e) != nil || e.Event != "PostToolUse" || e.Tool != AskUserQuestion {
		return nil
	}
	picks := make([]Pick, len(e.Input.Questions))
	answered := false
	for i, q := range e.Input.Questions {
		picks[i] = Pick{Question: q.Question, Answer: strings.TrimSpace(e.Input.Answers[q.Question])}
		for _, o := range q.Options {
			picks[i].Labels = append(picks[i].Labels, o.Label)
		}
		answered = answered || picks[i].Answer != ""
	}
	if !answered {
		return nil
	}
	return picks
}

// Ask is what q asks in one line: the first question of AskUserQuestion, or of an OpenCode form, with its options'
// labels and how many follow it, or the tool a permission is for with its command, file or URL.
func (q Question) Ask() string {
	if (q.Tool == AskUserQuestion || q.Tool == OpenCodeAsk) && len(q.Questions) > 0 {
		a := q.Questions[0]
		s := a.Question
		if len(a.Options) > 0 {
			labels := make([]string, len(a.Options))
			for i, c := range a.Options {
				labels[i] = c.Label
			}
			s += " (" + strings.Join(labels, " / ") + ")"
		}
		if more := len(q.Questions) - 1; more > 0 {
			s += fmt.Sprintf(" +%d more", more)
		}
		return s
	}
	if d := cmp.Or(q.Command, q.File, q.URL, q.Description); d != "" {
		return "allow " + q.Tool + ": " + d
	}
	return "allow " + q.Tool
}

// Shows reports whether screen shows q's dialog: its first question, else a permission's "Do you want" (Claude)
// or active agy dialog title and body with its file name, command, URL, or title (up to maxNeedle), ignoring how
// the screen wraps or styles it.
func (q Question) Shows(screen string) bool {
	rawScreen := screen
	screen = ansi.Strip(screen)
	var s string
	switch {
	case q.Tool == AskUserQuestion && len(q.Questions) > 0:
		s, screen = q.Questions[0].Question, dropGutter(screen)
	case q.File != "":
		s = filepath.Base(q.File)
	default:
		s = cmp.Or(q.Command, q.URL, q.Description, q.Tool)
	}
	r := []rune(squeeze(strings.TrimSuffix(s, "…")))
	if len(r) == 0 {
		return false
	}
	needle := string(r[:min(len(r), maxNeedle)])
	sq := squeeze(screen)
	if q.Tool == AskUserQuestion {
		return strings.Contains(sq, needle)
	}
	if title, body, ok := agyDialogParts(rawScreen); ok {
		if q.Description == "" {
			return false
		}
		desc := []rune(squeeze(strings.TrimSuffix(q.Description, "…")))
		if len(desc) == 0 || !strings.Contains(squeeze(title), string(desc[:min(len(desc), maxNeedle)])) {
			return false
		}
		return strings.Contains(squeeze(body+"\n"+title), needle)
	}
	// A command may have a │ of its own at a line's start
	return strings.Contains(sq, "Doyouwant") && (strings.Contains(squeeze(dropGutter(screen)), needle) || strings.Contains(sq, needle))
}

// agyDialogParts extracts the active agy numbered-option dialog's title and body from the bottom of a
// screen capture (with or without ANSI escapes); ok=false when no agy dialog is open.
func agyDialogParts(screen string) (title, body string, ok bool) {
	raw := strings.Split(screen, "\n")
	plain := make([]string, len(raw))
	for i, l := range raw {
		plain[i] = strings.TrimSpace(ansi.Strip(l))
	}
	for len(plain) > 0 && plain[len(plain)-1] == "" {
		plain = plain[:len(plain)-1]
	}
	if len(plain) == 0 {
		return "", "", false
	}
	hasFooter := strings.HasPrefix(plain[len(plain)-1], "esc to cancel")
	for i := len(plain) - 1; !hasFooter && i >= 0 && i >= len(plain)-3; i-- {
		hasFooter = strings.Contains(plain[i], "↑/↓ Navigate")
	}
	if !hasFooter {
		return "", "", false
	}
	lastOpt := -1
	for i := len(plain) - 1; i >= 0 && i >= len(plain)-6; i-- {
		if agyNumbered(plain[i]) {
			lastOpt = i
			break
		}
	}
	if lastOpt < 0 {
		return "", "", false
	}
	shellDeny := strings.HasSuffix(plain[lastOpt], ". No, cancel")
	firstOpt, hasCursor, crossedBlank := -1, false, false
	for i := lastOpt; i >= 0 && i >= lastOpt-40; i-- {
		l := plain[i]
		if agyRule(l) || (l == "" && !shellDeny) {
			break
		}
		if l == "" {
			crossedBlank = true
			continue
		}
		if agyNumbered(l) {
			if strings.HasPrefix(l, "> ") {
				hasCursor = true
			}
			trimmed := strings.TrimPrefix(l, "> ")
			if trimmed == "1. Yes, run command" || (!crossedBlank && strings.HasPrefix(trimmed, "1.")) {
				firstOpt = i
				break
			}
		}
	}
	if firstOpt < 0 || !hasCursor {
		return "", "", false
	}
	i := firstOpt - 1
	for i >= 0 && plain[i] == "" {
		i--
	}
	var titleLines []string
	for ; i >= 0 && len(titleLines) < 4 && plain[i] != "" && !agyRule(plain[i]); i-- {
		titleLines = append([]string{plain[i]}, titleLines...)
	}
	if len(titleLines) == 0 {
		return "", "", false
	}
	title = strings.Join(titleLines, " ")
	titleStart := i + 1
	ruleIdx := -1
	for r := titleStart - 1; r >= 0 && r >= titleStart-40; r-- {
		if agyDialogStop(plain[r]) {
			break
		}
		if agyRule(plain[r]) {
			ruleIdx = r
			break
		}
	}
	if ruleIdx >= 0 {
		return title, strings.Join(plain[ruleIdx+1:titleStart], "\n"), true
	}
	return title, agyClippedBody(raw, plain, titleStart, title), true
}

func agyFooterLine(l string) bool {
	return l == "esc to cancel" ||
		strings.HasPrefix(l, "esc to cancel ") ||
		l == "↑/↓ Navigate" ||
		strings.HasPrefix(l, "↑/↓ Navigate ")
}

func agyTurnStop(l string) bool {
	return strings.HasPrefix(l, "> ") ||
		strings.HasPrefix(l, "● ") ||
		strings.HasPrefix(l, "⎿")
}

func agyDialogStop(l string) bool {
	return agyTurnStop(l) || agyFooterLine(l)
}

func agyBodyLabel(l string) bool {
	if len(l) < 2 || !strings.HasSuffix(l, ":") {
		return false
	}
	for i, r := range l[:len(l)-1] {
		if i == 0 && !unicode.IsUpper(r) {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func agyLeadingSGR(s string) string {
	s = strings.TrimLeft(s, " \t")
	i := 0
	for strings.HasPrefix(s[i:], "\x1b[") {
		end := strings.IndexByte(s[i+2:], 'm')
		if end < 0 {
			break
		}
		i += 2 + end + 1
	}
	return s[:i]
}

func agyBoldSGR(sgr string) bool {
	for len(sgr) > 0 {
		if !strings.HasPrefix(sgr, "\x1b[") {
			return false
		}
		end := strings.IndexByte(sgr[2:], 'm')
		if end < 0 {
			return false
		}
		params := strings.Split(sgr[2:2+end], ";")
		for i := 0; i < len(params); i++ {
			switch params[i] {
			case "1":
				return true
			case "38", "48":
				if i+1 < len(params) {
					switch params[i+1] {
					case "5":
						i += 2
					case "2":
						i += 4
					}
				}
			}
		}
		sgr = sgr[2+end+1:]
	}
	return false
}

func agyFileOpLabel(l string) bool {
	switch l {
	case "Read:", "Write:", "Edit:", "Delete:", "Create:", "Update:",
		"Modify:", "Remove:", "List:", "Access:", "Move:", "Copy:",
		"Rename:", "Append:", "Search:", "File:", "Path:":
		return true
	}
	return false
}

func agyStyledPathContinuation(raw []string, m int) bool {
	if m <= 0 || m >= len(raw) {
		return false
	}
	cur := agyLeadingSGR(raw[m])
	return cur != "" && !agyBoldSGR(cur) && cur == agyLeadingSGR(raw[m-1])
}

// agyClippedBody returns the active clipped agy dialog's body when its header and top rule scrolled
// offscreen, bounded by the nearest explicit permission marker matching title.
func agyClippedBody(raw, plain []string, titleStart int, title string) string {
	end := titleStart - 1
	for end >= 0 && plain[end] == "" {
		end--
	}
	if end < 0 {
		return ""
	}
	lo := max(0, titleStart-40)
	lowTitle := strings.ToLower(title)
	switch {
	case lowTitle == "run this command?":
		for m := end; m >= lo; m-- {
			l := plain[m]
			if l == "Requesting permission for:" {
				var body []string
				for _, b := range plain[m+1 : end+1] {
					if b != "" {
						body = append(body, b)
					}
				}
				return strings.Join(body, "\n")
			}
			if agyRule(l) || agyTurnStop(l) {
				break
			}
		}
	case strings.HasPrefix(lowTitle, "allow access to ") && strings.HasSuffix(lowTitle, "?"):
		for m := end; m >= lo; m-- {
			l := plain[m]
			if l == "" || agyRule(l) || agyDialogStop(l) {
				break
			}
			if agyBodyLabel(l) {
				if m > lo && agyStyledPathContinuation(raw, m) {
					continue
				}
				if m < end && (strings.HasPrefix(plain[m+1], "/") || strings.HasPrefix(plain[m+1], "~/")) {
					return strings.Join(plain[m+1:end+1], "\n")
				}
				if agyFileOpLabel(l) || (m < len(raw) && agyBoldSGR(agyLeadingSGR(raw[m]))) {
					return ""
				}
			}
		}
	}
	return ""
}

func agyRule(l string) bool { return len([]rune(l)) >= 10 && strings.Trim(l, "─") == "" }

func agyNumbered(l string) bool {
	s := strings.TrimPrefix(l, "> ")
	digits := strings.TrimLeftFunc(s, unicode.IsDigit)
	return len(digits) < len(s) && strings.HasPrefix(digits, ".")
}

// maxNeedle bounds how much of a question or command must show: a long one may be cut on screen.
const maxNeedle = 200

// squeeze drops s's whitespace.
func squeeze(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// dropGutter drops the │ Claude Code draws before each line of a question or command that takes more than one.
func dropGutter(screen string) string {
	lines := strings.Split(screen, "\n")
	for i, l := range lines {
		if t := strings.TrimLeft(l, " "); strings.HasPrefix(t, "│") {
			lines[i] = strings.TrimPrefix(t, "│")
		}
	}
	return strings.Join(lines, "\n")
}

func cut(s string) string {
	if r := []rune(s); len(r) > maxDetail {
		return string(r[:maxDetail-1]) + "…"
	}
	return s
}

// RecordQuestion writes q to pane's OptQuestion; Record unsets it once the pane stops waiting.
func RecordQuestion(c *tmux.Client, pane string, q Question) error {
	data, err := json.Marshal(q)
	if err != nil {
		return err
	}
	_, err = c.Run("set-option", "-p", "-t", pane, OptQuestion, string(data))
	return err
}

// ParseQuestion reads an OptQuestion value; ok=false when unset or malformed.
func ParseQuestion(v string) (Question, bool) {
	var q Question
	if v == "" || json.Unmarshal([]byte(v), &q) != nil || q.Tool == "" {
		return Question{}, false
	}
	return q, true
}

// OpenCodeForm is the question of an OpenCode form asking asks, each text cut to what the pane option takes.
func OpenCodeForm(asks []Ask) Question {
	q := Question{Tool: OpenCodeAsk}
	for _, a := range asks {
		a.Question, a.Header, a.Options = cut(a.Question), cut(a.Header), slices.Clone(a.Options)
		for i, o := range a.Options {
			a.Options[i] = Choice{Label: cut(o.Label), Description: cut(o.Description)}
		}
		q.Questions = append(q.Questions, a)
	}
	return q
}

// OpenCodeQuestion is the permission question of an OpenCode request: what it asks to do (action: edit, shell,
// subagent …) on its resources (files, commands).
func OpenCodeQuestion(action string, resources []string) Question {
	what := cut(strings.Join(resources, " · "))
	q := Question{Tool: action}
	switch action {
	case "edit", "read", "write":
		q.File = what
	case "shell":
		q.Command = what
	case "webfetch":
		q.URL = what
	default:
		q.Description = what
	}
	return q
}
