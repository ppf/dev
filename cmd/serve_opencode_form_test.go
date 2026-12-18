package cmd

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

const styleForm = `{"id":"frm_1","sessionID":"ses_kid","title":"Questions","metadata":{"kind":"question","tool":{"messageID":"msg_1","id":"call_q0"}},"fields":[
	{"key":"q0","title":"Style","description":"Which output style?","type":"string","options":[{"value":"Diff","label":"Diff","description":"Show diff"},{"value":"Code","label":"Code","description":"Show code"}],"custom":true},
	{"key":"q1","title":"Extras","description":"Pick extra rows","type":"multiselect","options":[{"value":"Usage","label":"Usage","description":"Add usage"}],"custom":true}]}`

// newFormPane is an OpenCode worker waiting on forms, a JSON list on its server, with no permission request.
func newFormPane(t *testing.T, forms string) *openCodePane {
	t.Helper()
	p := newOpenCodePane(t, "", "")
	p.ask, p.form, p.forms = "", "ses_kid frm_1", forms
	return p
}

// The card has the form's questions and options, and no buttons: it is answered in the terminal.
func TestOpenCodeFormCard(t *testing.T) {
	p := newFormPane(t, "["+styleForm+"]")
	d := p.shown(t)
	if d.Agent != "OpenCode" || d.Tool != "question" || d.Nonce != "frm_1" || d.Key == "" || d.Title != "Which output style? +1" || d.GotoCmd != "dev goto w" {
		t.Errorf("card = %+v", d)
	}
	if !d.ReadOnly || d.Cut || d.Unseen || d.Answered || len(d.Options) != 0 {
		t.Errorf("card read_only=%v cut=%v unseen=%v answered=%v options=%v", d.ReadOnly, d.Cut, d.Unseen, d.Answered, d.Options)
	}
	want := []serve.LiveQuestion{
		{Question: "Which output style?", Header: "Style", Options: []serve.LiveQuestionOption{{Label: "Diff", Desc: "Show diff"}, {Label: "Code", Desc: "Show code"}}},
		{Question: "Pick extra rows", Header: "Extras", Multi: true, Options: []serve.LiveQuestionOption{{Label: "Usage", Desc: "Add usage"}}},
	}
	if len(d.Questions) != 2 || d.Questions[0].Question != want[0].Question || d.Questions[0].Header != "Style" || d.Questions[0].Multi ||
		len(d.Questions[0].Options) != 2 || d.Questions[0].Options[1] != want[0].Options[1] ||
		!d.Questions[1].Multi || d.Questions[1].Options[0] != want[1].Options[0] {
		t.Errorf("questions = %+v, want %+v", d.Questions, want)
	}
	// Another content, another key: what the card doesn't show too
	for _, change := range [][2]string{{"Show code", "Show c0de"}, {`"value":"Code"`, `"value":"C0de"`}, {`"custom":true`, `"custom":false`}} {
		p.forms = strings.Replace("["+styleForm+"]", change[0], change[1], 1)
		if again := p.shown(t); again.Key == d.Key || again.Nonce != d.Nonce {
			t.Errorf("%s: key %s after a change of the form, was %s", change[1], again.Key, d.Key)
		}
	}
}

// Only a trusted OpenCode pane's form is read, and a permission request the pane waits on comes before it.
func TestOpenCodeFormPane(t *testing.T) {
	for _, tc := range [][2]string{{"zsh", "opencode"}, {"claude", "claude"}, {"opencode", "claude"}, {"opencode", ""}} {
		p := newFormPane(t, "["+styleForm+"]")
		p.command, p.stateCmd = tc[0], tc[1]
		if list, err := p.d.list(); err != nil || len(list) != 0 {
			t.Errorf("dialogs of a pane running %q, its state by %q = %+v, %v", tc[0], tc[1], list, err)
		}
	}
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "ls"}))
	p.form, p.forms = "ses_kid frm_1", "["+styleForm+"]"
	if d := p.shown(t); d.Tool != "shell" || len(d.Questions) != 0 {
		t.Errorf("card of a pane with a request and a form = %+v", d)
	}
}

// A form answered or cancelled meanwhile has no card, whatever the pane still says.
func TestOpenCodeFormGone(t *testing.T) {
	p := newFormPane(t, "")
	if list, err := p.d.list(); err != nil || len(list) != 0 {
		t.Errorf("dialogs = %+v, %v", list, err)
	}
	p.forms = strings.Replace("["+styleForm+"]", "frm_1", "frm_2", 1)
	if list, err := p.d.list(); err != nil || len(list) != 0 {
		t.Errorf("dialogs for another form = %+v, %v", list, err)
	}
}

// Characters a reader can't see are written out, and a text over the card's size is cut and said to be.
func TestOpenCodeFormUnseenAndCut(t *testing.T) {
	p := newFormPane(t, "["+strings.Replace(styleForm, "Which output style?", "Which\u202e\u00a0style?", 1)+"]")
	if d := p.shown(t); !d.Unseen || d.Cut || d.Questions[0].Question != "Which[U+202E][U+00A0]style?" {
		t.Errorf("unseen=%v cut=%v question %q", d.Unseen, d.Cut, d.Questions[0].Question)
	}
	p.forms = "[" + strings.Replace(styleForm, "Show diff", strings.Repeat("x", maxOpenCodeNote+1), 1) + "]"
	if d := p.shown(t); !d.Cut || !d.ReadOnly || len(d.Questions[0].Options[0].Desc) > maxOpenCodeNote+len("…") {
		t.Errorf("cut=%v, description of %d bytes", d.Cut, len(d.Questions[0].Options[0].Desc))
	}
	// Over the card's size as a whole, each text within its own
	p.forms = "[" + strings.Replace(styleForm, `"title":"Questions"`, `"title":"`+strings.Repeat("x", maxOpenCodeBody)+`"`, 1) + "]"
	if d := p.shown(t); !d.Cut {
		t.Error("a form over the card's size isn't cut")
	}
}

// A page that answers the card all the same sends nothing to the worker's server.
func TestOpenCodeFormNoReply(t *testing.T) {
	p := newFormPane(t, "["+styleForm+"]")
	res, err := p.d.reply(replyTo(p.shown(t), 1), testPhone, yes)
	if err == nil || len(p.replies) != 0 || p.answered != "" {
		t.Errorf("reply = %+v, %v; sent %q, answered %q", res, err, p.replies, p.answered)
	}
}

// The pane names the form or the permission request it waits on, never both, and neither once answered or ended.
func TestOpenCodeFormPaneOptions(t *testing.T) {
	setupRulesEnv(t)
	var got []string
	tooBig := false
	fx := &openCodeEffects{pane: "%9", session: "ses_root", c: tmux.NewFake(func(args []string) (string, error) {
		if tooBig && args[0] == "set-option" && slices.Contains(args, agent.OptQuestion) && strings.Contains(args[len(args)-1], "Show code") {
			return "", errors.New("command too long")
		}
		if args[0] == "set-option" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "@opencode_") || a == agent.OptQuestion }) {
			got = append(got, strings.Join(args, " "))
		}
		if args[0] == "display-message" && args[len(args)-1] == "#{pane_current_command}" {
			return "opencode\n", nil
		}
		return "", nil
	})}
	form := opencode.Form{ID: "frm_1", SessionID: "ses_kid", Fields: []opencode.FormField{
		{Title: "Style", Description: "Which output style?", Type: "string", Options: []opencode.FormOption{{Label: "Diff"}, {Label: "Code", Description: "Show code"}}},
		{Description: "Pick extra rows", Type: "multiselect"}}}
	q := formQuestion(form)
	if q.Ask() != "Which output style? (Diff / Code) +1 more" || q.Questions[0].Header != "Style" || q.Questions[0].Options[1].Description != "Show code" || !q.Questions[1].MultiSelect {
		t.Errorf("question = %+v", q)
	}
	// Their errors are of telling the boss, which this tmux has none of
	_ = fx.AskedForm(form)
	_ = fx.Asked(opencode.Permission{ID: "per_1", SessionID: "ses_kid", Action: "shell"})
	_ = fx.Answered()
	_ = fx.Finished("done")
	want := []string{
		"set-option -p -t %9 @opencode_form ses_kid frm_1 ; set-option -pu -t %9 @opencode_ask",
		"set-option -p -t %9 @opencode_ask ses_kid per_1 ; set-option -pu -t %9 @opencode_form",
		"set-option -pu -t %9 @agent_question ; set-option -pu -t %9 @opencode_ask ; set-option -pu -t %9 @opencode_form",
		"set-option -pu -t %9 @opencode_ask ; set-option -pu -t %9 @opencode_form",
	}
	asked := slices.DeleteFunc(slices.Clone(got), func(c string) bool { return !strings.Contains(c, "@opencode_") })
	if !slices.Equal(asked, want) {
		t.Errorf("pane options:\n%s\nwant:\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
	// A form over what tmux takes in a command: the pane still waits on it, with its first question alone
	got, tooBig = nil, true
	if err := fx.AskedForm(form); err == nil || !strings.Contains(err.Error(), "command too long") {
		t.Errorf("err = %v, want tmux's", err)
	}
	if len(got) != 2 || !strings.HasSuffix(got[0], `{"tool":"question","questions":[{"question":"Which output style?","header":"Style","options":null,"multiSelect":false}]}`) || got[1] != want[0] {
		t.Errorf("pane options of a big form:\n%s", strings.Join(got, "\n"))
	}
}
