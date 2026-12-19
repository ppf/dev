package cmd

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// answersLog is the file in authDir with every answer sent, or refused, from the page: one JSON object a line.
const answersLog = "answers.log"

// optAnswered is the pane option with the nonce of the last prompt the page answered (a key, or for an OpenCode worker
// a reply to its server): never a second one, from another dev serve or after a restart neither.
const optAnswered = "@dev_answered"

// optAnsweredForm is optAnswered of an OpenCode worker's forms: a permission request it shows and gets answered before
// a form does not take the form's mark.
const optAnsweredForm = "@dev_answered_form"

// dialogs reads the prompts open on c's panes for /manager, and answers Claude's, Antigravity's and OpenCode's permission prompts there.
type dialogs struct {
	c   *tmux.Client
	clk control.Clock
	log string
	// held is the questions waiting on the page; nil: none
	held func() ([]pageask.Held, error)
	// approvals answers a held approval (pageQuestions.replyApproval); nil: none is
	approvals func(serve.DialogReply, *answerEntry, func() bool) (serve.DialogReplyResult, bool, error)
	// counts is, by pane, the prompt that counts down there and when Claude denies it
	mu     sync.Mutex
	counts map[string]countdown
}

type countdown struct {
	nonce string
	at    int64 // when Claude denies it
	// out: it was gone when its time was up, and counting at the look before
	out bool
}

// countdownSlack: a look reads a second more or less than the one before.
const countdownSlack = 2

// deniesAt is when Claude denies pane's prompt nonce itself, with left seconds on its screen now. The first look's time
// stays: with a second more or less each look would be another list to the page.
func (d *dialogs) deniesAt(pane, nonce string, left int) int64 {
	at := d.clk.Now().Unix() + int64(left)
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.counts[pane]; ok && c.nonce == nonce && !c.out && max(c.at-at, at-c.at) <= countdownSlack {
		return c.at
	}
	if d.counts == nil {
		d.counts = map[string]countdown{}
	}
	d.counts[pane] = countdown{nonce: nonce, at: at}
	return at
}

// uncounted notes that pane shows no prompt counting down, and the prompt open there, if any. One that counted and is
// open still was stopped by a key; one gone before its time was answered.
func (d *dialogs) uncounted(pane, open string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.counts[pane]
	if !ok || c.out {
		return
	}
	if open == c.nonce || d.clk.Now().Unix() < c.at {
		delete(d.counts, pane)
		return
	}
	c.out = true
	d.counts[pane] = c
}

// countedOut is whether pane's prompt nonce was gone when its countdown was over: Claude denied it itself, unless it
// was answered at the terminal since the last look. No hook of Claude's says which.
func (d *dialogs) countedOut(pane, nonce string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.counts[pane]
	return ok && c.out && c.nonce == nonce
}

func newDialogs(c *tmux.Client, log string) *dialogs {
	return &dialogs{c: c, clk: control.Clock{Now: time.Now, Sleep: time.Sleep}, log: log}
}

// newHeldDialogs lists, for a command, the prompts and the questions the running dev serve holds.
func newHeldDialogs(c *tmux.Client) *dialogs {
	d := newDialogs(c, "")
	d.held = heldElsewhere
	return d
}

type dialogPane struct {
	Session   string `tmux:"session_name"`
	SessionID string `tmux:"session_id"`
	Pane      string `tmux:"pane_id"`
	Project   string `tmux:"@project"`
	Question  string `tmux:"@agent_question"`
	Socket    string `tmux:"socket_path"`
	Command   string `tmux:"pane_current_command"`
	StartedBy string `tmux:"@dev_started_by"`
	StateCmd  string `tmux:"@agent_cmd"`
	StatePID  string `tmux:"@agent_pid"`
	Answered  string `tmux:"@dev_answered"`
	// AnsweredForm is the last form's ID, as Answered
	AnsweredForm string `tmux:"@dev_answered_form"`
	InMode       int    `tmux:"pane_in_mode"`
	Synced       bool   `tmux:"pane_synchronized"`
	// The last ones: an OpenCode worker's session and the request, or the form, it waits on
	OpenCode string `tmux:"@opencode_session"`
	Ask      string `tmux:"@opencode_ask"`
	Form     string `tmux:"@opencode_form"`
}

// list is every open dialog, with an error too for the panes it couldn't read; read-only where /manager can't answer it; full commands of closed ones are dropped.
func (d *dialogs) list() ([]serve.LiveDialog, error) {
	detailDir, _ := agent.QuestionDetailDir()
	rows, err := tmux.Query[dialogPane](d.c, "list-panes", "-a")
	if err != nil {
		if tmux.IsNoServer(err) {
			if sock := agent.TmuxSocketFromEnv(); detailDir != "" && sock != "" {
				_ = agent.PruneQuestionDetails(detailDir, sock, nil)
			}
			return nil, nil
		}
		return nil, err
	}
	var out []serve.LiveDialog
	var errs []error
	active := map[string]string{}
	socket := ""
	for _, r := range rows {
		socket = cmp.Or(socket, r.Socket)
		if r.Question == "" { // no prompt any more: a countdown there is over
			d.uncounted(r.Pane, "")
			continue
		}
		v, ok, err := d.read(r.Pane, detailDir)
		if err != nil { // maybe still open: its record stays, whatever its nonce
			active[r.Pane] = ""
		}
		if err != nil && !strings.Contains(err.Error(), "can't find pane") {
			errs = append(errs, fmt.Errorf("%s: %w", r.Session, err))
		}
		if err != nil || !ok {
			continue
		}
		if v.shown {
			active[r.Pane] = v.dlg.Nonce
		}
		v.dlg.Boss = startedBy(rows, r.StartedBy)
		out = append(out, v.dlg)
	}
	if detailDir != "" && socket != "" {
		_ = agent.PruneQuestionDetails(detailDir, socket, active)
	}
	if d.held != nil {
		held, err := d.held()
		if err != nil {
			errs = append(errs, fmt.Errorf("the questions on the page: %w", err))
		}
		for _, h := range held {
			if i := slices.IndexFunc(rows, func(r dialogPane) bool { return r.Pane == h.Pane && r.Socket == h.Socket }); i >= 0 {
				// A dialog open in that pane meanwhile is another call's, though the pane's mark names h
				for k := range out {
					if out[k].Nonce == h.ID && out[k].Session == rows[i].Session && !out[k].Held {
						out[k].Nonce = ""
					}
				}
				dlg := heldDialog(h, rows[i])
				dlg.Boss = startedBy(rows, rows[i].StartedBy)
				out = append(out, dlg)
			}
		}
	}
	return out, errors.Join(errs...)
}

// startedBy is the name of the session v, a @dev_started_by value, names; "" for none or one gone.
func startedBy(rows []dialogPane, v string) string {
	if !sidebar.IsSessionID(v) {
		return v
	}
	for _, r := range rows {
		if r.SessionID == v {
			return r.Session
		}
	}
	return ""
}

// dialogView is a pane's dialog with the pane and screen it was read from, at one moment.
type dialogView struct {
	dlg     serve.LiveDialog
	pane    dialogPane
	capture string
	shown   bool // the pane's question is the one on screen
	// ask is set for an OpenCode worker's request: answered through its server, not with a key
	ask *openCodeAsk
	// form is set for an OpenCode worker's form: answered through its server too
	form *openCodeForm
}

// look is pane and its screen, read in one tmux command: nothing can change between the two.
func (d *dialogs) look(pane string) (dialogPane, string, error) {
	return tmux.DisplayThen[dialogPane](d.c, pane, "capture-pane", "-p", "-e", "-t", pane)
}

// read is the dialog on pane; ok=false for none. What it shows of an answerable one is the screen's own text, as it is:
// the hook's record may be another call's, so it only has to match.
func (d *dialogs) read(pane, detailDir string) (v dialogView, ok bool, err error) {
	r, capture, err := d.look(pane)
	if err != nil {
		return v, false, err
	}
	defer func() {
		if v.dlg.DeniesAt == 0 {
			d.uncounted(pane, v.dlg.Nonce)
		}
	}()
	if (r.Ask != "" || r.Form != "") && agent.OpenCodeCommand(r.Command) && agent.Trusted(agent.OpenCode, r.StateCmd, r.Command) != "" {
		if r.Ask != "" {
			return d.readOpenCode(r, capture)
		}
		return d.readOpenCodeForm(r, capture)
	}
	q, ok := agent.ParseQuestion(r.Question)
	if !ok {
		return v, false, nil
	}
	dv, ok := herd.ParseDialogView(capture)
	if !ok {
		return v, false, nil
	}
	keySum := sha256.Sum256([]byte(dv.Key))
	v = dialogView{pane: r, capture: capture, shown: q.Shows(capture), dlg: serve.LiveDialog{
		Session:  r.Session,
		Project:  r.Project,
		Agent:    "Claude Code",
		Tool:     q.Tool,
		Nonce:    q.Nonce,
		Key:      hex.EncodeToString(keySum[:8]),
		Title:    dv.Title,
		Multi:    dv.Multi,
		Tabs:     dv.Tabs,
		ReadOnly: true,
		GotoCmd:  "dev goto " + r.Session,
	}}
	for _, o := range dv.Options {
		v.dlg.Options = append(v.dlg.Options, serve.LiveDialogOption{Num: o.Num, Label: o.Label, Desc: o.Desc, Checkbox: o.Checkbox, Checked: o.Checked})
	}
	switch {
	case agent.AgyCommand(r.Command):
		v.dlg.Agent = "Antigravity"
	case agent.CodexCommand(r.Command):
		v.dlg.Agent = "Codex"
	}
	detail, recorded := agent.ReadQuestionDetail(detailDir, r.Socket, r.Pane)
	recorded = recorded && v.shown && detail.Nonce == q.Nonce && detail.Tool == q.Tool
	prompt, whole := herd.ParsePermission(capture)
	claude := agent.ClaudeCommand(r.Command) && agent.Trusted(agent.Claude, r.StateCmd, r.Command) != "" && runs(r.StatePID, detail.OpenedAt)
	if claude && whole && prompt.Counting {
		v.dlg.DeniesAt = d.deniesAt(r.Pane, q.Nonce, prompt.DeniesIn)
	}
	if claude && whole && recorded && detail.Event == "PermissionRequest" && q.Nonce != "" && prompt.Asks(detail) && !prompt.Typing {
		v.dlg.Head, v.dlg.Body, v.dlg.Note = prompt.Head, prompt.Body, prompt.Note
		v.dlg.CommandSHA256, v.dlg.OpenedAt = detail.CommandSHA256, detail.OpenedAt
		setKeeps(v.dlg.Options, prompt.Options, detail.Always)
		for i, o := range prompt.Options {
			v.dlg.Options[i].Desc = o.Desc
		}
		v.dlg.Answered = r.Answered == q.Nonce
		v.dlg.ReadOnly = v.dlg.Answered
		return v, true, nil
	}
	agy := agent.AgyCommand(r.Command) && agent.Trusted(agent.Agy, r.StateCmd, r.Command) != ""
	agyPrompt, agyWhole, agyCut := herd.ParseAgyPermission(capture)
	if agy && agyWhole && v.shown && q.Nonce != "" && agyPrompt.Asks(q) {
		v.dlg.Head, v.dlg.Body = agyPrompt.Head, agyPrompt.Body
		sum := sha256.Sum256([]byte(agyPrompt.Body))
		v.dlg.CommandSHA256 = hex.EncodeToString(sum[:])
		v.dlg.Options = nil
		for _, o := range agyPrompt.Options {
			if screen.AgyOnce(o.Label) {
				v.dlg.Options = append(v.dlg.Options, serve.LiveDialogOption{Num: o.Num, Label: o.Label})
			}
		}
		v.dlg.Answered = r.Answered == q.Nonce
		v.dlg.ReadOnly = v.dlg.Answered || len(v.dlg.Options) == 0
		return v, true, nil
	}
	v.dlg.Cut = (claude && !whole && strings.HasPrefix(dv.Title, "Do you want")) || (agy && agyCut)
	scrub := homeScrubber()
	switch {
	case claude && whole: // the screen has all of it, and the record may be another call's
	case recorded:
		v.dlg.Command, v.dlg.File, v.dlg.URL = scrub(detail.Command), scrub(detail.File), scrub(detail.URL)
		v.dlg.CommandSHA256, v.dlg.OpenedAt = detail.CommandSHA256, detail.OpenedAt
	case v.shown:
		v.dlg.Command, v.dlg.File, v.dlg.URL, v.dlg.Truncated = scrub(q.Command), scrub(q.File), scrub(q.URL), q.Truncated
		if q.Command != "" && !q.Truncated {
			sum := sha256.Sum256([]byte(q.Command))
			v.dlg.CommandSHA256 = hex.EncodeToString(sum[:])
		}
	}
	if v.dlg.Command == "" {
		v.dlg.Body = scrub(dv.Above)
		if v.dlg.DeniesAt != 0 { // not the line that ticks
			v.dlg.Body = scrub(strings.Join(slices.DeleteFunc([]string{prompt.Head, prompt.Body, prompt.Note}, func(s string) bool { return s == "" }), "\n"))
		}
	}
	v.dlg.Title = scrub(v.dlg.Title)
	for i, o := range v.dlg.Options {
		v.dlg.Options[i].Label, v.dlg.Options[i].Desc = scrub(o.Label), scrub(o.Desc)
	}
	return v, true, nil
}

// runs is whether pid, the Claude that asked at since, still gets the pane's keys. A dead or suspended one leaves its
// prompt on screen, and if a script started it tmux names the script's shell all along. One started later reused the pid.
func runs(pid string, since int64) bool {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 {
		return false
	}
	started, ok := desktop.ProcReads(n)
	return ok && (since == 0 || started.Unix() <= since) // 0: nothing recorded, so no buttons anyway
}

// setKeeps marks which of opts, the prompt's options from, allow more than the one call, and how long each holds. always
// is where the suggested rules go (QuestionDetail.Always): with two lasting options dev can't tell whose it is.
func setKeeps(opts []serve.LiveDialogOption, from []herd.PermissionOption, always string) {
	lasting := 0
	for _, o := range from {
		if o.Permanent && !o.Mode {
			lasting++
		}
	}
	for i, o := range from {
		opts[i].Permanent = o.Permanent
		switch {
		case o.Mode:
			opts[i].Keeps = serve.KeepsMode
		case !o.Permanent || lasting != 1: // nothing kept, or dev can't tell
		case always == agent.AlwaysProject:
			opts[i].Keeps = serve.KeepsProject
		case always == agent.AlwaysSession:
			opts[i].Keeps = serve.KeepsSession
		}
	}
}

// answerEntry is a line of answersLog. The command is only a hash, and an option that quotes it only its number.
type answerEntry struct {
	At            string `json:"at"`
	DeviceID      string `json:"device_id"`
	Device        string `json:"device"`
	Session       string `json:"session"`
	Tool          string `json:"tool,omitempty"`
	CommandSHA256 string `json:"command_sha256,omitempty"`
	Option        int    `json:"option"`
	Answer        string `json:"answer,omitempty"` // the option's words, or "permanent"
	Confirmed     bool   `json:"confirmed,omitempty"`
	Result        string `json:"result"`
	Error         string `json:"error,omitempty"`
}

// nothingSent is the refusal for a failure before the key: what dev couldn't do, err only in the server's output.
func nothingSent(what string, err error) error {
	log.Printf("dev serve: an answer, nothing was sent: %s: %v", what, err)
	return serve.Refused{Code: http.StatusConflict, Err: errors.New("nothing was sent: " + what)}
}

// reply answers the prompt req was shown with the option picked there. The prompt on screen (an OpenCode worker's: on
// its server) is read again, and tmux sends the key only while the pane still shows it: any difference (nonce, dialog or
// command) sends nothing. Every reply that comes here is logged, a refused one too; without a log to write to nothing is
// sent. The log's lock makes it one at a time, for every dev serve on it; may checks the device's right again after that
// wait.
func (d *dialogs) reply(req serve.DialogReply, device *openbot.Device, may func() bool) (res serve.DialogReplyResult, err error) {
	file, err := os.OpenFile(d.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return res, nothingSent("can't write the log of answers", err)
	}
	defer func() { _ = file.Close() }()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return res, nothingSent("can't write the log of answers", err)
	}
	entry := answerEntry{DeviceID: device.ID, Device: device.Label, Session: req.Session, CommandSHA256: req.CommandSHA256, Option: req.Option, Confirmed: req.Confirmed}
	defer func() {
		entry.At, entry.Result = d.clk.Now().Format(time.RFC3339), res.Result
		if err != nil {
			entry.Error = err.Error()
			entry.Result = cmp.Or(entry.Result, "refused")
		}
		line, lerr := json.Marshal(entry)
		if lerr == nil {
			_, lerr = file.Write(append(line, '\n'))
		}
		if lerr != nil { // the answer's own result stands
			log.Printf("dev serve: the log of answers: %v: %s", lerr, line)
		}
	}()

	if d.approvals != nil {
		if res, ok, err := d.approvals(req, &entry, may); ok {
			return res, err
		}
	}
	if req.Terminal { // only a prompt held on the page goes to the terminal
		res.Result = serve.ReplyGone
		return res, nil
	}
	detailDir, err := agent.QuestionDetailDir()
	if err != nil {
		return res, nothingSent("can't read the prompt's record", err)
	}
	rows, err := tmux.Query[struct { // no question: an error quotes the row, and goes into the server's output
		Session string `tmux:"session_name"`
		Pane    string `tmux:"pane_id"`
	}](d.c, "list-panes", "-a")
	if err != nil && !tmux.IsNoServer(err) {
		return res, nothingSent("can't read the panes", err)
	}
	gone := serve.ReplyGone
	for _, r := range rows {
		if r.Session != req.Session {
			continue
		}
		v, ok, err := d.read(r.Pane, detailDir)
		if err != nil && !tmux.IsNoTarget(err) && !strings.Contains(err.Error(), "can't find pane") {
			return res, nothingSent("can't read the worker's pane", err)
		}
		if err != nil || !ok {
			res.CountedOut = res.CountedOut || err == nil && d.countedOut(r.Pane, req.Nonce)
			continue
		}
		if v.dlg.Nonce != req.Nonce || v.dlg.Key != req.Key || v.dlg.CommandSHA256 != req.CommandSHA256 {
			gone = serve.ReplyChanged
			continue
		}
		entry.Tool = v.dlg.Tool
		if !may() {
			return res, serve.Refused{Code: http.StatusForbidden, Err: errors.New("this device no longer has the right to answer permission prompts")}
		}
		return d.press(v, req, &entry)
	}
	res.Result, res.CountedOut = gone, res.CountedOut && gone == serve.ReplyGone
	return res, nil
}

// source runs a tmux command from a file: as arguments a full screen's text is too long for tmux, and an error would
// quote it into the server's output.
func (d *dialogs) source(command string) (string, error) {
	f, err := os.CreateTemp("", "dev-answer-*.tmux")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.WriteString(command + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	return d.c.Run("source-file", f.Name())
}

// press sends req's option to v, the dialog req was shown, just read.
func (d *dialogs) press(v dialogView, req serve.DialogReply, entry *answerEntry) (serve.DialogReplyResult, error) {
	var res serve.DialogReplyResult
	refuse := func(code int, why string) (serve.DialogReplyResult, error) {
		return res, serve.Refused{Code: code, Err: errors.New(why)}
	}
	dlg, pane := v.dlg, v.pane.Pane
	switch {
	case v.form != nil:
		return refuse(http.StatusConflict, "this is a question, not a permission prompt: answer it with its own form")
	case dlg.Answered:
		return refuse(http.StatusConflict, "answered from the page already: check the worker")
	case dlg.ReadOnly:
		return refuse(http.StatusConflict, "this prompt can't be answered from the page: answer it in the terminal")
	}
	optIdx := slices.IndexFunc(dlg.Options, func(o serve.LiveDialogOption) bool { return o.Num == req.Option })
	if optIdx < 0 {
		return refuse(http.StatusBadRequest, "no such option")
	}
	opt := dlg.Options[optIdx]
	if entry.Answer = opt.Label; opt.Permanent {
		entry.Answer = "permanent"
		if !req.Confirmed {
			return refuse(http.StatusBadRequest, "this option allows more than this one call: confirm it first")
		}
	}
	if v.ask != nil {
		return d.answerOpenCode(v, req)
	}
	switch {
	case v.pane.InMode > 0: // a count
		return refuse(http.StatusConflict, "the worker's pane is scrolled back in tmux, so the key wouldn't reach the prompt: leave that view (q) or answer there")
	case v.pane.Synced:
		return refuse(http.StatusConflict, "the worker's pane shares its keys with others (synchronize-panes): answer it in the terminal")
	}
	key, err := herd.OptionKey(v.capture, req.Option)
	if err != nil {
		return res, nothingSent("the option has no key", err)
	}
	shown, err := herd.StillShown(v.capture)
	if err != nil {
		return res, nothingSent("dev can't tell whether the prompt stays: answer it in the terminal", err)
	}
	// Once more, for what the condition can't see
	now, capture, err := d.look(pane)
	if err != nil {
		return res, nothingSent("can't read the worker's pane", err)
	}
	if still, err := herd.StillShown(capture); err != nil || still != shown || now != v.pane {
		res.Result = serve.ReplyChanged
		return res, nil
	}
	// tmux checks and sends in one step: the prompt may have changed since it was read
	is := func(name, value string) string { return "#{m/r:" + tmux.FormatRegexp(value) + ",#{" + name + "}}" }
	same := "#{==:#{pane_in_mode}#{pane_synchronized}" + is("pane_current_command", v.pane.Command) + is(agent.OptQuestion, v.pane.Question) +
		is(optAnswered, v.pane.Answered) + shown + ",001111}"
	send := tmux.ShellJoin("set-option", "-p", "-t", pane, optAnswered, dlg.Nonce) + " ; " + tmux.ShellJoin("send-keys", "-t", pane, "-l", key) + " ; display-message -p sent"
	out, err := d.source(tmux.ShellJoin("if-shell", "-F", "-t", pane, same, send))
	if err != nil {
		if _, uerr := d.c.Run("set-option", "-pu", "-t", pane, optAnswered); uerr != nil {
			err = errors.Join(err, uerr)
		}
		return res, nothingSent("the key didn't reach the pane", err)
	}
	if strings.TrimSpace(out) != "sent" {
		res.Result = serve.ReplyChanged
		return res, nil
	}
	res.Result = serve.ReplySent
	err = herd.AwaitAnswer(d.c, d.clk, pane, v.capture)
	if errors.Is(err, herd.ErrStillOpen) {
		// Maybe the next one, word for word the same
		now, _, lerr := d.look(pane)
		if q, ok := agent.ParseQuestion(now.Question); lerr != nil || !ok || q.Nonce == dlg.Nonce {
			res.Result = serve.ReplyOpen
		}
		return res, nil
	}
	return res, err
}
