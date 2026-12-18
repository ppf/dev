package cmd

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
)

const claudeAsks = `{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"Claude needs your permission"}`

// answersPhone pairs a device, gives it the right to answer and holds a dev serve's alive lock.
func answersPhone(t *testing.T) {
	t.Helper()
	srv, dir, _ := answersServer(t, serve.Loopback)
	pairDevice(t, srv, dir, "iPhone", "all")
	if _, _, err := execute(t, "", "serve", "answers", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	alive, err := serve.Alive(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = alive.Close() })
}

// onPageNote is whether the note of a Claude Notification hook on p's pane, its input as given, says the page answers.
func onPageNote(t *testing.T, p *promptPane, input string) (bool, error) {
	t.Helper()
	out, err := claudeNotification(p.d.c, "%9", agent.ParseHook([]byte(input)), []byte(input))
	n, ok := inbox.FromHook("w", out)
	if !ok || n.Kind != inbox.Decision || n.Text != "Claude needs your permission" {
		t.Fatalf("note %+v, %v from %s", n, ok, out)
	}
	return n.OnPage, err
}

func writeFile() agent.QuestionDetail {
	return agent.QuestionDetail{Tool: "Write", Nonce: "n1", Event: "PermissionRequest", File: "/p/notes.txt", Cwd: "/p", OpenedAt: readDir().OpenedAt}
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
	pairDevice(t, srv, dir, "iPhone", "all")
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("a device without the right = %v, %v", on, err)
	}
	if _, _, err := execute(t, "", "serve", "answers", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	if on, err := onPageNote(t, p, claudeAsks); on || err != nil {
		t.Errorf("no dev serve running = %v, %v", on, err)
	}
	alive, err := serve.Alive(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alive.Close() }()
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

// Whatever leaves the card without buttons leaves the note as it was: someone asks the user.
func TestClaudeNotOnPage(t *testing.T) {
	for _, tt := range []struct {
		name, golden string
		q            agent.QuestionDetail
		edit         func(p *promptPane)
		input        string
	}{
		{"a prompt cut by the pane", "claude-permission-write-long", agent.QuestionDetail{Tool: "Write", Nonce: "n1", Event: "PermissionRequest", File: "/p/long.txt"}, nil, claudeAsks},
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
		{"the field in the input, a cut prompt", "claude-permission-write-long", agent.QuestionDetail{Tool: "Write", Nonce: "n1", Event: "PermissionRequest", File: "/p/long.txt"}, nil,
			strings.Replace(claudeAsks, "{", `{"dev_on_page":"1",`, 1)},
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
		})
	}
}

// A hook that makes no decision note keeps its input to the byte.
func TestClaudeNotificationOthers(t *testing.T) {
	setupRulesEnv(t)
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	for _, input := range []string{
		`{"hook_event_name":"Stop","last_assistant_message":"done","dev_on_page":"1"}`,
		`{"hook_event_name":"UserPromptSubmit","prompt":"go"}`,
	} {
		out, err := claudeNotification(p.d.c, "%9", agent.ParseHook([]byte(input)), []byte(input))
		if string(out) != input || err != nil {
			t.Errorf("%s = %s, %v", input, out, err)
		}
	}
}

// A relay's card names the worker's own card only when that card has the buttons, and every prompt below it has.
func TestPointRelays(t *testing.T) {
	rows := []dialogPane{
		{Session: "manager", SessionID: "$1"},
		{Session: "boss-dev", SessionID: "$2"},
		{Session: "w", SessionID: "$3", StartedBy: "boss-dev"},
		{Session: "w2", SessionID: "$4", StartedBy: "$2"},
		{Session: "boss-web", SessionID: "$5"},
		{Session: "x", SessionID: "$6", StartedBy: "boss-web"},
		{Session: "kid", SessionID: "$7", StartedBy: "$3"},
		{Session: "loop", SessionID: "$8", StartedBy: "$8"},
	}
	relay := func(session, title string) serve.LiveDialog {
		return serve.LiveDialog{Session: session, Tool: agent.AskUserQuestion, Title: title, ReadOnly: true}
	}
	prompt := func(session string, readOnly bool) serve.LiveDialog {
		return serve.LiveDialog{Session: session, Tool: "Bash", Title: "Do you want to proceed?", ReadOnly: readOnly}
	}
	ask, bossAsk := relay("manager", "Permission: dev, run ls?"), relay("boss-dev", "Permission: run ls?")
	for _, tt := range []struct {
		name string
		dlgs []serve.LiveDialog
		want []string // of the first card
	}{
		{"the manager's, the worker's card has buttons", []serve.LiveDialog{ask, prompt("w", false)}, []string{"w"}},
		{"the worker's card has none", []serve.LiveDialog{ask, prompt("w", true)}, nil},
		{"one of two has none: the relay may be its", []serve.LiveDialog{ask, prompt("w", false), prompt("x", true)}, nil},
		{"two with buttons", []serve.LiveDialog{ask, prompt("x", false), prompt("w", false), prompt("w", false)}, []string{"w", "x"}},
		{"no card but the relay", []serve.LiveDialog{ask}, nil},
		{"a boss's, its worker's card", []serve.LiveDialog{bossAsk, prompt("w2", false)}, []string{"w2"}},
		{"a boss's, its worker's worker", []serve.LiveDialog{bossAsk, prompt("kid", false)}, []string{"kid"}},
		{"a boss's, another boss's worker", []serve.LiveDialog{bossAsk, prompt("x", false)}, nil},
		{"a boss's, a session that started itself", []serve.LiveDialog{bossAsk, prompt("loop", false)}, nil},
		{"a boss's, the manager's prompt", []serve.LiveDialog{bossAsk, prompt("manager", false)}, nil},
		{"a question that relays nothing", []serve.LiveDialog{relay("manager", "Which colour?"), prompt("w", false)}, nil},
		{"a question on the page below is no prompt", []serve.LiveDialog{ask, prompt("w", false),
			{Session: "w2", Tool: agent.AskUserQuestion, ReadOnly: true, Questions: []serve.LiveQuestion{{Question: "Which colour?"}}}}, []string{"w"}},
		{"a prompt is no relay", []serve.LiveDialog{prompt("manager", true), prompt("w", false)}, nil},
		{"a question held on the page is no relay", []serve.LiveDialog{{Session: "manager", Tool: agent.AskUserQuestion, Title: "Permission: dev, run ls?",
			Questions: []serve.LiveQuestion{{Question: "Permission: dev, run ls?"}}}, prompt("w", false)}, nil},
	} {
		pointRelays(tt.dlgs, rows)
		if got := tt.dlgs[0].AnswerOn; !slices.Equal(got, tt.want) {
			t.Errorf("%s: answer on %q, want %q", tt.name, got, tt.want)
		}
		for _, d := range tt.dlgs[1:] {
			if d.AnswerOn != nil {
				t.Errorf("%s: %s answer on %q", tt.name, d.Session, d.AnswerOn)
			}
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
