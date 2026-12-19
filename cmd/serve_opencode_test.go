package cmd

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// openCodePane is a fake tmux server with one OpenCode worker, w, and its fake OpenCode server.
type openCodePane struct {
	mu       sync.Mutex
	d        *dialogs
	log      string
	command  string // the pane's process
	stateCmd string // @agent_cmd
	ask      string // @opencode_ask
	answered string // @dev_answered
	// @dev_answered_form
	formAnswered string
	form         string            // @opencode_form
	settled      bool              // a reply to a form finds it settled
	drop         bool              // a reply's connection breaks with no answer
	noMark       bool              // the pane takes no @dev_answered
	forms        string            // the server's forms, a JSON list; "": none
	pending      map[string]string // the server's pending requests, as JSON by ID
	messages     map[string]string // its messages, as JSON by ID
	replies      []string          // the replies it got: "<path> <body>"
	status       int               // of a reply; 0: taken
}

const (
	openCodeLong = "echo " + "xxxxxxxxxx" + " && ls -la /tmp\necho second line; rm -rf ./nothing"
	shellAsk     = `{"id":"per_1","sessionID":"ses_kid","action":"shell","resources":["echo x","ls -la /tmp","echo second line","rm -rf ./nothing"],
		"save":["echo *"],"source":{"type":"tool","messageID":"msg_1","id":"call_1"}}`
	editAsk = `{"id":"per_1","sessionID":"ses_kid","action":"edit","resources":["main.go"],"metadata":{"files":[{"file":"main.go",
		"patch":"--- main.go\n+++ main.go\n@@ -1,1 +1,1 @@\n-old\n+new\n","status":"modified"}]},"source":{"type":"tool","messageID":"msg_1","id":"call_1"}}`
	folderAsk = `{"id":"per_1","sessionID":"ses_kid","action":"external_directory","resources":["/srv/other/*"],
		"source":{"type":"tool","messageID":"msg_1","id":"call_1"}}`
)

func toolMessage(name string, input map[string]string) string {
	b, _ := json.Marshal(map[string]any{"id": "msg_1", "content": []any{
		map[string]any{"type": "text", "text": "hm"},
		map[string]any{"type": "tool", "id": "call_0", "name": "read", "state": map[string]any{"input": map[string]string{"path": "other"}}},
		map[string]any{"type": "tool", "id": "call_1", "name": name, "state": map[string]any{"input": input}},
	}})
	return string(b)
}

func newOpenCodePane(t *testing.T, ask, message string) *openCodePane {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := &openCodePane{command: "opencode", stateCmd: "opencode", ask: "ses_kid per_1", pending: map[string]string{"per_1": ask}, messages: map[string]string{},
		log: filepath.Join(t.TempDir(), "answers.log")}
	if message != "" {
		p.messages["msg_1"] = message
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		_, password, _ := r.BasicAuth()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/session/ses_kid/"), "/")
		data, found := "", false
		switch {
		case password != "pw" || !strings.HasPrefix(r.URL.Path, "/api/session/ses_kid/"):
		case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "permission":
			data, found = p.pending[parts[1]]
		case r.Method == http.MethodGet && len(parts) == 1 && parts[0] == "form":
			data, found = cmp.Or(p.forms, "[]"), true
		case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "form" && parts[2] == "reply":
			p.replies = append(p.replies, r.URL.Path+" "+string(body))
			switch {
			case p.drop:
				panic(http.ErrAbortHandler)
			case p.status != 0:
				w.WriteHeader(p.status)
			case p.settled || !strings.Contains(p.forms, `"id":"`+parts[1]+`"`):
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"_tag":"FormAlreadySettledError","id":"` + parts[1] + `"}`))
			default:
				p.forms = ""
				w.WriteHeader(http.StatusNoContent)
			}
			return
		case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "message":
			data, found = p.messages[parts[1]]
		case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "permission" && parts[2] == "reply":
			p.replies = append(p.replies, r.URL.Path+" "+string(body))
			if p.status != 0 {
				w.WriteHeader(p.status)
				return
			}
			if _, found = p.pending[parts[1]]; found {
				delete(p.pending, parts[1])
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if !found {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"_tag":"PermissionNotFoundError"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":` + data + `}`))
	}))
	t.Cleanup(srv.Close)
	if err := (opencode.Service{URL: srv.URL, Password: "pw", PID: 1}).Save("ses_root"); err != nil {
		t.Fatal(err)
	}
	row := func(format string) string {
		vals := map[string]string{"#{session_name}": "w", "#{session_id}": "$1", "#{pane_id}": "%9", "#{@project}": "dev", "#{@agent_question}": `{"tool":"shell","command":"echo x…"}`,
			"#{socket_path}": "/tmp/s", "#{pane_current_command}": p.command, "#{@dev_started_by}": "boss-dev", "#{@agent_cmd}": p.stateCmd,
			"#{@dev_answered}": p.answered, "#{@dev_answered_form}": p.formAnswered, "#{pane_in_mode}": "0", "#{pane_synchronized}": "0", "#{@opencode_session}": "ses_root", "#{@opencode_ask}": p.ask, "#{@opencode_form}": p.form}
		var row []string
		for _, f := range strings.Split(strings.TrimSuffix(format, tmux.Sep), tmux.Sep) {
			row = append(row, vals[f])
		}
		return tmux.FormatRow(row...)
	}
	p.d = newDialogs(tmux.NewFake(func(args []string) (string, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch args[0] {
		case "list-panes":
			return row(args[len(args)-1]), nil
		case "display-message":
			return row(args[4]), nil
		case "set-option":
			if !strings.HasPrefix(args[1], "-p") || args[3] != "%9" || args[4] != optAnswered && args[4] != optAnsweredForm {
				t.Errorf("not the pane's answered option: %q", args)
			}
			if p.noMark && args[1] == "-p" {
				return "", errors.New("no such pane")
			}
			mark := &p.answered
			if args[4] == optAnsweredForm {
				mark = &p.formAnswered
			}
			if *mark = args[len(args)-1]; args[1] == "-pu" {
				*mark = ""
			}
			return "", nil
		}
		t.Errorf("tmux %q: an OpenCode prompt takes no keys", args)
		return "", nil
	}), p.log)
	return p
}

func (p *openCodePane) shown(t *testing.T) serve.LiveDialog {
	t.Helper()
	dlgs, err := p.d.list()
	if err != nil || len(dlgs) != 1 {
		t.Fatalf("dialogs %+v %v", dlgs, err)
	}
	return dlgs[0]
}

func (p *openCodePane) logged(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(p.log)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The card shows what the server has, whole: a command with its joins and past the pane's 300 characters, an edit's
// change, a folder with the call that wants it. Its options are once and reject only.
func TestOpenCodeCard(t *testing.T) {
	long := strings.ReplaceAll(openCodeLong, "xxxxxxxxxx", strings.Repeat("x", 700))
	for _, tc := range []struct {
		name, ask, message string
		want               serve.LiveDialog
	}{
		{"shell", shellAsk, toolMessage("shell", map[string]string{"command": long, "workdir": "/srv/w"}),
			serve.LiveDialog{Tool: "shell", Title: "Run this command?", Head: "In /srv/w", Body: long}},
		{"edit", editAsk, toolMessage("edit", map[string]string{"path": "main.go"}),
			serve.LiveDialog{Tool: "edit", Title: "Make this edit?", Head: "main.go", Body: "--- main.go\n+++ main.go\n@@ -1,1 +1,1 @@\n-old\n+new"}},
		{"folder", folderAsk, toolMessage("read", map[string]string{"path": "/srv/other/a.txt"}),
			serve.LiveDialog{Tool: "external_directory", Title: "Allow this folder outside the project?", Body: "/srv/other/*", Note: "Asked for read /srv/other/a.txt"}},
		{"another action", strings.Replace(folderAsk, "external_directory", "webfetch", 1), "",
			serve.LiveDialog{Tool: "webfetch", Title: "Allow webfetch?", Body: "/srv/other/*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newOpenCodePane(t, tc.ask, tc.message).shown(t)
			if d.Tool != tc.want.Tool || d.Title != tc.want.Title || d.Head != tc.want.Head || d.Body != tc.want.Body || d.Note != tc.want.Note {
				t.Errorf("card = %+v", d)
			}
			if d.Agent != "OpenCode" || d.Session != "w" || d.Boss != "boss-dev" || d.Nonce != "per_1" || d.Key == "" || len(d.CommandSHA256) != 64 || d.ReadOnly || d.Cut {
				t.Errorf("card = %+v, want an answerable one of the request per_1", d)
			}
			if len(d.Options) != 2 || d.Options[0].Label != "Allow once" || d.Options[1].Label != "Reject" || d.Options[0].Permanent || d.Options[1].Permanent {
				t.Errorf("options = %+v, want allow once and reject, neither lasting", d.Options)
			}
		})
	}
}

// A prompt dev can't show whole has no buttons: a command whose tool call the server doesn't name, an edit without its
// change, one past the card's size.
func TestOpenCodeCardNotWhole(t *testing.T) {
	huge := toolMessage("shell", map[string]string{"command": strings.Repeat("é", maxOpenCodeBody)})
	for name, tc := range map[string][2]string{
		"no tool call":      {shellAsk, ""},
		"another call":      {shellAsk, strings.Replace(toolMessage("shell", map[string]string{"command": "ls"}), "call_1", "call_2", 1)},
		"no source":         {strings.Replace(shellAsk, `"messageID":"msg_1"`, `"messageID":""`, 1), toolMessage("shell", map[string]string{"command": "ls"})},
		"no change":         {strings.Replace(editAsk, `"metadata"`, `"other"`, 1), ""},
		"a file's change":   {strings.Replace(editAsk, `["main.go"]`, `["main.go","go.mod"]`, 1), ""},
		"an empty change":   {strings.Replace(editAsk, `"files":[`, `"files":[{"file":"go.mod","patch":""},`, 1), ""},
		"too long":          {shellAsk, huge},
		"nothing asked for": {strings.Replace(folderAsk, `["/srv/other/*"]`, `[]`, 1), ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := newOpenCodePane(t, tc[0], tc[1])
			d := p.shown(t)
			if !d.ReadOnly || !d.Cut || len(d.Body) > maxOpenCodeBody+8 {
				t.Errorf("card = read only %v, cut %v, %d bytes; want no buttons", d.ReadOnly, d.Cut, len(d.Body))
			}
			var refused serve.Refused
			if _, err := p.d.reply(replyTo(d, 1), testPhone, yes); !errors.As(err, &refused) || refused.Code != http.StatusConflict || len(p.replies) != 0 {
				t.Errorf("reply = %v, sent %q; want it refused", err, p.replies)
			}
		})
	}
}

// What isn't a running OpenCode worker's request is no OpenCode card, whatever its pane's options say.
func TestOpenCodeCardNotOpenCode(t *testing.T) {
	for _, tc := range [][2]string{{"zsh", "opencode"}, {"claude", "claude"}, {"opencode", "claude"}, {"opencode", ""}} {
		p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
		p.command, p.stateCmd = tc[0], tc[1]
		if dlgs, err := p.d.list(); err != nil || len(dlgs) != 0 {
			t.Errorf("dialogs of a pane running %q, its state by %q = %+v, %v", tc[0], tc[1], dlgs, err)
		}
	}
}

// Characters a reader can't see are written out, in all the card shows of the request.
func TestOpenCodeCardUnseen(t *testing.T) {
	d := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls \u202e a\u00a0b", "workdir": "/w\u200b\u00a0x"})).shown(t)
	if d.Body != "ls [U+202E] a[U+00A0]b" || d.Head != "In /w[U+200B][U+00A0]x" {
		t.Errorf("card = %q, %q", d.Body, d.Head)
	}
	d = newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "echo \\ \ntouch marker", "workdir": "/w "})).shown(t)
	if d.Body != "echo \\[U+0020]\ntouch marker" || d.Head != "In /w[U+0020]" {
		t.Errorf("a space after a backslash, and one after the folder = %q, %q", d.Body, d.Head)
	}
	d = newOpenCodePane(t, strings.Replace(folderAsk, "external_directory", `web\u202efetch`, 1), "").shown(t)
	if d.Title != "Allow web[U+202E]fetch?" {
		t.Errorf("title = %q", d.Title)
	}
	d = newOpenCodePane(t, folderAsk, toolMessage("read", map[string]string{"path": "/a\u202e"})).shown(t)
	if d.Note != "Asked for read /a[U+202E]" {
		t.Errorf("note = %q", d.Note)
	}
}

// An answer goes to the request by its ID, as once or reject, and is logged with the command as a hash only.
func TestOpenCodeReply(t *testing.T) {
	for option, decision := range map[int]string{1: "once", 2: "reject"} {
		p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "rm -rf ./secret-dir"}))
		d := p.shown(t)
		res, err := p.d.reply(replyTo(d, option), testPhone, yes)
		if err != nil || res.Result != serve.ReplySent {
			t.Fatalf("reply %d = %+v, %v", option, res, err)
		}
		if want := []string{`/api/session/ses_kid/permission/per_1/reply {"decision":"` + decision + `"}`}; !slices.Equal(p.replies, want) {
			t.Errorf("the server got %q, want %q", p.replies, want)
		}
		if p.answered != "per_1" {
			t.Errorf("@dev_answered = %q", p.answered)
		}
		var e answerEntry
		line := p.logged(t)
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e.DeviceID != "id1" || e.Device != "iPhone" || e.Session != "w" || e.Tool != "shell" || e.CommandSHA256 != d.CommandSHA256 || e.Option != option ||
			e.Answer != d.Options[option-1].Label || e.Result != serve.ReplySent || e.At == "" {
			t.Errorf("logged %+v", e)
		}
		if sum := sha256.Sum256([]byte("rm -rf ./secret-dir")); e.CommandSHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("logged hash %s isn't the command's", e.CommandSHA256)
		}
		if strings.Contains(line, "secret-dir") {
			t.Errorf("the log has the command: %s", line)
		}
		// Gone on the server: a second answer finds no prompt
		if res, err := p.d.reply(replyTo(d, option), testPhone, yes); err != nil || res.Result != serve.ReplyGone || len(p.replies) != 1 {
			t.Errorf("second reply = %+v, %v, sent %q", res, err, p.replies)
		}
	}
}

// One prompt, one answer: a second one is refused even while the server still lists the request.
func TestOpenCodeReplyOnce(t *testing.T) {
	p := newOpenCodePane(t, editAsk, "")
	d := p.shown(t)
	if _, err := p.d.reply(replyTo(d, 1), testPhone, yes); err != nil {
		t.Fatal(err)
	}
	p.pending["per_1"] = editAsk
	var refused serve.Refused
	if _, err := p.d.reply(replyTo(d, 2), testPhone, yes); !errors.As(err, &refused) || !strings.Contains(err.Error(), "answered from the page already") {
		t.Errorf("second reply = %v", err)
	}
	if now := p.shown(t); !now.Answered || !now.ReadOnly {
		t.Errorf("card after an answer = %+v", now)
	}
	if len(p.replies) != 1 || strings.Count(p.logged(t), "\n") != 2 {
		t.Errorf("sent %q, logged %q; want one answer sent and both logged", p.replies, p.logged(t))
	}
}

// The answer counts only for the prompt shown: another request, or the same one with other content, gets none.
func TestOpenCodeReplyChanged(t *testing.T) {
	for name, change := range map[string]func(p *openCodePane){
		"another request": func(p *openCodePane) {
			delete(p.pending, "per_1")
			p.pending["per_2"], p.ask = strings.Replace(editAsk, "per_1", "per_2", 1), "ses_kid per_2"
		},
		"another change": func(p *openCodePane) { p.pending["per_1"] = strings.Replace(editAsk, "+new", "+evil", 1) },
		"another file":   func(p *openCodePane) { p.pending["per_1"] = strings.Replace(editAsk, `["main.go"]`, `["go.mod"]`, 1) },
		"another command": func(p *openCodePane) {
			p.messages["msg_1"] = toolMessage("shell", map[string]string{"command": "rm -rf /"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			ask := editAsk
			if name == "another command" {
				ask = shellAsk
			}
			p := newOpenCodePane(t, ask, toolMessage("shell", map[string]string{"command": "ls"}))
			d := p.shown(t)
			change(p)
			res, err := p.d.reply(replyTo(d, 1), testPhone, yes)
			if err != nil || res.Result != serve.ReplyChanged || len(p.replies) != 0 || p.answered != "" {
				t.Errorf("reply = %+v, %v, sent %q, answered %q; want changed and nothing sent", res, err, p.replies, p.answered)
			}
		})
	}
}

// A device whose right went while the reply waited sends nothing, and that is logged.
func TestOpenCodeReplyNoRight(t *testing.T) {
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
	var refused serve.Refused
	_, err := p.d.reply(replyTo(p.shown(t), 1), testPhone, func() bool { return false })
	if !errors.As(err, &refused) || refused.Code != http.StatusForbidden || len(p.replies) != 0 || p.answered != "" {
		t.Errorf("reply = %v, sent %q", err, p.replies)
	}
	if line := p.logged(t); !strings.Contains(line, `"result":"refused"`) || !strings.Contains(line, "no longer has the right") {
		t.Errorf("logged %s", line)
	}
}

// No "always": there is no third option, confirmed or not.
func TestOpenCodeReplyNoAlways(t *testing.T) {
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
	req := replyTo(p.shown(t), 3)
	req.Confirmed = true
	var refused serve.Refused
	if _, err := p.d.reply(req, testPhone, yes); !errors.As(err, &refused) || refused.Code != http.StatusBadRequest || len(p.replies) != 0 {
		t.Errorf("reply = %v, sent %q", err, p.replies)
	}
	if len(control.OpenCodeReplies) != 2 || slices.Contains(control.OpenCodeReplies, "always") {
		t.Error("dev has an always reply")
	}
}

// A server that failed may have acted on the answer first: the prompt stays answered, and the log says sent.
func TestOpenCodeReplyMaybeSent(t *testing.T) {
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
	p.status = http.StatusInternalServerError
	d := p.shown(t)
	var refused serve.Refused
	if res, err := p.d.reply(replyTo(d, 1), testPhone, yes); err == nil || errors.As(err, &refused) || res.Result != serve.ReplySent || p.answered != "per_1" {
		t.Errorf("reply = %+v, %v, answered %q; want an error that isn't a refusal, and the mark kept", res, err, p.answered)
	}
	if line := p.logged(t); !strings.Contains(line, `"result":"sent"`) || !strings.Contains(line, `"error":`) {
		t.Errorf("logged %s", line)
	}
	p.status = 0
	if _, err := p.d.reply(replyTo(d, 1), testPhone, yes); !errors.As(err, &refused) || len(p.replies) != 1 {
		t.Errorf("second reply = %v, sent %q; want it refused", err, p.replies)
	}
}

// A server that refuses the answer took none: the prompt can be answered again.
func TestOpenCodeReplyRefusedByServer(t *testing.T) {
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
	p.status = http.StatusBadRequest
	d := p.shown(t)
	var refused serve.Refused
	if _, err := p.d.reply(replyTo(d, 1), testPhone, yes); !errors.As(err, &refused) || !strings.Contains(err.Error(), "nothing was sent") || p.answered != "" {
		t.Errorf("reply = %v, answered %q", err, p.answered)
	}
	p.status = 0
	if res, err := p.d.reply(replyTo(d, 1), testPhone, yes); err != nil || res.Result != serve.ReplySent {
		t.Errorf("reply after it = %+v, %v", res, err)
	}
}

// Only a paired device given the right counts for the note that the page answers.
func TestAnswersDevice(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	if on, err := answersDevice(); on || err != nil {
		t.Errorf("no device paired = %v, %v", on, err)
	}
	srv, dir, _ := answersServer(t, serve.Loopback)
	pairDevice(t, srv, dir, "iPhone", "all")
	if on, err := answersDevice(); on || err != nil {
		t.Errorf("a device without the right = %v, %v", on, err)
	}
	if _, _, err := execute(t, "", "serve", "answers", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	if on, err := answersDevice(); !on || err != nil {
		t.Errorf("a device with the right = %v, %v", on, err)
	}
}

// The note says the page answers only for a request whose card has buttons, and only with a device that has the right.
func TestOpenCodeOnPage(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
	ask := opencode.Permission{ID: "per_1", SessionID: "ses_kid", Action: "shell"} // as the event gives it: the server has the rest
	fx := &openCodeEffects{c: p.d.c, pane: "%9", session: "ses_root"}
	if on, err := fx.onPage(ask); on || err != nil {
		t.Errorf("without a device = %v, %v", on, err)
	}
	srv, dir, _ := answersServer(t, serve.Loopback)
	pairDevice(t, srv, dir, "iPhone", "all")
	if _, _, err := execute(t, "", "serve", "answers", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	if on, err := fx.onPage(ask); !on || err != nil {
		t.Errorf("a command with its tool call = %v, %v", on, err)
	}
	delete(p.messages, "msg_1")
	if on, err := fx.onPage(ask); on || err == nil {
		t.Errorf("a tool call the server doesn't have = %v, %v; want the error", on, err)
	}
	p.pending["per_1"] = editAsk // needs no tool call
	if on, err := fx.onPage(ask); !on || err == nil {
		t.Errorf("an edit with its change = %v, %v", on, err)
	}
	p.messages["msg_1"] = toolMessage("edit", map[string]string{"path": "main.go"})
	p.pending["per_1"] = strings.Replace(editAsk, `"metadata"`, `"other"`, 1)
	if on, err := fx.onPage(ask); on || err != nil {
		t.Errorf("an edit without its change = %v, %v", on, err)
	}
	delete(p.pending, "per_1")
	if on, err := fx.onPage(ask); on || err != nil {
		t.Errorf("a request answered already = %v, %v", on, err)
	}
}
