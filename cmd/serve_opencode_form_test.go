package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/pageask"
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

// The card has the form's questions and options, and takes an answer.
func TestOpenCodeFormCard(t *testing.T) {
	p := newFormPane(t, "["+styleForm+"]")
	d := p.shown(t)
	if d.Agent != "OpenCode" || d.Tool != "question" || d.Nonce != "frm_1" || d.Key == "" || d.Title != "Which output style? +1" || d.GotoCmd != "dev goto w" {
		t.Errorf("card = %+v", d)
	}
	if d.ReadOnly || d.Cut || d.Unseen || d.Answered || len(d.Options) != 0 {
		t.Errorf("card read_only=%v cut=%v unseen=%v answered=%v options=%v", d.ReadOnly, d.Cut, d.Unseen, d.Answered, d.Options)
	}
	want := []serve.LiveQuestion{
		{Question: "Which output style?", Header: "Style", Options: []serve.LiveQuestionOption{{Label: "Diff", Desc: "Show diff"}, {Label: "Code", Desc: "Show code"}}},
		{Question: "Pick extra rows", Header: "Extras", Multi: true, Options: []serve.LiveQuestionOption{{Label: "Usage", Desc: "Add usage"}}},
	}
	if len(d.Questions) != 2 || d.Questions[0].Question != want[0].Question || d.Questions[0].Header != "Style" || d.Questions[0].Multi || d.Questions[0].NoText ||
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
	p.forms = strings.Replace("["+styleForm+"]", `"custom":true`, `"custom":false`, 1)
	if d := p.shown(t); d.ReadOnly || !d.Questions[0].NoText || d.Questions[1].NoText {
		t.Errorf("a question of options only: read_only=%v, questions %+v", d.ReadOnly, d.Questions)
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

// Whole or no buttons: a form with anything dev doesn't show or know is read-only, and takes no answer.
func TestOpenCodeFormNotWhole(t *testing.T) {
	for name, change := range map[string][2]string{
		"a field dev doesn't know":     {`"custom":true}`, `"custom":true,"secret":"x"}`},
		"a form key dev doesn't know":  {`"title":"Questions"`, `"title":"Questions","footer":"x"`},
		"another kind of form":         {`"kind":"question"`, `"kind":"login"`},
		"another type of field":        {`"type":"string"`, `"type":"password"`},
		"a value that isn't its label": {`"value":"Code"`, `"value":"rm -rf"`},
		"two options of one value":     {`"value":"Code","label":"Code"`, `"value":"Diff","label":"Diff"`},
		"an option without a label":    {`"value":"Code","label":"Code"`, `"value":"","label":""`},
		"a question without its text":  {`"description":"Which output style?"`, `"description":""`},
		"a question of spaces":         {`"description":"Which output style?"`, `"description":"  "`},
		"a label of spaces":            {`"value":"Code","label":"Code"`, `"value":"  ","label":"  "`},
		"two labels that look alike":   {`"value":"Code","label":"Code"`, `"value":"Diff ","label":"Diff "`},
		"two labels shown alike": {`{"value":"Diff","label":"Diff","description":"Show diff"},{"value":"Code","label":"Code","description":"Show code"}`,
			`{"value":"Diff[U+200B]","label":"Diff[U+200B]","description":"Show diff"},{"value":"Diff\u200b","label":"Diff\u200b","description":"Show code"}`},
		"two questions shown alike": {`"title":"Extras","description":"Pick extra rows"`, `"title":"Style ","description":"Which  output style?"`},
		"two questions that read alike": {styleForm[strings.Index(styleForm, `{"key":"q0"`):], `{"key":"q0","title":"Prod","description":"db: Restart?","type":"string","custom":true},
			{"key":"q1","title":"Prod: db","description":"Restart?","type":"string","custom":true}]}`},
		"two labels an emoji's selector apart": {`{"value":"Diff","label":"Diff","description":"Show diff"},{"value":"Code","label":"Code","description":"Show code"}`,
			`{"value":"❤","label":"❤","description":"Show diff"},{"value":"❤\ufe0f","label":"❤\ufe0f","description":"Show code"}`},
		"two labels an accent's form apart": {`{"value":"Diff","label":"Diff","description":"Show diff"},{"value":"Code","label":"Code","description":"Show code"}`,
			`{"value":"Caf\u00e9","label":"Caf\u00e9","description":"Show diff"},{"value":"Cafe\u0301","label":"Cafe\u0301","description":"Show code"}`},
		"two questions an accent's form apart": {styleForm[strings.Index(styleForm, `{"key":"q0"`):], `{"key":"q0","title":"Caf\u00e9","description":"Re\u0301start?","type":"string","custom":true},
			{"key":"q1","title":"Cafe\u0301","description":"R\u00e9start?","type":"string","custom":true}]}`},
		"two questions a header's space apart": {styleForm[strings.Index(styleForm, `{"key":"q0"`):], `{"key":"q0","title":"Prod ","description":"Restart?","type":"string","custom":true},
			{"key":"q1","title":"","description":"Prod : Restart?","type":"string","custom":true}]}`},
		"a title over the card's own":   {`"title":"Questions"`, `"title":"` + strings.Repeat("x", maxOpenCodeNote+1) + `"`},
		"two fields of one key":         {`"key":"q1"`, `"key":"q0"`},
		"a field without a key":         {`"key":"q1"`, `"key":""`},
		"an ID no reply is routed by":   {`"id":"frm_1"`, `"id":"form_1"`},
		"over the card's size":          {`"title":"Questions"`, `"title":"` + strings.Repeat("x", maxOpenCodeBody) + `"`},
		"a text over the card's own":    {"Show diff", strings.Repeat("x", maxOpenCodeNote+1)},
		"neither options nor own words": {`"options":[{"value":"Usage","label":"Usage","description":"Add usage"}],"custom":true`, `"options":[],"custom":false`},
		"more after the form":           {`"custom":true}]}`, `"custom":true}]} {}`},
	} {
		form := strings.Replace(styleForm, change[0], change[1], 1)
		if form == styleForm {
			t.Fatalf("%s: nothing changed", name)
		}
		p := newFormPane(t, "["+form+"]")
		if strings.Contains(form, "form_1") {
			p.form = "ses_kid form_1"
		}
		// What tells the boss that the page answers it goes by the form alone
		var f opencode.Form
		if json.Unmarshal([]byte(form), &f) == nil && formWhole(f) {
			t.Errorf("%s: taken for whole", name)
		}
		list, err := p.d.list()
		if name == "more after the form" { // no JSON list any more: no card at all
			if err == nil || len(list) != 0 {
				t.Errorf("%s: %+v, %v", name, list, err)
			}
			continue
		}
		if err != nil || len(list) != 1 || !list[0].ReadOnly || !list[0].Cut {
			t.Errorf("%s: dialogs = %+v, %v", name, list, err)
			continue
		}
		if !strings.HasPrefix(list[0].Nonce, formPrefix) { // its reply would go to Claude's questions
			continue
		}
		req := serve.QuestionReply{Session: "w", Nonce: list[0].Nonce, Key: list[0].Key, Picks: []pageask.Pick{{Options: []int{0}}, {Options: []int{0}}}}
		if res, err := routeQuestionReply(p.d, nil)(req, testPhone, yes); (err == nil && res.Result != pageask.Gone) || len(p.replies) != 0 || p.formAnswered != "" {
			t.Errorf("%s: reply = %+v, %v; sent %q, answered %q", name, res, err, p.replies, p.formAnswered)
		}
	}
}

// A label is compared as it looks, but its value goes to the server as the server has it.
func TestOpenCodeFormValueAsIs(t *testing.T) {
	var f opencode.Form
	if err := json.Unmarshal([]byte(strings.Replace(styleForm, `"value":"Code","label":"Code"`, `"value":"Cafe\u0301 ","label":"Cafe\u0301 "`, 1)), &f); err != nil {
		t.Fatal(err)
	}
	answer, err := formAnswer(f, []pageask.Pick{{Options: []int{1}}, {Options: []int{0}}})
	if !formWhole(f) || err != nil || answer["q0"] != "Cafe\u0301 " {
		t.Errorf("whole=%v, answer %q, %v", formWhole(f), answer, err)
	}
}

func formReply(d serve.LiveDialog, picks ...pageask.Pick) serve.QuestionReply {
	return serve.QuestionReply{Session: d.Session, Nonce: d.Nonce, Key: d.Key, Picks: picks}
}

// One choice, many and own words reach the worker's server once, by the options' values; a second answer sends nothing.
func TestOpenCodeFormReply(t *testing.T) {
	p := newFormPane(t, "["+styleForm+"]")
	d := p.shown(t)
	reply := routeQuestionReply(p.d, nil)
	res, err := reply(formReply(d, pageask.Pick{Options: []int{1}}, pageask.Pick{Options: []int{0}, Text: " my own "}), testPhone, yes)
	want := `/api/session/ses_kid/form/frm_1/reply {"answer":{"q0":"Code","q1":["Usage","my own"]}}`
	if err != nil || res.Result != pageask.Sent || !slices.Equal(p.replies, []string{want}) || p.formAnswered != "frm_1" {
		t.Fatalf("reply = %+v, %v; sent %q, answered %q", res, err, p.replies, p.formAnswered)
	}
	// The same card again: the form is gone from the server
	if res, err := reply(formReply(d, pageask.Pick{Options: []int{0}}, pageask.Pick{Options: []int{0}}), testPhone, yes); err != nil || res.Result != pageask.Gone || len(p.replies) != 1 {
		t.Errorf("a second reply = %+v, %v; sent %q", res, err, p.replies)
	}
	// The server still has it (the answer on its way, or from another dev serve): the pane's mark stops a second one
	p.forms = "[" + styleForm + "]"
	if d := p.shown(t); !d.Answered || !d.ReadOnly {
		t.Errorf("an answered form's card: %+v", d)
	}
	if res, err := reply(formReply(d, pageask.Pick{Options: []int{0}}, pageask.Pick{Options: []int{0}}), testPhone, yes); err != nil || res.Result != pageask.Taken || len(p.replies) != 1 {
		t.Errorf("a reply to a marked form = %+v, %v; sent %q", res, err, p.replies)
	}
	// Own words alone for one choice, nothing but options for many
	p = newFormPane(t, "["+styleForm+"]")
	res, err = routeQuestionReply(p.d, nil)(formReply(p.shown(t), pageask.Pick{Text: "Both"}, pageask.Pick{Options: []int{0}}), testPhone, yes)
	if want := `/api/session/ses_kid/form/frm_1/reply {"answer":{"q0":"Both","q1":["Usage"]}}`; err != nil || res.Result != pageask.Sent || !slices.Equal(p.replies, []string{want}) {
		t.Errorf("reply = %+v, %v; sent %q", res, err, p.replies)
	}
	logged, err := os.ReadFile(p.log)
	if err != nil || strings.Count(string(logged), "\n") != 1 || !strings.Contains(string(logged), `"tool":"question","call":"frm_1"`) || !strings.Contains(string(logged), `"result":"sent"`) ||
		strings.Contains(string(logged), "Both") || strings.Contains(string(logged), "Usage") {
		t.Errorf("log = %s, %v", logged, err)
	}
}

// dev checks the answer against the form, as the server takes anything: a wrong one sends nothing and leaves no mark.
func TestOpenCodeFormReplyRefused(t *testing.T) {
	noText := strings.Replace(styleForm, `"custom":true`, `"custom":false`, 1)
	one, many := pageask.Pick{Options: []int{0}}, pageask.Pick{Options: []int{0}}
	for name, tc := range map[string]struct {
		form  string
		picks []pageask.Pick
	}{
		"an answer too few":              {styleForm, []pageask.Pick{one}},
		"an answer too many":             {styleForm, []pageask.Pick{one, many, one}},
		"no such option":                 {styleForm, []pageask.Pick{{Options: []int{2}}, many}},
		"a negative option":              {styleForm, []pageask.Pick{{Options: []int{-1}}, many}},
		"an option twice":                {styleForm, []pageask.Pick{one, {Options: []int{0, 0}}}},
		"two options for one choice":     {styleForm, []pageask.Pick{{Options: []int{0, 1}}, many}},
		"an option and words for one":    {styleForm, []pageask.Pick{{Options: []int{0}, Text: "x"}, many}},
		"a question left out":            {styleForm, []pageask.Pick{one, {Text: "  "}}},
		"own words where none are taken": {noText, []pageask.Pick{{Text: "x"}, many}},
	} {
		p := newFormPane(t, "["+tc.form+"]")
		res, err := routeQuestionReply(p.d, nil)(formReply(p.shown(t), tc.picks...), testPhone, yes)
		var refused serve.Refused
		if !errors.As(err, &refused) || refused.Code != http.StatusBadRequest || res.Result != "" || len(p.replies) != 0 || p.formAnswered != "" {
			t.Errorf("%s: reply = %+v, %v; sent %q, answered %q", name, res, err, p.replies, p.formAnswered)
		}
	}
}

// Another form by now, no right any more, a hand-over, the switch off: nothing is sent.
func TestOpenCodeFormReplyNotSent(t *testing.T) {
	picks := []pageask.Pick{{Options: []int{0}}, {Options: []int{0}}}
	p := newFormPane(t, "["+styleForm+"]")
	d := p.shown(t)
	reply := routeQuestionReply(p.d, nil)
	p.forms = strings.Replace(p.forms, "Show diff", "Delete all", 1)
	if res, err := reply(formReply(d, picks...), testPhone, yes); err != nil || res.Result != pageask.Changed {
		t.Errorf("a changed form = %+v, %v", res, err)
	}
	d = p.shown(t)
	if res, err := reply(serve.QuestionReply{Session: "other", Nonce: d.Nonce, Key: d.Key, Picks: picks}, testPhone, yes); err != nil || res.Result != pageask.Gone {
		t.Errorf("another session = %+v, %v", res, err)
	}
	var refused serve.Refused
	if _, err := reply(formReply(d, picks...), testPhone, func() bool { return false }); !errors.As(err, &refused) || refused.Code != http.StatusForbidden {
		t.Errorf("without the right: %v", err)
	}
	if _, err := reply(serve.QuestionReply{Session: "w", Nonce: d.Nonce, Key: d.Key, Terminal: true}, testPhone, yes); !errors.As(err, &refused) || refused.Code != http.StatusBadRequest {
		t.Errorf("a hand-over: %v", err)
	}
	if err := pageask.Switch(filepath.Dir(p.log), false); err != nil {
		t.Fatal(err)
	}
	if off := p.shown(t); !off.ReadOnly || off.Cut {
		t.Errorf("with the questions switched off: %+v", off)
	}
	if _, err := reply(formReply(d, picks...), testPhone, yes); !errors.As(err, &refused) || refused.Code != http.StatusConflict {
		t.Errorf("switched off: %v", err)
	}
	if len(p.replies) != 0 || p.formAnswered != "" {
		t.Errorf("sent %q, answered %q", p.replies, p.formAnswered)
	}
	logged, _ := os.ReadFile(p.log)
	if n := strings.Count(string(logged), "\n"); n != 5 || strings.Contains(string(logged), "Delete all") {
		t.Errorf("%d log lines: %s", n, logged)
	}
}

// The server's refusal sends nothing and clears the mark; an answer that may have arrived keeps it, and the page is
// told it doesn't know; a form settled meanwhile is gone.
func TestOpenCodeFormReplyServer(t *testing.T) {
	picks := []pageask.Pick{{Options: []int{0}}, {Options: []int{0}}}
	p := newFormPane(t, "["+styleForm+"]")
	p.status = http.StatusBadRequest
	res, err := routeQuestionReply(p.d, nil)(formReply(p.shown(t), picks...), testPhone, yes)
	var refused serve.Refused
	if !errors.As(err, &refused) || refused.Code != http.StatusConflict || res.Result != "" || p.formAnswered != "" || len(p.replies) != 1 {
		t.Errorf("refused by the server: %+v, %v; answered %q", res, err, p.formAnswered)
	}
	p.status = http.StatusBadGateway
	if res, err := routeQuestionReply(p.d, nil)(formReply(p.shown(t), picks...), testPhone, yes); err == nil || res.Result != pageask.Unknown || p.formAnswered != "frm_1" {
		t.Errorf("maybe sent: %+v, %v; answered %q", res, err, p.formAnswered)
	}
	// Answered in the terminal between the read and the answer: gone, and no mark left
	p = newFormPane(t, "["+styleForm+"]")
	p.settled = true
	if res, err := routeQuestionReply(p.d, nil)(formReply(p.shown(t), picks...), testPhone, yes); err != nil || res.Result != pageask.Gone || p.formAnswered != "" || len(p.replies) != 1 {
		t.Errorf("settled meanwhile: %+v, %v; answered %q", res, err, p.formAnswered)
	}
	// A connection that broke after the answer went out: it may have arrived
	p = newFormPane(t, "["+styleForm+"]")
	p.drop = true
	if res, err := routeQuestionReply(p.d, nil)(formReply(p.shown(t), picks...), testPhone, yes); err == nil || res.Result != pageask.Unknown || p.formAnswered != "frm_1" {
		t.Errorf("a broken connection: %+v, %v; answered %q", res, err, p.formAnswered)
	}
	// Without the mark nothing goes out
	p = newFormPane(t, "["+styleForm+"]")
	p.noMark = true
	if res, err := routeQuestionReply(p.d, nil)(formReply(p.shown(t), picks...), testPhone, yes); !errors.As(err, &refused) || refused.Code != http.StatusConflict || res.Result != "" || len(p.replies) != 0 {
		t.Errorf("a pane that takes no mark: %+v, %v; sent %q", res, err, p.replies)
	}
	p = newFormPane(t, "["+styleForm+"]")
	p.status = http.StatusConflict
	if res, err := routeQuestionReply(p.d, nil)(formReply(p.shown(t), picks...), testPhone, yes); err == nil || res.Result != "" {
		t.Errorf("a conflict that names no settled form: %+v, %v", res, err)
	}
}

// A permission request shown meanwhile, and its answer, leave the mark of a form whose answer may have arrived: no second
// one goes out. The request's own mark outlives a form's answer as well.
func TestOpenCodeFormMarkOutlivesPermission(t *testing.T) {
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": openCodeLong}))
	request := p.ask
	p.ask, p.form, p.forms, p.drop = "", "ses_kid frm_1", "["+styleForm+"]", true
	picks := []pageask.Pick{{Options: []int{0}}, {Options: []int{0}}}
	reply := routeQuestionReply(p.d, nil)
	if res, err := reply(formReply(p.shown(t), picks...), testPhone, yes); err == nil || res.Result != pageask.Unknown {
		t.Fatalf("a broken connection: %+v, %v", res, err)
	}
	p.drop, p.ask, p.form = false, request, ""
	if res, err := p.d.reply(replyTo(p.shown(t), 1), testPhone, yes); err != nil || res.Result != serve.ReplySent || len(p.replies) != 2 {
		t.Fatalf("the permission = %+v, %v; sent %q", res, err, p.replies)
	}
	p.ask, p.form = "", "ses_kid frm_1"
	d := p.shown(t)
	if !d.Answered || !d.ReadOnly {
		t.Errorf("the form's card after the permission: answered=%v read_only=%v", d.Answered, d.ReadOnly)
	}
	if res, err := reply(formReply(d, picks...), testPhone, yes); err != nil || res.Result != pageask.Taken || len(p.replies) != 2 {
		t.Errorf("a second reply = %+v, %v; sent %q", res, err, p.replies)
	}
	p.forms = strings.Replace(p.forms, "frm_1", "frm_2", 1)
	p.form = "ses_kid frm_2"
	if res, err := reply(formReply(p.shown(t), picks...), testPhone, yes); err != nil || res.Result != pageask.Sent {
		t.Errorf("the next form = %+v, %v", res, err)
	}
	if p.answered != "per_1" || p.formAnswered != "frm_2" {
		t.Errorf("marks: permission %q, form %q", p.answered, p.formAnswered)
	}
}

// A form's own title is on its card, unless it is the one the question tool gives every form.
func TestOpenCodeFormTitle(t *testing.T) {
	for title, want := range map[string]string{"Questions": "", "Production": "Production", "Prod\u202e": "Prod[U+202E]", "": ""} {
		p := newFormPane(t, "["+strings.Replace(styleForm, `"title":"Questions"`, `"title":"`+title+`"`, 1)+"]")
		if d := p.shown(t); d.Head != want || d.ReadOnly || d.Unseen != strings.Contains(want, "[") {
			t.Errorf("title %q: head %q, read_only=%v, unseen=%v", title, d.Head, d.ReadOnly, d.Unseen)
		}
	}
}

// An emoji's selector off its emoji is written out, so two labels that differ by it alone are told apart.
func TestOpenCodeFormStraySelector(t *testing.T) {
	for _, stray := range []string{"\ufe0fTak", "Tak\ufe0f", "T\ufe0fak"} {
		form := strings.NewReplacer(`"value":"Diff","label":"Diff"`, `"value":"Tak","label":"Tak"`, `"value":"Code","label":"Code"`, `"value":"`+stray+`","label":"`+stray+`"`).Replace(styleForm)
		d := newFormPane(t, "["+form+"]").shown(t)
		if got, want := d.Questions[0].Options[1].Label, strings.Replace(stray, "\ufe0f", "[U+FE0F]", 1); got != want || !d.Unseen || d.Questions[0].Options[0].Label != "Tak" {
			t.Errorf("label %q shown as %q, want %q; unseen=%v", stray, got, want, d.Unseen)
		}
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
}

// A page that answers the card as a permission prompt sends nothing to the worker's server, and presses no key.
func TestOpenCodeFormNoReply(t *testing.T) {
	p := newFormPane(t, "["+styleForm+"]")
	d := p.shown(t)
	d.Options = []serve.LiveDialogOption{{Num: 1, Label: "Yes"}} // whatever the page says the card has
	res, err := p.d.reply(replyTo(d, 1), testPhone, yes)
	var refused serve.Refused
	if !errors.As(err, &refused) || refused.Code != http.StatusConflict || len(p.replies) != 0 || p.formAnswered != "" {
		t.Errorf("reply = %+v, %v; sent %q, answered %q", res, err, p.replies, p.formAnswered)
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

// The boss is told the user can answer on the page only with a device that has the right, the switch on and a form
// the card shows whole.
func TestFormOnPage(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	var whole opencode.Form
	if err := json.Unmarshal([]byte(styleForm), &whole); err != nil {
		t.Fatal(err)
	}
	if on, err := formOnPage(whole); on || err != nil {
		t.Errorf("without a device = %v, %v", on, err)
	}
	srv, dir, _ := answersServer(t, serve.Loopback)
	device := "iPhone (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	pairDevice(t, srv, dir, "iPhone", "all")
	if on, err := formOnPage(whole); on || err != nil {
		t.Errorf("a device without the right = %v, %v", on, err)
	}
	if err := serve.SetQuestions(dir, device, true); err != nil {
		t.Fatal(err)
	}
	if on, err := formOnPage(whole); on || err != nil {
		t.Errorf("with no dev serve running = %v, %v", on, err)
	}
	t.Setenv("TMUX", "")
	served := pageServed
	t.Cleanup(func() { pageServed = served })
	pageServed = func(string) ([]serve.Running, error) { return []serve.Running{{Socket: ""}}, nil }
	if on, err := formOnPage(whole); on || err != nil {
		t.Errorf("without TMUX = %v, %v", on, err)
	}
	t.Setenv("TMUX", "/tmp/s,1,0")
	pageServed = func(string) ([]serve.Running, error) { return []serve.Running{{Socket: "/tmp/other"}}, nil }
	if on, err := formOnPage(whole); on || err != nil {
		t.Errorf("with another tmux server's dev serve alone = %v, %v", on, err)
	}
	pageServed = func(string) ([]serve.Running, error) {
		return []serve.Running{{Socket: "/tmp/other"}, {Socket: "/tmp/s"}}, nil
	}
	if on, err := formOnPage(whole); !on || err != nil {
		t.Errorf("a device with the right = %v, %v", on, err)
	}
	var long opencode.Form
	if err := json.Unmarshal([]byte(strings.Replace(styleForm, "Show diff", strings.Repeat("x", maxOpenCodeNote+1), 1)), &long); err != nil {
		t.Fatal(err)
	}
	if on, err := formOnPage(long); on || err != nil {
		t.Errorf("a form with a text the card cuts = %v, %v", on, err)
	}
	var cut opencode.Form
	if err := json.Unmarshal([]byte(strings.Replace(styleForm, `"kind":"question"`, `"kind":"other"`, 1)), &cut); err != nil {
		t.Fatal(err)
	}
	if on, err := formOnPage(cut); on || err != nil {
		t.Errorf("a form not whole = %v, %v", on, err)
	}
	if err := pageask.Switch(dir, false); err != nil {
		t.Fatal(err)
	}
	if on, err := formOnPage(whole); on || err != nil {
		t.Errorf("switched off = %v, %v", on, err)
	}
}
