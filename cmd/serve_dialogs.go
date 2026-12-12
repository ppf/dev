package cmd

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// answersLog is the file in authDir with every answer sent, or refused, from the page: one JSON object a line.
const answersLog = "answers.log"

// dialogs reads the prompts open on c's panes for /manager, and answers Claude's permission prompts there.
type dialogs struct {
	c   *tmux.Client
	clk control.Clock
	log string

	mu       sync.Mutex // one answer at a time
	answered sync.Map   // pane → the nonce of its last prompt a key was sent to: never a second one
}

func newDialogs(c *tmux.Client, log string) *dialogs {
	return &dialogs{c: c, clk: control.Clock{Now: time.Now, Sleep: time.Sleep}, log: log}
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
}

// list is every open dialog, read-only where /manager can't answer it; full commands of closed ones are dropped.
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
	active := map[string]string{}
	socket := ""
	for _, r := range rows {
		socket = cmp.Or(socket, r.Socket)
		dlg, _, shown, ok := d.read(r, detailDir)
		if !ok {
			continue
		}
		if shown {
			active[r.Pane] = dlg.Nonce
		}
		dlg.Boss = startedBy(rows, r.StartedBy)
		out = append(out, dlg)
	}
	if detailDir != "" && socket != "" {
		_ = agent.PruneQuestionDetails(detailDir, socket, active)
	}
	return out, nil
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

// read is the dialog on r's pane with the screen it was read from; shown is whether r's question is the one on it.
func (d *dialogs) read(r dialogPane, detailDir string) (dlg serve.LiveDialog, capture string, shown, ok bool) {
	q, ok := agent.ParseQuestion(r.Question)
	if !ok {
		return dlg, "", false, false
	}
	capture, err := d.c.Run("capture-pane", "-p", "-e", "-t", r.Pane)
	if err != nil {
		return dlg, "", false, false
	}
	dv, ok := herd.ParseDialogView(capture)
	if !ok {
		return dlg, "", false, false
	}
	scrub := homeScrubber()
	keySum := sha256.Sum256([]byte(dv.Key))
	dlg = serve.LiveDialog{
		Session:   r.Session,
		Project:   r.Project,
		Agent:     "Claude Code",
		Tool:      q.Tool,
		Nonce:     q.Nonce,
		Key:       hex.EncodeToString(keySum[:8]),
		Title:     scrub(dv.Title),
		Truncated: q.Truncated,
		Multi:     dv.Multi,
		Tabs:      dv.Tabs,
		ReadOnly:  true,
		GotoCmd:   "dev goto " + r.Session,
	}
	claude := true
	switch {
	case agent.AgyCommand(r.Command):
		dlg.Agent, claude = "Antigravity", false
	case agent.CodexCommand(r.Command):
		dlg.Agent, claude = "Codex", false
	}
	for _, o := range dv.Options {
		dlg.Options = append(dlg.Options, serve.LiveDialogOption{
			Num:      o.Num,
			Label:    scrub(o.Label),
			Desc:     scrub(o.Desc),
			Checkbox: o.Checkbox,
			Checked:  o.Checked,
		})
	}
	dlg.Cut = claude && strings.HasPrefix(dv.Title, "Do you want")
	if shown = q.Shows(capture); !shown {
		return dlg, capture, false, true
	}
	detail, ok := agent.ReadQuestionDetail(detailDir, r.Socket, r.Pane)
	if !ok || detail.Nonce != q.Nonce || detail.Tool != q.Tool {
		dlg.Command, dlg.File, dlg.URL = scrub(q.Command), scrub(q.File), scrub(q.URL)
		if q.Command != "" && !q.Truncated {
			sum := sha256.Sum256([]byte(q.Command))
			dlg.CommandSHA256 = hex.EncodeToString(sum[:])
		}
		return dlg, capture, true, true
	}
	dlg.Command, dlg.File, dlg.URL = scrub(detail.Command), scrub(detail.File), scrub(detail.URL)
	dlg.CommandSHA256, dlg.OpenedAt, dlg.Truncated = detail.CommandSHA256, detail.OpenedAt, false
	if !claude || detail.Event != "PermissionRequest" || q.Nonce == "" {
		return dlg, capture, true, true
	}
	p, whole := herd.ParsePermission(capture)
	if !whole || !p.Asks(detail) {
		return dlg, capture, true, true
	}
	dlg.Cut = false
	dlg.Head, dlg.Body, dlg.Note = scrub(p.Head), scrub(p.Body), scrub(p.Note)
	setKeeps(dlg.Options, p.Options, detail.Always)
	last, _ := d.answered.Load(r.Pane)
	dlg.Answered = last == q.Nonce
	dlg.ReadOnly = dlg.Answered
	return dlg, capture, true, true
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

// reply answers the prompt req was shown with the option picked there. The prompt on screen is read again right before
// the key: any difference (nonce, dialog or command) sends nothing. Every answer is logged, a refused one too; without
// a log to write to nothing is sent.
func (d *dialogs) reply(req serve.DialogReply, device *openbot.Device) (res serve.DialogReplyResult, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	log, err := os.OpenFile(d.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return res, fmt.Errorf("the log of answers: %w", err)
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
			_, lerr = log.Write(append(line, '\n'))
		}
		if lerr = errors.Join(lerr, log.Close()); lerr != nil {
			err = errors.Join(err, fmt.Errorf("the log of answers: %w", lerr))
		}
	}()

	detailDir, err := agent.QuestionDetailDir()
	if err != nil {
		return res, err
	}
	rows, err := tmux.Query[dialogPane](d.c, "list-panes", "-a")
	if err != nil && !tmux.IsNoServer(err) {
		return res, err
	}
	res.Result = serve.ReplyGone
	for _, r := range rows {
		if r.Session != req.Session {
			continue
		}
		dlg, capture, _, ok := d.read(r, detailDir)
		if !ok {
			continue
		}
		if dlg.Nonce != req.Nonce || dlg.Key != req.Key || dlg.CommandSHA256 != req.CommandSHA256 {
			res.Result = serve.ReplyChanged
			continue
		}
		entry.Tool = dlg.Tool
		return d.press(r, dlg, capture, req, &entry)
	}
	return res, nil
}

// press sends req's option to dlg, the dialog on r's pane as capture shows it, the one req was shown.
func (d *dialogs) press(r dialogPane, dlg serve.LiveDialog, capture string, req serve.DialogReply, entry *answerEntry) (serve.DialogReplyResult, error) {
	var res serve.DialogReplyResult
	refuse := func(code int, why string) (serve.DialogReplyResult, error) {
		return res, serve.Refused{Code: code, Err: errors.New(why)}
	}
	switch {
	case dlg.Answered:
		return refuse(http.StatusConflict, "answered from the page already: check the worker")
	case dlg.ReadOnly:
		return refuse(http.StatusConflict, "this prompt can't be answered from the page: answer it in the terminal")
	case req.Option < 1 || req.Option > len(dlg.Options):
		return refuse(http.StatusBadRequest, "no such option")
	}
	opt := dlg.Options[req.Option-1]
	if entry.Answer = opt.Label; opt.Permanent {
		entry.Answer = "permanent"
		if !req.Confirmed {
			return refuse(http.StatusBadRequest, "this option allows more than this one call: confirm it first")
		}
	}
	// Read last: two prompts may look the same, and the next one's question is set before it is drawn
	raw, err := d.c.Run("display-message", "-p", "-t", r.Pane, "#{"+agent.OptQuestion+"}")
	if err != nil {
		return res, err
	}
	if now, ok := agent.ParseQuestion(strings.TrimSuffix(raw, "\n")); !ok || now.Nonce != dlg.Nonce {
		res.Result = serve.ReplyGone
		if ok {
			res.Result = serve.ReplyChanged
		}
		return res, nil
	}
	sent, err := herd.PressOption(d.c, d.clk, r.Pane, capture, req.Option)
	if sent {
		d.answered.Store(r.Pane, dlg.Nonce)
		res.Result = serve.ReplySent
	}
	if errors.Is(err, herd.ErrStillOpen) {
		res.Result, err = serve.ReplyOpen, nil
	}
	return res, err
}
