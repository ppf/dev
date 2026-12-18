// Package pageask lets the manager page answer a Claude's AskUserQuestion: the hook that runs before the question's
// dialog (Hold) keeps the call open on a unix socket of dev serve (Broker) until a device answers it. Question texts stay
// in the two processes' memory: no file, no log.
package pageask

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ppf/dev/internal/agent"
)

// Call is one AskUserQuestion call, whole.
type Call struct {
	ID     string
	Digest string // of ID and the call's input: an answer names it, so it counts for this very call only
	Asks   []Ask
	input  map[string]json.RawMessage
}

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
	var compact bytes.Buffer
	if err := json.Compact(&compact, input); err != nil {
		return c, err
	}
	// Encoding a message escapes HTML's characters on the way to the broker: both sides hash the same form
	var same bytes.Buffer
	json.HTMLEscape(&same, compact.Bytes())
	sum := sha256.Sum256(append([]byte(id+"\n"), same.Bytes()...))
	c.Digest = hex.EncodeToString(sum[:])
	return c, nil
}

// Answers is the picks as Claude takes them, by question; an error for any question left out or answered in a way its
// dialog wouldn't allow.
func (c Call) Answers(picks []Pick) (map[string]string, error) {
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
	input := make(map[string]any, len(c.input)+1)
	for k, v := range c.input {
		input[k] = v
	}
	input["answers"] = answers
	return json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": "allow", "updatedInput": input,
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
