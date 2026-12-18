package cmd

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
)

const claudeAsks = `{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"Claude needs your permission"}`

// answersPhone pairs a device, gives it the right to answer and runs a dev serve for the fake panes' tmux server that
// has seen it.
func answersPhone(t *testing.T) {
	t.Helper()
	srv, dir, _ := answersServer(t, serve.Loopback)
	phone := pairDevice(t, srv, dir, "iPhone", "all")
	if _, _, err := execute(t, "", "serve", "answers", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	servesPage(t, dir, srv, "/tmp/s")
	sees(t, srv, phone)
}

// servesPage records srv in dir as a dev serve that reads the tmux server on socket.
func servesPage(t *testing.T, dir string, srv *httptest.Server, socket string) {
	t.Helper()
	if _, err := serve.RecordAddr(dir, netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://")), false, socket); err != nil {
		t.Fatal(err)
	}
}

// sees has srv see the device of cookie, as when its /manager page loads the prompts; a cookie's name is per port.
func sees(t *testing.T, srv *httptest.Server, cookie *http.Cookie) {
	t.Helper()
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	if code, body := call(t, srv, http.MethodGet, "/v1/manager/dialogs", "", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "dev_session_" + port, Value: cookie.Value})
	}); code != http.StatusOK {
		t.Fatalf("the prompts for the device: %d %s", code, body)
	}
}

// onPageNote is whether the note of a Claude Notification hook on p's pane, its input as given, says the page answers.
func onPageNote(t *testing.T, p *promptPane, input string) (bool, error) {
	t.Helper()
	out, err := hookOnPage(p.d.c, "%9", agent.ParseHook([]byte(input)), []byte(input), true)
	n, ok := inbox.FromHook("w", out)
	if !ok || n.Kind != inbox.Decision || n.Text != "Claude needs your permission" {
		t.Fatalf("note %+v, %v from %s", n, ok, out)
	}
	return n.OnPage, err
}

func writeFile() agent.QuestionDetail {
	return agent.QuestionDetail{Tool: "Write", Nonce: "n1", Event: "PermissionRequest", File: "/p/notes.txt", Cwd: "/p", OpenedAt: readDir().OpenedAt}
}

// longFile is the record of a prompt the pane is too short for: all that keeps its card from buttons.
func longFile() agent.QuestionDetail {
	q := writeFile()
	q.File = "/p/long.txt"
	return q
}

// The command gives the Manager's reminder its second look at the card.
func TestOnPageNowSet(t *testing.T) {
	if inbox.OnPageNow == nil {
		t.Error("inbox.OnPageNow isn't set: a reminder would repeat what the hook found")
	}
}

// The note says the page answers only for a prompt whose card has buttons, with a device that has the right and a dev
// serve to show it.
func TestClaudeOnPage(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("without a device = %v, %v", on, err)
	}
	srv, dir, _ := answersServer(t, serve.Loopback)
	phone := pairDevice(t, srv, dir, "iPhone", "all")
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("a device without the right = %v, %v", on, err)
	}
	if _, _, err := execute(t, "", "serve", "answers", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	sees(t, srv, phone)
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("no dev serve running = %v, %v", on, err)
	}
	servesPage(t, dir, srv, "/tmp/another")
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("a dev serve for another tmux server = %v, %v", on, err)
	}
	servesPage(t, dir, srv, "/tmp/s")
	if d := p.shown(t); d.ReadOnly {
		t.Fatalf("card %+v", d)
	}
	if on, err := onPageNote(t, p, claudeAsks); !on || err != nil {
		t.Errorf("a whole card, a device with the right = %v, %v", on, err)
	}
	p.fails = map[string]error{"display-message": errors.New("no server")}
	if on, err := onPageNote(t, p, claudeAsks); on || err == nil {
		t.Errorf("a pane that can't be read = %v, %v; want the error", on, err)
	}
}

// A device's right is no way to the page: the dev serve that reads the pane's tmux server must have seen the device, on
// the address it serves now.
func TestClaudeOnPageUnseen(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	srv, dir, _ := answersServer(t, serve.Loopback)
	phone := pairDevice(t, srv, dir, "iPhone", "all")
	if _, _, err := execute(t, "", "serve", "answers", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	servesPage(t, dir, srv, "/tmp/s")
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("a device the dev serve never saw = %v, %v", on, err)
	}
	other, _, _ := answersServer(t, serve.Loopback)
	sees(t, other, phone)
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("a device seen on an address no dev serve has now = %v, %v", on, err)
	}
	// One dev serve saw the device, another reads the pane's tmux server: neither is both
	servesPage(t, dir, other, "/tmp/another")
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("a device seen by a dev serve for another tmux server = %v, %v", on, err)
	}
	sees(t, srv, phone)
	if on, err := onPageNote(t, p, claudeAsks); !on || err != nil {
		t.Errorf("a device the dev serve saw = %v, %v", on, err)
	}
}

// dev serve refuses a reply it can't log before a key goes: a page with such a log answers nothing.
func TestClaudeOnPageNoLog(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	answersPhone(t)
	log := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "serve", answersLog)
	if err := os.Mkdir(log, 0o700); err != nil {
		t.Fatal(err)
	}
	if on, err := onPageNote(t, p, claudeAsks); on || err == nil {
		t.Errorf("a log that can't be opened = %v, %v; want the error", on, err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if on, err := onPageNote(t, p, claudeAsks); !on || err != nil {
		t.Errorf("a log that can = %v, %v", on, err)
	}
}

// Only a dev serve that reads the pane's tmux server and takes answers counts: one on a LAN address refuses them.
func TestTakesAnswers(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	dir := t.TempDir()
	if err := errors.Join(os.Symlink(dir, link), os.WriteFile(filepath.Join(dir, "default"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, addr, socket, pane string
		want                     bool
	}{
		{"loopback", "127.0.0.1:8417", "/tmp/s", "/tmp/s", true},
		{"tailnet", "100.64.0.1:8417", "/tmp/s", "/tmp/s", true},
		{"a LAN address", "192.168.1.5:8417", "/tmp/s", "/tmp/s", false},
		{"another tmux server", "127.0.0.1:8417", "/tmp/s", "/tmp/other", false},
		{"a record without its tmux server", "127.0.0.1:8417", "", "", false},
		{"the same server through a link", "127.0.0.1:8417", filepath.Join(link, "default"), filepath.Join(dir, "default"), true},
		{"an address dev serve refuses", "8.8.8.8:8417", "/tmp/s", "/tmp/s", false},
	} {
		if got := takesAnswers(serve.Running{Addr: netip.MustParseAddrPort(tt.addr), Socket: tt.socket}, tt.pane); got != tt.want {
			t.Errorf("%s = %v", tt.name, got)
		}
	}
}

// Whatever leaves the card without buttons, or its pane out of the keys' reach, leaves the note as it was: someone asks
// the user.
func TestClaudeNotOnPage(t *testing.T) {
	for _, tt := range []struct {
		name, golden string
		q            agent.QuestionDetail
		edit         func(p *promptPane)
		input        string
	}{
		{"a prompt cut by the pane", "claude-permission-write-long", longFile(), nil, claudeAsks},
		{"a pane scrolled back in tmux", "claude-permission-read-dir", readDir(), func(p *promptPane) { p.inMode = 1 }, claudeAsks},
		{"a pane that shares its keys", "claude-permission-read-dir", readDir(), func(p *promptPane) { p.synced = true }, claudeAsks},
		{"a character the reader can't see", "claude-permission-read-dir", func() agent.QuestionDetail {
			q := readDir()
			q.Command = strings.Replace(q.Command, "a.txt", "a\u200b.txt", 1)
			return q
		}(), func(p *promptPane) { p.screen = strings.ReplaceAll(p.screen, "a.txt", "a\u200b.txt") }, claudeAsks},
		{"an answer being typed in the terminal", "claude-permission-write", writeFile(), func(p *promptPane) {
			p.screen = strings.Replace(ansi.Strip(p.screen), "1. Yes\n", "1. Yes, and tell Claude what to do next\n", 1)
		}, claudeAsks},
		{"answered from the page already", "claude-permission-read-dir", readDir(), func(p *promptPane) { p.answered = "n1" }, claudeAsks},
		{"no record of the call", "claude-permission-read-dir", agent.QuestionDetail{Tool: "Bash", Nonce: "n1", Event: "PermissionRequest"}, nil, claudeAsks},
		{"a question of Claude's", "claude-ask-single", agent.QuestionDetail{Tool: agent.AskUserQuestion, Nonce: "n1", Event: "PreToolUse"}, nil, claudeAsks},
		{"the dialog gone", "claude-permission-read-dir", readDir(), func(p *promptPane) { p.screen = "\n" }, claudeAsks},
		{"another agent's pane", "claude-permission-read-dir", readDir(), func(p *promptPane) { p.command, p.stateCmd = "codex", "codex" }, claudeAsks},
		// Only dev says the page answers: the hook's input may be anybody's
		{"the field in the input, a cut prompt", "claude-permission-write-long", longFile(), nil, strings.Replace(claudeAsks, "{", `{"dev_on_page":"1",`, 1)},
		{"the field in other letters, as the note's reader takes it too", "claude-permission-write-long", longFile(), nil,
			strings.Replace(claudeAsks, "{", `{"DEV_ON_PAGE":"1","Dev_On_Page":"1",`, 1)},
		{"the field in the input, another dialog", "claude-permission-read-dir", readDir(), nil,
			`{"dev_on_page":"1","hook_event_name":"Notification","notification_type":"elicitation_dialog","message":"Claude needs your permission"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setupRulesEnv(t)
			withTerminal(t, true)
			p := newPromptPane(t, tt.golden, tt.q)
			answersPhone(t)
			if tt.edit != nil {
				tt.edit(p)
			}
			if on, err := onPageNote(t, p, tt.input); on || err != nil {
				t.Errorf("on the page = %v, %v", on, err)
			}
			// The cut rows are of a card that is cut, and of nothing else
			if tt.golden == "claude-permission-write-long" {
				dir, err := agent.QuestionDetailDir()
				if err != nil {
					t.Fatal(err)
				}
				if v, ok, err := newDialogs(p.d.c, "").read("%9", dir); !ok || err != nil || !v.dlg.Cut || !v.dlg.ReadOnly {
					t.Errorf("the card = %+v, %v, %v, want a cut one", v.dlg, ok, err)
				}
			}
		})
	}
}

// A hook dev sets nothing for keeps its input to the byte, or loses the field if it came with one: the input's own
// field never says the page answers, whatever the prompt's card has.
func TestHookOnPageOthers(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	answersPhone(t)
	const codexAsks = `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"description":"run ls"}}`
	for _, tt := range []struct {
		input  string
		claude bool
	}{
		{`{"hook_event_name":"Stop","last_assistant_message":"done"}`, true},
		{`{"hook_event_name":"UserPromptSubmit","prompt":"go"}`, true},
		{claudeAsks, false},
		{codexAsks, false},
		{`not JSON`, true},
	} {
		out, err := hookOnPage(p.d.c, "%9", agent.ParseHook([]byte(tt.input)), []byte(tt.input), tt.claude)
		if string(out) != tt.input || err != nil {
			t.Errorf("%s = %s, %v", tt.input, out, err)
		}
	}
	for _, tt := range []struct {
		input  string
		claude bool
	}{
		{strings.Replace(codexAsks, "{", `{"dev_on_page":"1",`, 1), false},
		{strings.Replace(codexAsks, "{", `{"Dev_On_Page":"1",`, 1), false},
		{strings.Replace(codexAsks, "{", `{"dev_on_p\u0061ge":"1",`, 1), false},
		{strings.Replace(codexAsks, "{", `{"dev_on_page":"1",`, 1), true},
		{strings.Replace(claudeAsks, "{", `{"dev_on_page":"1",`, 1), false},
	} {
		out, err := hookOnPage(p.d.c, "%9", agent.ParseHook([]byte(tt.input)), []byte(tt.input), tt.claude)
		if n, ok := inbox.FromHook("w", out); !ok || n.Kind != inbox.Decision || n.OnPage || err != nil {
			t.Errorf("%s (claude %v) = %s: note %+v, %v, %v", tt.input, tt.claude, out, n, ok, err)
		}
	}
}

// The reminder's check knows an OpenCode worker's card too.
func TestCardOnPageOpenCode(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
	answersPhone(t)
	if on, err := cardOnPage(p.d.c, "%9"); !on || err != nil {
		t.Errorf("a command with its tool call = %v, %v", on, err)
	}
	delete(p.messages, "msg_1")
	if on, _ := cardOnPage(p.d.c, "%9"); on {
		t.Error("a tool call the server doesn't have: on the page")
	}
}
