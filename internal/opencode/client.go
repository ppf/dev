// Package opencode drives OpenCode workers through the API of OpenCode's shared background server: dev makes a
// worker's session with its own permission rules, follows the server's events for it and sends prompts and
// permission replies, while the user watches the same session in the OpenCode TUI in the worker's pane.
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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Command is the OpenCode binary, and a pane's command while its TUI runs.
const Command = "opencode"

// OptSession is the pane option holding the id of the session a worker pane's TUI shows, and OptAsk the
// "<session> <request>" of the permission request it waits on.
const (
	OptSession = "@opencode_session"
	OptAsk     = "@opencode_ask"
)

// Service is where OpenCode's background server listens, and its password (HTTP basic auth, user "opencode").
type Service struct {
	URL      string `json:"url"`
	Password string `json:"password"`
}

// ServiceFile is the file OpenCode's background server writes its Service to.
func ServiceFile() (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("opencode: %w", err)
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "opencode", "service.json"), nil
}

// ReadService reads the background server's Service: an error when it never ran (opencode service start) or
// wrote no URL.
func ReadService() (Service, error) {
	path, err := ServiceFile()
	if err != nil {
		return Service{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Service{}, fmt.Errorf("opencode: background server not found (run opencode service start): %w", err)
	}
	var s Service
	if err := json.Unmarshal(data, &s); err != nil {
		return Service{}, fmt.Errorf("opencode: %s: %w", path, err)
	}
	if s.URL == "" {
		return Service{}, fmt.Errorf("opencode: %s names no server URL", path)
	}
	return s, nil
}

// Client calls the background server's API. Its Service is read again on each call, as the server may restart
// on another port with another password.
type Client struct {
	HTTP    *http.Client
	service func() (Service, error)
}

// New is a Client of the background server in ServiceFile.
func New() *Client {
	return &Client{HTTP: &http.Client{}, service: ReadService}
}

// NewFor is a Client of the server s, for tests.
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
		return unsent{fmt.Errorf("opencode: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))}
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

// CreateSession creates s on the server and returns its id.
func (c *Client) CreateSession(s NewSession) (string, error) {
	body := map[string]any{
		"title":       s.Title,
		"location":    map[string]string{"directory": s.Directory},
		"permissions": s.Rules,
	}
	if s.Model.ID != "" {
		body["model"] = s.Model
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.call(http.MethodPost, "/api/session", body, &out); err != nil {
		return "", err
	}
	if !strings.HasPrefix(out.ID, "ses") {
		return "", fmt.Errorf("opencode: new session has no id: %q", out.ID)
	}
	return out.ID, nil
}

// SessionExists reports whether the server still has session id.
func (c *Client) SessionExists(id string) (bool, error) {
	err := c.call(http.MethodGet, "/api/session/"+id, nil, nil)
	if err != nil && strings.Contains(err.Error(), ": 404 ") {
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

// Permission is a pending permission request: what it asks to do (action: edit, shell, subagent …) on what.
type Permission struct {
	ID        string   `json:"id"`
	SessionID string   `json:"sessionID"`
	Action    string   `json:"action"`
	Resources []string `json:"resources"`
}

// Pending lists session id's pending permission requests.
func (c *Client) Pending(id string) ([]Permission, error) {
	var out []Permission
	err := c.call(http.MethodGet, "/api/session/"+id+"/permission", nil, &out)
	return out, err
}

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

// Unsent reports err a call's the server didn't act on; any other may have reached it before it broke off.
func Unsent(err error) bool {
	var u unsent
	return errors.As(err, &u)
}
