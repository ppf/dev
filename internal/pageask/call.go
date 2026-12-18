// Package pageask lets the manager page answer a Claude's AskUserQuestion, or a Codex approval of a shell command: the
// hook that runs before the call's dialog (Hold) keeps it open on a unix socket of dev serve (Broker) until a device
// answers it. Question and command texts stay in the two processes' memory: no file, no log.
package pageask

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ppf/dev/internal/agent"
)

// Call is one AskUserQuestion call, or one Codex approval of a shell command.
type Call struct {
	ID       string
	Digest   string // of ID and the call's input, and of a held approval's Cwd: an answer names it, so it counts for this very call only
	Asks     []Ask
	Approval *Approval
	input    map[string]json.RawMessage
}

// Approval is a Codex approval of a shell command.
type Approval struct {
	Tool    string `json:"tool"`
	Command string `json:"command"`
	Reason  string `json:"reason"`
	Sandbox string `json:"sandbox"`
	// Cwd is the folder the command runs in, as its hook says; ParseApproval alone doesn't know it.
	Cwd string `json:"cwd"`
}

// DeniedOnPage is the message for a denied Codex approval.
const DeniedOnPage = "Denied by the user on the manager page"

type Ask struct {
	Question    string   `json:"question"`
	Header      string   `json:"header"`
	MultiSelect bool     `json:"multiSelect"`
	Options     []Option `json:"options"`
}

type Option struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	Preview     string `json:"preview"`
}

// Pick answers one Ask: the options picked, by index, and the user's own words.
type Pick struct {
	Options []int  `json:"options"`
	Text    string `json:"text"`
}

// Parse is the call with id and tool input. A field it doesn't know in a question or an option is an error: the page
// couldn't show the whole question.
func Parse(id string, input json.RawMessage) (Call, error) {
	c := Call{ID: id}
	if strings.TrimSpace(id) == "" {
		return c, errors.New("the call has no id")
	}
	if err := json.Unmarshal(input, &c.input); err != nil {
		return c, errors.New("the call's input isn't a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(c.input["questions"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c.Asks); err != nil || len(c.Asks) == 0 {
		return c, errors.New("the call's questions have a form dev doesn't know")
	}
	// Of a repeated key the last one wins here, and encoding/json takes a key in another case for the same field: the
	// page would show another text than Claude's own window
	var asks []json.RawMessage
	if err := json.Unmarshal(c.input["questions"], &asks); err != nil {
		return c, err
	}
	objects := append([]json.RawMessage{input}, asks...)
	for _, ask := range asks {
		var a struct {
			Options []json.RawMessage `json:"options"`
		}
		if err := json.Unmarshal(ask, &a); err != nil {
			return c, err
		}
		objects = append(objects, a.Options...)
	}
	for _, o := range objects {
		if dup, err := repeatedKeyIn(o, true); err != nil {
			return c, err
		} else if dup != "" {
			return c, fmt.Errorf(`%q is repeated`, dup)
		}
	}
	seen := map[string]bool{}
	for _, a := range c.Asks {
		// Claude takes the answers by the question's text
		if strings.TrimSpace(a.Question) == "" || seen[a.Question] {
			return c, errors.New("a question is empty or asked twice")
		}
		seen[a.Question] = true
		labels := map[string]bool{}
		for _, o := range a.Options {
			if strings.TrimSpace(o.Label) == "" || labels[o.Label] {
				return c, errors.New("an option is empty or there twice")
			}
			labels[o.Label] = true
		}
	}
	d, err := digest(id, input)
	if err != nil {
		return c, err
	}
	c.Digest = d
	return c, nil
}

func digest(id string, input json.RawMessage) (string, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, input); err != nil {
		return "", err
	}
	// Encoding a message escapes HTML's characters on the way to the broker: both sides hash the same form
	var same bytes.Buffer
	json.HTMLEscape(&same, compact.Bytes())
	sum := sha256.Sum256(append([]byte(id+"\n"), same.Bytes()...))
	return hex.EncodeToString(sum[:]), nil
}

// Answers is the picks as Claude takes them, by question; an error for any question left out or answered in a way its
// dialog wouldn't allow.
func (c Call) Answers(picks []Pick) (map[string]string, error) {
	if c.Approval != nil {
		return nil, errors.New("an approval takes no answers") // none for no questions would read as allowed
	}
	if len(picks) != len(c.Asks) {
		return nil, fmt.Errorf("%d answers for %d questions", len(picks), len(c.Asks))
	}
	out := make(map[string]string, len(picks))
	for i, p := range picks {
		a := c.Asks[i]
		var parts []string
		last := -1
		for _, n := range p.Options {
			if n <= last || n >= len(a.Options) {
				return nil, fmt.Errorf("question %d: no such option, or not in order", i+1)
			}
			last = n
			parts = append(parts, a.Options[n].Label)
		}
		if text := strings.TrimSpace(p.Text); text != "" {
			parts = append(parts, text)
		}
		switch {
		case len(parts) == 0:
			return nil, fmt.Errorf("question %d has no answer", i+1)
		case len(parts) > 1 && !a.MultiSelect:
			return nil, fmt.Errorf("question %d takes one answer", i+1)
		}
		out[a.Question] = strings.Join(parts, ", ")
	}
	return out, nil
}

// Output is what the hook prints to answer the call: its input as it was, with the answers.
func (c Call) Output(answers map[string]string) ([]byte, error) {
	if c.Approval != nil {
		return nil, errors.New("an approval's output is its Decision")
	}
	input := make(map[string]any, len(c.input)+1)
	for k, v := range c.input {
		input[k] = v
	}
	input["answers"] = answers
	return json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": "allow", "updatedInput": input,
	}})
}

// HookApproval extracts a Codex approval call from the hook's input. ok=false for non-JSON, wrong event, or missing keys.
func HookApproval(input []byte) (id string, call json.RawMessage, ok bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(input, &obj); err != nil {
		return "", nil, false
	}
	hookEventRaw, ok := obj["hook_event_name"]
	if !ok || string(hookEventRaw) != `"PermissionRequest"` {
		return "", nil, false
	}
	turnIDRaw, ok := obj["turn_id"]
	if !ok {
		return "", nil, false
	}
	var turnID string
	if err := json.Unmarshal(turnIDRaw, &turnID); err != nil || strings.TrimSpace(turnID) == "" {
		return "", nil, false
	}
	toolNameRaw, ok := obj["tool_name"]
	if !ok {
		return "", nil, false
	}
	var toolName string
	if err := json.Unmarshal(toolNameRaw, &toolName); err != nil || strings.TrimSpace(toolName) == "" {
		return "", nil, false
	}
	toolInputRaw, ok := obj["tool_input"]
	if !ok {
		return "", nil, false
	}
	var toolInput map[string]json.RawMessage
	if err := json.Unmarshal(toolInputRaw, &toolInput); err != nil || toolInput == nil {
		return "", nil, false
	}
	if dup, err := repeatedKey(input); err != nil || dup != "" {
		return "", nil, false
	}
	callObj, err := json.Marshal(map[string]json.RawMessage{"tool_name": toolNameRaw, "tool_input": toolInputRaw})
	if err != nil {
		return "", nil, false
	}
	sum := sha256.Sum256(callObj)
	hexSum := hex.EncodeToString(sum[:])
	randomBytes := make([]byte, 4)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", nil, false
	}
	hexRandom := hex.EncodeToString(randomBytes)
	id = turnID + "-" + hexSum[:16] + "-" + hexRandom
	return id, callObj, true
}

// Decision returns the hook output for a Codex approval: allow or deny.
func (c Call) Decision(allow bool) ([]byte, error) {
	decision := map[string]any{"behavior": "allow"}
	if !allow {
		decision = map[string]any{"behavior": "deny", "message": DeniedOnPage}
	}
	return json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PermissionRequest", "decision": decision,
	}})
}

// HookCall is the call in a PreToolUse hook's input; ok=false for another event or tool, and for a subagent's.
func HookCall(input []byte) (id string, toolInput json.RawMessage, ok bool) {
	var e struct {
		Event string          `json:"hook_event_name"`
		Tool  string          `json:"tool_name"`
		ID    string          `json:"tool_use_id"`
		Agent string          `json:"agent_id"`
		Input json.RawMessage `json:"tool_input"`
	}
	if json.Unmarshal(input, &e) != nil || e.Event != "PreToolUse" || e.Tool != agent.AskUserQuestion || e.Agent != "" {
		return "", nil, false
	}
	return e.ID, e.Input, true
}

// ParseApproval parses a Codex approval of a shell command. A field it doesn't know is an error: the card couldn't show
// the whole input. Its digest isn't the held one, which names the folder too (Hold, Held).
func ParseApproval(id string, input json.RawMessage) (Call, error) {
	c := Call{ID: id}
	if strings.TrimSpace(id) == "" {
		return c, errors.New("the call has no id")
	}
	if !utf8.Valid(input) {
		return c, errors.New("the input isn't valid UTF-8")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(input, &obj); err != nil {
		return c, errors.New("the input isn't a JSON object")
	}
	if obj == nil {
		return c, errors.New("the input isn't a JSON object")
	}
	toolRaw, ok := obj["tool_name"]
	if !ok {
		return c, errors.New(`the input lacks "tool_name"`)
	}
	toolInputRaw, ok := obj["tool_input"]
	if !ok {
		return c, errors.New(`the input lacks "tool_input"`)
	}
	allowedTopKeys := map[string]bool{"tool_name": true, "tool_input": true}
	for k := range obj {
		if !allowedTopKeys[k] {
			return c, fmt.Errorf(`unexpected top-level field %q`, k)
		}
	}
	if dup, err := repeatedKey(input); err != nil {
		return c, err
	} else if dup != "" {
		return c, fmt.Errorf(`%q is repeated`, dup)
	}
	var tool string
	if err := json.Unmarshal(toolRaw, &tool); err != nil || tool != "Bash" {
		return c, errors.New(`"tool_name" isn't exactly "Bash"`)
	}
	var toolInput map[string]json.RawMessage
	if err := json.Unmarshal(toolInputRaw, &toolInput); err != nil {
		return c, errors.New(`"tool_input" isn't a JSON object`)
	}
	if toolInput == nil {
		return c, errors.New(`"tool_input" isn't a JSON object`)
	}
	if dup, err := repeatedKey(toolInputRaw); err != nil {
		return c, err
	} else if dup != "" {
		return c, fmt.Errorf(`%q is repeated`, dup)
	}
	allowedFields := map[string]bool{"command": true, "description": true, "sandbox_permissions": true}
	for k := range toolInput {
		if !allowedFields[k] {
			return c, fmt.Errorf(`"tool_input" has an unknown field %q`, k)
		}
	}
	commandRaw, ok := toolInput["command"]
	if !ok {
		return c, errors.New(`"tool_input" lacks "command"`)
	}
	var command string
	if err := json.Unmarshal(commandRaw, &command); err != nil {
		return c, errors.New(`"command" isn't a string`)
	}
	if strings.TrimSpace(command) == "" {
		return c, errors.New(`"command" is blank`)
	}
	if !utf8.ValidString(command) || strings.ContainsRune(command, utf8.RuneError) {
		return c, errors.New(`"command" contains invalid UTF-8`)
	}
	reason := ""
	if descRaw, ok := toolInput["description"]; ok {
		var desc string
		if err := json.Unmarshal(descRaw, &desc); err != nil {
			return c, errors.New(`"description" isn't a string`)
		}
		// Check if it was actually null (unmarshals to "" but raw is "null")
		if string(descRaw) == "null" {
			return c, errors.New(`"description" is null`)
		}
		reason = desc
	}
	if reason != "" && (!utf8.ValidString(reason) || strings.ContainsRune(reason, utf8.RuneError)) {
		return c, errors.New(`"description" contains invalid UTF-8`)
	}
	sandbox := ""
	if sandboxRaw, ok := toolInput["sandbox_permissions"]; ok {
		var sandboxVal string
		if err := json.Unmarshal(sandboxRaw, &sandboxVal); err != nil || sandboxVal != "require_escalated" {
			return c, errors.New(`"sandbox_permissions" isn't exactly "require_escalated"`)
		}
		sandbox = sandboxVal
	}
	d, err := digest(id, input)
	if err != nil {
		return c, err
	}
	c.Digest = d
	c.Approval = &Approval{Tool: "Bash", Command: command, Reason: reason, Sandbox: sandbox}
	return c, nil
}

// kindApproval is the kind of a hold that asks for an approval; a question's has none.
const kindApproval = "approval"

// parse is the call a hold of kind asks: a question as Parse reads it, or an approval as ParseApproval does, of a
// command that runs in cwd. The approval's digest names that folder too.
func parse(kind, id string, input json.RawMessage, cwd string) (Call, error) {
	if kind == "" {
		return Parse(id, input)
	}
	if kind != kindApproval {
		return Call{ID: id}, errors.New("the call is of a kind dev doesn't know")
	}
	c, err := ParseApproval(id, input)
	if err != nil {
		return c, err
	}
	if !filepath.IsAbs(cwd) || !utf8.ValidString(cwd) || strings.ContainsRune(cwd, utf8.RuneError) {
		return c, errors.New("the approval's folder isn't an absolute path of valid text")
	}
	sum := sha256.Sum256([]byte(c.Digest + "\n" + cwd)) // the digest before is of a fixed length
	c.Digest, c.Approval.Cwd = hex.EncodeToString(sum[:]), cwd
	return c, nil
}

// repeatedKey walks an object's own keys with json.Decoder and returns the first duplicate, if any.
func repeatedKey(obj json.RawMessage) (string, error) {
	return repeatedKeyIn(obj, false)
}

// repeatedKeyIn is repeatedKey; with fold a key that differs from an earlier one only in case is a duplicate too.
func repeatedKeyIn(obj json.RawMessage, fold bool) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(obj))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", errors.New("not a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		var key string
		if err := dec.Decode(&key); err != nil {
			return "", err
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return "", err
		}
		if seen[key] {
			return key, nil
		}
		if fold {
			for prev := range seen {
				if strings.EqualFold(prev, key) {
					return key, nil
				}
			}
		}
		seen[key] = true
	}
	return "", nil
}
