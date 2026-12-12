package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// promptPane is a fake tmux server with one worker, w, asking permission, and the keys sent to it.
type promptPane struct {
	d        *dialogs
	log      string
	screen   string
	question string // @agent_question
	late     string // what it is right before the key; "" for question
	command  string // the pane's process
	stays    bool   // the prompt doesn't take the key
	keys     []string
}

func newPromptPane(t *testing.T, golden string, q agent.QuestionDetail) *promptPane {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	raw, err := os.ReadFile(filepath.Join("..", "internal", "herd", "testdata", golden+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	p := &promptPane{screen: strings.ReplaceAll(string(raw), `\x1b`, "\x1b"), command: "2.1.346", log: filepath.Join(t.TempDir(), "answers.log")}
	p.ask(t, q)
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-panes":
			vals := map[string]string{"#{session_name}": "w", "#{session_id}": "$1", "#{pane_id}": "%9", "#{@project}": "dev", "#{@agent_question}": p.question,
				"#{socket_path}": "/tmp/s", "#{pane_current_command}": p.command, "#{@dev_started_by}": "boss-dev"}
			var row []string
			for _, f := range strings.Split(strings.TrimSuffix(args[len(args)-1], tmux.Sep), tmux.Sep) {
				row = append(row, vals[f])
			}
			return tmux.FormatRow(row...), nil
		case "capture-pane":
			return p.screen, nil
		case "display-message":
			if p.late != "" {
				return p.late + "\n", nil
			}
			return p.question + "\n", nil
		case "send-keys":
			p.keys = append(p.keys, strings.Join(args[1:], " "))
			if !p.stays {
				p.screen = "\n"
			}
			return "", nil
		}
		t.Errorf("tmux %q", args)
		return "", nil
	})
	p.d = newDialogs(c, p.log)
	now := time.Unix(1796800000, 0)
	p.d.clk = control.Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}
	return p
}

// ask records q as the hook does: in full in its file, short on the pane.
func (p *promptPane) ask(t *testing.T, q agent.QuestionDetail) {
	t.Helper()
	dir, err := agent.QuestionDetailDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.WriteQuestionDetail(dir, "/tmp/s", "%9", q); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(agent.Question{Tool: q.Tool, Nonce: q.Nonce, Command: q.Command, File: q.File})
	p.question = string(b)
}

func (p *promptPane) shown(t *testing.T) serve.LiveDialog {
	t.Helper()
	dlgs, err := p.d.list()
	if err != nil || len(dlgs) != 1 {
		t.Fatalf("dialogs %+v %v", dlgs, err)
	}
	return dlgs[0]
}

func replyTo(d serve.LiveDialog, option int) serve.DialogReply {
	return serve.DialogReply{Session: d.Session, Nonce: d.Nonce, Key: d.Key, CommandSHA256: d.CommandSHA256, Option: option}
}

var testPhone = &openbot.Device{ID: "id1", Label: "iPhone"}

func readDir() agent.QuestionDetail {
	return agent.QuestionDetail{Tool: "Bash", Nonce: "n1", Event: "PermissionRequest", CommandSHA256: "sha1", OpenedAt: time.Now().Unix(),
		Command: "cat /private/tmp/claude-503/s/475599576970/scratchpad/probe/outside/a.txt",
		Always:  agent.AlwaysSession}
}

func (p *promptPane) logged(t *testing.T) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(p.log)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p.log); fi.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v", fi.Mode())
	}
	var out []map[string]any
	for line := range strings.Lines(string(b)) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestDialogCard(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	d := p.shown(t)
	if d.ReadOnly || d.Cut || d.Boss != "boss-dev" || len(d.Options) != 4 {
		t.Fatalf("card %+v", d)
	}
	// The option says "from this project"; Claude's hook says it holds for the session
	if o := d.Options[1]; !o.Permanent || o.Keeps != serve.KeepsSession {
		t.Errorf("option 2: %+v", o)
	}
	if o := d.Options[2]; !o.Permanent || o.Keeps != serve.KeepsMode {
		t.Errorf("option 3: %+v", o)
	}
	if d.Options[0].Permanent || d.Options[3].Permanent {
		t.Errorf("yes and no: %+v", d.Options)
	}
}

// Claude draws a bar down the left of a command that takes more than one line.
func TestDialogCardLines(t *testing.T) {
	q := readDir()
	q.Command = "set -eu\nfor f in a b; do\n  mkdir -p \"four/$f\"\n  printf '%s\\n' \"x\" > \"four/$f/out.txt\"\ndone\n\nls four | wc -l\n"
	if d := newPromptPane(t, "claude-permission-lines", q).shown(t); d.ReadOnly || d.Cut || d.Command != q.Command || d.Note == "" {
		t.Fatalf("card %+v", d)
	}
}

// What can't be answered from the page: the server refuses it too.
func TestDialogNotAnswerable(t *testing.T) {
	for _, tt := range []struct {
		name, golden string
		q            agent.QuestionDetail
		edit         func(t *testing.T, p *promptPane)
		cut          bool
	}{
		{"a longer command than the screen shows", "claude-permission-read-dir", func() agent.QuestionDetail {
			q := readDir()
			q.Command += strings.Repeat(" && echo x", 30)
			return q
		}(), nil, true},
		{"a file too long for the pane", "claude-permission-write-long", agent.QuestionDetail{Tool: "Write", Nonce: "n1", Event: "PermissionRequest", File: "/p/long.txt"}, nil, true},
		{"no full command", "claude-permission-read-dir", readDir(), func(t *testing.T, p *promptPane) {
			dir, _ := agent.QuestionDetailDir()
			if err := agent.RemoveQuestionDetail(dir, "/tmp/s", "%9"); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"another prompt's question", "claude-permission-write", readDir(), nil, true},
		{"agy", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) { p.command = "agy" }, false},
		{"codex", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) { p.command = "codex" }, false},
		{"a question of Claude's", "claude-ask-single", agent.QuestionDetail{Tool: agent.AskUserQuestion, Nonce: "n1", Event: "PreToolUse"}, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPromptPane(t, tt.golden, tt.q)
			if tt.edit != nil {
				tt.edit(t, p)
			}
			d := p.shown(t)
			if !d.ReadOnly || d.Cut != tt.cut {
				t.Errorf("read only %v, cut %v", d.ReadOnly, d.Cut)
			}
			_, err := p.d.reply(replyTo(d, 1), testPhone)
			if _, refused := errors.AsType[serve.Refused](err); !refused || len(p.keys) > 0 {
				t.Errorf("reply: %v, keys %q", err, p.keys)
			}
		})
	}
}

func TestDialogReply(t *testing.T) {
	for _, tt := range []struct {
		name      string
		option    int
		confirmed bool
		edit      func(t *testing.T, p *promptPane, r *serve.DialogReply) // after the page showed the prompt
		result    string
		refused   string
		keys      int
		answer    string // logged
	}{
		{name: "once", option: 1, result: serve.ReplySent, keys: 1, answer: "Yes"},
		{name: "no", option: 4, result: serve.ReplySent, keys: 1, answer: "No"},
		{name: "always, confirmed", option: 2, confirmed: true, result: serve.ReplySent, keys: 1, answer: "permanent"},
		{name: "always, not confirmed", option: 2, refused: "confirm it first", answer: "permanent"},
		{name: "auto mode, not confirmed", option: 3, refused: "confirm it first", answer: "permanent"},
		{name: "no such option", option: 5, refused: "no such option"},
		{name: "stays open", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) { p.stays = true }, result: serve.ReplyOpen, keys: 1, answer: "Yes"},
		{name: "closed", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) { p.screen = "\n" }, result: serve.ReplyGone},
		{name: "the same prompt again", option: 1, edit: func(t *testing.T, p *promptPane, _ *serve.DialogReply) {
			q := readDir()
			q.Nonce = "n2"
			p.ask(t, q)
		}, result: serve.ReplyChanged},
		{name: "another command", option: 1, edit: func(t *testing.T, p *promptPane, _ *serve.DialogReply) {
			q := readDir()
			q.CommandSHA256 = "sha2"
			p.ask(t, q)
		}, result: serve.ReplyChanged},
		{name: "another screen", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.screen = strings.Replace(p.screen, "Run shell command", "Run another command", 1)
			p.screen = strings.Replace(p.screen, "shell", "other", 1)
		}, result: serve.ReplyChanged},
		{name: "answered while dev read the screen", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) { p.late = "\n" }, result: serve.ReplyGone, answer: "Yes"},
		{name: "the next prompt came while dev read the screen", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.late = `{"tool":"Bash","nonce":"n2"}`
		}, result: serve.ReplyChanged, answer: "Yes"},
		{name: "another session", option: 1, edit: func(_ *testing.T, _ *promptPane, r *serve.DialogReply) { r.Session = "x" }, result: serve.ReplyGone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPromptPane(t, "claude-permission-read-dir", readDir())
			req := replyTo(p.shown(t), tt.option)
			req.Confirmed = tt.confirmed
			if tt.edit != nil {
				tt.edit(t, p, &req)
			}
			res, err := p.d.reply(req, testPhone)
			if res.Result != tt.result || (err != nil) != (tt.refused != "") || err != nil && !strings.Contains(err.Error(), tt.refused) {
				t.Errorf("result %q, %v", res.Result, err)
			}
			if len(p.keys) != tt.keys {
				t.Errorf("keys %q, want %d", p.keys, tt.keys)
			}
			log := p.logged(t)
			want := tt.result
			if want == "" {
				want = "refused"
			}
			if len(log) != 1 || log[0]["result"] != want || log[0]["device"] != "iPhone" || log[0]["device_id"] != "id1" || log[0]["session"] != req.Session ||
				log[0]["option"] != float64(tt.option) || log[0]["command_sha256"] != "sha1" || tt.answer != "" && log[0]["answer"] != tt.answer {
				t.Errorf("log %v", log)
			}
			if raw, _ := os.ReadFile(p.log); strings.Contains(string(raw), "outside") {
				t.Errorf("the command is in the log: %s", raw)
			}
		})
	}
}

// One key a prompt: a double tap, or a prompt that stays, gets no second one.
func TestDialogReplyOnce(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	p.stays = true
	req := replyTo(p.shown(t), 1)
	if res, err := p.d.reply(req, testPhone); err != nil || res.Result != serve.ReplyOpen {
		t.Fatalf("first: %+v %v", res, err)
	}
	if d := p.shown(t); !d.ReadOnly || !d.Answered {
		t.Errorf("card after the answer: %+v", d)
	}
	if _, err := p.d.reply(req, testPhone); err == nil || len(p.keys) != 1 {
		t.Errorf("second: %v, keys %q", err, p.keys)
	}
}

func TestDialogReplyWithoutLog(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	p.d.log = filepath.Join(t.TempDir(), "none", "answers.log")
	if _, err := p.d.reply(replyTo(p.shown(t), 1), testPhone); err == nil || len(p.keys) > 0 {
		t.Errorf("reply: %v, keys %q", err, p.keys)
	}
}
