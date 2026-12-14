package inbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/memory"
)

// CodexMemoryRule matches the save server selection in agent.CodexMemory.
func CodexMemoryRule(project string) string {
	if project == agent.CodexNoSaveProject {
		return "Do not save to any shared memory, including _global and other projects. Read with dev memory show or search."
	}
	return `Save a durable fact to shared memory with the save tool of the ` + agent.CodexMemoryServer + ` MCP server: to your own ` +
		`project's, another project's in projects.toml or ` + memory.GlobalScope + `, never ` + codexNever + `'s. Your sandbox keeps the memory folder closed ` +
		`to your shell, dev memory set included; read with dev memory show or search.`
}

const saveTool = `{"tools":[{"name":"save","description":"Save a durable note to dev's shared project memory. An existing note of that topic is replaced. Refuses passwords, tokens and keys: name where one is kept instead.",` +
	`"inputSchema":{"type":"object","properties":{` +
	`"topic":{"type":"string","description":"The note's id: one word, like release_steps"},` +
	`"description":{"type":"string","description":"One-line summary for the index"},` +
	`"body":{"type":"string","description":"The whole note, in markdown"},` +
	`"type":{"type":"string","enum":["feedback","project","user","reference"]},` +
	`"project":{"type":"string","description":"Whose memory: a project's name, or _global for the one all share. Left out: this session's project"}},` +
	`"required":["topic","description","body"],"additionalProperties":false}}]}`

// ServeMemory answers w's Codex as an MCP server on in and out (JSON-RPC, a message a line) until in ends: one tool, save.
func ServeMemory(w MemoryWriter, in io.Reader, out io.Writer) error {
	dec, enc := json.NewDecoder(in), json.NewEncoder(out)
	for {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		err := dec.Decode(&req)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("memory MCP server: %w", err)
		}
		// A notification
		if req.ID == nil {
			continue
		}
		res := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if result, err := w.answer(req.Method, req.Params); err != nil {
			res["error"] = map[string]any{"code": -32601, "message": err.Error()}
		} else {
			res["result"] = result
		}
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
}

// answer is the result of an MCP request; a refused save is one too, so the model reads why.
func (w MemoryWriter) answer(method string, params json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		return map[string]any{"protocolVersion": p.Version, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]string{"name": agent.CodexMemoryServer, "version": "1"}}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return json.RawMessage(saveTool), nil
	case "tools/call":
		text, err := w.saveCall(params)
		if err != nil {
			text = err.Error()
		}
		return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": err != nil}, nil
	}
	return nil, fmt.Errorf("unknown method %q", method)
}

func (w MemoryWriter) saveCall(params json.RawMessage) (string, error) {
	var call struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return "", err
	}
	if call.Name != "save" {
		return "", fmt.Errorf("unknown tool %q", call.Name)
	}
	var a struct {
		Topic, Description, Body, Type string
		Project                        json.RawMessage
	}
	dec := json.NewDecoder(bytes.NewReader(call.Args))
	// A misspelt project must not save to this session's
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return "", err
	}
	if a.Description == "" || a.Body == "" {
		return "", errors.New("a note needs a description and a body")
	}
	scope := w.Project
	if a.Project != nil {
		// Given but null or empty: not a reason to save to this session's
		scope = ""
		if err := json.Unmarshal(a.Project, &scope); err != nil || scope == "" {
			return "", errors.New("project needs a name; leave it out for this session's project")
		}
	}
	path, warnLines, err := w.Save(scope, memory.Topic{ID: a.Topic, Description: a.Description, Type: a.Type, Source: w.Kind, Body: a.Body},
		memory.SetOptions{DescSet: true, TypeSet: a.Type != "", BodySet: true}, time.Now())
	if err != nil {
		return "", err
	}
	text := "Saved to " + scope + "'s memory: " + path
	if warnLines > 0 {
		text += fmt.Sprintf("\nIts %s has %d lines (> %d, Claude's auto-load limit): tell the user", memory.IndexFile, warnLines, memory.IndexLineWarn)
	}
	return text, nil
}
