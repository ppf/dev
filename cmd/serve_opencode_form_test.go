package cmd

import (
	"strings"
	"testing"

	"github.com/ppf/dev/internal/serve"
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
	// Another content, another key
	p.forms = strings.Replace(p.forms, "Show code", "Show c0de", 1)
	if again := p.shown(t); again.Key == d.Key || again.Nonce != d.Nonce {
		t.Errorf("key %s after a change of the form, was %s", again.Key, d.Key)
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
	p := newFormPane(t, "["+strings.Replace(styleForm, "Which output style?", "Which\u202e style?", 1)+"]")
	if d := p.shown(t); !d.Unseen || d.Cut || d.Questions[0].Question != "Which[U+202E] style?" {
		t.Errorf("unseen=%v cut=%v question %q", d.Unseen, d.Cut, d.Questions[0].Question)
	}
	p.forms = "[" + strings.Replace(styleForm, "Show diff", strings.Repeat("x", maxOpenCodeNote+1), 1) + "]"
	if d := p.shown(t); !d.Cut || !d.ReadOnly || len(d.Questions[0].Options[0].Desc) > maxOpenCodeNote+len("…") {
		t.Errorf("cut=%v, description of %d bytes", d.Cut, len(d.Questions[0].Options[0].Desc))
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
