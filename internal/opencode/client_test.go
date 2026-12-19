package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// fakeServer answers like OpenCode's server: basic auth user opencode with password pw, replies wrapped in data.
func fakeServer(t *testing.T, pw string, handle func(w http.ResponseWriter, r *http.Request, body []byte)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "opencode" || p != pw {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		handle(w, r, body)
	}))
	t.Cleanup(srv.Close)
	return NewFor(Service{URL: srv.URL, Password: pw})
}

func TestCreateSession(t *testing.T) {
	var got map[string]any
	c := fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/session" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"data":{"id":"ses_new","title":"dev-x"}}`)
	})
	id, _, err := c.CreateSession(NewSession{Title: "dev-x", Directory: "/wt", Model: WorkerModel, Rules: Rules()})
	if err != nil || id != "ses_new" {
		t.Fatalf("CreateSession = %q, %v", id, err)
	}
	if got["title"] != "dev-x" || got["location"].(map[string]any)["directory"] != "/wt" {
		t.Errorf("body %v", got)
	}
	if m := got["model"].(map[string]any); m["providerID"] != "google-ai-plan" || m["id"] != WorkerModel.ID {
		t.Errorf("model %v, want the plan's", m)
	}
	if rules := got["permissions"].([]any); len(rules) != len(Rules()) {
		t.Errorf("%d rules sent, want %d", len(rules), len(Rules()))
	}
}

func TestPromptReplyErrors(t *testing.T) {
	var calls []string
	c := fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls = append(calls, r.Method+" "+r.URL.Path+" "+string(body))
		switch {
		case strings.HasSuffix(r.URL.Path, "/prompt"):
			fmt.Fprint(w, `{"data":{"id":"msg_1"}}`)
		case strings.HasSuffix(r.URL.Path, "/reply"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"no session"}`)
		}
	})
	if err := c.Prompt("ses_1", "do it"); err != nil {
		t.Fatal(err)
	}
	if err := c.Prompt("ses_1", "  "); err == nil {
		t.Error("an empty prompt was sent")
	}
	if err := c.Reply("ses_1", "per_1", ReplyOnce); err != nil {
		t.Fatal(err)
	}
	if err := c.Interrupt("ses_gone"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("Interrupt on a 404 = %v, want the status", err)
	}
	if ok, err := c.SessionExists("ses_gone"); ok || err != nil {
		t.Errorf("SessionExists on a 404 = %v, %v, want false, nil", ok, err)
	}
	want := []string{
		`POST /api/session/ses_1/prompt {"metadata":{"dev":true},"text":"do it"}`,
		`POST /api/session/ses_1/permission/per_1/reply {"decision":"once"}`,
		`POST /api/session/ses_gone/interrupt `,
		`GET /api/session/ses_gone `,
	}
	if !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}
}

func TestWrongPassword(t *testing.T) {
	c := fakeServer(t, "right", func(w http.ResponseWriter, r *http.Request, body []byte) {})
	s, err := c.service()
	if err != nil {
		t.Fatal(err)
	}
	s.Password = "wrong"
	if _, err := NewFor(s).Pending("ses_1"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("Pending with a wrong password = %v, want 401", err)
	}
}

func TestEvents(t *testing.T) {
	c := fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"evt_1\",\"type\":\"server.connected\",\"data\":{}}\n\n")
		fmt.Fprint(w, "data: not json\n\n")
		fmt.Fprint(w, "data: {\"id\":\"evt_2\",\"type\":\"session.execution.succeeded\",\"data\":{\"sessionID\":\"ses_1\"}}\n\n")
	})
	var types []string
	connected := false
	err := c.Events(context.Background(), func() { connected = true }, func(e Event) { types = append(types, e.Type) })
	if err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Errorf("Events at the stream's end = %v, want EOF", err)
	}
	if !connected || !slices.Equal(types, []string{"server.connected", "session.execution.succeeded"}) {
		t.Errorf("connected %v, events %q", connected, types)
	}
}

func TestChildrenAndUnsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("parentID") {
		case "ses_root":
			_, _ = w.Write([]byte(`{"data":[{"id":"ses_a","parentID":"ses_root"},{"id":"ses_b","parentID":"ses_root"},{"id":"ses_root"}]}`))
		case "ses_a":
			// One that ignored the filter
			_, _ = w.Write([]byte(`{"data":[{"id":"ses_a1","parentID":"ses_a"},{"id":"ses_root"},{"id":"ses_a","parentID":"ses_root"}]}`))
		case "":
			http.Error(w, "no", http.StatusBadRequest)
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	defer srv.Close()
	c := NewFor(Service{URL: srv.URL, Password: "pw"})
	if got, err := c.Children("ses_root"); err != nil || !slices.Equal(got, []string{"ses_a", "ses_b", "ses_a1"}) {
		t.Fatalf("Children = %q, %v", got, err)
	}
	if err := c.Prompt("ses_x", "hi"); !Unsent(err) {
		t.Errorf("a refused prompt: %v, want unsent", err)
	}
	if err := c.Prompt("ses_x", " "); !Unsent(err) {
		t.Errorf("an empty prompt: %v, want unsent", err)
	}
	srv.Close()
	if err := c.Prompt("ses_x", "hi"); !Unsent(err) {
		t.Errorf("no server: %v, want unsent", err)
	}
}

// A request is read by its own ID, with an edit's change, and the tool call asking by the request's source.
func TestPendingRequestAndAsking(t *testing.T) {
	c := fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case "/api/session/ses_1/permission/per_1":
			_, _ = w.Write([]byte(`{"data":{"id":"per_1","sessionID":"ses_1","action":"edit","resources":["a.go"],"save":["*"],
				"metadata":{"files":[{"file":"a.go","patch":"-a\n+b\n","status":"modified"}]},"source":{"type":"tool","messageID":"msg_1","id":"call_2"}}}`))
		case "/api/session/ses_1/message/msg_1":
			_, _ = w.Write([]byte(`{"data":{"id":"msg_1","content":[{"type":"text","text":"x"},
				{"type":"tool","id":"call_1","name":"read","state":{"input":{"path":"b.go"}}},
				{"type":"tool","id":"call_2","name":"shell","state":{"input":{"command":"ls | wc","workdir":"/w","timeout":5}}}]}}`))
		case "/api/session/ses_1/permission/per_gone":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"_tag":"PermissionNotFoundError"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	p, ok, err := c.PendingRequest("ses_1", "per_1")
	if err != nil || !ok || p.Action != "edit" || len(p.Metadata.Files) != 1 || p.Metadata.Files[0].Patch != "-a\n+b\n" || p.Source.ID != "call_2" {
		t.Fatalf("request = %+v, %v, %v", p, ok, err)
	}
	if _, ok, err := c.PendingRequest("ses_1", "per_gone"); ok || err != nil {
		t.Errorf("an answered request = %v, %v", ok, err)
	}
	call, ok, err := c.Asking(p)
	if err != nil || !ok || call.Name != "shell" || call.Input.Command != "ls | wc" || call.Input.Workdir != "/w" {
		t.Errorf("tool call = %+v, %v, %v", call, ok, err)
	}
	q := p
	q.Source.ID = ""
	if _, ok, err := c.Asking(q); ok || err != nil {
		t.Errorf("no source: tool call found %v, %v", ok, err)
	}
	// One the server names and doesn't have is an error, not a request without a call
	for name, change := range map[string]func(*Permission){
		"another call":    func(p *Permission) { p.Source.ID = "call_9" },
		"another message": func(p *Permission) { p.Source.MessageID = "msg_9" },
	} {
		q := p
		change(&q)
		if _, ok, err := c.Asking(q); ok || err == nil {
			t.Errorf("%s: tool call found %v, %v; want an error", name, ok, err)
		}
	}
	// A 404 that doesn't name the request is no answered request: the route is missing
	if _, ok, err := c.PendingRequest("ses_2", "per_1"); ok || err == nil || Status(err) != http.StatusNotFound || !Unsent(err) {
		t.Errorf("a missing route = %v, %v", ok, err)
	}
}

func TestForms(t *testing.T) {
	const form = `{"id":"frm_1","sessionID":"ses_1","title":"Questions","metadata":{"kind":"question"},"fields":[{"key":"q0","title":"Style",
		"description":"Which style?","type":"multiselect","options":[{"value":"d","label":"Diff","description":"Show diff"}],"custom":true}]}`
	c := fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/session/ses_1/form":
			_, _ = w.Write([]byte(`{"data":[` + form + `]}`))
		case "GET /api/session/ses_2/form":
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	f, ok, err := c.PendingForm("ses_1", "frm_1")
	want := FormField{Key: "q0", Title: "Style", Description: "Which style?", Type: "multiselect", Custom: true,
		Options: []FormOption{{Value: "d", Label: "Diff", Description: "Show diff"}}}
	if err != nil || !ok || f.SessionID != "ses_1" || len(f.Fields) != 1 || !reflect.DeepEqual(f.Fields[0], want) || string(f.Raw) != form {
		t.Fatalf("form = %+v, %v, %v", f, ok, err)
	}
	if _, ok, err := c.PendingForm("ses_1", "frm_2"); ok || err != nil {
		t.Errorf("an answered form = %v, %v", ok, err)
	}
	if all, failed, err := c.FormsOf([]string{"ses_2", "ses_1"}); err != nil || len(failed) != 0 || len(all) != 1 || all[0].ID != "frm_1" {
		t.Errorf("forms of both = %+v, %v, %v", all, failed, err)
	}
	// One session's failed read keeps the others' forms
	if all, failed, err := c.FormsOf([]string{"ses_3", "ses_1"}); err == nil || !maps.Equal(failed, map[string]bool{"ses_3": true}) || len(all) != 1 || all[0].ID != "frm_1" {
		t.Errorf("forms with a failed read = %+v, %v, %v", all, failed, err)
	}
	if _, _, err := c.PendingForm("ses_3", "frm_1"); err == nil {
		t.Error("a server's error is no error")
	}
}

func TestReplyForm(t *testing.T) {
	var got string
	status := http.StatusNoContent
	c := fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, body []byte) {
		got = r.Method + " " + r.URL.Path + " " + string(body)
		w.WriteHeader(status)
		if status == http.StatusConflict {
			_, _ = w.Write([]byte(`{"_tag":"FormAlreadySettledError","id":"frm_1"}`))
		}
	})
	err := c.ReplyForm("ses_1", "frm_1", map[string]any{"q0": "Diff", "q1": []string{"Usage", "own"}})
	if want := `POST /api/session/ses_1/form/frm_1/reply {"answer":{"q0":"Diff","q1":["Usage","own"]}}`; err != nil || got != want {
		t.Errorf("sent %q, %v; want %q", got, err, want)
	}
	status = http.StatusConflict
	if err := c.ReplyForm("ses_1", "frm_1", map[string]any{"q0": "Diff"}); !FormSettled(err) || !Unsent(err) {
		t.Errorf("a settled form: %v", err)
	}
	status = http.StatusBadRequest
	if err := c.ReplyForm("ses_1", "frm_1", nil); err == nil || FormSettled(err) {
		t.Errorf("a refused answer: %v", err)
	}
}
