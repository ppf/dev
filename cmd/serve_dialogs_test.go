package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// promptPane is a fake tmux server with one worker, w, asking permission, and the keys sent to it.
type promptPane struct {
	mu       sync.Mutex
	d        *dialogs
	log      string
	screen   string
	other    string // the screen of another pane in w, %8, with the same question; "" for none
	question string // @agent_question
	command  string // the pane's process
	stateCmd string // @agent_cmd
	statePID string // @agent_pid
	answered string // @dev_answered
	inMode   int    // how many modes deep
	synced   bool
	stays    bool             // the prompt doesn't take the key
	fails    map[string]error // by tmux command
	onSend   func()           // as tmux is asked to send the key, before it checks the pane
	onKey    func()           // as the key arrives
	keys     []string
}

func newPromptPane(t *testing.T, golden string, q agent.QuestionDetail) *promptPane {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	raw, err := os.ReadFile(filepath.Join("..", "internal", "herd", "testdata", golden+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	p := &promptPane{screen: strings.ReplaceAll(string(raw), `\x1b`, "\x1b"), command: "2.1.346", stateCmd: "2.1.346", statePID: atTerminal(), log: filepath.Join(t.TempDir(), "answers.log")}
	p.ask(t, q)
	row := func(pane, format string) string {
		flag := map[bool]string{true: "1", false: "0"}
		vals := map[string]string{"#{session_name}": "w", "#{session_id}": "$1", "#{pane_id}": pane, "#{@project}": "dev", "#{@agent_question}": p.question,
			"#{socket_path}": "/tmp/s", "#{pane_current_command}": p.command, "#{@dev_started_by}": "boss-dev", "#{@agent_cmd}": p.stateCmd, "#{@agent_pid}": p.statePID,
			"#{@dev_answered}": p.answered, "#{pane_in_mode}": strconv.Itoa(p.inMode), "#{pane_synchronized}": flag[p.synced]}
		var row []string
		for _, f := range strings.Split(strings.TrimSuffix(format, tmux.Sep), tmux.Sep) {
			row = append(row, vals[f])
		}
		return tmux.FormatRow(row...)
	}
	// state is what a key depends on; read is it as dev last read the pane
	state := func() string {
		return fmt.Sprint(p.screen, p.question, p.command, p.answered, p.inMode, p.synced)
	}
	var read string
	var run func(args []string) (string, error)
	run = func(args []string) (string, error) {
		if err := p.fails[args[0]]; err != nil {
			return "", err
		}
		switch args[0] {
		case "list-panes":
			format := args[len(args)-1]
			if p.other != "" {
				return row("%8", format) + row("%9", format), nil
			}
			return row("%9", format), nil
		case "display-message":
			return row(args[3], args[4]), nil
		case "capture-pane":
			if slices.Contains(args, "%8") {
				return p.other, nil
			}
			read = state()
			return p.screen, nil
		case "source-file": // what it checks: TestDialogReplyTmux
			raw, err := os.ReadFile(args[1])
			if err != nil {
				return "", err
			}
			if p.onSend != nil {
				p.onSend()
			}
			if state() != read {
				return "", nil
			}
			for l := range strings.Lines(string(raw)) {
				words := strings.Fields(strings.ReplaceAll(l, "'", ""))
				if l == "display-message -p sent\n" {
					return "sent\n", nil
				}
				if !slices.Contains(words, optAnswered) && !slices.Contains(words, "-l") || words[0] == "if-shell" {
					continue
				}
				if _, err := run(words); err != nil {
					return "", err
				}
			}
			return "", nil
		case "set-option":
			if !strings.HasPrefix(args[1], "-p") || args[3] != "%9" {
				t.Errorf("not the pane's option: %q", args)
			}
			if p.answered = args[len(args)-1]; args[1] == "-pu" {
				p.answered = ""
			}
			return "", nil
		case "send-keys":
			p.keys = append(p.keys, strings.Join(args[1:], " "))
			if !p.stays {
				p.screen = "\n"
			}
			if p.onKey != nil {
				p.onKey()
			}
			return "", nil
		}
		t.Errorf("tmux %q", args)
		return "", nil
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		var out strings.Builder
		for len(args) > 0 {
			end := slices.Index(args, ";")
			if end < 0 {
				end = len(args)
			}
			o, err := run(args[:end])
			if out.WriteString(o); err != nil {
				return out.String(), err
			}
			args = args[min(end+1, len(args)):]
		}
		return out.String(), nil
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

func yes() bool { return true }

// openTTYs stay open until the tests end: a closed one ends its process.
var openTTYs []*os.File

// atTerminal is a process that gets the keys of a terminal of its own, as a worker's Claude does.
var atTerminal = sync.OnceValue(func() string {
	cmd := exec.Command("sleep", "600")
	tty, err := pty.Start(cmd)
	if err != nil {
		panic(err)
	}
	openTTYs = append(openTTYs, tty)
	return strconv.Itoa(cmd.Process.Pid)
})

var testPhone = &openbot.Device{ID: "id1", Label: "iPhone"}

func readDir() agent.QuestionDetail {
	return agent.QuestionDetail{Tool: "Bash", Nonce: "n1", Event: "PermissionRequest", CommandSHA256: "sha1", OpenedAt: time.Now().Add(time.Minute).Unix(),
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
	// Only the screen's words: the record stays here
	if d.Body != readDir().Command || d.Head != "Bash command\nRun shell command" || d.Command != "" || d.CommandSHA256 != "sha1" {
		t.Errorf("text: %+v", d)
	}
}

// A prompt that Claude answers itself in time says about when, and keeps its buttons; a key at the terminal stops that.
func TestDialogCardCountdown(t *testing.T) {
	q := readDir()
	q.Command, q.Always = "rm -rf /tmp/ap13/work", ""
	keys := map[string]string{}
	for golden, want := range map[string]int64{
		"claude-permission-countdown":         1796800107, // 1:47 left
		"claude-permission-countdown-last":    1796800001, // 0:01 left
		"claude-permission-countdown-stopped": 0,
	} {
		p := newPromptPane(t, golden, q)
		d := p.shown(t)
		// The next look reads a second or two less or more on the same clock: the same time, and the same list
		p.screen = strings.Replace(p.screen, "in 1:47,", "in 1:45,", 1)
		if again := p.shown(t); again.DeniesAt != want {
			t.Errorf("%s, the next look: %d", golden, again.DeniesAt)
		}
		// With no record of the call the card is to read only, without the line that ticks
		p.ask(t, agent.QuestionDetail{Tool: "Bash", Nonce: "n1", Event: "PermissionRequest", Command: "ls"})
		if ro := p.shown(t); !ro.ReadOnly || ro.DeniesAt != want || strings.Contains(ro.Body+ro.Command, "automatically block") {
			t.Errorf("%s, read only: %+v", golden, ro)
		}
		if d.DeniesAt != want || d.ReadOnly || d.Body != q.Command || strings.Contains(d.Note, "automatically block") {
			t.Errorf("%s: %+v", golden, d)
		}
		keys[golden] = d.Key
	}
	// The seconds are no part of the key: a reply to the card of a look ago is still for this prompt
	if keys["claude-permission-countdown"] != keys["claude-permission-countdown-last"] || keys["claude-permission-countdown"] == keys["claude-permission-countdown-stopped"] {
		t.Errorf("keys: %v", keys)
	}
}

// A reply to the card of a second ago answers the counting prompt; a prompt that only counted on took no key.
func TestDialogReplyCountdown(t *testing.T) {
	q := readDir()
	q.Command, q.Always = "rm -rf /tmp/ap13/work", ""
	for stays, want := range map[bool]string{false: serve.ReplySent, true: serve.ReplyOpen} {
		p := newPromptPane(t, "claude-permission-countdown", q)
		p.stays = stays
		req := replyTo(p.shown(t), 2)
		p.screen = strings.Replace(p.screen, "in 1:47,", "in 1:46,", 1)
		p.onKey = func() { p.screen = strings.Replace(p.screen, "in 1:46,", "in 1:45,", 1) }
		if res, err := p.d.reply(req, testPhone, yes); err != nil || res.Result != want || !slices.Equal(p.keys, []string{"-t %9 -l 2"}) {
			t.Errorf("stays %v: %+v %v, keys %q", stays, res, err, p.keys)
		}
	}
}

// A reply that finds the prompt gone says that its countdown was over only when it was gone after its time and counting at
// the look before: not for one answered at the terminal before that, nor one a key stopped.
func TestDialogReplyCountedOut(t *testing.T) {
	q := readDir()
	q.Command, q.Always = "rm -rf /tmp/ap13/work", ""
	type unlooked func(*promptPane)
	closed := func(p *promptPane) { p.screen = "\n" }
	answered := func(p *promptPane) { p.screen, p.question = "\n", "" } // the hook cleared its question too
	stopped := func(p *promptPane) {
		p.screen = strings.Replace(p.screen, " ⚠ Claude Code will automatically block", " Claude Code would block", 1)
	}
	for _, tt := range []struct {
		name  string
		steps []any // a wait, a change of the screen followed by a look, or (unlooked) by none
		want  bool
	}{
		{"its time ran out", []any{108 * time.Second, closed}, true},
		{"found gone by the reply itself, long after", []any{600 * time.Second, unlooked(closed)}, true},
		{"gone a second before its time", []any{106 * time.Second, closed, 60 * time.Second}, false},
		{"answered at the terminal, a late tap", []any{closed, 200 * time.Second}, false},
		{"answered at the terminal and its question cleared, a late tap", []any{answered, 200 * time.Second}, false},
		{"stopped by a key, then answered", []any{100 * time.Second, stopped, 20 * time.Second, closed}, false},
		{"stopped by a key nobody saw, open after its time", []any{200 * time.Second, stopped, closed}, false},
	} {
		p := newPromptPane(t, "claude-permission-countdown", q)
		req := replyTo(p.shown(t), 2)
		for _, s := range tt.steps {
			switch s := s.(type) {
			case time.Duration:
				p.d.clk.Sleep(s)
			case unlooked:
				s(p)
			case func(*promptPane):
				s(p)
				if _, err := p.d.list(); err != nil {
					t.Fatal(err)
				}
			}
		}
		if res, err := p.d.reply(req, testPhone, yes); err != nil || res.Result != serve.ReplyGone || res.CountedOut != tt.want || len(p.keys) > 0 {
			t.Errorf("%s: %+v %v, keys %q", tt.name, res, err, p.keys)
		}
	}
}

// Home isn't shortened in a prompt with buttons: in a shell "~/x" in quotes is another path.
func TestDialogCardUnscrubbed(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	t.Setenv("HOME", "/private/tmp/claude-503")
	if d := p.shown(t); d.ReadOnly || d.Body != readDir().Command || !strings.Contains(d.Options[1].Label, "/private/tmp/claude-503/s/") {
		t.Errorf("card %+v", d)
	}
	p.command = "zsh"
	if d := p.shown(t); !d.ReadOnly || !strings.HasPrefix(d.Command, "cat ~/s/") || !strings.Contains(d.Options[1].Label, " ~/s/") {
		t.Errorf("read only: %+v", d)
	}
}

// A dialog without buttons shows what its screen says above the question.
func TestDialogContext(t *testing.T) {
	q := agent.QuestionDetail{Tool: agent.AskUserQuestion, Nonce: "n1", Event: "PreToolUse"}
	d := newPromptPane(t, "claude-ask-review", q).shown(t)
	if want := "Review your answers\n\n ● Which color should the theme use?\n   → Green\n ● Which extras do you want?\n   → Tests, Lint"; !d.ReadOnly || d.Body != want {
		t.Errorf("body %q", d.Body)
	}
}

// Claude draws a bar down the left of a command that takes more than one line.
func TestDialogCardLines(t *testing.T) {
	q := readDir()
	q.Command = "set -eu\nfor f in a b; do\n  mkdir -p \"four/$f\"\n  printf '%s\\n' \"x\" > \"four/$f/out.txt\"\ndone\n\nls four | wc -l\n"
	if d := newPromptPane(t, "claude-permission-lines", q).shown(t); d.ReadOnly || d.Cut || d.Body != strings.TrimSpace(q.Command) || d.Note == "" {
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
		}(), nil, false},
		{"a file too long for the pane", "claude-permission-write-long", agent.QuestionDetail{Tool: "Write", Nonce: "n1", Event: "PermissionRequest", File: "/p/long.txt"}, nil, true},
		{"no full command", "claude-permission-read-dir", readDir(), func(t *testing.T, p *promptPane) {
			dir, _ := agent.QuestionDetailDir()
			if err := agent.RemoveQuestionDetail(dir, "/tmp/s", "%9"); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"another prompt's question", "claude-permission-write", readDir(), nil, false},
		{"the other of two calls, which the screen's begins with", "claude-permission-rm", func() agent.QuestionDetail {
			q := readDir()
			q.Command = "rm -rf build/out"
			return q
		}(), nil, false},
		{"nothing recorded to tell it by", "claude-permission-read-dir", agent.QuestionDetail{Tool: "Bash", Nonce: "n1", Event: "PermissionRequest"}, nil, false},
		{"Claude gone, a shell in its place", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) { p.command = "zsh" }, false},
		{"Claude gone, the script that ran it still there", "claude-permission-read-dir", readDir(), func(t *testing.T, p *promptPane) {
			cmd := exec.Command("true")
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			p.command, p.stateCmd, p.statePID = "bash", "bash", strconv.Itoa(cmd.Process.Pid)
		}, false},
		{"Claude's pid not known", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) { p.statePID = "" }, false},
		{"no hook of Claude's yet", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) { p.stateCmd = "" }, false},
		{"an answer being amended in the terminal", "claude-permission-write", func() agent.QuestionDetail {
			return agent.QuestionDetail{Tool: "Write", Nonce: "n1", Event: "PermissionRequest", File: "/p/notes.txt", Cwd: "/p", OpenedAt: readDir().OpenedAt}
		}(), func(t *testing.T, p *promptPane) {
			if d := p.shown(t); d.ReadOnly {
				t.Fatalf("before: %+v", d)
			}
			p.screen = strings.Replace(ansi.Strip(p.screen), "1. Yes\n", "1. Yes, and tell Claude what to do next\n", 1)
		}, false},
		{"agy", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) { p.command, p.stateCmd = "agy", "agy" }, false},
		{"codex", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) { p.command, p.stateCmd = "codex", "codex" }, false},
		{"a record of an earlier prompt", "claude-permission-read-dir", readDir(), func(_ *testing.T, p *promptPane) {
			p.question = strings.Replace(p.question, `"n1"`, `"n2"`, 1)
		}, false},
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
			_, err := p.d.reply(replyTo(d, 1), testPhone, yes)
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
		{name: "another indent", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.screen = strings.Replace(p.screen, "Run shell command", "Run shell  command", 1)
		}, result: serve.ReplyChanged},
		{name: "Claude gone meanwhile", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) { p.command = "zsh" }, refused: "answer it in the terminal"},
		{name: "scrolled back", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) { p.inMode = 1 }, refused: "scrolled back", answer: "Yes"},
		{name: "a second view over it", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) { p.inMode = 2 }, refused: "scrolled back", answer: "Yes"},
		{name: "keys shared with other panes", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) { p.synced = true }, refused: "synchronize-panes", answer: "Yes"},
		{name: "the key not sent", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.fails = map[string]error{"send-keys": errors.New("boom")}
		}, refused: "nothing was sent: ", answer: "Yes"},
		{name: "the answer not noted on the pane", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.fails = map[string]error{"set-option": errors.New("boom")}
		}, refused: "nothing was sent: ", answer: "Yes"},
		{name: "the panes not read", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.fails = map[string]error{"list-panes": errors.New("boom")}
		}, refused: "nothing was sent: "},
		{name: "the screen not read", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.fails = map[string]error{"capture-pane": errors.New("boom")}
		}, refused: "nothing was sent: "},
		{name: "its pane just closed", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.fails = map[string]error{"display-message": &tmux.Error{Stderr: "can't find pane: %9", Err: errors.New("exit status 1")}}
		}, result: serve.ReplyGone},
		{name: "the next one looks the same", option: 1, edit: func(t *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.stays = true
			p.onKey = func() {
				q := readDir()
				q.Nonce = "n2"
				p.ask(t, q)
			}
		}, result: serve.ReplySent, keys: 1, answer: "Yes"},
		{name: "in the session's second pane", option: 1, edit: func(_ *testing.T, p *promptPane, _ *serve.DialogReply) {
			p.other = strings.Replace(p.screen, "outside/a.txt", "outside/b.txt", 1)
		}, result: serve.ReplySent, keys: 1, answer: "Yes"},
		{name: "another session", option: 1, edit: func(_ *testing.T, _ *promptPane, r *serve.DialogReply) { r.Session = "x" }, result: serve.ReplyGone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPromptPane(t, "claude-permission-read-dir", readDir())
			req := replyTo(p.shown(t), tt.option)
			req.Confirmed = tt.confirmed
			if tt.edit != nil {
				tt.edit(t, p, &req)
			}
			res, err := p.d.reply(req, testPhone, yes)
			if res.Result != tt.result || (err != nil) != (tt.refused != "") || err != nil && !strings.Contains(err.Error(), tt.refused) {
				t.Errorf("result %q, %v", res.Result, err)
			}
			if len(p.keys) > 0 && !strings.HasPrefix(p.keys[0], "-t %9 -l ") {
				t.Errorf("key to another pane: %q", p.keys)
			}
			if len(p.keys) != tt.keys || (p.answered != "") != (tt.keys > 0) {
				t.Errorf("keys %q, want %d; answered %q", p.keys, tt.keys, p.answered)
			}
			if _, refused := errors.AsType[serve.Refused](err); err != nil && !refused {
				t.Errorf("%v isn't a refusal: the page would say it may have been sent", err)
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
	if res, err := p.d.reply(req, testPhone, yes); err != nil || res.Result != serve.ReplyOpen {
		t.Fatalf("first: %+v %v", res, err)
	}
	if d := p.shown(t); !d.ReadOnly || !d.Answered {
		t.Errorf("card after the answer: %+v", d)
	}
	p.d = newDialogs(p.d.c, p.log) // another dev serve, or this one after a restart
	if _, err := p.d.reply(req, testPhone, yes); err == nil || len(p.keys) != 1 {
		t.Errorf("second: %v, keys %q", err, p.keys)
	}
}

func TestDialogReplyTwoServers(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	p.stays = true
	req := replyTo(p.shown(t), 1)
	var wg sync.WaitGroup
	for range 8 {
		d := newDialogs(p.d.c, p.log)
		d.clk.Sleep = func(time.Duration) { time.Sleep(time.Millisecond) }
		d.clk.Now = func() func() time.Time {
			now := time.Unix(1796800000, 0)
			return func() time.Time { now = now.Add(time.Second); return now }
		}()
		wg.Go(func() { _, _ = d.reply(req, testPhone, yes) })
	}
	wg.Wait()
	if len(p.keys) != 1 || len(p.logged(t)) != 8 {
		t.Errorf("keys %q, %d lines", p.keys, len(p.logged(t)))
	}
}

// The key went out, but the pane can't be read after it: no "nothing was sent", and no second key.
func TestDialogReplyUnread(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	req := replyTo(p.shown(t), 1)
	p.stays = true
	p.onKey = func() { p.fails = map[string]error{"capture-pane": errors.New("boom")} }
	_, err := p.d.reply(req, testPhone, yes)
	if _, refused := errors.AsType[serve.Refused](err); err == nil || refused {
		t.Errorf("reply: %v", err)
	}
	if log := p.logged(t); log[0]["result"] != serve.ReplySent || log[0]["error"] == nil {
		t.Errorf("log %v", log)
	}
	p.fails = nil
	if _, err := p.d.reply(req, testPhone, yes); err == nil || len(p.keys) != 1 {
		t.Errorf("second: %v, keys %q", err, p.keys)
	}
}

func TestDialogReplyWithoutLog(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	p.d.log = filepath.Join(t.TempDir(), "none", "answers.log")
	_, err := p.d.reply(replyTo(p.shown(t), 1), testPhone, yes)
	if _, refused := errors.AsType[serve.Refused](err); !refused || len(p.keys) > 0 {
		t.Errorf("reply: %v, keys %q", err, p.keys)
	}
}

// With two options that last dev can't tell which of them the hook's destination is for.
func TestSetKeepsTwoLasting(t *testing.T) {
	opts := make([]serve.LiveDialogOption, 2)
	setKeeps(opts, []herd.PermissionOption{{Permanent: true}, {Permanent: true}}, agent.AlwaysProject)
	if opts[0].Keeps+opts[1].Keeps != "" || !opts[0].Permanent || !opts[1].Permanent {
		t.Errorf("options %+v", opts)
	}
}

// The prompt changes after it was read: no key goes to what is there now.
func TestDialogReplyChangedSince(t *testing.T) {
	amend, next := agyGolden(t, "agy-1.6-amend-tab"), func(s string) string { return strings.NewReplacer("echo two", "echo six", "a.txt", "b.txt").Replace(s) }
	panes := map[string]func(t *testing.T) *promptPane{
		"claude": func(t *testing.T) *promptPane { return newPromptPane(t, "claude-permission-read-dir", readDir()) },
		"agy": func(t *testing.T) *promptPane {
			screen := agyGolden(t, "agy-1.6-before-digit-1")
			return newAgyPromptPane(t, screen, agyQuestionFrom(screen))
		},
	}
	for name, edit := range map[string]func(p *promptPane){
		"amend opened":        func(p *promptPane) { p.screen = amend },
		"another prompt":      func(p *promptPane) { p.screen = next(p.screen) },
		"the same one, again": func(p *promptPane) { p.question = strings.Replace(p.question, `"nonce":"`, `"nonce":"x`, 1) },
		"scrolled back":       func(p *promptPane) { p.inMode = 1 },
		"keys shared":         func(p *promptPane) { p.synced = true },
		"answered":            func(p *promptPane) { p.answered = "n1" },
		"agent gone":          func(p *promptPane) { p.command = "zsh" },
	} {
		for agent, pane := range panes {
			for _, during := range []string{"the rights check", "the send"} {
				t.Run(agent+", "+name+" during "+during, func(t *testing.T) {
					p := pane(t)
					req := replyTo(p.shown(t), 1)
					may := yes
					if during == "the send" {
						p.onSend = func() { edit(p) }
					} else {
						may = func() bool { edit(p); return true }
					}
					before := p.answered
					if name == "answered" {
						before = "n1"
					}
					res, err := p.d.reply(req, testPhone, may)
					if err != nil || res.Result != serve.ReplyChanged || len(p.keys) != 0 || p.answered != before {
						t.Errorf("reply %+v %v, keys %q, answered %q", res, err, p.keys, p.answered)
					}
				})
			}
		}
	}
}

// The right taken away while the reply waited for another one: no key.
func TestDialogReplyRightGone(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	_, err := p.d.reply(replyTo(p.shown(t), 1), testPhone, func() bool { return false })
	if refused, ok := errors.AsType[serve.Refused](err); !ok || refused.Code != http.StatusForbidden || len(p.keys) > 0 || p.answered != "" {
		t.Errorf("reply: %v, keys %q", err, p.keys)
	}
	if log := p.logged(t); len(log) != 1 || log[0]["result"] != "refused" {
		t.Errorf("log %v", log)
	}
}

// One failed read doesn't cost an open prompt its record, and so its buttons.
func TestDialogListKeepsRecord(t *testing.T) {
	q := readDir()
	q.OpenedAt = time.Now().Add(-time.Hour).Unix()
	p := newPromptPane(t, "claude-permission-read-dir", q)
	dir, _ := agent.QuestionDetailDir()
	for _, failing := range []string{"display-message", "capture-pane"} {
		p.fails = map[string]error{failing: errors.New("boom")}
		if dlgs, err := p.d.list(); err == nil || len(dlgs) > 0 { // said, as nothing else was read
			t.Errorf("%s: %+v %v", failing, dlgs, err)
		}
		next := q
		next.Nonce = "n2" // its hook may have written since the panes were listed
		if err := agent.WriteQuestionDetail(dir, "/tmp/s", "%9", next); err != nil {
			t.Fatal(err)
		}
		if dlgs, _ := p.d.list(); len(dlgs) > 0 {
			t.Error("read after all")
		}
		if _, ok := agent.ReadQuestionDetail(dir, "/tmp/s", "%9"); !ok {
			t.Fatalf("%s: the record is gone", failing)
		}
	}
}

func TestRuns(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("off macOS a pid is only alive or not")
	}
	cmd := exec.Command("sleep", "60")
	tty, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = tty.Close() })
	pid, now := strconv.Itoa(cmd.Process.Pid), time.Now().Unix()
	if !runs(pid, now) || runs(pid, now-60) || runs("", now) || runs("0", now) || runs("-1", now) {
		t.Errorf("runs: %v, before it started %v", runs(pid, now), runs(pid, now-60))
	}
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); runs(pid, now); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 2*time.Second {
			t.Fatal("a suspended one runs")
		}
	}
}
