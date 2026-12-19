package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/spent"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

var states = []string{agent.Working, agent.Waiting, agent.Idle, agent.Clear, agent.ToolFailed}

func newStateCmd() *cobra.Command {
	var codex, agy bool
	cmd := &cobra.Command{
		Use:   "state <working|waiting|idle|clear|tool-failed>",
		Short: "Claude, Codex or agy hook: record the agent state on its tmux pane (or a desktop app session's hook file)",
		Args: cobra.MatchAll(cobra.ExactArgs(1), func(_ *cobra.Command, args []string) error {
			if !slices.Contains(states, args[0]) {
				return fmt.Errorf("unknown state %q, want one of %v", args[0], states)
			}
			return nil
		}),
		RunE: func(cmd *cobra.Command, args []string) error {
			launch := os.Getenv(herd.CodexManagerEnv)
			manager := codex && launch != ""
			if !manager && os.Getenv("GROK_HOOK_EVENT") != "" { // Ignore legacy hooks, including those imported from Claude.
				return nil
			}
			state := args[0]
			pane := os.Getenv("TMUX_PANE")
			if pane == "" && (agy || !codex && !desktop.InApp()) {
				return nil
			}
			input, err := io.ReadAll(cmd.InOrStdin())
			if manager && (err != nil || !validManagerInput(state, input)) {
				cause := errors.Join(errors.New("invalid Codex manager hook input"), err)
				if state == agent.Working {
					refuseManager(cmd, "UserPromptSubmit", cause)
				} else {
					cause = errors.Join(cause, invalidateManagerStart(tmux.New(), launch, pane))
					fmt.Fprintln(cmd.ErrOrStderr(), cause)
					refuseManager(cmd, "SessionStart", cause)
				}
				return nil
			}
			if err != nil && agy {
				// agy's hooks report an error only on stderr, never through the exit status: how agy takes one is unknown
				fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
				return nil
			}
			if err != nil {
				return err
			}
			c := tmux.New()
			rawInput := input
			var agyBackgrounded bool
			if agy {
				// agy reads a hook's stdout as its decision ({} on PreToolUse denies the tool call): only runAgyHooks' output and
				// the memory refusal go there. Before the pane is read: a failing tmux must not let the call through
				if deny, err := inbox.AgyMemoryDeny(input); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: memory: "+err.Error())
				} else if deny != "" {
					fmt.Fprintln(cmd.OutOrStdout(), deny)
					return nil
				}
				command, err := c.Run("display-message", "-p", "-t", pane, "#{pane_current_command}")
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
					return nil
				}
				if !agent.AgyCommand(strings.TrimSpace(command)) {
					// An agy -p another agent runs in its pane inherits the pane's TMUX_PANE, but isn't its agent
					return nil
				}
				var rec bool
				if input, state, rec, agyBackgrounded = agyState(cmd, c, pane, input, state); !rec {
					out, _, _ := runAgyHooks(cmd, c, pane, rawInput)
					printHook(cmd, c, pane, out, true)
					return nil
				}
			}
			if pane == "" && !codex {
				// A desktop app session: its hook file stands in for the pane's options
				dir, err := desktop.HookDir()
				if err == nil {
					err = desktop.RecordState(dir, state, input, time.Now())
				}
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
				}
				out, err := desktopBossTodo(cmd, input)
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: todo: "+err.Error())
				}
				if out != "" {
					fmt.Fprintln(cmd.OutOrStdout(), out)
				}
				return nil
			}
			state, ok, err := agent.Resolve(state, input)
			if err != nil {
				// A failing hook would show as an error on every Claude event; report and leave the pane alone.
				fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
				return nil
			}
			claude := !codex && !agy
			var pid string
			if claude {
				pid = os.Getenv("CLAUDE_PID")
				nested, err := agent.Nested(c, pane, pid)
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
					return nil
				}
				if nested {
					return nil
				}
			}
			if !ok {
				// A subagent's tool call: progress for the boss inbox, though not the pane's state
				if pane != "" && !codex {
					if err := agent.Touch(c, pane); err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
					}
				}
				return nil
			}
			hook := agent.ParseHook(input)
			if hook.Event == "Stop" {
				hook.Background = agent.BackgroundCount(rawInput)
			}
			var session agent.Session
			if !codex {
				session = agent.HookSession(input)
			} else {
				hook.CodexSession = agent.HookSession(input).ID
			}
			if claude {
				hook.Socket, hook.PID = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"), pid
			}
			// A Codex boss's coordinator: its inbox goes through its hooks as a Claude's does
			codexBoss := false
			var gate managerContext
			if codex {
				if manager {
					gate, err = managerPane(c, launch, pane, hook.Event, input)
					if gate.ready != nil {
						defer func() {
							if closeErr := gate.ready.Close(); closeErr != nil {
								fmt.Fprintln(cmd.ErrOrStderr(), closeErr)
							}
						}()
					}
					if err == nil {
						err = checkCurrentManagerProfile(true)
					}
					if err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), err)
						refuseManager(cmd, hook.Event, err)
						return nil
					}
				} else if pane, ok, err = agent.CodexPane(c, input, pane); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
				}
				if inbox.ManagerBatch(input) {
					if !ok || err != nil {
						pane = ""
					}
					codexBoss = true
				} else if !ok || err != nil {
					return nil
				} else if codexBoss, err = inbox.CodexHook(c, pane, state, input); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
				}
				if manager && (!codexBoss || err != nil) {
					refuseManager(cmd, hook.Event, err)
					return nil
				}
				if manager && hook.Event == "SessionStart" {
					gate.start(cmd, c, pane, hook)
					return nil
				}
				if codexBoss {
					block, err := inbox.RepeatBlock(c, pane, input)
					if err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
					}
					if manager && err != nil && block == "" {
						refuseManager(cmd, hook.Event, err)
						return nil
					}
					if block != "" {
						fmt.Fprintln(cmd.OutOrStdout(), block)
						return nil
					}
				}
			}
			var out string
			busy := false
			if claude || codexBoss {
				bossKind := agent.Claude
				if codexBoss {
					bossKind = agent.Codex
				}
				// Before Record: a Stop blocked with inbox notes keeps the boss working
				if out, busy, err = inbox.BossHookWithRules(c, pane, bossKind, herd.CodexManagerPrompt, input, func(s todo.Store) string { return takeOverHint(cmd, s, pane, "", time.Now()) }); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
				}
				if claude && out == "" && hook.Event == "SessionStart" && (hook.Source == "startup" || hook.Source == "clear" || hook.Source == "compact") {
					out = workerContext(cmd, c, pane, agent.Claude)
				}
				// So does a worker's Stop waiting on background tasks: Claude carries on by itself when they end,
				// and @agent_since stays put, so a long wait still makes a stuck note. A coordinator stays idle,
				// as Deliver pastes only into an idle boss and its background waits can outlast its workers
				if !busy && agent.Backgrounded(input) {
					_, boss, err := inbox.Self(c, pane)
					if err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
					}
					busy = !boss
				}
				if busy {
					state = agent.Working
				}
			} else if agy {
				out, busy, _ = runAgyHooks(cmd, c, pane, rawInput)
				// A worker's Stop with fullyIdle:false has background tasks/subagents still running: keep it working
				// so its boss isn't woken prematurely; a coordinator stays idle so Deliver can paste notes.
				if !busy && agyBackgrounded {
					_, boss, err := inbox.Self(c, pane)
					if err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
					}
					busy = !boss
				}
				if busy {
					state = agent.Working
				}
			} else if codex && !codexBoss && hook.Event == "SessionStart" && (hook.Source == "startup" || hook.Source == "clear" || hook.Source == "compact") {
				out = workerContext(cmd, c, pane, agent.Codex)
			}
			if (claude || codex) && hook.Event == "SessionStart" && hook.Source == "compact" {
				// A compaction, often mid-turn, changes no state: only its context goes out
				if out != "" {
					fmt.Fprintln(cmd.OutOrStdout(), out)
				}
				return nil
			}
			if state == agent.Clear && claude {
				// Before Record unsets the cost: the boss's total keeps the ended conversation's
				if err := spent.Ended(c, pane, session.ID); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: cost: "+err.Error())
				}
			}
			if codex && state == agent.Working {
				hook.Codex = true
				if hook.Rollout, hook.Turn, err = agent.CodexRollout(c, pane, input); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
				}
			}
			recErr := agent.Record(c, pane, state, session, hook)
			// The notes are already out of the inbox: print them even if Record failed. Claude and Codex may ignore the
			// output of a hook that fails with it, so notes dev can give again then do
			printHook(cmd, c, pane, out, recErr == nil || agy)
			if recErr != nil && agy {
				fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+recErr.Error())
				return nil
			}
			if recErr != nil {
				return recErr
			}
			if busy {
				// A blocked or backgrounded Stop isn't a finished turn, for notify or for a boss above this one
				if claude {
					if err := inbox.TurnWorked(c, pane); err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
					}
				}
				return nil
			}
			if agy && hook.Event == "SessionStart" {
				return nil
			}
			if codex && hook.Event == "PermissionRequest" {
				if err := agent.NewApproval(c, pane); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
				}
			}
			// Before CallNotification, which makes a call pane's input anew, without the field
			if input, err = hookOnPage(c, pane, hook, input, claude); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: on the page: "+err.Error())
			}
			input, err = inbox.CallNotification(c, pane, hook, input)
			if err != nil {
				return err
			}
			if err := notify.Run(c, pane, input, os.Getenv("__CFBundleIdentifier")); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: "+err.Error())
			}
			if err := inbox.WorkerHook(c, control.RealClock, pane, input); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&codex, "codex", false, "Codex hook: find the pane by the hook's cwd instead of TMUX_PANE")
	cmd.Flags().BoolVar(&agy, "agy", false, "agy (Antigravity) hook: SessionStart registers idle, a turn starts at PreInvocation (invocationNum 0) and ends at Stop; injects coordinator/worker context on stdout")
	cmd.MarkFlagsMutuallyExclusive("codex", "agy")
	return cmd
}

// printHook prints out, a hook's output, "" for none: its agent reads stdout as JSON, so nothing else may go there. Printed
// and taken by the agent, its inbox notes are received (inbox.HookPrinted).
func printHook(cmd *cobra.Command, c *tmux.Client, pane, out string, taken bool) {
	if out == "" {
		return
	}
	_, err := fmt.Fprintln(cmd.OutOrStdout(), out)
	if err == nil && taken {
		err = inbox.HookPrinted(c, pane)
	}
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
	}
}

// workerContext is inbox.WorkerContext, its error on stderr.
func workerContext(cmd *cobra.Command, c *tmux.Client, pane, kind string) string {
	out, err := inbox.WorkerContext(c, pane, kind)
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: worker start: "+err.Error())
	}
	return out
}

func runAgyHooks(cmd *cobra.Command, c *tmux.Client, pane string, rawInput []byte) (out string, busy bool, err error) {
	out, busy, err = inbox.AgyBossHook(c, pane, rawInput, func(s todo.Store) string { return takeOverHint(cmd, s, pane, "", time.Now()) })
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: inbox: "+err.Error())
		return out, busy, err
	}
	if out == "" && !busy {
		var werr error
		out, werr = inbox.AgyWorkerHook(c, pane, rawInput)
		if werr != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev state: worker start: "+werr.Error())
			err = werr
		}
	}
	return out, busy, err
}

// desktopBossTodo is a desktop app boss's open to do list as hook output, on worker notes (so it ticks what they
// closed), and on resume or /clear with its notes; "" otherwise.
func desktopBossTodo(cmd *cobra.Command, input []byte) (string, error) {
	stderr := cmd.ErrOrStderr()
	var e struct {
		Name   string `json:"hook_event_name"`
		Prompt string `json:"prompt"`
		Source string `json:"source"`
		// The conversation (todo.Store.Remind)
		Session string `json:"session_id"`
	}
	id := os.Getenv("CLAUDE_CODE_HOST_SESSION_ID")
	if json.Unmarshal(input, &e) != nil || id == "" {
		return "", nil
	}
	if e.Name == "SessionStart" {
		// A new app session has no list yet, and a claude -p the boss runs inherits its host session id
		if e.Source == "startup" {
			return "", nil
		}
		// Its own list, read without its app record: a start takes over nothing, and a worker has no list
		s, err := todo.Desktop(id)
		if err != nil {
			return "", err
		}
		hint := func(s todo.Store) string { return desktopHint(cmd, s, id) }
		return inbox.StartContext(s, func() ([]todo.Session, error) { return todoWorkers(id, stderr) }, hint, "", e.Source, e.Session, time.Now())
	}
	if e.Name != "UserPromptSubmit" || !strings.Contains(e.Prompt, "</side-sessions-event>") {
		return "", nil
	}
	s, err := desktopTodo(id, true, stderr)
	if errors.Is(err, errDesktopWorker) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	now := time.Now()
	l, err := s.Read(now)
	if err != nil {
		return "", err
	}
	if err := l.MarkGone(func() ([]todo.Session, error) { return todoWorkers(id, stderr) }); err != nil {
		return "", err
	}
	// Taken last: a reminder that doesn't go out leaves them for the next
	ticked, err := s.TakeTicked(now, nil, nil)
	if err != nil {
		return "", err
	}
	// The text holds even with err: what it named not kept
	text, err := s.Remind(l, ticked, e.Session, now)
	if text == "" {
		return "", err
	}
	out, jerr := inbox.PromptContext(text)
	return out, errors.Join(err, jerr)
}
