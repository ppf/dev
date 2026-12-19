package cmd

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// pageQuestions answers on /manager the questions Claude's hooks (dev question --page) hold there, and the approvals a
// Codex hook (dev question --codex) does.
type pageQuestions struct {
	dir, log string
	broker   pageask.Broker
	ours     atomic.Bool // this dev serve holds them, not another one on dir
	ownMu    sync.Mutex
	ownCtx   context.Context // non-nil while this broker holds questions.lock
	ownSig   chan struct{}   // closed and replaced on ownership change
	ownWG    sync.WaitGroup  // broker waits for dependents (e.g. Auto Mode socket) before releasing questions.lock
	// sessions is the names of the sessions pane of the tmux server of socket is in now; none once it is gone
	sessions func(socket, pane string) ([]string, error)
	// paneInfo is the dialogPane rows matching (socket, pane); used by checked Auto Mode replies.
	paneInfo func(socket, pane string) ([]dialogPane, error)
}

// newPageQuestions holds questions while allowed says a device may answer them, approvals while allowedApprovals does.
func newPageQuestions(c *tmux.Client, dir, log string, allowed, allowedApprovals func() (bool, error)) *pageQuestions {
	p := &pageQuestions{dir: dir, log: log}
	p.broker = pageask.Broker{Dir: dir, Allowed: allowed, AllowedApprovals: allowedApprovals, OnRun: func() { p.ours.Store(true) }, OnServe: p.holdOwnership, Known: func(socket, pane string) bool {
		row, err := tmux.Display[struct {
			Pane   string `tmux:"pane_id"`
			Socket string `tmux:"socket_path"`
		}](c, pane)
		return err == nil && row.Pane == pane && row.Socket == socket
	}}
	p.sessions = func(socket, pane string) (names []string, err error) {
		rows, err := tmux.Query[struct {
			Session string `tmux:"session_name"`
			Pane    string `tmux:"pane_id"`
			Socket  string `tmux:"socket_path"`
		}](c, "list-panes", "-a")
		for _, r := range rows {
			if r.Pane == pane && r.Socket == socket {
				names = append(names, r.Session)
			}
		}
		if tmux.IsNoServer(err) {
			err = nil
		}
		return names, err
	}
	p.paneInfo = func(socket, pane string) (matched []dialogPane, err error) {
		rows, err := tmux.Query[dialogPane](c, "list-panes", "-a")
		for _, r := range rows {
			if r.Pane == pane && r.Socket == socket {
				matched = append(matched, r)
			}
		}
		if tmux.IsNoServer(err) {
			err = nil
		}
		return matched, err
	}
	return p
}

// onPage holds questions and approvals in dir as auth's devices may answer them; d lists them, and answers the approvals.
func (d *dialogs) onPage(dir string, auth *serve.Auth) *pageQuestions {
	p := newPageQuestions(d.c, dir, d.log, auth.AnyMayAnswerQuestions, auth.AnyMayAnswer)
	d.held, d.approvals = p.list, p.replyApprovalChecked
	return p
}

func (p *pageQuestions) notifyOwnershipLocked() {
	if p.ownSig != nil {
		close(p.ownSig)
		p.ownSig = nil
	}
}

func (p *pageQuestions) holdOwnership(ownCtx context.Context) {
	p.ownMu.Lock()
	p.ownCtx = ownCtx
	p.notifyOwnershipLocked()
	p.ownMu.Unlock()

	<-ownCtx.Done()

	p.ownMu.Lock()
	p.ownCtx = nil
	p.notifyOwnershipLocked()
	p.ownMu.Unlock()
	p.ownWG.Wait()
}

// waitOwnership blocks until this pageQuestions owns questions.lock (or ctx ends).
// Callers must invoke release once they finish cleaning up their owned resources.
func (p *pageQuestions) waitOwnership(ctx context.Context) (context.Context, func(), bool) {
	for {
		p.ownMu.Lock()
		if p.ownCtx != nil && p.ownCtx.Err() == nil {
			ownCtx := p.ownCtx
			p.ownWG.Add(1)
			p.ownMu.Unlock()
			return ownCtx, p.ownWG.Done, true
		}
		if p.ownSig == nil {
			p.ownSig = make(chan struct{})
		}
		ch := p.ownSig
		p.ownMu.Unlock()

		select {
		case <-ctx.Done():
			return nil, nil, false
		case <-ch:
		}
	}
}

// run holds questions until ctx ends. Where it can't, they open in the terminal.
func (p *pageQuestions) run(ctx context.Context) {
	defer p.ours.Store(false)
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		log.Printf("dev serve: no questions on the page: %v", err)
		return
	}
	for {
		err := p.broker.Run(ctx)
		p.ours.Store(false)
		if err == nil {
			return
		}
		log.Printf("dev serve: no questions on the page, trying again in a minute: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func (p *pageQuestions) list() ([]pageask.Held, error) {
	if p.ours.Load() {
		return p.broker.List(), nil
	}
	return pageask.List(p.dir)
}

// heldElsewhere is the questions the running dev serve holds, for another process.
func heldElsewhere() ([]pageask.Held, error) {
	dir, err := authDir()
	if err != nil {
		return nil, err
	}
	return pageask.List(dir)
}

// flip turns the questions on the page on or off, with approvals the Codex approvals too; off opens those held in the
// terminal.
func (p *pageQuestions) flip(on, approvals bool) error {
	turn := pageask.SwitchQuestions
	if approvals {
		turn = pageask.Switch
	}
	err := turn(p.dir, on)
	p.broker.Recheck()
	return err
}

// The options of a held approval's card, by their number: Codex takes no lasting one from a hook.
var approvalOptions = []string{"Allow once", "Deny"}

// heldDialog is h, asked in the pane of r, as the page shows it.
func heldDialog(h pageask.Held, r dialogPane) serve.LiveDialog {
	d := serve.LiveDialog{Session: r.Session, Project: r.Project, Agent: "Claude Code", Tool: agent.AskUserQuestion, Nonce: h.ID, Key: h.Digest, OpenedAt: h.At,
		Answered: h.Answering, ReadOnly: h.Answering, GotoCmd: "dev goto " + r.Session}
	if a := h.Approval; a != nil {
		// No title: the commands that list the cards say only the tool, never a word of the command
		sum := sha256.Sum256([]byte(a.Command))
		body, _ := clip(a.Command, maxOpenCodeBody)
		d.Agent, d.Tool, d.Held, d.CommandSHA256 = "Codex", a.Tool, true, hex.EncodeToString(sum[:])
		head, unseenReason := herd.MarkUnseen(a.Reason)
		d.Head, d.Body, d.Cwd = head, markCommand(body), markCommand(a.Cwd)
		d.Unseen = unseenReason || d.Body != body || d.Cwd != a.Cwd
		// Buttons only for what the hook itself would ask the page
		d.ReadOnly = d.ReadOnly || !approvalOnPage(*a)
		if a.Sandbox == "require_escalated" {
			d.Note = "Runs outside the sandbox"
		}
		for i, label := range approvalOptions {
			d.Options = append(d.Options, serve.LiveDialogOption{Num: i + 1, Label: label})
		}
		return d
	}
	mark := func(s string) string {
		s, found := herd.MarkUnseen(s)
		d.Unseen = d.Unseen || found
		return s
	}
	for _, a := range h.Asks {
		q := serve.LiveQuestion{Question: mark(a.Question), Header: mark(a.Header), Multi: a.MultiSelect}
		for _, o := range a.Options {
			label, rec := strings.CutSuffix(o.Label, " (Recommended)")
			q.Options = append(q.Options, serve.LiveQuestionOption{Label: mark(label), Desc: mark(o.Description), Preview: mark(o.Preview), Recommended: rec})
		}
		d.Questions = append(d.Questions, q)
	}
	d.Title = d.Questions[0].Question
	if more := len(d.Questions) - 1; more > 0 {
		d.Title += fmt.Sprintf(" +%d", more)
	}
	return d
}

// questionEntry is a line of answersLog for a question: no text of it, nor of the answer.
type questionEntry struct {
	At       string `json:"at"`
	DeviceID string `json:"device_id"`
	Device   string `json:"device"`
	Session  string `json:"session,omitempty"`
	Tool     string `json:"tool"`
	Call     string `json:"call"`
	SHA256   string `json:"sha256"` // of the call's id and content
	Answer   string `json:"answer"` // "picks" or "terminal"
	Result   string `json:"result"`
	Error    string `json:"error,omitempty"`
}

// reply answers the questions req was shown, or opens them in the terminal. Each reply is logged before the page hears of
// it; without a log to write to nothing is sent.
func (p *pageQuestions) reply(req serve.QuestionReply, device *openbot.Device, may func() bool) (serve.DialogReplyResult, error) {
	return p.replyChecked(req, device, may, nil)
}

func (p *pageQuestions) replyChecked(req serve.QuestionReply, device *openbot.Device, may func() bool, check func(serve.LiveDialog) error) (res serve.DialogReplyResult, err error) {
	file, err := os.OpenFile(p.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return res, nothingSent("can't write the log of answers", err)
	}
	defer func() { _ = file.Close() }()
	entry := questionEntry{DeviceID: device.ID, Device: device.Label, Session: req.Session, Tool: agent.AskUserQuestion, Call: req.Nonce, SHA256: req.Key, Answer: "picks"}
	if req.Terminal {
		entry.Answer = "terminal"
	}
	defer func() {
		entry.At, entry.Result = time.Now().Format(time.RFC3339), res.Result
		if err != nil {
			entry.Error, entry.Result = err.Error(), cmp.Or(entry.Result, "refused")
		}
		line, lerr := json.Marshal(entry)
		if lerr == nil {
			lerr = syscall.Flock(int(file.Fd()), syscall.LOCK_EX) // press writes its line under it too
		}
		if lerr == nil {
			_, lerr = file.Write(append(line, '\n'))
		}
		if lerr != nil { // the answer's own result stands
			log.Printf("dev serve: the log of answers: %v: %s", lerr, line)
		}
	}()
	switch {
	case !p.ours.Load():
		return res, serve.Refused{Code: http.StatusConflict, Err: errors.New("nothing was sent: this dev serve doesn't hold the questions: it is just starting (try again in a moment), or another one on this Mac does (answer on its page)")}
	case p.approval(req.Nonce).Approval != nil:
		// Its own right, which this route never checks: not to the terminal either
		return res, serve.Refused{Code: http.StatusForbidden, Err: errors.New("nothing was sent: an approval is answered with the right to answer permission prompts")}
	}
	if check != nil {
		h, ok := p.heldQuestion(req.Nonce)
		if !ok {
			res.Result = pageask.Gone
			return res, nil
		}
		if h.Digest != req.Key {
			res.Result = pageask.Changed
			return res, nil
		}
		r, matched, perr := p.matchPane(h.Socket, h.Pane, req.Session)
		if perr != nil {
			return res, nothingSent("can't read the panes", perr)
		}
		if !matched {
			res.Result = pageask.Changed
			return res, nil
		}
		if cerr := check(heldDialog(h, r)); cerr != nil {
			return res, cerr
		}
	}
	switch {
	case !may():
		return res, serve.Refused{Code: http.StatusForbidden, Err: errors.New("this device no longer has the right to answer questions")}
	case req.Terminal:
		res.Result, err = p.broker.ToTerminal(req.Nonce, req.Key)
	default:
		res.Result, err = p.broker.Answer(req.Nonce, req.Key, req.Picks)
	}
	if err != nil {
		return res, serve.Refused{Code: http.StatusBadRequest, Err: fmt.Errorf("nothing was sent: %w", err)}
	}
	return res, nil
}

func (p *pageQuestions) heldQuestion(id string) (pageask.Held, bool) {
	held, _ := p.list()
	for _, h := range held {
		if h.ID == id && h.Approval == nil {
			return h, true
		}
	}
	return pageask.Held{}, false
}

func (p *pageQuestions) matchPane(socket, pane, session string) (dialogPane, bool, error) {
	if p.paneInfo == nil {
		return dialogPane{}, false, nil
	}
	rows, err := p.paneInfo(socket, pane)
	if err != nil {
		return dialogPane{}, false, err
	}
	for _, r := range rows {
		if r.Session == session {
			return r, true, nil
		}
	}
	return dialogPane{}, false, nil
}

// approval is the call held as id, by this dev serve or another on dir, if it is an approval; else its Approval is nil.
func (p *pageQuestions) approval(id string) pageask.Held {
	held, _ := p.list() // not read: none this dev serve can answer
	for _, h := range held {
		if h.ID == id && h.Approval != nil {
			return h
		}
	}
	return pageask.Held{}
}

// replyApproval answers the held approval req names with its option, 1 to allow and 2 to deny, or opens its dialog in
// the terminal, or says what became of one that is held no more; ok=false when req names none, and nothing was done. dialogs.reply calls it with the log open: entry is
// the reply's line there, may the device's right to answer permission prompts, the only one that counts here. It does
// nothing unless req names the session whose pane holds the approval now, and only a reply that names the command shown,
// by its hash, to a card that had buttons allows or denies.
func (p *pageQuestions) replyApproval(req serve.DialogReply, entry *answerEntry, may func() bool) (serve.DialogReplyResult, bool, error) {
	return p.replyApprovalChecked(req, entry, may, nil)
}

func (p *pageQuestions) replyApprovalChecked(req serve.DialogReply, entry *answerEntry, may func() bool, check func(serve.LiveDialog, *serve.DialogReply) error) (res serve.DialogReplyResult, ok bool, err error) {
	h := p.approval(req.Nonce)
	a := h.Approval
	if a == nil {
		res.Result = p.broker.ApprovalEnd(req.Nonce)
		return res, res.Result != "", nil
	}
	entry.Tool = a.Tool
	in, err := p.sessions(h.Socket, h.Pane)
	if err != nil {
		return res, true, nothingSent("can't read the panes", err)
	}
	here := slices.Contains(in, req.Session)
	if !here { // the log names the session that asks, or none
		entry.Session = strings.Join(in, ", ")
	}
	sum := sha256.Sum256([]byte(a.Command))
	if !p.ours.Load() {
		return res, true, serve.Refused{Code: http.StatusConflict, Err: errors.New("nothing was sent: another dev serve on this Mac holds the approval: answer on its page")}
	}
	if check != nil {
		switch {
		case len(in) == 0:
			res.Result = serve.ReplyGone
			return res, true, nil
		case !here || req.Key != h.Digest || req.CommandSHA256 != hex.EncodeToString(sum[:]):
			res.Result = serve.ReplyChanged
			return res, true, nil
		}
		r, matched, perr := p.matchPane(h.Socket, h.Pane, req.Session)
		if perr != nil {
			return res, true, nothingSent("can't read the panes", perr)
		}
		if !matched {
			res.Result = serve.ReplyChanged
			return res, true, nil
		}
		if cerr := check(heldDialog(h, r), &req); cerr != nil {
			return res, true, cerr
		}
		entry.Option = req.Option
	}
	switch {
	case !may():
		return res, true, serve.Refused{Code: http.StatusForbidden, Err: errors.New("this device no longer has the right to answer permission prompts")}
	case len(in) == 0:
		res.Result = serve.ReplyGone
	case !here:
		res.Result = serve.ReplyChanged
	case req.Terminal:
		entry.Answer = "terminal"
		res.Result, err = p.broker.ToTerminal(req.Nonce, req.Key)
	case req.Option < 1 || req.Option > len(approvalOptions) || req.CommandSHA256 != hex.EncodeToString(sum[:]) || !approvalOnPage(*a):
		res.Result = serve.ReplyChanged
	default:
		entry.Answer = approvalOptions[req.Option-1]
		res.Result, err = p.broker.AnswerApproval(req.Nonce, req.Key, req.Option == 1)
	}
	if err != nil {
		return res, true, serve.Refused{Code: http.StatusBadRequest, Err: fmt.Errorf("nothing was sent: %w", err)}
	}
	return res, true, nil
}

const macBrowserWarning = `a browser that agents drive too (on a Mac with the browse extension, say) then lets them answer questions meant for you`

func newServeQuestionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "questions",
		Short: "List which paired devices may answer Claude's own questions on /manager, or turn those on or off",
		Long: `List the paired devices and whether each may answer Claude's own questions (AskUserQuestion) on /manager. The workers, bosses
and manager dev starts ask them there as long as dev serve runs, some device may answer and the switch is on; else, and once
you pick "Odpowiem w terminalu", after a day or on any error, the dialog opens in the terminal.

A device with dev serve answers may answer questions too. Any other starts without, a browser on this Mac too: no pairing
gives the right, not even --scope all. dev serve questions on <device> does, off takes it away, at once and for that one
pairing; it never covers permission prompts, so a question that relays one ("Permission: …") stays in the terminal, and so does
any question of a session while one it started (for the manager: any other) shows a permission prompt. Unlike dev serve answers it takes a browser on a Mac. Mind that
` + macBrowserWarning + `:
dev can't tell you from an agent in the same browser. The refusal of a Mac by dev serve answers goes by the device's
name alone, which the browser picks: a guard against a slip, not against a program that sets out to act as you.

switch off opens every question in the terminal, as before, and every Codex approval a hook (dev question --codex) would
ask there; switch on brings them back. The page has the same switch; from a device without dev serve answers it leaves the
Codex approvals as they are.
All but the list is refused in an agent's session and outside a terminal: only the user does it. Every answer is logged in
$XDG_STATE_HOME/dev/serve/answers.log, without the texts.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return listQuestions(cmd.OutOrStdout()) },
	}
	cmd.AddCommand(newServeQuestionsSetCmd(true), newServeQuestionsSetCmd(false), &cobra.Command{
		Use:       "switch <on|off>",
		Short:     "Turn Claude's questions on /manager on or off, for every device",
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		ValidArgs: []string{"on", "off"},
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := questionsDir()
			if err != nil {
				return err
			}
			if err := pageask.Switch(dir, args[0] == "on"); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Claude's questions on /manager: "+args[0])
			return err
		},
	})
	return cmd
}

// questionsDir is authDir for the user in a terminal only.
func questionsDir() (string, error) {
	switch {
	case agent.InAgent():
		return "", errors.New("refused in an agent's session: only the user decides who answers questions (in a shell)")
	case !hasTerminal():
		return "", errors.New("refused outside a terminal: run dev serve questions in a shell")
	}
	return authDir()
}

func newServeQuestionsSetCmd(on bool) *cobra.Command {
	use, short, done := "off <device>", "Take the right to answer Claude's questions from a paired device", "can no longer answer Claude's questions"
	if on {
		use, short, done = "on <device>", "Let a paired device answer Claude's questions: "+macBrowserWarning, "can now answer Claude's questions"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := questionsDir()
			if err != nil {
				return err
			}
			if err := serve.SetQuestions(dir, args[0], on); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), args[0]+" "+done)
			return err
		},
	}
}

func listQuestions(out io.Writer) error {
	dir, err := authDir()
	if err != nil {
		return err
	}
	off, err := pageask.Off(dir)
	if err != nil {
		return err
	}
	approvalsOff, err := pageask.OffApprovals(dir)
	if err != nil {
		return err
	}
	state := map[bool]string{true: "off", false: "on"}
	line := "switch: " + state[off]
	if approvalsOff != off {
		line += ", for Codex approvals " + state[approvalsOff]
	}
	if _, err := fmt.Fprintln(out, line); err != nil {
		return err
	}
	devices, err := serve.Devices(dir)
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		_, err = fmt.Fprintln(out, "no paired devices")
		return err
	}
	for _, d := range devices {
		if _, err := fmt.Fprintf(out, "%-3s  %s  paired %s\n", yesNo(d.Questions), d.Device, d.Paired.Format("2006-01-02 15:04")); err != nil {
			return err
		}
	}
	return nil
}
