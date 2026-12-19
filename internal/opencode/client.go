// Package opencode drives OpenCode workers through the API of an OpenCode server of each worker's own: dev starts it
// without the user's global files (Env), makes the worker's session with its own permission rules, follows the
// server's events for it and sends prompts and permission replies, while the user watches the same session in the
// OpenCode TUI in the worker's pane.
package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Command is the OpenCode binary, and a pane's command while its TUI runs.
const Command = "opencode"

// OptSession is the pane option holding the id of the session a worker pane's TUI shows, OptAsk the
// "<session> <request>" of the permission request it waits on, and OptForm the "<session> <form>" of the form it
// waits on with no request.
const (
	OptSession = "@opencode_session"
	OptAsk     = "@opencode_ask"
	OptForm    = "@opencode_form"
)

// Service is where a worker's OpenCode server listens, its password (HTTP basic auth, user "opencode") and process.
type Service struct {
	URL      string `json:"url"`
	Password string `json:"password"`
	PID      int    `json:"pid"`
	// Started is when PID started (processStart): the number may be another process's later
	Started string `json:"started"`
}

// Client calls the API of a worker's server.
type Client struct {
	HTTP    *http.Client
	service func() (Service, error)
}

// New is a Client of the server of the worker whose session is id.
func New(id string) *Client {
	return &Client{HTTP: &http.Client{}, service: func() (Service, error) { return ReadService(id) }}
}

// NewFor is a Client of the server s.
func NewFor(s Service) *Client {
	return &Client{HTTP: &http.Client{}, service: func() (Service, error) { return s, nil }}
}

// requestTimeout bounds every call but Events.
const requestTimeout = 15 * time.Second

func (c *Client) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	s, err := c.service()
	if err != nil {
		return nil, err
	}
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(s.URL, "/")+path, r)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("opencode", s.Password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// call sends method path with body as JSON and decodes the reply's data field into out (nil: reply ignored).
func (c *Client) call(method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	req, err := c.request(ctx, method, path, body)
	if err != nil {
		return unsent{err}
	}
	resp, err := c.HTTP.Do(req)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return unsent{fmt.Errorf("opencode: %s %s: %w", method, path, err)}
	}
	if err != nil {
		return fmt.Errorf("opencode: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("opencode: %s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		return unsent{statusError{resp.StatusCode, fmt.Errorf("opencode: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))}}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("opencode: %s %s: %w", method, path, err)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("opencode: %s %s: %w", method, path, err)
	}
	return nil
}

// Model is a model OpenCode runs, by provider.
type Model struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
}

// NewSession is a session to create: its title, directory, model and permission rules.
type NewSession struct {
	Title     string
	Directory string
	Model     Model
	Rules     []Rule
}

// CreateSession creates s on the server and returns its id and its project's.
func (c *Client) CreateSession(s NewSession) (id, project string, err error) {
	body := map[string]any{
		"title":       s.Title,
		"location":    map[string]string{"directory": s.Directory},
		"permissions": s.Rules,
	}
	if s.Model.ID != "" {
		body["model"] = s.Model
	}
	var out struct {
		ID        string `json:"id"`
		ProjectID string `json:"projectID"`
	}
	if err := c.call(http.MethodPost, "/api/session", body, &out); err != nil {
		return "", "", err
	}
	if !strings.HasPrefix(out.ID, "ses") {
		return "", "", fmt.Errorf("opencode: new session has no id: %q", out.ID)
	}
	return out.ID, out.ProjectID, nil
}

// SetRules replaces session id's permission rules.
func (c *Client) SetRules(id string, rules []Rule) error {
	return c.call(http.MethodPatch, "/api/session/"+id, map[string]any{"permissions": rules}, nil)
}

// NewWorkerSession creates a worker's session on model ("": WorkerModel) in the worktree dir, with RulesFor. A
// local model's gets the rules for its project's shell output folder only after the server named the project as
// dev does, so a wrong id never allows a folder: unread says why they are missing, and the asks stay.
func (c *Client) NewWorkerSession(title, dir, model string) (id string, unread, err error) {
	m := WorkerModel
	local, isLocal := strings.CutPrefix(model, "local/")
	if isLocal {
		m.ProviderID, m.ID = "local", local
	} else if model != "" {
		m.ID = model
	}
	id, project, err := c.CreateSession(NewSession{Title: title, Directory: dir, Model: m, Rules: RulesFor(model, dir, "")})
	if err != nil || !isLocal {
		return id, nil, err
	}
	output, err := outputFolder(dir, project)
	if err == nil {
		err = c.SetRules(id, RulesFor(model, dir, output))
	}
	if err != nil {
		return id, fmt.Errorf("the worker asks before it reads its own command output: %w", err), nil
	}
	return id, nil, nil
}

// SessionExists reports whether the server still has session id.
func (c *Client) SessionExists(id string) (bool, error) {
	err := c.call(http.MethodGet, "/api/session/"+id, nil, nil)
	if notFound(err) {
		return false, nil
	}
	return err == nil, err
}

// PromptMeta marks a prompt dev sent, in its metadata (which the model doesn't see).
const PromptMeta = "dev"

// Prompt sends text to session id as the user's prompt, marked as dev's: the server queues it while a turn runs.
func (c *Client) Prompt(id, text string) error {
	if strings.TrimSpace(text) == "" {
		return unsent{errors.New("empty prompt")}
	}
	return c.call(http.MethodPost, "/api/session/"+id+"/prompt", map[string]any{"text": text, "metadata": map[string]bool{PromptMeta: true}}, &struct{}{})
}

// Replies are the answers dev gives a permission request; not OpenCode's "always", which it saves for the whole project.
const (
	ReplyOnce   = "once"
	ReplyReject = "reject"
)

// Reply answers permission request req of session id with decision (ReplyOnce or ReplyReject).
func (c *Client) Reply(id, req, decision string) error {
	return c.call(http.MethodPost, "/api/session/"+id+"/permission/"+req+"/reply", map[string]string{"decision": decision}, nil)
}

// Interrupt stops session id's running turn; a pending permission request goes with it.
func (c *Client) Interrupt(id string) error {
	return c.call(http.MethodPost, "/api/session/"+id+"/interrupt", nil, nil)
}

// Permission is a pending permission request: what it asks to do (action: edit, shell, subagent …) on what. Resources
// are a shell command's parts, an edit's files or a folder; Metadata has an edit's change, Source the tool call asking.
type Permission struct {
	ID        string   `json:"id"`
	SessionID string   `json:"sessionID"`
	Action    string   `json:"action"`
	Resources []string `json:"resources"`
	Metadata  struct {
		Files []struct {
			File  string `json:"file"`
			Patch string `json:"patch"`
		} `json:"files"`
	} `json:"metadata"`
	Source struct {
		MessageID string `json:"messageID"`
		ID        string `json:"id"`
	} `json:"source"`
}

// Pending lists session id's pending permission requests.
func (c *Client) Pending(id string) ([]Permission, error) {
	var out []Permission
	err := c.call(http.MethodGet, "/api/session/"+id+"/permission", nil, &out)
	return out, err
}

// PendingRequest is session id's pending permission request req, as the server has it now; ok=false once it is
// answered or gone, which the server says by name: another 404 (no such route) is an error.
func (c *Client) PendingRequest(id, req string) (p Permission, ok bool, err error) {
	err = c.call(http.MethodGet, "/api/session/"+id+"/permission/"+req, nil, &p)
	if notFound(err) && strings.Contains(err.Error(), "PermissionNotFoundError") {
		return Permission{}, false, nil
	}
	return p, err == nil && p.ID == req, err
}

// Form is what a session's question tool asks the user: a question a field. Raw is the form as the server gave it,
// with what dev doesn't read of it too.
type Form struct {
	ID        string      `json:"id"`
	SessionID string      `json:"sessionID"`
	Title     string      `json:"title"`
	Fields    []FormField `json:"fields"`
	Raw       []byte      `json:"-"`
}

// FormField is one question of a Form: Title its short header, Description its text, Type "string" for one choice and
// "multiselect" for many, Custom whether the user may answer in their own words.
type FormField struct {
	Key         string       `json:"key"`
	Title       string       `json:"title"`
	Description string       `json:"description"`
	Type        string       `json:"type"`
	Options     []FormOption `json:"options"`
	Custom      bool         `json:"custom"`
}

// FormOption is a choice of a FormField: Value is what an answer names it by.
type FormOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

func (f *Form) UnmarshalJSON(data []byte) error {
	type plain Form
	if err := json.Unmarshal(data, (*plain)(f)); err != nil {
		return err
	}
	f.Raw = slices.Clone(data)
	return nil
}

func (c *Client) Forms(id string) ([]Form, error) {
	var out []Form
	err := c.call(http.MethodGet, "/api/session/"+id+"/form", nil, &out)
	return out, err
}

// PendingForm is the form of session id the server waits on now; ok=false once it is answered or gone.
func (c *Client) PendingForm(id, form string) (f Form, ok bool, err error) {
	forms, err := c.Forms(id)
	if i := slices.IndexFunc(forms, func(x Form) bool { return x.ID == form }); i >= 0 {
		return forms[i], true, err
	}
	return Form{}, false, err
}

// ReplyForm answers session id's form: answer has, by a field's key, the value picked or, for a field of many, the
// values. The server checks none of it against the form, and takes one answer a form.
func (c *Client) ReplyForm(id, form string, answer map[string]any) error {
	return c.call(http.MethodPost, "/api/session/"+id+"/form/"+form+"/reply", map[string]any{"answer": answer}, nil)
}

// FormSettled reports err the server's word that the form was answered or cancelled before.
func FormSettled(err error) bool {
	return Status(err) == http.StatusConflict && strings.Contains(err.Error(), "FormAlreadySettledError")
}

// ToolCall is a tool call of the model: the tool and, of its input, what a permission request for it is about.
type ToolCall struct {
	Name  string
	Input struct {
		Command string `json:"command"`
		Workdir string `json:"workdir"`
		Path    string `json:"path"`
	}
}

// Asking is the tool call p's request is for, whole: p's resources are only a shell command's parts; ok=false when
// the server names none. One it names and doesn't have is an error.
func (c *Client) Asking(p Permission) (call ToolCall, ok bool, err error) {
	if p.Source.MessageID == "" || p.Source.ID == "" {
		return call, false, nil
	}
	var msg struct {
		Content []struct {
			Type  string `json:"type"`
			ID    string `json:"id"`
			Name  string `json:"name"`
			State struct {
				Input json.RawMessage `json:"input"`
			} `json:"state"`
		} `json:"content"`
	}
	if err := c.call(http.MethodGet, "/api/session/"+p.SessionID+"/message/"+p.Source.MessageID, nil, &msg); err != nil {
		return call, false, err
	}
	for _, part := range msg.Content {
		if part.Type != "tool" || part.ID != p.Source.ID {
			continue
		}
		call.Name = part.Name
		if err := json.Unmarshal(part.State.Input, &call.Input); err != nil {
			return call, false, fmt.Errorf("opencode: tool call %s: %w", part.ID, err)
		}
		return call, true, nil
	}
	return call, false, fmt.Errorf("opencode: message %s has no tool call %s", p.Source.MessageID, p.Source.ID)
}

// statusError is the server's refusal of a call, with its HTTP status.
type statusError struct {
	status int
	error
}

func (e statusError) Unwrap() error { return e.error }

// Status is the HTTP status the server refused a call with, 0 for an err that is none: a 5xx may come after it acted.
func Status(err error) int {
	var s statusError
	if errors.As(err, &s) {
		return s.status
	}
	return 0
}

func notFound(err error) bool { return Status(err) == http.StatusNotFound }

// Event is one server event: its type and its data.
type Event struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// Events follows the server's event stream, calling on for each event until ctx ends or the stream breaks (the
// error says which: ctx's error for the end).
func (c *Client) Events(ctx context.Context, connected func(), on func(Event)) error {
	req, err := c.request(ctx, http.MethodGet, "/api/event", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("opencode: events: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("opencode: events: %s", resp.Status)
	}
	connected()
	r := bufio.NewReader(resp.Body)
	for {
		line, err := r.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:")); ok {
			var e Event
			if json.Unmarshal(bytes.TrimSpace(data), &e) == nil && e.Type != "" {
				on(e)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("opencode: events: %w", err)
		}
	}
}

// Instruct attaches text to session id as its durable instruction entry key: the model gets it from its next step.
func (c *Client) Instruct(id, key, text string) error {
	return c.call(http.MethodPut, "/api/experimental/session/"+id+"/instructions/entries/"+key, map[string]string{"value": text}, nil)
}

// Active is the sessions the server runs a turn of now.
func (c *Client) Active() (map[string]bool, error) {
	var out map[string]json.RawMessage
	if err := c.call(http.MethodGet, "/api/session/active", nil, &out); err != nil {
		return nil, err
	}
	active := make(map[string]bool, len(out))
	for id := range out {
		active[id] = true
	}
	return active, nil
}

// PendingOf lists the pending permission requests of sessions ids.
func (c *Client) PendingOf(ids []string) ([]Permission, error) {
	var all []Permission
	for _, id := range ids {
		p, err := c.Pending(id)
		if err != nil {
			return nil, err
		}
		all = append(all, p...)
	}
	return all, nil
}

// FormsOf lists the pending forms of sessions ids; failed are those it couldn't read, with the errors.
func (c *Client) FormsOf(ids []string) (all []Form, failed map[string]bool, err error) {
	failed = map[string]bool{}
	for _, id := range ids {
		f, ferr := c.Forms(id)
		if ferr != nil {
			failed[id], err = true, errors.Join(err, ferr)
			continue
		}
		all = append(all, f...)
	}
	return all, failed, err
}

// Children lists the sessions under session id, theirs too: the subagents' of a worker.
func (c *Client) Children(id string) ([]string, error) {
	var all []string
	seen := map[string]bool{id: true}
	for next := []string{id}; len(next) > 0; {
		parent := next[0]
		next = next[1:]
		var out []struct {
			ID       string `json:"id"`
			ParentID string `json:"parentID"`
		}
		if err := c.call(http.MethodGet, "/api/session?parentID="+url.QueryEscape(parent), nil, &out); err != nil {
			return nil, err
		}
		for _, s := range out {
			// A server that ignored the filter lists others too
			if s.ParentID == parent && !seen[s.ID] {
				seen[s.ID] = true
				all = append(all, s.ID)
				next = append(next, s.ID)
			}
		}
	}
	return all, nil
}

// unsent is an error of a call the server didn't act on: it was never sent, or the server refused it.
type unsent struct{ error }

func (e unsent) Unwrap() error { return e.error }

// Unsent reports err a call's the server didn't act on, or refused with a status (Status: a 5xx may come after it
// acted); any other may have reached it before it broke off.
func Unsent(err error) bool {
	var u unsent
	return errors.As(err, &u)
}
