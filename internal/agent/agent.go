// Package agent records Claude, Codex and agy hook state on tmux panes, detects a session's agent pane and
// gives the command that reopens a saved Claude conversation.
package agent

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
	"github.com/ppf/dev/internal/worktree"
)

// Hook states passed to `dev state`.
const (
	Working    = "working"
	Waiting    = "waiting"
	Idle       = "idle"
	Clear      = "clear"
	ToolFailed = "tool-failed"
)

// Resolve maps a hook state and the hook's stdin JSON to the state to record.
// ok=false means leave the pane alone (subagent events). Malformed JSON is an error.
func Resolve(state string, input []byte) (resolved string, ok bool, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input, &fields); err != nil {
		return "", false, fmt.Errorf("agent: hook input: %w", err)
	}
	if state != Working && state != ToolFailed {
		return state, true, nil
	}
	// Subagent tool events would mask the main thread's waiting/idle state
	if _, sub := fields["agent_id"]; sub {
		return "", false, nil
	}
	// Esc during a tool ends the turn without a Stop event
	if state == ToolFailed {
		if string(fields["is_interrupt"]) == "true" {
			return Idle, true, nil
		}
		return Working, true, nil
	}
	return state, true, nil
}

// AgyKind is what an agy hook event is to the pane's state (AgyHook).
type AgyKind int

const (
	// AgyProgress is any other event (a later model call): activity only.
	AgyProgress AgyKind = iota
	// AgySessionStart is a session's start (SessionStart): records idle, session/transcript, and clears stale state.
	AgySessionStart
	// AgyTurn is a turn's start (its first model call, PreInvocation with invocationNum 0) or end (Stop).
	AgyTurn
	// AgyTool is a tool call about to run, other than a question: agy may draw a permission prompt for it, which
	// no hook tells from an auto-approved call.
	AgyTool
	// AgyToolDone is a tool call's end (PostToolUse): it ends a question answered or skipped, or a permission prompt
	// approved, else it is activity only.
	AgyToolDone
	// AgyAsk is a question (PreToolUse of ask_question): Question holds it.
	AgyAsk
)

// agyFailureReasons are the Stop terminationReason values (after stripping proto enum prefixes)
// that mean a turn stopped due to an error or execution limit rather than finishing normally.
var agyFailureReasons = []string{
	"ERROR",
	"MAX_INVOCATIONS",
	"MAX_FORCED_INVOCATIONS",
	"MAX_TOKEN_BUDGET_EXCEEDED",
}

// AgyFailureReason strips agy's proto enum prefixes from termination and reports whether it is
// a failure or limit stop reason (ERROR, MAX_INVOCATIONS, MAX_FORCED_INVOCATIONS, MAX_TOKEN_BUDGET_EXCEEDED).
func AgyFailureReason(termination string) (string, bool) {
	reason := strings.TrimPrefix(strings.TrimPrefix(termination, "EXECUTOR_TERMINATION_REASON_"), "TERMINATION_REASON_")
	if slices.Contains(agyFailureReasons, reason) {
		return reason, true
	}
	return "", false
}

// agyError is a Stop's error field as text: the string (only "" was seen), else its JSON; "" for none.
func agyError(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	if t := string(raw); t != "null" {
		return t
	}
	return ""
}

// AgyQuestionTool is agy's question tool.
const AgyQuestionTool = "ask_question"

// AgyEvent is an agy hook event: its kind and, except for AgyProgress and AgyTool, its input in the shape of
// Claude's that the state recorder, notifications and boss notes read.
type AgyEvent struct {
	Kind     AgyKind
	Input    []byte
	Question Question
	// Backgrounded is true on a non-failed Stop whose fullyIdle is explicitly false: agy still has
	// a background task or subagent running and will resume when it finishes.
	Backgrounded bool
	// ReplyErr is why a Stop's input has no last reply (AgyLastReply): it is still recorded
	ReplyErr error
}

// AgyHook reads an agy hook's input (camelCase fields, its own events): SessionStart records idle with the
// conversation's session and transcript; a turn starts at its first model call (PreInvocation with invocationNum 0),
// recorded as a UserPromptSubmit with its prompt, and ends at Stop (a StopFailure when its error or
// terminationReason says it failed or hit a limit; Backgrounded when fullyIdle is explicitly false); a question
// (PreToolUse of ask_question) is a permission_prompt Notification asking it, as Claude's questions are; the
// conversation is the session. Malformed input is an error.
func AgyHook(input []byte) (AgyEvent, error) {
	var e struct {
		Event        string          `json:"hookEventName"`
		Source       string          `json:"source"`
		Invocation   *int            `json:"invocationNum"`
		Prompt       string          `json:"lastUserInput"`
		Conversation string          `json:"conversationId"`
		Transcript   string          `json:"transcriptPath"`
		Cwd          string          `json:"cwd"`
		FullyIdle    *bool           `json:"fullyIdle"`
		Err          json.RawMessage `json:"error"`
		Termination  string          `json:"terminationReason"`
		Tool         struct {
			Name string `json:"name"`
			Args struct {
				Questions []struct {
					Question string   `json:"question"`
					Options  []string `json:"options"`
					Multi    bool     `json:"is_multi_select"`
				} `json:"questions"`
			} `json:"args"`
		} `json:"toolCall"`
	}
	if err := json.Unmarshal(input, &e); err != nil {
		return AgyEvent{}, fmt.Errorf("agent: hook input: %w", err)
	}
	ev := AgyEvent{Kind: AgyTurn}
	fields := map[string]string{"hook_event_name": e.Event, "prompt": e.Prompt}
	switch {
	case e.Event == "SessionStart":
		ev.Kind = AgySessionStart
		fields["hook_event_name"] = "SessionStart"
		fields["source"] = cmp.Or(e.Source, "startup")
	case e.Event == "PreInvocation" && e.Invocation == nil:
		// Else no turn would ever start, and prompt --wait would stall without a word
		return AgyEvent{}, errors.New("agent: agy PreInvocation without invocationNum")
	case e.Event == "PreInvocation" && *e.Invocation == 0:
		fields["hook_event_name"] = "UserPromptSubmit"
	case e.Event == "Stop":
		// agy's Stop carries no reply: its transcript has it, written before the hook runs
		fields["last_assistant_message"], ev.ReplyErr = AgyLastReply(e.Transcript)
		why := agyError(e.Err)
		reason, failed := AgyFailureReason(e.Termination)
		if why != "" || failed {
			// A turn ended on an error or limit, as Claude's StopFailure: its boss note says failed
			fields["hook_event_name"], fields["error"] = "StopFailure", cmp.Or(why, reason)
		} else if e.FullyIdle != nil && !*e.FullyIdle {
			ev.Backgrounded = true
		}
	case e.Event == "PreToolUse" && e.Tool.Name == AgyQuestionTool:
		ev.Kind, ev.Question = AgyAsk, Question{Tool: AskUserQuestion}
		for _, q := range e.Tool.Args.Questions {
			a := Ask{Question: cut(q.Question), MultiSelect: q.Multi}
			for _, o := range q.Options {
				a.Options = append(a.Options, Choice{Label: cut(o)})
			}
			ev.Question.Questions = append(ev.Question.Questions, a)
		}
		if len(ev.Question.Questions) == 0 {
			// Its args in another shape: the note would ask nothing
			return AgyEvent{}, errors.New("agent: agy ask_question without questions")
		}
		fields["hook_event_name"], fields["notification_type"], fields["message"] = "Notification", PermissionPrompt, ev.Question.Ask()
	case e.Event == "PreToolUse":
		return AgyEvent{Kind: AgyTool}, nil
	case e.Event == "PostToolUse":
		ev.Kind = AgyToolDone
	default:
		return AgyEvent{Kind: AgyProgress}, nil
	}
	fields["session_id"], fields["transcript_path"], fields["cwd"] = e.Conversation, e.Transcript, e.Cwd
	var err error
	ev.Input, err = json.Marshal(fields)
	return ev, err
}

// resumers are the background task types whose end resumes Claude on its own. Left out: Claude's own
// housekeeping (dream, auto-mode scan, memory import), and monitors and teammates, which stay registered
// as running while idle.
var resumers = []string{"subagent", "workflow", "shell", "MCP task", "cloud session"}

type backgroundTask struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

// Backgrounded reports a Claude Stop with background tasks (subagents, shells) still running or pending:
// Claude resumes when they finish, so it isn't a finished turn.
func Backgrounded(input []byte) bool {
	var e struct {
		Event string           `json:"hook_event_name"`
		Tasks []backgroundTask `json:"background_tasks"`
	}
	if json.Unmarshal(input, &e) != nil || e.Event != "Stop" {
		return false
	}
	for _, t := range e.Tasks {
		if slices.Contains(resumers, t.Type) && (t.Status == "running" || t.Status == "pending") {
			return true
		}
	}
	return false
}

// taskEnded is the start of the prompt Claude Code starts a turn with when a background task ends: a shell's
// notification, or a subagent's hand-back after any indented notes (a cross-session message is an <agent-message>
// without that frame).
var taskEnded = regexp.MustCompile(`^(<task-notification>\n<task-id>|<agent-message from="[^"]*">\n(?:[ \t][^\n]*\n)*\[Subagent hand-back\])`)

// TaskEnded reports a UserPromptSubmit prompt starting the turn a background task's end starts: no one's prompt.
func TaskEnded(prompt string) bool { return taskEnded.MatchString(prompt) }

// IdlePrompt is the Notification type Claude sends after a minute idle: waiting, but safe to prompt.
const IdlePrompt = "idle_prompt"

// PermissionPrompt is the Notification type of Claude's permission prompts and questions.
const PermissionPrompt = "permission_prompt"

// NotReady is why a pane Cleared recorded waits: its screen hasn't shown Claude's empty input box yet.
const NotReady = "not_ready"

// Deciding reports a trusted state waiting on the user's decision (a permission prompt or question),
// not just Claude's idle reminder; waitingFor is @agent_waiting_for.
func Deciding(state, waitingFor string) bool {
	return state == Waiting && waitingFor != IdlePrompt
}

// Hook is the part of a hook's input Record needs besides the Session.
type Hook struct {
	Background       string `json:"-"`
	Event            string `json:"hook_event_name"`
	NotificationType string `json:"notification_type"`
	Prompt           string `json:"prompt"`
	PermissionMode   string `json:"permission_mode"`
	Source           string `json:"source"` // how a SessionStart began: startup, resume, clear, compact
	ToolInput        struct {
		Command string `json:"command"` // a shell tool's command
	} `json:"tool_input"`
	// Socket is Claude's cross-session messaging socket, from the hook's environment (CLAUDE_CODE_MESSAGING_SOCKET).
	Socket string `json:"-"`
	// PID is the Claude process running the hook, from its environment (CLAUDE_PID).
	PID string `json:"-"`
	// CodexSession is the Codex conversation the hook reports on (OptCodexSession).
	CodexSession string `json:"-"`
	// Codex is a Codex hook, Rollout its turn's rollout file and Turn that turn's id (CodexRollout).
	Codex   bool   `json:"-"`
	Rollout string `json:"-"`
	Turn    string `json:"-"`
}

// OptCodexSession is the pane option holding a Codex agent's conversation, which codex resume takes: its close keeps
// it in the archive record. Not @agent_session, which is Claude's and agy's to resume after a restore.
const OptCodexSession = "@agent_codex_session"

// OptSocket and OptMode are the pane options holding Claude's messaging socket (Hook.Socket) and permission
// mode, for the boss inbox.
const (
	OptSocket = "@agent_socket"
	OptMode   = "@agent_mode"
)

// OptPID is the pane option holding the pid of the Claude that recorded the pane's state (Hook.PID).
const OptPID = "@agent_pid"

// OptCodexRollout is the pane option holding a working Codex's rollout file (Hook.Rollout), "" when its last hook named
// none. Not @agent_transcript: that one's readers expect Claude's or agy's file.
const OptCodexRollout = "@agent_codex_rollout"

// OptCodexTurn is the pane option holding the id of the turn OptCodexRollout was named for (Hook.Turn), "" with no rollout.
const OptCodexTurn = "@agent_codex_turn"

// OptEndedSession and OptEndedTranscript are the pane options keeping the last conversation a SessionEnd cleared.
const (
	OptEndedSession    = "@agent_ended_session"
	OptEndedTranscript = "@agent_ended_transcript"
)

// OptPromptAt is the pane option holding when its agent last took a prompt (unix seconds), a background task's end not counted.
const OptPromptAt = "@agent_prompt_at"

// optEndedBackground keeps @agent_background over a SessionEnd, for the session a /clear starts.
const optEndedBackground = "@agent_ended_background"

// prCommand is a gh command that opens a PR or changes its state, global flags (-R owner/repo) included.
var prCommand = regexp.MustCompile(`\bgh(\s+-\S+(\s+[^-\s]\S*)?)*\s+pr\s+(create|merge|close|reopen|ready)\b`)

// ParseHook reads a hook's input; input that isn't JSON gives the zero Hook (Resolve reports it), and a
// field of another type (Codex's apply_patch tool_input is a string) is left zero.
func ParseHook(input []byte) Hook {
	var h Hook
	_ = json.Unmarshal(input, &h)
	return h
}

// BackgroundCount includes scheduled wakeups, monitors and teammates even though they don't
// resume Claude. Missing evidence is different from an empty task list.
func BackgroundCount(input []byte) string {
	var h struct {
		Tasks     []backgroundTask `json:"background_tasks"`
		FullyIdle *bool            `json:"fullyIdle"`
		// Wakeups Claude scheduled for itself (/loop, cron)
		Crons []json.RawMessage `json:"session_crons"`
	}
	if json.Unmarshal(input, &h) != nil {
		return ""
	}
	if h.FullyIdle != nil {
		if !*h.FullyIdle {
			return "1"
		}
		return "0"
	}
	if h.Tasks == nil {
		return ""
	}
	count := len(h.Crons)
	for _, task := range h.Tasks {
		switch task.Status {
		case "running", "pending":
			count++
		case "completed", "failed", "killed", "stopped", "cancelled":
		default:
			return ""
		}
	}
	return strconv.Itoa(count)
}

// Session is the conversation a hook event belongs to.
type Session struct {
	ID         string `json:"session_id"`
	Transcript string `json:"transcript_path"`
}

// safeID is a session id that can be typed into a shell as one argument (Claude's are UUIDs).
var safeID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z_-]*$`)

// HookSession reads the session from hook stdin that Resolve accepted; an id unsafe to type into a shell,
// or a transcript path that would break the tab-separated resurrect state, gives no session.
func HookSession(input []byte) Session {
	var s Session
	if json.Unmarshal(input, &s) != nil || !safeID.MatchString(s.ID) || strings.ContainsAny(s.Transcript, "\t\n") {
		return Session{}
	}
	return s
}

// Record writes state to @agent_state (and when it changed to @agent_since), the time to @agent_active, the pane's current command to @agent_cmd and s to @agent_session
// and @agent_transcript in one chained tmux call, bumping @agent_prompts on UserPromptSubmit,
// setting @agent_waiting_for to why a waiting state waits (Claude's notification type, else the event:
// Codex's PermissionRequest), unsetting @agent_question at a turn's start
// or end, recording h's socket (OptSocket), pid (OptPID) and permission mode (OptMode), and bumping @dev_pr_gen on a PostToolUse
// of a gh command that changes a PR; Clear (or no session) unsets the session options; Clear keeps the
// cleared conversation in OptEndedSession and OptEndedTranscript. /clear's SessionStart writes nothing on a pane that
// has s already: a hook of the new conversation came first, and its state is newer.
func Record(c *tmux.Client, pane, state string, s Session, h Hook) error {
	unset := func(option string) []string { return []string{"set-option", "-pu", "-t", pane, option} }
	set := func(option, value string) []string { return []string{"set-option", "-p", "-t", pane, option, value} }
	var cmds [][]string
	if state == Clear {
		// @agent_prompts stays: a count that restarted could repeat the value a waiter read before /clear
		cmds = [][]string{unset("@agent_state"), unset("@agent_cmd"), unset("@agent_cost"), unset(OptContext), unset("@agent_since"), unset(OptActive), unset(OptQuestion), unset(OptSocket), unset(OptMode), unset(OptPID)}
		// For the archive record of a session closed once its agent exited
		if s.ID != "" {
			cmds = append(cmds, set(OptEndedSession, s.ID), set(OptEndedTranscript, s.Transcript))
		}
		s = Session{}
	} else {
		// @agent_since (unix seconds) only moves when the state changes (or a decision comes), so it must run before @agent_state is set;
		// @agent_cmd ties the state to the writing process, so a crash's leftover is ignored by the sidebar
		stamp := strconv.FormatInt(now().Unix(), 10)
		since := "#{?#{&&:#{==:#{@agent_state}," + state + "},#{@agent_since}},#{@agent_since}," + stamp + "}"
		if state == Waiting && h.NotificationType != IdlePrompt {
			// Each decision starts its own stretch, so DialogGone never takes a newer dialog for the one it read
			since = stamp
		}
		cmds = [][]string{{"set-option", "-pF", "-t", pane, "@agent_since", since}, set(OptActive, stamp), set("@agent_state", state), {"set-option", "-pF", "-t", pane, "@agent_cmd", "#{pane_current_command}"}}
		if h.Event == "SessionStart" {
			// A crashed session's cost and context would show until the new one's first status line
			cmds = append(cmds, unset("@agent_cost"), unset(OptContext))
		}
		if h.Event == "PostToolUse" && prCommand.MatchString(h.ToolInput.Command) {
			// The views' shared PR lookup (@dev_pr) is stale: every view looks it up again
			cmds = append(cmds, []string{"set-option", "-pF", "-t", pane, "@dev_pr_gen", "#{e|+:#{@dev_pr_gen},1}"})
		}
		if h.Event == "UserPromptSubmit" {
			// Counts prompts, so `dev agent prompt --wait` sees a turn that ended between two polls
			cmds = append(cmds, []string{"set-option", "-pF", "-t", pane, "@agent_prompts", "#{e|+:#{@agent_prompts},1}"})
			if TaskEnded(h.Prompt) {
				// Not a prompt: a planned wait no prompt came since moves its count along, so the boss's Watch keeps it
				cmds = append(cmds, []string{"if-shell", "-F", "-t", pane, "#{==:#{" + wait.OptPrompts + "},#{e|-:#{@agent_prompts},1}}",
					"set-option -pF -t " + pane + " " + wait.OptPrompts + " '#{@agent_prompts}'"})
			} else {
				cmds = append(cmds, set(OptPromptAt, stamp))
			}
		}
		if h.Codex && state == Working {
			cmds = append(cmds, set(OptCodexRollout, h.Rollout), set(OptCodexTurn, h.Turn))
		}
		if state == Waiting {
			// dev agent prompt refuses a waiting agent unless it's only idle: a paste would answer a permission dialog
			cmds = append(cmds, set("@agent_waiting_for", cmp.Or(h.NotificationType, h.Event)))
		}
		if slices.Contains(TurnBounds, h.Event) {
			// Not on a PostToolUse: a tool run alongside may end while the dialog is still open
			cmds = append(cmds, unset(OptQuestion))
		}
		if h.Socket == "" {
			cmds = append(cmds, unset(OptSocket))
		} else {
			cmds = append(cmds, set(OptSocket, h.Socket))
		}
		if h.PID == "" {
			cmds = append(cmds, unset(OptPID))
		} else {
			cmds = append(cmds, set(OptPID, h.PID))
		}
		switch {
		case h.PermissionMode != "":
			cmds = append(cmds, set(OptMode, h.PermissionMode))
		case h.Event == "SessionStart":
			// SessionStart carries no mode: a new session's is unknown until its first prompt (a Notification, also
			// without one, keeps the last)
			cmds = append(cmds, unset(OptMode))
		}
	}
	switch h.Event {
	case "Stop":
		cmds = append(cmds, set("@agent_background", h.Background))
	case "UserPromptSubmit", "StopFailure":
		cmds = append(cmds, unset("@agent_background"))
	case "SessionEnd":
		cmds = append(cmds, []string{"set-option", "-pF", "-t", pane, optEndedBackground, "#{@agent_background}"}, unset("@agent_background"))
	case "SessionStart":
		// A /clear starts no turn: what the last one left running is all there can be
		if h.Source == "clear" {
			cmds = append(cmds, []string{"set-option", "-pF", "-t", pane, "@agent_background", "#{" + optEndedBackground + "}"})
		} else {
			cmds = append(cmds, unset("@agent_background"))
		}
		cmds = append(cmds, unset(optEndedBackground))
	}
	if h.CodexSession != "" {
		cmds = append(cmds, set(OptCodexSession, h.CodexSession))
	}
	if s.ID == "" {
		cmds = append(cmds, unset("@agent_session"), unset("@agent_transcript"))
	} else {
		cmds = append(cmds, set("@agent_session", s.ID), set("@agent_transcript", s.Transcript))
	}
	var args []string
	for i, cmd := range cmds {
		if i > 0 {
			args = append(args, ";")
		}
		args = append(args, cmd...)
	}
	clearStart := h.Event == "SessionStart" && h.Source == "clear" && s.ID != ""
	if clearStart {
		for i, arg := range args {
			if arg != ";" {
				args[i] = tmuxQuote(arg)
			}
		}
		// One tmux command, so no hook lands between the check and the writes
		args = []string{"if-shell", "-F", "-t", pane, "#{!=:#{@agent_session}," + s.ID + "}", strings.Join(args, " ")}
	}
	_, err := c.Run(args...)
	// Not at /clear's start: its SessionEnd did, and a question since is the new conversation's
	if state == Clear || slices.Contains(TurnBounds, h.Event) && !clearStart {
		if sock := TmuxSocketFromEnv(); sock != "" {
			if dir, derr := QuestionDetailDir(); derr == nil {
				_ = RemoveQuestionDetail(dir, sock, pane)
			}
		}
	}
	return err
}

// Ready records Idle on a pane whose agent shows its input box but ran no hook yet (agy, Codex), as Record with no
// session would; a pane whose agent's hook recorded a state meanwhile (a first prompt) is left alone: the check and
// the writes run as one tmux command.
func Ready(c *tmux.Client, pane string) error {
	stamp := strconv.FormatInt(now().Unix(), 10)
	set, unset := "set-option -p -t "+pane+" ", "set-option -pu -t "+pane+" "
	cmds := []string{set + "@agent_since " + stamp, set + OptActive + " " + stamp, set + "@agent_state " + Idle,
		"set-option -pF -t " + pane + " @agent_cmd '#{pane_current_command}'"}
	for _, o := range []string{OptSocket, OptPID, "@agent_session", "@agent_transcript"} {
		cmds = append(cmds, unset+o)
	}
	_, err := c.Run("if-shell", "-F", "-t", pane, "#{?#{&&:#{@agent_state},#{==:#{@agent_cmd},#{pane_current_command}}},0,1}", strings.Join(cmds, " ; "))
	return err
}

// Nested reports a Claude hook (pid: its CLAUDE_PID) from a claude running below the pane's registered one
// (OptPID), such as a `claude -p` from its Bash tool: it inherits the pane's TMUX_PANE but isn't its agent.
// A registered claude that is gone, or isn't an ancestor, doesn't hold the pane; a hook without a pid is never nested.
func Nested(c *tmux.Client, pane, pid string) (bool, error) {
	if pid == "" {
		return false, nil
	}
	registered, err := c.Run("display-message", "-t", pane, "-p", "#{"+OptPID+"}")
	if err != nil {
		return false, err
	}
	registered = strings.TrimSpace(registered)
	if registered == "" || registered == pid {
		return false, nil
	}
	out, err := exec.Command("ps", "-A", "-o", "pid=", "-o", "ppid=").Output()
	if e, ok := errors.AsType[*exec.ExitError](err); ok && len(e.Stderr) > 0 {
		return false, fmt.Errorf("agent: ps: %s", strings.Join(strings.Fields(string(e.Stderr)), " "))
	}
	if err != nil {
		return false, fmt.Errorf("agent: ps: %w", err)
	}
	return descends(string(out), pid, registered)
}

// CodexBelow reports this process, a hook, run by the codex in front in pane (ownCodex), not by a codex exec its shell
// runs nor the shared app-server daemon, which runs other panes' hooks. A codex nested in another agent (a Claude's
// codex review) is that agent's, not its pane's. A pane gone is false.
func CodexBelow(c *tmux.Client, pane string) (bool, error) {
	out, err := c.Run("display-message", "-p", "-t", pane, "#{pane_pid}\t#{pane_current_command}")
	pid, command, _ := strings.Cut(strings.TrimRight(out, "\n"), "\t")
	// A pane gone: the shared app-server daemon keeps the TMUX_PANE of the pane that started it
	gone := err != nil && strings.Contains(err.Error(), "can't find pane")
	if gone || tmux.IsNoServer(err) || tmux.IsNoSession(err) || err == nil && (pid == "" || !isCodex(command)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ps, err := processes()
	if err != nil {
		return false, fmt.Errorf("agent: ps: %w", err)
	}
	return ownCodex(string(ps), strconv.Itoa(os.Getpid()), pid)
}

// processes lists every process as "pid ppid comm" lines; tests replace it.
var processes = func() ([]byte, error) {
	return exec.Command("ps", "-A", "-o", "pid=", "-o", "ppid=", "-o", "comm=").Output()
}

// ownCodex reports the nearest codex above process pid, in ps's "pid ppid comm" lines, being panePID or running below
// it with no other codex up to it; a pid ps doesn't list is an error.
func ownCodex(ps, pid, panePID string) (bool, error) {
	parent, codex := map[string]string{}, map[string]bool{}
	for line := range strings.Lines(ps) {
		if f := strings.Fields(line); len(f) >= 3 {
			parent[f[0]] = f[1]
			codex[f[0]] = isCodex(filepath.Base(strings.Join(f[2:], " ")))
		}
	}
	if _, ok := parent[pid]; !ok {
		return false, fmt.Errorf("agent: ps doesn't list process %s", pid)
	}
	// Bounded: ps lists processes over time, so a pid reused meanwhile could close a loop
	p := parent[pid]
	for i := 0; i < len(parent) && p != "" && !codex[p]; i++ {
		p = parent[p]
	}
	if !codex[p] {
		return false, nil
	}
	if p == panePID {
		return true, nil
	}
	for i, q := 0, parent[p]; i < len(parent) && q != "" && !codex[q]; i, q = i+1, parent[q] {
		if q == panePID {
			return true, nil
		}
	}
	return false, nil
}

// descends reports process pid running below ancestor in ps's "pid ppid" lines; a pid ps doesn't list (the
// hook's own claude runs) is an error.
func descends(ps, pid, ancestor string) (bool, error) {
	parent := map[string]string{}
	for line := range strings.Lines(ps) {
		if f := strings.Fields(line); len(f) == 2 {
			parent[f[0]] = f[1]
		}
	}
	if _, ok := parent[pid]; !ok {
		return false, fmt.Errorf("agent: ps doesn't list process %s", pid)
	}
	// Bounded: ps lists processes over time, so a pid reused meanwhile could close a loop
	for i, p := 0, parent[pid]; i < len(parent) && p != ""; i, p = i+1, parent[p] {
		if p == ancestor {
			return true, nil
		}
	}
	return false, nil
}

// OptActive is the pane option holding when (unix seconds) the agent last ran a hook: a finished tool call, its
// own or a subagent's, or a turn's start or end. A working agent whose hooks and screen both stay still makes no progress.
const OptActive = "@agent_active"

// Touch stamps the pane's OptActive alone, for a subagent's hook event, which leaves the pane's state alone.
func Touch(c *tmux.Client, pane string) error {
	_, err := c.Run("set-option", "-p", "-t", pane, OptActive, strconv.FormatInt(now().Unix(), 10))
	return err
}

// DialogGone records state (Idle or Working) on a pane whose dialog closed without a hook (Claude fires
// none when it's answered No or Esc), unsetting @agent_question; since is the @agent_since read with the
// waiting state. A pane whose state changed since (its @agent_since moved) is left alone: the check and the
// writes run as one tmux command.
func DialogGone(c *tmux.Client, pane, state, since string) error {
	cond := "#{&&:#{==:#{@agent_state}," + Waiting + "},#{==:#{@agent_since}," + since + "}}"
	return settle(c, pane, cond, state)
}

// Interrupted records Idle on a working pane whose turn Esc ended (Claude fires no hook for it), unless a
// hook moved it since: since and prompts are the @agent_since and @agent_prompts read with the working
// state, as a new prompt keeps it working without moving @agent_since.
func Interrupted(c *tmux.Client, pane, since, prompts string) error {
	cond := "#{&&:#{==:#{@agent_state}," + Working + "},#{&&:#{==:#{@agent_since}," + since + "},#{==:#{@agent_prompts}," + prompts + "}}}"
	return settle(c, pane, cond, Idle)
}

// Cleared records Waiting on NotReady, with no session, on a pane /clear left without a state, when the next
// conversation's start hook is late: no dev agent command finds a pane without one. A pane a hook recorded meanwhile,
// or that command (the agent's) no longer runs in, is left alone: the check and the writes run as one tmux command.
func Cleared(c *tmux.Client, pane, command string) error {
	stamp := strconv.FormatInt(now().Unix(), 10)
	cond := "#{&&:#{==:#{@agent_state},},#{==:#{pane_current_command}," + strings.NewReplacer(",", "#,", "}", "#}").Replace(command) + "}}"
	set := strings.Join([]string{
		"set-option -p -t " + pane + " @agent_state " + Waiting,
		"set-option -p -t " + pane + " @agent_waiting_for " + NotReady,
		"set-option -p -t " + pane + " @agent_since " + stamp,
		"set-option -p -t " + pane + " " + OptActive + " " + stamp,
		"set-option -pF -t " + pane + " @agent_cmd '#{pane_current_command}'",
	}, " ; ")
	_, err := c.Run("if-shell", "-F", "-t", pane, cond, set)
	return err
}

// ClearedReady records Idle on a pane still as Cleared left it, its screen now showing an empty input box.
func ClearedReady(c *tmux.Client, pane string) error {
	return settle(c, pane, "#{&&:#{==:#{@agent_state},"+Waiting+"},#{==:#{@agent_waiting_for},"+NotReady+"}}", Idle)
}

// AgyLastReply is the last reply of the turn agy's transcript (transcript_full.jsonl, path) ends on: its last model
// response with text after the last user input; "" when it has none. Only the transcript's last agyTail bytes are read.
func AgyLastReply(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("agent: agy transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("agent: agy transcript: %w", err)
	}
	from := max(0, info.Size()-agyTail)
	// One byte more: whether the tail starts a line
	at := max(0, from-1)
	data := make([]byte, info.Size()-at)
	if _, err := f.ReadAt(data, at); err != nil {
		return "", fmt.Errorf("agent: agy transcript: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data[from-at:])), "\n")
	if from > 0 && data[0] != '\n' {
		// Its first line is cut
		lines = lines[1:]
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] == "" {
			continue
		}
		var step struct {
			Source  string `json:"source"`
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		if json.Unmarshal([]byte(lines[i]), &step) != nil {
			return "", fmt.Errorf("agent: agy transcript %s: a line isn't JSON", path)
		}
		switch {
		case step.Type == "USER_INPUT":
			return "", nil
		case step.Source == "MODEL" && step.Type == "PLANNER_RESPONSE" && step.Content != "":
			return step.Content, nil
		}
	}
	if from > 0 {
		return "", fmt.Errorf("agent: agy transcript %s: no reply nor prompt in its last %d bytes", path, agyTail)
	}
	return "", nil
}

// agyTail is how much of a transcript's end AgyLastReply and the *LastModel readers read.
const agyTail = 1 << 20

// AgyLastModel reads the model of the latest non-synthetic PLANNER_RESPONSE in agy's transcript (path), or "" if unavailable.
func AgyLastModel(path string) string {
	lines := tailJSONLLines(path, agyTail)
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] == "" {
			continue
		}
		var step struct {
			Source string `json:"source"`
			Type   string `json:"type"`
			Model  string `json:"model"`
		}
		if json.Unmarshal([]byte(lines[i]), &step) == nil && step.Source == "MODEL" && step.Type == "PLANNER_RESPONSE" {
			if m := validModelName(step.Model); m != "" {
				return m
			}
		}
	}
	return ""
}

// ClaudeLastModel reads the model of the latest non-synthetic assistant entry in Claude's JSONL transcript (path), or "" if unavailable.
func ClaudeLastModel(path string) string {
	lines := tailJSONLLines(path, agyTail)
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] == "" {
			continue
		}
		var entry struct {
			Type    string `json:"type"`
			Message struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(lines[i]), &entry) == nil && entry.Type == "assistant" {
			if m := validModelName(entry.Message.Model); m != "" {
				return m
			}
		}
	}
	return ""
}

// CodexLastModel reads the model of the latest turn in Codex's transcript (path), or "" if unavailable.
func CodexLastModel(path string) string {
	lines := tailJSONLLines(path, agyTail)
	for i := len(lines) - 1; i >= 0; i-- {
		var entry struct {
			Type    string `json:"type"`
			Payload struct {
				Model string `json:"model"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(lines[i]), &entry) == nil && entry.Type == "turn_context" {
			if m := validModelName(entry.Payload.Model); m != "" {
				return m
			}
		}
	}
	return ""
}

// CodexRollout is the rollout file and the turn id a Codex hook's input names, both "" unless it names both and the
// codex in front in pane ran the hook (CodexBelow) for its own thread: a subagent's or a nested codex exec's turn ends
// while the pane's still runs.
func CodexRollout(c *tmux.Client, pane string, input []byte) (rollout, turn string, err error) {
	var in struct {
		Agent string `json:"agent_id"`
		Turn  string `json:"turn_id"`
	}
	s := HookSession(input)
	if s.ID == "" || json.Unmarshal(input, &in) != nil || in.Agent != "" || !safeID.MatchString(in.Turn) || !strings.HasSuffix(s.Transcript, "-"+s.ID+".jsonl") {
		return "", "", nil
	}
	own, err := CodexBelow(c, pane)
	if err != nil || !own {
		return "", "", err
	}
	return s.Transcript, in.Turn, nil
}

// CodexTurnEnded reports that a Codex rollout (path, OptCodexRollout) holds the end of the pane's own turn (turn,
// OptCodexTurn), written since the pane's last hook (active, OptActive), and no later turn still runs. Another pane
// resuming the same thread writes to the same file: its turns' ends say nothing of this one's. Codex writes an end for
// every turn, also a refused, failed or interrupted one, which runs no Stop hook, and writes a prompt's turn start
// before its hook. Whatever can't be read proves nothing: false.
func CodexTurnEnded(path, turn, active string) bool {
	since, err := strconv.ParseInt(active, 10, 64)
	if err != nil || turn == "" {
		return false
	}
	ended := map[string]bool{}
	lines := tailJSONLLines(path, agyTail)
	for i := len(lines) - 1; i >= 0; i-- {
		var entry struct {
			Timestamp time.Time `json:"timestamp"`
			Type      string    `json:"type"`
			Payload   struct {
				Type string `json:"type"`
				Turn string `json:"turn_id"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(lines[i]), &entry) != nil {
			return false // half written: it may be the next turn's start
		}
		if entry.Type != "event_msg" {
			continue
		}
		switch entry.Payload.Type {
		case "task_started":
			if entry.Payload.Turn == "" || !ended[entry.Payload.Turn] {
				return false
			}
		case "task_complete", "turn_aborted":
			if entry.Payload.Turn == turn {
				return !entry.Timestamp.Before(time.Unix(since, 0))
			}
			ended[entry.Payload.Turn] = true
		}
	}
	return false
}

// validModelName trims raw and skips empty or synthetic placeholder tags (such as Claude's "<synthetic>").
func validModelName(raw string) string {
	m := strings.TrimSpace(raw)
	if m == "" || (strings.HasPrefix(m, "<") && strings.HasSuffix(m, ">")) {
		return ""
	}
	return m
}

func tailJSONLLines(path string, maxBytes int64) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	from := max(int64(0), info.Size()-maxBytes)
	at := max(int64(0), from-1)
	data := make([]byte, info.Size()-at)
	if _, err := f.ReadAt(data, at); err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(data[from-at:])), "\n")
	if from > 0 && data[0] != '\n' && len(lines) > 0 {
		lines = lines[1:]
	}
	return lines
}

// AgyPermission records a working agy pane as waiting on the permission prompt its screen shows (agy fires no
// hook for one; screen.AgyPermission reads its tool, what it asks to run and its title) and q, that question, unless
// a hook moved it since: since, prompts and active are the @agent_since, @agent_prompts and @agent_active read with
// the working state (a tool call's end, once its prompt was approved, only stamps @agent_active). recorded reports the
// pane now waits on it.
func AgyPermission(c *tmux.Client, pane, since, prompts, active, tool, what, title string) (q Question, recorded bool, err error) {
	fallbackTool := "command"
	if what == "" {
		fallbackTool = "dialog"
	}
	truncated := len([]rune(what)) > maxDetail || len([]rune(title)) > maxDetail
	// The question in the same tmux command as the state, and optClaim marking this write: two checks
	// reading the same prompt in one second (agy-dialog, the boss inbox) record and report it once
	mark := "agy-dialog-" + strconv.FormatInt(now().UnixNano(), 10)
	q = Question{Tool: cmp.Or(tool, fallbackTool), Nonce: mark, Truncated: truncated, Description: cut(title)}
	if what != "" && (strings.Contains(strings.ToLower(title), "file") || tool == "File access") {
		q.File = cut(what)
	} else {
		q.Command = cut(what)
	}
	data, err := json.Marshal(q)
	if err != nil {
		return q, false, err
	}
	cond := "#{&&:#{==:#{@agent_state}," + Working + "},#{&&:#{==:#{@agent_since}," + since + "},#{&&:#{==:#{@agent_prompts}," + prompts +
		"},#{==:#{" + OptActive + "}," + active + "}}}}"
	set := strings.Join([]string{
		"set-option -p -t " + pane + " @agent_state " + Waiting,
		"set-option -p -t " + pane + " @agent_since " + strconv.FormatInt(now().Unix(), 10),
		"set-option -p -t " + pane + " @agent_waiting_for " + PermissionPrompt,
		"set-option -p -t " + pane + " " + OptQuestion + " " + tmuxQuote(string(data)),
		"set-option -p -t " + pane + " " + optClaim + " " + mark,
	}, " ; ")
	if _, err := c.Run("if-shell", "-F", "-t", pane, cond, set); err != nil {
		return q, false, err
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{"+optClaim+"}")
	return q, err == nil && strings.TrimSpace(out) == mark, err
}

// OptAgyAnswered is the pane option holding the @agent_since of the agy question whose PostToolUse came before agy
// drew its input box again: its screen settles it.
const OptAgyAnswered = "@agent_agy_answered"

// optClaim is the pane option naming the last AgyPermission write.
const optClaim = "@agent_agy_claim"

// tmuxQuote is s as one double-quoted word of a tmux command: \, " and $ escaped (no environment expanded).
func tmuxQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`).Replace(s) + `"`
}

// settle records state on pane, unsetting @agent_question, when the format cond holds: the check and the
// writes run as one tmux command.
func settle(c *tmux.Client, pane, cond, state string) error {
	set := strings.Join([]string{
		"set-option -p -t " + pane + " @agent_state " + state,
		"set-option -p -t " + pane + " @agent_since " + strconv.FormatInt(now().Unix(), 10),
		"set-option -pu -t " + pane + " " + OptQuestion,
	}, " ; ")
	_, err := c.Run("if-shell", "-F", "-t", pane, cond, set)
	return err
}

// TurnBounds are the hook events starting or ending a turn, which end any dialog in it.
var TurnBounds = []string{"SessionStart", "UserPromptSubmit", "Stop", "StopFailure"}

// now is the clock @agent_since reads; tests replace it.
var now = time.Now

// Trusted is state when the process that recorded it (stateCmd) still runs in the pane, else "".
func Trusted(state, stateCmd, command string) string {
	if stateCmd == "" || stateCmd != command || isGrok(command) {
		return ""
	}
	return state
}

// ProofEnv, set in a dev run's environment (exported before a private tmux server starts, so its panes
// have it), marks a proof or test run: dev restores no saved sessions and starts claude without Remote Control.
const ProofEnv = "DEV_PROOF"

// MarkerEnv holds the kind of the agent dev started in a pane, in its environment and its shells': what only the
// user may run refuses under it (InAgent), also for agents that set no $CLAUDECODE.
const MarkerEnv = "DEV_AGENT"

// CodexManagerEnv marks a Codex manager launch so role guards fail closed even without TMUX_PANE or MarkerEnv.
const CodexManagerEnv = "DEV_CODEX_MANAGER"

// OpenBotMarkerEnv is OpenBot's own bot marker; BotMarkerEnv is the neutral one.
const OpenBotMarkerEnv = "OPENBOT_AGENT_PROCESS"

func InOpenBot() bool { return os.Getenv(OpenBotMarkerEnv) != "" && os.Getenv(CodexManagerEnv) == "" }

// BotMarkerEnv, nonempty, marks a bot's call to dev bot (any bot, not only OpenBot).
const BotMarkerEnv = "DEV_BOT_PROCESS"

// InBot reports a bot marker set: such a caller may only use dev bot and a few reads.
func InBot() bool { return os.Getenv(BotMarkerEnv) != "" || InOpenBot() }

// InDevAgent reports running under Claude Code or an agent dev started.
func InDevAgent() bool {
	return os.Getenv("CLAUDECODE") != "" || os.Getenv(MarkerEnv) != "" || os.Getenv(CodexManagerEnv) != ""
}

// BotCaller reports a caller that bot-only commands accept: OpenBot's marker anywhere, or BotMarkerEnv outside a dev
// agent's session.
func BotCaller() bool { return InOpenBot() || (os.Getenv(BotMarkerEnv) != "" && !InDevAgent()) }

// Marked is the shell line running cmd with MarkerEnv set for it alone: the shell's own is emptied first, as a tmux
// server an agent started hands every pane its marker (export, not unset, is fish's too).
func Marked(kind, cmd string, trimpath bool) string {
	line := MarkerEnv + "=" + kind + " " + cmd
	if trimpath {
		const flags = `-trimpath${_dev_go_flags:+ $_dev_go_flags}`
		if kind == Codex {
			// Codex filters its shells' environment. A trailing space protects a final quote in the raw value.
			line += ` -c "shell_environment_policy.set.GOFLAGS=` + flags + ` "`
		}
		// A subshell hides the agent from tmux. Keep the command in the foreground and GOFLAGS local to it.
		line = `_dev_go_flags=$(command go env GOFLAGS) && GOFLAGS="` + flags + `" ` + line +
			` && unset _dev_go_flags || { unset _dev_go_flags; false; }`
	}
	return "export " + MarkerEnv + "= && " + line
}

// VersionEnv holds, in a boss coordinator's environment, the version of the dev that started it and wrote its prompt.
const VersionEnv = "DEV_BOSS_VERSION"

// ToolMarkers are the variables Codex and Antigravity set in the shells of their tool calls, whoever started them:
// Codex the thread's id in each and CODEX_SANDBOX in a sandboxed command, Antigravity its own in each. Neither app sets
// them in the terminal it gives the user. Not every CODEX_*: CODEX_HOME and others are the user's own settings.
var ToolMarkers = tmux.ToolMarkers

// IsToolMarker reports kv, a KEY=value of an environment, setting one of ToolMarkers.
func IsToolMarker(kv string) bool { return tmux.IsToolMarker(kv) }

// InAgent reports running under Claude Code, Codex or Antigravity, an agent dev started, or a bot. ToolMarkers count
// here, not in InDevAgent: a bot built on Codex or Antigravity stays a BotCaller.
func InAgent() bool {
	return InBot() || InDevAgent() || slices.ContainsFunc(ToolMarkers, func(k string) bool { return os.Getenv(k) != "" })
}

// Claude is the agent kind whose sessions `dev state` records.
const Claude = "claude"

// Codex, Agy (Antigravity's CLI) and OpenCode (workers only) are the other agent kinds dev agent start can open.
const (
	Codex    = "codex"
	Agy      = "agy"
	OpenCode = "opencode"
)

// WorkerBashOutputLimit is the BASH_MAX_OUTPUT_LENGTH a worker's Bash tool runs with: command results longer
// than this are saved to a file; the worker gets their start and the path.
const WorkerBashOutputLimit = "12000"

// ClaudeArgv is claude's argv with args, its Remote Control session named session. Not --name: that pins
// the pane title to the name, leaving the sidebar and previews no task title. Joined with =, as the name
// is optional: a name starting with - would be taken for a flag. A worker (a new session dev agent start
// opens from a pane; workerExe is its dev, "" for any other claude) starts without Remote Control, session unused, even
// under remoteControlAtStartup: --settings outranks the user's settings. Every claude under DEV_PROOF (a proof or test
// run) starts the same way. A worker also gets Hooks.
func ClaudeArgv(session, workerExe string, args ...string) []string {
	argv := append([]string{Claude}, args...)
	proof := os.Getenv(ProofEnv) != ""
	switch {
	case workerExe != "":
		data, err := json.Marshal(map[string]any{"hooks": Hooks(workerExe), "remoteControlAtStartup": false, "env": map[string]string{"BASH_MAX_OUTPUT_LENGTH": WorkerBashOutputLimit}})
		if err != nil {
			panic(err) // maps of strings, bools and ints always marshal
		}
		return append(argv, "--settings", string(data))
	case proof && slices.Contains(args, "--settings"):
		return argv // the caller's settings carry remoteControlAtStartup:false
	case proof:
		return append(argv, "--settings", `{"remoteControlAtStartup":false}`)
	}
	return append(argv, "--remote-control="+session)
}

// pageHookTimeout, in seconds, outlasts the day a question waits on the page at most (pageask.Limit).
const pageHookTimeout = 24*60*60 + 60

// Hooks is the hooks setting of a Claude dev starts, beside the user's own hooks: exe's dev state after a compaction, which
// brings back its standing rules or a boss's list, and dev question --page, which asks its questions on the manager page.
func Hooks(exe string) map[string]any {
	on := func(matcher string, hook map[string]any) []any {
		hook["type"] = "command"
		return []any{map[string]any{"matcher": matcher, "hooks": []any{hook}}}
	}
	return map[string]any{
		"SessionStart": on("compact", map[string]any{"command": tmux.ShellJoin(exe, "state", "idle"), "timeout": 5}),
		"PreToolUse": on(AskUserQuestion, map[string]any{"command": tmux.ShellJoin(exe, "question", "--page"), "timeout": pageHookTimeout,
			"statusMessage": "The question waits on the manager page (dev)"}),
	}
}

// CodexApprovalHook returns the -c flag value for a Codex approval hook. The text is trusted by its hash, so a change needs
// the user's trust again.
func CodexApprovalHook(exe string) []string {
	command := codexApprovalCommand(exe)
	// TOML basic string: first every \ becomes \\, then every " becomes \"
	tomlCommand := strings.ReplaceAll(command, `\`, `\\`)
	tomlCommand = strings.ReplaceAll(tomlCommand, `"`, `\"`)
	value := `hooks.PermissionRequest=[{hooks=[{type="command",command="` + tomlCommand + `",timeout=` + strconv.Itoa(pageHookTimeout) + `}]}]`
	return []string{"-c", value}
}

func codexApprovalCommand(exe string) string {
	return tmux.ShellJoin(exe, "question", "--codex")
}

// CodexApprovalHash is the trusted_hash Codex writes for CodexApprovalHook(exe) once the user trusts it: hook_hash in
// its hooks/src/engine/discovery.rs, as of 0.179.0. A Codex that counts it another way leaves the hook untrusted to dev.
func CodexApprovalHash(exe string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	// Compact, its keys in order. Strings and numbers always encode
	_ = enc.Encode(map[string]any{"event_name": "permission_request", "hooks": []any{
		map[string]any{"type": "command", "command": codexApprovalCommand(exe), "timeout": pageHookTimeout, "async": false},
	}})
	return fmt.Sprintf("sha256:%x", sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n"))))
}

// Efforts are the levels claude's --effort takes.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// CodexEfforts are the reasoning levels in codex's model catalog (codex debug models); each model takes some.
var CodexEfforts = []string{"low", "medium", "high", "xhigh", "max", "ultra"}

// CodexModels reads codex debug models' catalog: each model's slug and the reasoning levels it takes.
func CodexModels(catalog []byte) (map[string][]string, error) {
	var c struct {
		Models []struct {
			Slug   string `json:"slug"`
			Levels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if err := json.Unmarshal(catalog, &c); err != nil {
		return nil, fmt.Errorf("agent: codex model catalog: %w", err)
	}
	if len(c.Models) == 0 {
		return nil, errors.New("agent: codex model catalog lists no models")
	}
	models := make(map[string][]string, len(c.Models))
	for _, m := range c.Models {
		if m.Slug == "" {
			return nil, errors.New("agent: codex model catalog has a model without a slug")
		}
		efforts := []string{}
		for _, l := range m.Levels {
			if l.Effort == "" {
				return nil, fmt.Errorf("agent: codex model catalog: %s has a reasoning level without an effort", m.Slug)
			}
			efforts = append(efforts, l.Effort)
		}
		models[m.Slug] = efforts
	}
	return models, nil
}

// OptModel and OptEffort are the session options holding the Start of a session's Claude or Codex.
const (
	OptModel  = "@dev_model"
	OptEffort = "@dev_effort"
)

// Start is the --model and --effort a session's Claude (or Codex) was started with (dev agent start, dev boss); an empty
// field leaves that one to the user's settings.
type Start struct{ Model, Effort string }

// Args are claude's args for s. claude --resume keeps the conversation's model but takes the user's default
// effort, so a resumed conversation gets only --effort.
func (s Start) Args(resumed bool) []string {
	var args []string
	if s.Model != "" && !resumed {
		args = append(args, "--model", s.Model)
	}
	if s.Effort != "" {
		args = append(args, "--effort", s.Effort)
	}
	return args
}

// CodexWritable are codex's args making dirs writable in its workspace-write sandbox (in place of the user's own
// writable_roots), nil for none.
func CodexWritable(dirs []string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	list, err := TOMLValue(dirs)
	return []string{"-c", "sandbox_workspace_write.writable_roots=" + list}, err
}

// CodexMemoryServer names the MCP server CodexMemory gives a Codex.
const CodexMemoryServer = "dev_memory"

// CodexNoSaveProject is the project whose Codex sessions save no memory anywhere.
const CodexNoSaveProject = "vitay"

// CodexMemoryWorkerEnv marks a dev_memory MCP server launched for a Codex worker (enabling read-only
// list/show/search of its own allowed shared project). Never set for bosses, manager, or Vitay.
const CodexMemoryWorkerEnv = "DEV_CODEX_MEMORY_WORKER"

// CodexMemory are codex's args for an MCP server of session's own, dev memory mcp, that saves to shared memory without a
// prompt: it runs outside Codex's sandbox, which keeps the folder closed. Codex gives a server few of its variables, so
// the directories dev uses are passed. Short: a worker's command is typed, and one over TypedMax goes through a start
// file. None for CodexNoSaveProject.
func CodexMemory(project, session string) ([]string, error) {
	return codexMemory(project, session, false)
}

// CodexWorkerMemory is CodexMemory for a Codex worker, adding CodexMemoryWorkerEnv so dev_memory exposes
// read-only list/show/search for the worker's own allowed shared project. Returns nil for CodexNoSaveProject,
// manager, _global, boss sessions, or mismatched/empty project and session names.
func CodexWorkerMemory(project, session string) ([]string, error) {
	if project == "" || session == "" ||
		project == CodexNoSaveProject || session == CodexNoSaveProject || strings.HasPrefix(session, CodexNoSaveProject+"-") ||
		project == "manager" || session == "manager" ||
		project == "_global" ||
		strings.HasPrefix(session, "boss-") ||
		(session != project && !strings.HasPrefix(session, project+"-")) {
		return nil, nil
	}
	return codexMemory(project, session, true)
}

func codexMemory(project, session string, worker bool) ([]string, error) {
	if project == CodexNoSaveProject {
		return nil, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	command, err := TOMLValue(exe)
	if err != nil {
		return nil, err
	}
	args, err := TOMLValue([]string{"memory", "mcp", project, session})
	if err != nil {
		return nil, err
	}
	server := "command=" + command + ",args=" + args + `,default_tools_approval_mode="approve"`
	var env []string
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		if dir := os.Getenv(name); dir != "" {
			value, err := TOMLValue(dir)
			if err != nil {
				return nil, err
			}
			env = append(env, name+"="+value)
		}
	}
	if worker {
		env = append(env, CodexMemoryWorkerEnv+`="1"`)
	}
	if env != nil {
		server += ",env={" + strings.Join(env, ",") + "}"
	}
	return []string{"-c", "mcp_servers." + CodexMemoryServer + "={" + server + "}"}, nil
}

// IsWorktreeGitFile reports whether path is a regular (non-symlink, non-directory) git worktree pointer file
// whose contents start with "gitdir: " (bounded to 4 KiB).
func IsWorktreeGitFile(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	const maxBytes = 4096
	if fi.Size() == 0 || fi.Size() > maxBytes {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return false
	}
	return bytes.HasPrefix(buf, []byte("gitdir: "))
}

// AgyWorktreeSettings are agy's session-scoped --settings args granting read-only access to a linked worktree's
// shared git directory (so sandboxed git status/diff/log work) and its 1-line .git pointer file
// (so read_file on <worktree>/.git does not trigger agy's built-in .git prompt). Because agy's --settings replaces
// permissions.allow from ~/.gemini/antigravity-cli/settings.json rather than merging it, existing permissions from
// settings.json are preserved in the emitted payload. Returns nil outside a linked worktree.
func AgyWorktreeSettings(dir string) ([]string, error) {
	gitDirs, err := worktree.GitDirs(dir)
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return agyWorktreeSettings(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), dir, gitDirs)
}

func agyWorktreeSettings(settingsPath, dir string, gitDirs []string) ([]string, error) {
	if len(gitDirs) < 2 {
		return nil, nil
	}
	extra := []string{"read_file(" + gitDirs[0] + ")"}
	wtDir := dir
	if abs, err := filepath.Abs(wtDir); err == nil {
		wtDir = abs
	}
	if realDir, err := filepath.EvalSymlinks(wtDir); err == nil {
		wtDir = realDir
	}
	gitFile := filepath.Join(wtDir, ".git")
	if IsWorktreeGitFile(gitFile) {
		extra = append(extra, "read_file("+gitFile+")")
	}

	perms := map[string]any{}
	raw, err := os.ReadFile(settingsPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("agent: reading agy settings %s: %w", settingsPath, err)
	}
	if err == nil {
		var root map[string]any
		if err := json.Unmarshal(raw, &root); err != nil {
			return nil, fmt.Errorf("agent: parsing agy settings %s: %w", settingsPath, err)
		}
		if root == nil {
			return nil, fmt.Errorf("agent: agy settings %s: root is not an object", settingsPath)
		}
		if p, ok := root["permissions"]; ok && p != nil {
			pm, ok := p.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("agent: agy settings %s: permissions is not an object", settingsPath)
			}
			perms = pm
		}
	}

	var allow []any
	seen := map[string]bool{}
	if a, ok := perms["allow"]; ok && a != nil {
		list, ok := a.([]any)
		if !ok {
			return nil, fmt.Errorf("agent: agy settings %s: permissions.allow is not an array", settingsPath)
		}
		for _, item := range list {
			allow = append(allow, item)
			if s, ok := item.(string); ok {
				seen[s] = true
			}
		}
	}
	for _, rule := range extra {
		if !seen[rule] {
			allow = append(allow, rule)
			seen[rule] = true
		}
	}
	perms["allow"] = allow

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"permissions": perms}); err != nil {
		return nil, err
	}
	return []string{"--settings", strings.TrimSuffix(buf.String(), "\n")}, nil
}

// TOMLValue is v as a TOML value, for codex -c key=value (which reads a value that isn't TOML as a string).
func TOMLValue(v any) (string, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(map[string]any{"v": v}); err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(buf.String()), "v = "), nil
}

// CodexArgs are codex's args for s: -m, and model_reasoning_effort as a config override (codex has no flag
// for it; a value that isn't TOML is taken as a string).
func (s Start) CodexArgs() []string {
	var args []string
	if s.Model != "" {
		args = append(args, "-m", s.Model)
	}
	if s.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+s.Effort)
	}
	return args
}

// SetOptions is the tmux command recording s on the session at target (OptModel, OptEffort): nil for an empty s.
func (s Start) SetOptions(target string) []string {
	var cmd []string
	for _, o := range [][2]string{{OptModel, s.Model}, {OptEffort, s.Effort}} {
		if o[1] == "" {
			continue
		}
		if cmd != nil {
			cmd = append(cmd, ";")
		}
		cmd = append(cmd, "set-option", "-t", target, o[0], o[1])
	}
	return cmd
}

// CheckExisting refuses s for session, whose Claude already runs, unless each flag given equals what the session
// recorded at its start (OptModel, OptEffort); a flag left out isn't compared, so a retried start is accepted.
func (s Start) CheckExisting(c *tmux.Client, session string) error {
	if s == (Start{}) {
		return nil
	}
	out, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(session), "#{"+OptModel+"}\t#{"+OptEffort+"}")
	if err != nil {
		return err
	}
	model, effort, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\t")
	for _, f := range [][3]string{{"--model", s.Model, model}, {"--effort", s.Effort, effort}} {
		switch flag, given, recorded := f[0], f[1], f[2]; {
		case given == "" || given == recorded:
		case recorded == "":
			return fmt.Errorf("session %s was started without %s, not with %s: --model and --effort only apply to a new session", session, flag, given)
		default:
			return fmt.Errorf("session %s was started with %s %s, not %s: --model and --effort only apply to a new session", session, flag, recorded, given)
		}
	}
	return nil
}

// ResumeCommand is the shell command that restarts an agent of kind in session, without Remote Control
// for a Claude worker (workerExe set, see ClaudeArgv; its subagents on subagent, see SubagentEnv), with start's args
// (Start.Args: for Claude, only --effort when resumed;
// for agy, --model and --effort even when resumed, and a worker's AgyWorktreeSettings for dir): resumed, its
// conversation id when the id is safe to type and the conversation's transcript still exists, else a fresh agent.
func ResumeCommand(kind, id, transcript, session, dir, workerExe, subagent string, start Start) (cmd string, resumed bool, err error) {
	switch kind {
	case Claude:
		args := ResumeArgs(id, transcript)
		resumed = args != nil
		cmd := tmux.ShellJoin(ClaudeArgv(session, workerExe, append(args, start.Args(resumed)...)...)...)
		if workerExe != "" {
			cmd = SubagentEnv(subagent) + cmd
		}
		return cmd, resumed, nil
	case Agy:
		args := ResumeArgs(id, transcript)
		resumed = args != nil
		args = append(args, start.Args(false)...)
		if workerExe != "" {
			settings, err := AgyWorktreeSettings(dir)
			if err != nil {
				return "", false, err
			}
			args = append(args, settings...)
		}
		return tmux.ShellJoin(append([]string{Agy}, args...)...), resumed, nil
	default:
		return "", false, fmt.Errorf("unknown agent %s", kind)
	}
}

// ResumeArgs are claude's args resuming conversation id: nil unless the id is safe to type and its
// transcript still exists.
func ResumeArgs(id, transcript string) []string {
	if !safeID.MatchString(id) {
		return nil
	}
	if _, err := os.Stat(transcript); err != nil {
		return nil
	}
	return []string{"--resume", id}
}

type codexPane struct {
	ID      string `tmux:"pane_id"`
	Command string `tmux:"pane_current_command"`
	Path    string `tmux:"pane_current_path"`
	Boss    string `tmux:"@dev_boss_pane"`
}

// CodexPane finds the pane of the Codex session a hook reports on. envPane, the hook's TMUX_PANE, when its own codex runs
// the hook (CodexBelow) in its directory: a codex running embedded (any -c, as a Codex boss's) runs its hooks itself. Else the
// only pane running codex whose directory is the hook's cwd, a boss's panes left out (its coordinator is embedded): Codex
// runs hooks in its shared app-server daemon, whose TMUX_PANE is the pane that started it, so the hook's environment
// can't say. ok=false: no tmux server or session, no such pane (e.g. Codex's background memory agent) or several in
// that directory. A missing cwd is an error.
func CodexPane(c *tmux.Client, input []byte, envPane string) (pane string, ok bool, err error) {
	var hook struct {
		Cwd string `json:"cwd"`
	}
	if err := json.Unmarshal(input, &hook); err != nil {
		return "", false, fmt.Errorf("agent: hook input: %w", err)
	}
	if hook.Cwd == "" {
		return "", false, errors.New("agent: hook input: no cwd")
	}
	// tmux reports pane paths with symlinks resolved
	cwd, err := filepath.EvalSymlinks(hook.Cwd)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil // no pane is in a deleted directory
	}
	if err != nil {
		return "", false, fmt.Errorf("agent: hook cwd: %w", err)
	}
	if envPane != "" {
		below, err := CodexBelow(c, envPane)
		if err != nil {
			return "", false, err
		}
		if below {
			// Its own codex runs it in another directory only for another session (Codex's background memory agent)
			path, err := c.Run("display-message", "-p", "-t", envPane, "#{pane_current_path}")
			if err != nil {
				return "", false, err
			}
			return envPane, strings.TrimSpace(path) == cwd, nil
		}
	}
	panes, err := tmux.Query[codexPane](c, "list-panes", "-a", "-f", "#{m:codex*,#{pane_current_command}}")
	if tmux.IsNoServer(err) || tmux.IsNoSession(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	for _, p := range panes {
		if !isCodex(p.Command) || p.Path != cwd || p.Boss != "" {
			continue
		}
		// A window linked into several sessions lists its panes once per session
		if pane != "" && pane != p.ID {
			return "", false, nil
		}
		pane = p.ID
	}
	return pane, pane != "", nil
}

// CodexHookPane reports whether envPane, a hook's TMUX_PANE, is the pane of the Codex session whose hook runs in cwd:
// only when that pane's own codex runs the hook (CodexBelow) in the pane's directory. Unlike CodexPane it never matches
// panes by directory, which two sessions can share.
func CodexHookPane(c *tmux.Client, cwd, envPane string) (bool, error) {
	if envPane == "" || !filepath.IsAbs(cwd) {
		return false, nil
	}
	below, err := CodexBelow(c, envPane)
	if err != nil || !below {
		return false, err
	}
	// tmux reports pane paths with symlinks resolved
	cwd, err = filepath.EvalSymlinks(cwd)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("agent: hook cwd: %w", err)
	}
	path, err := c.Run("display-message", "-p", "-t", envPane, "#{pane_current_path}")
	// Only tmux's own line end comes off: a space or a line end can close a folder's name
	return err == nil && strings.TrimSuffix(path, "\n") == cwd, err
}

// Pane is a pane as the sidebar lists it (list-panes -a).
type Pane struct {
	Session  string `tmux:"session_name"`
	Window   int    `tmux:"window_index"`
	ID       string `tmux:"pane_id"`
	Path     string `tmux:"pane_current_path"`
	Title    string `tmux:"pane_title"`
	Command  string `tmux:"pane_current_command"`
	State    string `tmux:"@agent_state"`
	StateCmd string `tmux:"@agent_cmd"`
	Cost     string `tmux:"@agent_cost"`
}

// Agent is a session's detected agent pane.
type Agent struct {
	Pane  Pane
	Label string // "Claude", "Codex", "Agy" or "OpenCode"
	State string // hook state, only when @agent_cmd matches the pane's command; else ""
	// Cost is @agent_cost in USD, only for a hook-registered Claude pane (@agent_cmd ties it to the process)
	Cost   float64
	CostOK bool
}

// Detect finds the agent among one session's panes: in window 1, excluding sidebarPane, the pane whose
// command equals its @agent_cmd (hook-registered Claude), else agy, else OpenCode, else one whose command is codex or codex-*.
func Detect(panes []Pane, sidebarPane string) (Agent, bool) {
	var codex, agy, opencode *Pane
	for i := range panes {
		p := &panes[i]
		if p.Window != 1 || p.ID == sidebarPane {
			continue
		}
		if AgyCommand(p.Command) {
			if agy == nil {
				agy = p
			}
			continue
		}
		if OpenCodeCommand(p.Command) {
			if opencode == nil {
				opencode = p
			}
			continue
		}
		if isCodex(p.Command) {
			if codex == nil {
				codex = p
			}
			continue
		}
		if p.StateCmd != "" && p.Command == p.StateCmd && ClaudeCommand(p.Command) {
			a := Agent{Pane: *p, Label: "Claude", State: p.State}
			a.Cost, a.CostOK = ParseCost(p.Cost)
			return a, true
		}
	}
	if agy != nil {
		return Agent{Pane: *agy, Label: "Agy", State: Trusted(agy.State, agy.StateCmd, agy.Command)}, true
	}
	if opencode != nil {
		return Agent{Pane: *opencode, Label: "OpenCode", State: Trusted(opencode.State, opencode.StateCmd, opencode.Command)}, true
	}
	if codex == nil {
		return Agent{}, false
	}
	return Agent{Pane: *codex, Label: "Codex", State: Trusted(codex.State, codex.StateCmd, codex.Command)}, true
}

// ClaudeCommand excludes other agents from Claude screen reading and hook state.
func ClaudeCommand(command string) bool {
	return !isCodex(command) && !AgyCommand(command) && !OpenCodeCommand(command) && !isGrok(command)
}

// OpenCodeCommand reports a pane running OpenCode's TUI.
func OpenCodeCommand(command string) bool { return command == OpenCode }

// isGrok matches a pane dev treats as plain: an older dev state may have left hook state on it.
func isGrok(command string) bool {
	return command == "grok" || strings.HasPrefix(command, "grok-")
}

// AgyCommand reports a pane running agy, Antigravity's CLI.
func AgyCommand(command string) bool { return command == Agy }

// CodexCommand reports a pane running codex (or a versioned codex-* binary).
func CodexCommand(command string) bool { return isCodex(command) }

func isCodex(command string) bool {
	return command == "codex" || strings.HasPrefix(command, "codex-")
}

// AgyModels are the model slugs in agy models' output: each line's first tab-separated field.
func AgyModels(out string) []string {
	var slugs []string
	for l := range strings.Lines(out) {
		if slug, _, ok := strings.Cut(l, "\t"); ok {
			slugs = append(slugs, slug)
		}
	}
	return slugs
}

// OptContext is the pane option holding the share of Claude's context window in use (whole percent), from its
// status line.
const OptContext = "@agent_context"

// Status is what a Claude status line's stdin says of its session: cost.total_cost_usd and
// context_window.used_percentage, each ok=false when missing, malformed or negative; and of its account: rate_limits.
type Status struct {
	SessionID string
	Cost      float64
	CostOK    bool
	Context   int
	ContextOK bool
	// FiveHour and SevenDay are zero when missing or malformed
	FiveHour, SevenDay RateLimit
}

// RateLimit is one window of a Claude status line's rate_limits.
type RateLimit struct {
	UsedPct  float64
	ResetsAt int64 // Unix seconds
}

// ParseStatus reads a Claude status line's stdin, each field on its own: one of another type doesn't hide
// the other.
func ParseStatus(input []byte) Status {
	var cost struct {
		Cost struct {
			USD *float64 `json:"total_cost_usd"`
		} `json:"cost"`
	}
	var context struct {
		Context struct {
			Used *float64 `json:"used_percentage"`
		} `json:"context_window"`
	}
	var session struct {
		ID string `json:"session_id"`
	}
	var st Status
	if json.Unmarshal(input, &session) == nil {
		st.SessionID = session.ID
	}
	if json.Unmarshal(input, &cost) == nil && cost.Cost.USD != nil && *cost.Cost.USD >= 0 {
		st.Cost, st.CostOK = *cost.Cost.USD, true
	}
	if json.Unmarshal(input, &context) == nil && context.Context.Used != nil && *context.Context.Used >= 0 {
		st.Context, st.ContextOK = int(math.Round(*context.Context.Used)), true
	}
	var limits struct {
		Windows struct {
			FiveHour json.RawMessage `json:"five_hour"`
			SevenDay json.RawMessage `json:"seven_day"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(input, &limits) == nil {
		st.FiveHour, st.SevenDay = parseRateLimit(limits.Windows.FiveHour), parseRateLimit(limits.Windows.SevenDay)
	}
	return st
}

func parseRateLimit(raw json.RawMessage) RateLimit {
	var w struct {
		Used     *float64 `json:"used_percentage"`
		ResetsAt int64    `json:"resets_at"`
	}
	if json.Unmarshal(raw, &w) != nil || w.Used == nil || *w.Used < 0 || w.ResetsAt <= 0 {
		return RateLimit{}
	}
	return RateLimit{UsedPct: min(*w.Used, 100), ResetsAt: w.ResetsAt}
}

// RecordStatus writes st to the pane's @agent_cost and OptContext in one tmux call, unsetting what it lacks:
// the last value would show as current.
func RecordStatus(c *tmux.Client, pane string, st Status) error {
	cost := []string{"set-option", "-pu", "-t", pane, "@agent_cost"}
	if st.CostOK {
		cost = []string{"set-option", "-p", "-t", pane, "@agent_cost", strconv.FormatFloat(st.Cost, 'f', -1, 64)}
	}
	context := []string{"set-option", "-pu", "-t", pane, OptContext}
	if st.ContextOK {
		context = []string{"set-option", "-p", "-t", pane, OptContext, strconv.Itoa(st.Context)}
	}
	_, err := c.Run(append(append(cost, ";"), context...)...)
	return err
}

// ParseCost reads an @agent_cost value; ok=false when unset, malformed, negative or not finite.
func ParseCost(v string) (float64, bool) {
	usd, err := strconv.ParseFloat(v, 64)
	if err != nil || usd < 0 || math.IsInf(usd, 0) || math.IsNaN(usd) {
		return 0, false
	}
	return usd, true
}
