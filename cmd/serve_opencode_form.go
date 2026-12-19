package cmd

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
	"golang.org/x/text/unicode/norm"
)

// formPrefix starts the ID of an OpenCode form: a reply to the questions of such a nonce goes to the worker's server,
// any other to the Claude hook that holds them.
const formPrefix = "frm_"

// openCodeForm is the form an OpenCode worker's pane waits on, on its server.
type openCodeForm struct {
	api     *opencode.Client
	session string
	form    opencode.Form
}

// readOpenCodeForm is the form r's OpenCode worker waits on, the questions of its question tool, as its server has it
// now; ok=false for none. Its nonce is the form's own ID, its key names all the server said of it. It has buttons
// when dev shows all of it (formWhole) and the questions on the page aren't switched off.
func (d *dialogs) readOpenCodeForm(r dialogPane, capture string) (v dialogView, ok bool, err error) {
	session, id, ok := strings.Cut(r.Form, " ")
	if !ok || r.OpenCode == "" {
		return v, false, nil
	}
	api := opencode.New(r.OpenCode)
	api.HTTP.Timeout = openCodePageWait
	f, ok, err := api.PendingForm(session, id)
	if err != nil {
		return v, false, fmt.Errorf("the worker's OpenCode server: %w", err)
	}
	if !ok || len(f.Fields) == 0 {
		return v, false, nil
	}
	off := false
	if d.log != "" {
		if off, err = pageask.Off(filepath.Dir(d.log)); err != nil {
			return v, false, err
		}
	}
	keySum := sha256.Sum256(append([]byte(session+"\n"+id+"\n"), f.Raw...))
	answered := r.AnsweredForm == id
	v = dialogView{pane: r, capture: capture, shown: true, form: &openCodeForm{api: api, session: session, form: f}, dlg: serve.LiveDialog{
		Session:  r.Session,
		Project:  r.Project,
		Agent:    "OpenCode",
		Tool:     agent.OpenCodeAsk,
		Nonce:    id,
		Key:      hex.EncodeToString(keySum[:8]),
		Cut:      !formWhole(f),
		Answered: answered,
		GotoCmd:  "dev goto " + r.Session,
	}}
	mark := func(s string) string {
		s, cut := clip(s, maxOpenCodeNote)
		marked := markUnseen(s)
		v.dlg.Cut, v.dlg.Unseen = v.dlg.Cut || cut, v.dlg.Unseen || marked != s
		return marked
	}
	if f.Title != formTitle {
		v.dlg.Head = mark(f.Title)
	}
	for _, field := range f.Fields {
		q := serve.LiveQuestion{Question: mark(field.Description), Header: mark(field.Title), Multi: field.Type == formMany, NoText: !field.Custom}
		for _, o := range field.Options {
			q.Options = append(q.Options, serve.LiveQuestionOption{Label: mark(o.Label), Desc: mark(o.Description)})
		}
		v.dlg.Questions = append(v.dlg.Questions, q)
	}
	v.dlg.ReadOnly = answered || v.dlg.Cut || off
	v.dlg.Title = v.dlg.Questions[0].Question
	if more := len(v.dlg.Questions) - 1; more > 0 {
		v.dlg.Title += fmt.Sprintf(" +%d", more)
	}
	return v, true, nil
}

// formTitle is the title OpenCode's question tool gives every form: it tells nothing.
const formTitle = "Questions"

// The types of a form's field: one choice, many.
const (
	formOne  = "string"
	formMany = "multiselect"
)

// formWhole reports that the card shows all an answer to f would be about: f has nothing dev doesn't know, each field
// is a question of one or many choices with a way to answer it, and an option's label, which the card shows, is the
// value the answer names it by.
func formWhole(f opencode.Form) bool {
	var known struct {
		ID        string `json:"id"`
		SessionID string `json:"sessionID"`
		Title     string `json:"title"`
		Metadata  struct {
			Kind string `json:"kind"`
			Tool struct {
				MessageID string `json:"messageID"`
				ID        string `json:"id"`
			} `json:"tool"`
		} `json:"metadata"`
		Fields []opencode.FormField `json:"fields"`
	}
	dec := json.NewDecoder(bytes.NewReader(f.Raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&known); err != nil || dec.More() || known.Metadata.Kind != "question" {
		return false
	}
	if !strings.HasPrefix(f.ID, formPrefix) || len(f.Raw) > maxOpenCodeBody || len(f.Fields) == 0 {
		return false
	}
	long := func(texts ...string) bool {
		return slices.ContainsFunc(texts, func(t string) bool { return len(t) > maxOpenCodeNote })
	}
	if long(f.Title) {
		return false
	}
	// What a reader takes text the card shows for: spaces run together, an emoji's selector is hardly seen, and an accent
	// looks the same in its letter or after it
	look := func(marked string) string {
		return norm.NFC.String(strings.ReplaceAll(strings.Join(strings.Fields(marked), " "), "\ufe0f", ""))
	}
	// Two questions the card shows alike (askTitle in manager.js) could be answered for one another
	keys, asked := map[string]bool{}, map[string]bool{}
	for _, field := range f.Fields {
		if field.Key == "" || keys[field.Key] || look(markUnseen(field.Description)) == "" || field.Type != formOne && field.Type != formMany ||
			len(field.Options) == 0 && !field.Custom || long(field.Title, field.Description) {
			return false
		}
		shown := markUnseen(field.Description)
		if field.Title != "" {
			shown = markUnseen(field.Title) + ": " + shown
		}
		// A space before the colon is hardly seen
		shown = strings.ReplaceAll(look(shown), " :", ":")
		if asked[shown] {
			return false
		}
		keys[field.Key], asked[shown] = true, true
		// Two labels the card shows alike are no choice
		labels := map[string]bool{}
		for _, o := range field.Options {
			label := look(markUnseen(o.Label))
			if label == "" || o.Value != o.Label || labels[label] || long(o.Label, o.Description) {
				return false
			}
			labels[label] = true
		}
	}
	return true
}

// formAnswer is picks, one a field of f in order, as the server takes an answer: checked against f here, as the server
// takes any value. Every field has an answer: one option or own words for a field of one choice, any of them for many;
// own words only where the field takes them.
func formAnswer(f opencode.Form, picks []pageask.Pick) (map[string]any, error) {
	if len(picks) != len(f.Fields) {
		return nil, fmt.Errorf("%d answers for %d questions", len(picks), len(f.Fields))
	}
	answer := map[string]any{}
	for i, field := range f.Fields {
		p := picks[i]
		values := []string{}
		for k, n := range p.Options {
			if n < 0 || n >= len(field.Options) || k > 0 && n <= p.Options[k-1] {
				return nil, fmt.Errorf("question %d: no such option", i+1)
			}
			values = append(values, field.Options[n].Value)
		}
		if text := strings.TrimSpace(p.Text); text != "" {
			if !field.Custom {
				return nil, fmt.Errorf("question %d takes its options only", i+1)
			}
			values = append(values, text)
		}
		switch {
		case len(values) == 0:
			return nil, fmt.Errorf("question %d has no answer", i+1)
		case field.Type == formMany:
			answer[field.Key] = values
		case len(values) > 1:
			return nil, fmt.Errorf("question %d takes one answer", i+1)
		default:
			answer[field.Key] = values[0]
		}
	}
	return answer, nil
}

// routeQuestionReply sends a reply to the questions the page showed where they wait: an OpenCode form's to its worker's
// server, any other to the Claude hook holding them.
func routeQuestionReply(d *dialogs, p *pageQuestions) func(serve.QuestionReply, *openbot.Device, func() bool) (serve.DialogReplyResult, error) {
	return func(req serve.QuestionReply, device *openbot.Device, may func() bool) (serve.DialogReplyResult, error) {
		return routeQuestionReplyChecked(d, p, req, device, may, nil)
	}
}

func routeQuestionReplyChecked(d *dialogs, p *pageQuestions, req serve.QuestionReply, device *openbot.Device, may func() bool, check func(serve.LiveDialog) error) (serve.DialogReplyResult, error) {
	if strings.HasPrefix(req.Nonce, formPrefix) {
		return d.replyFormChecked(req, device, may, check)
	}
	if p == nil {
		return serve.DialogReplyResult{}, serve.Refused{Code: http.StatusConflict, Err: errors.New("nothing was sent: this dev serve doesn't hold the questions")}
	}
	return p.replyChecked(req, device, may, check)
}

// replyFormChecked answers the OpenCode form req was shown. As for a prompt (reply): the form is read from the worker's
// server again right before, and any difference sends nothing; each reply is logged, without its texts; the log's lock
// makes it one at a time, and may checks the device's right again after that wait.
func (d *dialogs) replyFormChecked(req serve.QuestionReply, device *openbot.Device, may func() bool, check func(serve.LiveDialog) error) (res serve.DialogReplyResult, err error) {
	file, err := os.OpenFile(d.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return res, nothingSent("can't write the log of answers", err)
	}
	defer func() { _ = file.Close() }()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return res, nothingSent("can't write the log of answers", err)
	}
	entry := questionEntry{DeviceID: device.ID, Device: device.Label, Session: req.Session, Tool: agent.OpenCodeAsk, Call: req.Nonce, SHA256: req.Key, Answer: "picks"}
	if req.Terminal {
		entry.Answer = "terminal"
	}
	defer func() {
		entry.At, entry.Result = d.clk.Now().Format(time.RFC3339), res.Result
		if err != nil {
			entry.Error, entry.Result = err.Error(), cmp.Or(entry.Result, "refused")
		}
		line, lerr := json.Marshal(entry)
		if lerr == nil {
			_, lerr = file.Write(append(line, '\n'))
		}
		if lerr != nil { // the answer's own result stands
			log.Printf("dev serve: the log of answers: %v: %s", lerr, line)
		}
	}()
	refuse := func(code int, why string) (serve.DialogReplyResult, error) {
		return res, serve.Refused{Code: code, Err: errors.New("nothing was sent: " + why)}
	}
	if req.Terminal {
		return refuse(http.StatusBadRequest, "an OpenCode worker's question is open in its terminal already: answer it there")
	}
	rows, err := tmux.Query[struct {
		Session string `tmux:"session_name"`
		Pane    string `tmux:"pane_id"`
	}](d.c, "list-panes", "-a")
	if err != nil && !tmux.IsNoServer(err) {
		return res, nothingSent("can't read the panes", err)
	}
	gone := pageask.Gone
	for _, r := range rows {
		if r.Session != req.Session {
			continue
		}
		v, ok, err := d.read(r.Pane, "")
		if err != nil && !tmux.IsNoTarget(err) && !strings.Contains(err.Error(), "can't find pane") {
			return res, nothingSent("can't read the worker's question", err)
		}
		if err != nil || !ok || v.form == nil || v.dlg.Nonce != req.Nonce {
			continue
		}
		if v.dlg.Key != req.Key {
			gone = pageask.Changed
			continue
		}
		if check != nil {
			if cerr := check(v.dlg); cerr != nil {
				return res, cerr
			}
		}
		switch {
		case !may():
			return res, serve.Refused{Code: http.StatusForbidden, Err: errors.New("this device no longer has the right to answer questions")}
		case v.dlg.Answered:
			res.Result = pageask.Taken
			return res, nil
		case v.dlg.ReadOnly:
			return refuse(http.StatusConflict, "this question can't be answered from the page: answer it in the terminal")
		}
		answer, err := formAnswer(v.form.form, req.Picks)
		if err != nil {
			return refuse(http.StatusBadRequest, err.Error())
		}
		return d.answerForm(v, answer)
	}
	res.Result = gone
	return res, nil
}

// answerForm sends answer to v's form through its worker's server. The pane is marked first, so no second answer goes
// out, from another dev serve or after a restart neither.
func (d *dialogs) answerForm(v dialogView, answer map[string]any) (res serve.DialogReplyResult, err error) {
	pane := v.pane.Pane
	if _, err := d.c.Run("set-option", "-p", "-t", pane, optAnsweredForm, v.dlg.Nonce); err != nil {
		return res, nothingSent("can't mark the question answered", err)
	}
	if err := v.form.api.ReplyForm(v.form.session, v.form.form.ID, answer); err != nil {
		if !opencode.Unsent(err) || opencode.Status(err) >= http.StatusInternalServerError {
			// It may have reached the server: the mark stays, and the page is told it doesn't know
			res.Result = pageask.Unknown
			return res, err
		}
		_, uerr := d.c.Run("set-option", "-pu", "-t", pane, optAnsweredForm)
		if opencode.FormSettled(err) {
			// Answered in the terminal, or cancelled, since it was read
			if uerr != nil {
				log.Printf("dev serve: %s: the mark of an answered question stays: %v", v.pane.Session, uerr)
			}
			res.Result = pageask.Gone
			return res, nil
		}
		err = errors.Join(err, uerr)
		return res, nothingSent("the worker's OpenCode server didn't take the answer", err)
	}
	res.Result = pageask.Sent
	return res, nil
}

// pageServed is the dev serves that answer now, as formOnPage asks.
var pageServed = func(dir string) ([]serve.Running, error) { return serve.Served(dir, ownIP, time.Second) }

// formOnPage reports that the user can answer f on /manager: a dev serve of this tmux server answers, a paired device
// has the right to questions, they aren't switched off, and the card shows all of f, so it has buttons. Else its boss
// relays it, as any question answered in the terminal.
func formOnPage(f opencode.Form) (bool, error) {
	if !formWhole(f) {
		return false, nil
	}
	dir, err := authDir()
	if err != nil {
		return false, err
	}
	if off, err := pageask.Off(dir); off || err != nil {
		return false, err
	}
	live, err := pageServed(dir)
	if err != nil && !errors.Is(err, serve.ErrNotRunning) {
		return false, err
	}
	socket := agent.TmuxSocketFromEnv()
	if socket == "" || !slices.ContainsFunc(live, func(r serve.Running) bool { return r.Socket == socket }) {
		return false, nil
	}
	devices, err := serve.Devices(dir)
	return slices.ContainsFunc(devices, func(d serve.PairedDeviceInfo) bool { return d.Questions || d.Answers }), err
}
