package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// questionWarn says an error on cmd's stderr, which a hook may do without failing.
func questionWarn(cmd *cobra.Command) func(error) {
	return func(err error) {
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev question: "+err.Error())
		}
	}
}

// askOnPage asks the AskUserQuestion call in a PreToolUse hook's input on the manager page and prints the answer for
// Claude. It prints nothing when the page can't take it, so the dialog opens in the terminal, and never fails the hook.
func askOnPage(cmd *cobra.Command) {
	warn := questionWarn(cmd)
	pane := os.Getenv("TMUX_PANE")
	if pane == "" || os.Getenv("GROK_HOOK_EVENT") != "" {
		return
	}
	input, err := io.ReadAll(cmd.InOrStdin())
	if err != nil {
		warn(err)
		return
	}
	id, toolInput, ok := pageask.HookCall(input)
	if !ok {
		return
	}
	if relaysPermission(toolInput) {
		return
	}
	dir, err := authDir()
	if err != nil {
		warn(err)
		return
	}
	c := tmux.New()
	if call, err := inbox.CallPane(c, pane); err != nil || call {
		warn(err)
		return
	}
	if open, err := promptBelow(c, pane); err != nil || open {
		warn(err)
		return
	}
	end := holdOnPage(cmd, c, pageask.Waiting{Dir: dir, Pane: pane, ID: id, Input: toolInput}, "question", func() error {
		return waitOnPage(c, pane, id, input)
	})
	// No boss relays what the user took to the terminal; any other goes the way it did before the page had it
	if end.let == pageask.LetTerminal {
		warn(agent.SetUserAnswers(c, pane, id, agent.InTerminal))
	}
}

// Tests replace them.
var (
	questionTmux  = tmux.New
	codexHookPane = agent.CodexHookPane
)

// approveOnPage asks the approval of a shell command in a Codex PermissionRequest hook's input on the manager page and
// prints the user's decision for Codex. It prints nothing when the page can't take it, so Codex's own dialog opens in
// the terminal, and never fails the hook.
func approveOnPage(cmd *cobra.Command) {
	warn := questionWarn(cmd)
	// A panic would exit 2, which Codex takes as a deny
	defer func() {
		if r := recover(); r != nil {
			warn(fmt.Errorf("the approval opens in the terminal: %v", r))
		}
	}()
	// Its own pane or none: without it a hook could only be matched by its directory, which two sessions can share
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return
	}
	input, err := io.ReadAll(cmd.InOrStdin())
	if err != nil {
		warn(err)
		return
	}
	id, call, ok := pageask.HookApproval(input)
	if !ok {
		return
	}
	parsed, err := pageask.ParseApproval(id, call)
	if err != nil {
		return // not a shell command the page can show whole: a file change, say
	}
	approval := *parsed.Approval
	approval.Cwd = hookCwd(input)
	if !approvalOnPage(approval) {
		return
	}
	dir, err := authDir()
	if err != nil {
		warn(err)
		return
	}
	c := questionTmux()
	if own, err := codexHookPane(c, approval.Cwd, pane); err != nil || !own {
		warn(err)
		return
	}
	// A call's pane stays out of every relay, as its questions do
	if call, err := inbox.CallPane(c, pane); err != nil || call {
		warn(err)
		return
	}
	// No look at the prompts of sessions it started (promptBelow), as for a question: an approval relays none, its card
	// shows the command itself, and only the right to answer prompts answers it.
	// After the answer the pane stays waiting until Codex's next hook: another approval of it may still be open
	end := holdOnPage(cmd, c, pageask.Waiting{Dir: dir, Pane: pane, ID: id, Input: call, Approval: true, Cwd: approval.Cwd}, "approval", func() error {
		h := agent.ParseHook(input)
		h.Event, h.NotificationType = "Notification", agent.PermissionPrompt
		// Each on its own: the approval waits on the page whatever fails here. The mark first: a hook of Codex's own
		// (dev state --codex) that looks after it sends no note, and one that sent its note before has it replaced
		return errors.Join(agent.MarkApproval(c, pane, approval.Tool, id, strconv.Itoa(os.Getpid()), ""), agent.Record(c, pane, agent.Waiting, agent.Session{}, h),
			pageNote(c, pane, input, true), notify.OnPage(c, pane, "approval", os.Getenv("__CFBundleIdentifier")))
	})
	if end.held {
		warn(leavePage(c, dir, pane, approval.Tool, id, input, end))
	}
}

// pageHook is inbox.WorkerHook; tests replace it.
var pageHook = inbox.WorkerHook

// pageNote sends pane's coordinators the note a Codex PermissionRequest hook's input makes: with onPage one that says
// the user can answer on the page, which takes the place of the plain one Codex's own hook sent; without, the plain one.
func pageNote(c *tmux.Client, pane string, input []byte, onPage bool) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(input, &obj); err != nil {
		return err
	}
	delete(obj, inbox.OnPageField)
	if onPage {
		obj[inbox.OnPageField] = json.RawMessage(`"1"`)
	}
	input, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return pageHook(c, control.RealClock, pane, input)
}

// leavePage ends what approveOnPage's hold of tool's approval id, over as end says, wrote on pane. The mark
// (agent.MarkApproval) goes over to another approval of the pane the page holds, two commands of one answer are held at
// once, else to the one the user took to the terminal, else away. When Codex's own dialog opens in the terminal without
// the user having picked that, the coordinators get the plain note again, unless another approval's mark says the user
// answers there.
func leavePage(c *tmux.Client, dir, pane, tool, id string, input []byte, end pageHold) error {
	row, err := tmux.Display[struct {
		Answers  string `tmux:"@dev_user_answers"`
		Question string `tmux:"@agent_question"`
		Socket   string `tmux:"socket_path"`
	}](c, pane)
	if err != nil {
		return err
	}
	mine := strings.HasPrefix(row.Answers, id+" ")
	q, _ := agent.ParseQuestion(row.Question)
	taken := q.Taken
	switch {
	case end.let == pageask.LetTerminal:
		taken = id
	case !end.answered && !end.stopped:
		if mine { // the mark would keep the note back
			err = agent.UnmarkApproval(c, pane)
		}
		err = errors.Join(err, pageNote(c, pane, input, false))
	}
	if !mine && taken != id {
		return err
	}
	held, lerr := pageask.List(dir)
	err = errors.Join(err, lerr)
	for _, h := range held {
		if h.Approval != nil && h.ID != id && h.Pane == pane && h.Socket == row.Socket && h.Pid > 0 {
			return errors.Join(err, agent.MarkApproval(c, pane, h.Approval.Tool, h.ID, strconv.Itoa(h.Pid), taken))
		}
	}
	if taken != "" {
		return errors.Join(err, agent.MarkApproval(c, pane, tool, taken, agent.InTerminal, ""))
	}
	return errors.Join(err, agent.UnmarkApproval(c, pane))
}

// hookCwd is the folder a hook's input names under the exact key, "" for none: a struct would take "CWD" for it too.
func hookCwd(input []byte) string {
	var obj map[string]json.RawMessage
	var cwd string
	if json.Unmarshal(input, &obj) == nil && obj["cwd"] != nil {
		_ = json.Unmarshal(obj["cwd"], &cwd) // not a string: none
	}
	return cwd
}

// approvalOnPage is whether the page may be asked a, which a card must show whole and as it runs: never with a character
// a reader can't see (herd.MarkUnseen) in the command, the reason or the folder, an emoji's selector there even on its
// emoji, what markCommand marks in the command or the folder, or a command longer than a card takes.
func approvalOnPage(a pageask.Approval) bool {
	_, reason := herd.MarkUnseen(a.Reason)
	return len(a.Command) <= maxOpenCodeBody && markCommand(a.Command) == a.Command && !reason && markCommand(a.Cwd) == a.Cwd &&
		!strings.ContainsRune(a.Command+a.Reason+a.Cwd, '\ufe0f')
}

// pageHold is how holdOnPage's hold ended.
type pageHold struct {
	held, answered bool
	let            string // pageask.Let…
	stopped        bool   // by a signal to the hook
}

// holdOnPage holds w, the hook cmd's question or approval (what names it in a warning), on the page and prints its
// answer for the agent. onHeld records the pane as waiting once the page has it; c is the tmux server of w's pane.
func holdOnPage(cmd *cobra.Command, c *tmux.Client, w pageask.Waiting, what string, onHeld func() error) (end pageHold) {
	warn := questionWarn(cmd)
	socket, err := c.Run("display-message", "-p", "-t", w.Pane, "#{socket_path}")
	if err != nil {
		warn(err)
		return end
	}
	signalled, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithTimeout(signalled, pageask.Limit)
	defer cancel()
	w.Socket = strings.TrimSpace(socket)
	w.OnHeld = func() {
		end.held = true
		warn(onHeld())
	}
	w.Take = func(out []byte) error {
		_, err := cmd.OutOrStdout().Write(append(out, '\n'))
		return err
	}
	end.answered, end.let, err = pageask.Hold(ctx, w)
	end.stopped = signalled.Err() != nil
	if !end.held {
		if err != nil && !pageask.NoServe(err) {
			warn(fmt.Errorf("the %s opens in the terminal: %w", what, err))
		}
		return end
	}
	warn(err)
	return end
}

// waitOnPage records pane as waiting on the user's answer to the call id, in the PreToolUse hook's input, on the page, as
// its dialog would in the terminal, and notifies the Mac: no boss hears of it.
func waitOnPage(c *tmux.Client, pane, id string, input []byte) error {
	q, ok := agent.HookQuestion(input)
	if !ok {
		return nil
	}
	// Each on its own: the question waits on the page whatever fails here
	err := errors.Join(agent.RecordQuestion(c, pane, q), agent.SetUserAnswers(c, pane, id, strconv.Itoa(os.Getpid())))
	h := agent.ParseHook(input)
	h.Event, h.NotificationType = "Notification", agent.PermissionPrompt
	h.Socket, h.PID = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"), os.Getenv("CLAUDE_PID")
	return errors.Join(err, agent.Record(c, pane, agent.Waiting, agent.HookSession(input), h), notify.OnPage(c, pane, "question", os.Getenv("__CFBundleIdentifier")))
}

// relaysPermission reports whether a question of the call relays a permission prompt (inbox.PermissionRelay): its answer
// approves a command, which the right to answer questions doesn't cover, so it stays in the terminal.
func relaysPermission(toolInput json.RawMessage) bool {
	var in struct {
		Questions []agent.Ask `json:"questions"`
	}
	if json.Unmarshal(toolInput, &in) != nil {
		return false // refused as a form dev doesn't know (pageask.Parse)
	}
	prefix := strings.ToLower(strings.TrimSpace(inbox.PermissionRelay))
	noLetter := func(r rune) bool { return !unicode.IsLetter(r) }
	return slices.ContainsFunc(in.Questions, func(a agent.Ask) bool {
		return strings.HasPrefix(strings.ToLower(strings.TrimLeftFunc(a.Question, noLetter)), prefix) ||
			slices.Index(strings.FieldsFunc(strings.ToLower(a.Header), noLetter), strings.TrimSuffix(prefix, ":")) == 0
	})
}

// promptBelow reports whether a session that pane's started, itself or through others, shows a permission prompt now; for
// the manager, any other session. A question asked meanwhile may relay it, whatever its words, so it stays in the terminal.
func promptBelow(c *tmux.Client, pane string) (bool, error) {
	type row struct {
		ID         string `tmux:"session_id"`
		Name       string `tmux:"session_name"`
		Pane       string `tmux:"pane_id"`
		StartedBy  string `tmux:"@dev_started_by"`
		Herd       string `tmux:"@dev_herd"`
		Command    string `tmux:"pane_current_command"`
		State      string `tmux:"@agent_state"`
		StateCmd   string `tmux:"@agent_cmd"`
		WaitingFor string `tmux:"@agent_waiting_for"`
		Since      string `tmux:"@agent_since"`
		Question   string `tmux:"@agent_question"`
	}
	rows, err := tmux.Query[row](c, "list-panes", "-a")
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(rows, func(r row) bool { return r.Pane == pane })
	if i < 0 {
		return false, fmt.Errorf("pane %s isn't listed", pane)
	}
	below := map[string]bool{rows[i].ID: true}
	for grew := true; grew; {
		grew = false
		for _, r := range rows {
			if below[r.ID] {
				continue
			}
			if rows[i].Name == inbox.Manager || slices.ContainsFunc(rows, func(by row) bool {
				return below[by.ID] && sidebar.Names(r.StartedBy, by.ID, by.Name, by.Herd != "")
			}) {
				below[r.ID], grew = true, true
			}
		}
	}
	for _, r := range rows {
		if r.Pane == pane || !below[r.ID] {
			continue
		}
		open, err := inbox.PermissionOpen(c, r.Pane, r.Question, control.Status{Command: r.Command, State: r.State, StateCmd: r.StateCmd, WaitingFor: r.WaitingFor, Since: r.Since})
		if err != nil || open {
			return open, err
		}
	}
	return false, nil
}
