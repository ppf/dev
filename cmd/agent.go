package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/skill"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/worktree"
)

// Exit codes of dev agent besides 0 and 1, for coordinators to branch on.
const (
	exitTimeout = 2
	exitStalled = 3
)

// timedOut reports the timeout of a wait on a working agent as one neutral stdout line and true: the caller exits 0, it
// is not failing. Any other error, a timeout in another state included, is left to the caller.
func timedOut(cmd *cobra.Command, st control.Status, err error, timeout time.Duration) bool {
	if !errors.Is(err, control.ErrTimeout) || st.Trusted() != agent.Working {
		return false
	}
	fmt.Fprintf(cmd.OutOrStdout(), "working: still at it after %s; wait again or read it\n", timeout)
	return true
}

// exitCode maps an error to dev's exit status.
func exitCode(err error) int {
	if e, ok := errors.AsType[botExit](err); ok {
		return e.code
	}
	switch {
	case errors.Is(err, control.ErrTimeout):
		return exitTimeout
	case errors.Is(err, control.ErrStalled):
		return exitStalled
	}
	return 1
}

var agentTmux = tmux.New

func newAgentCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Drive agent sessions from a coordinator agent (targets: session name or pane id)",
		Long: `Drive agent sessions from a coordinator agent. A target is a session name (exact) or an agent
pane id (%N), never a sidebar position. Exit status: 0 ok, 1 error, 2 timeout (an agent not working; one still working prints a neutral line on stdout and exits 0), 3 stalled (prompt not picked up).
Run "dev agent skill [dev-agents|dev-agents-manager|desktop-boss]" for a coordinator skill, "dev agent skill worker-rules" for a worker's standing rules.`,
	}
	cmd.AddCommand(newAgentListCmd(), newAgentGetCmd(), newAgentReadCmd(), newAgentPromptCmd(), newAgentWaitCmd(), newAgentWaitUntilCmd(),
		newAgentProgressCmd(), newAgentSendKeysCmd(), newAgentStartCmd(), newAgentPickCmd(), newAgentCloseCmd(), newAgentCloseListCmd(), newAgentSkillCmd(), newAgentMessageCmd(), newAgentReplyCmd(),
		newAgentMessagesCmd(), newAgentHandoffsCmd(), newAgentStopCmd(), newAgentClearCmd(), newAgentTriageCmd())
	return cmd
}

func newAgentListCmd() *cobra.Command {
	var asJSON, mine bool
	var boss string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List every session's agent: session, pane, agent, state, branch, path, cost",
		Long:  "List the agents on this tmux server. Without a server the list is empty and stderr says why. --mine needs a running session.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if boss != "" && !mine {
				return errors.New("--boss needs --mine")
			}
			c := agentTmux()
			agents, err := listRunningAgents(c)
			if !mine && tmux.IsNoServer(err) {
				fmt.Fprintln(cmd.ErrOrStderr(), "dev agent list: no tmux server running: no agents")
				return printAgents(cmd.OutOrStdout(), asJSON, []control.Agent{})
			}
			if err != nil {
				return err
			}
			if mine {
				pane, err := callerPane(c, boss)
				if err != nil {
					return err
				}
				if pane == "" {
					return errors.New("--mine lists the workers of the session it runs in: run it inside tmux, or pass --boss <session>")
				}
				if agents, err = control.StartedBy(c, agents, pane); err != nil {
					return err
				}
			}
			return printAgents(cmd.OutOrStdout(), asJSON, agents)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON array")
	cmd.Flags().BoolVar(&mine, "mine", false, "only the workers this session (or --boss's) started with dev agent start (its child sessions)")
	addBossFlag(cmd, &boss)
	return cmd
}

func newAgentGetCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "get <target>",
		Short: "Show one agent",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := agentTmux()
			a, err := control.Resolve(c, args[0])
			if err != nil {
				return err
			}
			if err := a.ReadQueued(c); err != nil {
				return err
			}
			if err := a.ReadInput(c); err != nil {
				return err
			}
			return printAgent(cmd.OutOrStdout(), asJSON, a)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON object")
	return cmd
}

// printAgents prints agents as a JSON array or as tab-separated rows (state "-" when unknown, a resting boss's
// sidebar.WorkingLabel while its workers work, cost "-" when unknown or hidden).
func printAgents(out io.Writer, asJSON bool, agents []control.Agent) error {
	if asJSON {
		return printJSON(out, agents)
	}
	for _, a := range agents {
		state := cmp.Or(a.State, "-")
		if a.WorkersWorking > 0 {
			state = sidebar.WorkingLabel(a.WorkersWorking)
		}
		cost := "-"
		if a.CostUSD != nil && !a.HideCost {
			cost = sidebar.FormatCost(*a.CostUSD)
		}
		fmt.Fprintln(out, strings.Join([]string{a.Session, a.Pane, a.Label, state, a.Branch, a.Path, cost}, "\t"))
	}
	return nil
}

// printAgent prints one agent as a JSON object or as a printAgents row.
func printAgent(out io.Writer, asJSON bool, a control.Agent) error {
	if asJSON {
		return printJSON(out, a)
	}
	return printAgents(out, false, []control.Agent{a})
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newAgentReadCmd() *cobra.Command {
	var lines int
	cmd := &cobra.Command{
		Use:   "read <target>",
		Short: "Print the last lines of the agent's pane (its screen, plus scrollback when it has any)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := agentTmux()
			a, err := control.Resolve(c, args[0])
			if err != nil {
				return err
			}
			text, err := control.Read(c, a.Pane, lines, a.Label == "Claude")
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), text)
			return nil
		},
	}
	cmd.Flags().IntVar(&lines, "lines", 50, "number of lines")
	return cmd
}

// addBossFlag adds --boss, naming the boss session a coordinator outside tmux acts as.
func addBossFlag(cmd *cobra.Command, boss *string) {
	cmd.Flags().StringVar(boss, "boss", "", "act as this boss session, not the one it runs in (for a coordinator outside tmux)")
}

// callerPane is the pane of the session dev agent acts as: --boss's session, else its own ("" outside tmux).
func callerPane(c *tmux.Client, boss string) (string, error) {
	if boss == "" {
		return os.Getenv("TMUX_PANE"), nil
	}
	return control.BossPane(c, boss)
}

// outsideBoss reports a --boss coordinator outside tmux, whose workers the boss's own coordinator leaves alone.
func outsideBoss(boss string) bool {
	return boss != "" && os.Getenv("TMUX_PANE") == ""
}

// resolveOther resolves target and refuses this process's own pane: a coordinator waiting on itself
// would never see its turn end.
func resolveOther(c *tmux.Client, target string) (control.Agent, error) {
	return notOwn(control.Resolve, c, target)
}

// resolveWorker is resolveOther that also finds a worker whose agent has exited (control.ResolveExited).
func resolveWorker(c *tmux.Client, target string) (control.Agent, error) {
	return notOwn(control.ResolveExited, c, target)
}

func notOwn(resolve func(*tmux.Client, string) (control.Agent, error), c *tmux.Client, target string) (control.Agent, error) {
	a, err := resolve(c, target)
	if err == nil && a.Pane == os.Getenv("TMUX_PANE") {
		return a, fmt.Errorf("%s is this agent's own pane", target)
	}
	return a, err
}

// typeInto is resolveOther for a command that types into the pane, refusing an agent's session the manager: a key
// there could make the user's pick in its AskUserQuestion (dev todo answer --via manager).
func typeInto(c *tmux.Client, target string) (control.Agent, error) {
	a, err := resolveOther(c, target)
	if err == nil && a.Session == herd.Manager && agent.InAgent() {
		return a, errors.New("refused in an agent's session: the manager's prompts are the user's; use dev agent message manager")
	}
	return a, err
}

// typedOnly ends the receipt of a prompt sent without --wait.
const typedOnly = " (typed in its pane, start not checked)"

func newAgentPromptCmd() *cobra.Command {
	var wait, screenshot bool
	var kind, words, command, approvalID, why string
	var stall, timeout time.Duration
	cmd := &cobra.Command{
		Use:   "prompt <target> [text...]",
		Short: "Paste a prompt into the agent and submit it (text from the arguments, else or with - stdin)",
		Long: `Paste a prompt into the agent as one bracketed paste and press Enter, so multi-line text submits
as a single prompt. Without text arguments, or with a single "-", the prompt is read from stdin;
with "-" an empty one is an error. An agent showing a permission
prompt or question, or a Codex or agy without its input box (a menu), is refused: the text would answer
it (use send-keys). To a working agent it is queued (printed): Claude reads it at its turn's next step.
A one-line slash command to an idle Claude is watched up to 3s: the dialog /effort and /model open
mid-conversation is confirmed with 1, any other dialog is an error.

--wait needs an idle agent whose dev state hooks run (Claude, Codex; agy's count the prompt at its
first model call) and returns once the hook saw the prompt and the agent settled again (idle or waiting),
printing that state; another slash command Claude runs itself, once its screen shows it ran (Claude only).
Exit 3 when the prompt isn't picked up (or the new conversation of a /clear not started, exit 1 once the old one ended) within --stall (it may still sit in the input box: read the pane),
exit 2 on --timeout of a worker not working (a still-working one prints a neutral line and exits 0). "/clear" (or /reset, /new) starts no turn: --wait returns once the agent's new
conversation started (its hook recorded a new session). Refused for Codex, whose hooks record none, and for agy, whose
hook records one only from its first turn.

From the manager's coordinator pane --kind is needed (see dev agent handoffs): work passes with
--approval <id>, from the note of the user's "Hand it on" on a hand-on card (dev todo ask --hand-on), once, within 24 h and
only with that card's brief unchanged (give its file on stdin); in a manager started before its questions were cards, also on
their latest "Hand it on" pick in its dialog. Or, with --go '<the user's words>' (once per message) or --command '<the user's words>'
(once per message and boss, for batch orders; either way the brief carries the words, and without one they are the brief), selective card-skipping
passes through dev's provenance gate: terminal typed/queued messages (including mid-turn or an earlier message of that turn when
newer ones only lack the words and take nothing back), authenticated /manager web page messages (paired device with manager scope,
exact text, non-picture, non-uncertain, bound to one transcript UUID), or an accepted suggestion (suggestion_accepted) immediately
following the manager's own text reply with nothing else in between. dev enforces provenance (rejecting peer, plugin, task-notification,
hookText, dev-typed prompts, picks, pasted-only/image-only content, web pictures, and non-Claude managers such as
agy whose transcript provenance cannot be verified like Claude's yet), one-shot ClaimGo, and auto-fallback to
mandatory cards after 3 false starts in the last 20 no-card handoffs or 2 consecutive false starts (or manual dev agent handoffs
--require-cards); permission prompts and dialogs stay untouched. The manager judges semantic exclusions (cost, access/secrets, sending
to people, hard-to-reverse steps, large/multi-message scope, and non-orders like conditions/prohibitions/quotes/withdrawals)
and keeps those on hand-on cards. Every no-card handoff gets an ID (#H<n>) that the user can stop in one move with /stop, /stop <id>,
dev agent stop [id], or the /manager UI "Zatrzymaj" button. Close an open card with dev todo done <n> --result 'handed on as #H<n>' only after
the send reaches the boss. A refused send leaves it open.
With --screenshot, dev uses the user's latest picture-only message once for a draft (refusing web pictures and accepted
suggestions), writing the order and saving the pictures
to files the boss can open; the text (arguments or stdin, may be empty) is the manager's context. dev appends the boss's list state (open asks, in progress)
to a work send and prints it once the brief is in its pane; a target with no readable list is refused. The manager's prompt prints
"received by <boss>" once typed in its pane, without --wait adding that its start isn't checked; one of --kind question, pick or own whose text
went to the same boss within 10 minutes (by any recorded send) is refused as a duplicate, naming the boss's reply when it was a message with one.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args[1:], " ")
			noBrief := false
			dash := len(args) == 2 && args[1] == "-"
			if dash || (len(args) == 1 && (!screenshot || cmd.InOrStdin() != os.Stdin || !term.IsTerminal(int(os.Stdin.Fd())))) {
				in, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				text = strings.TrimRight(string(in), "\n")
				if dash && strings.TrimSpace(text) == "" {
					return errors.New(`empty prompt: "-" reads it from stdin, which had no text`)
				}
				// The user's plain command or typed go is its own brief
				if noBrief = command+words != "" && strings.TrimSpace(text) == ""; noBrief {
					text = command + words
				}
			}
			c := agentTmux()
			a, err := typeInto(c, args[0])
			if err != nil {
				return err
			}
			g, err := gateHandOnFull(c, kind, words, command, approvalID, why, a.Session, text, screenshot)
			if err != nil {
				return err
			}
			if g != nil {
				g.h.Delivery = "prompt"
			}
			if noBrief {
				fmt.Fprintln(cmd.ErrOrStderr(), "no brief given: the quoted words are the brief")
			}
			if err := g.reserve(text, time.Now()); err != nil {
				return err
			}
			text, block, err := withListState(cmd.ErrOrStderr(), g, text, nil)
			if err != nil {
				return errors.Join(err, g.done(false, time.Now()))
			}
			if !wait {
				// For no-card work handoffs, avoid uncancellable queued direct prompts on a Working boss: route
				// through the boss's cancellable inbox queue carrying H<n> so /stop <id> can remove it cleanly
				// before delivery without interrupting the boss's unrelated active turn.
				if g != nil && g.h.IsNoCardWork() && g.h.ID != "" {
					st, serr := control.ReadChecked(c, a.Pane)
					if serr == nil && st.Trusted() == agent.Working {
						b, berr := inbox.Recipient(c, a.Session)
						if berr != nil {
							return errors.Join(fmt.Errorf("cannot queue no-card handoff onto working %s without an inbox: %w (wait until it settles or use --approval <id>)", a.Session, berr), g.done(false, time.Now()))
						}
						noteKey := "handoff:" + g.h.ID
						noteText := fmt.Sprintf("handoff %s from %s: %s", g.h.ID, inbox.Manager, text)
						fate, perr := b.Place(c, control.RealClock, inbox.Note{
							Key:       noteKey,
							HandoffID: g.h.ID,
							Kind:      inbox.Message,
							Worker:    inbox.Manager,
							Text:      noteText,
						})
						if !fate.Queued {
							return errors.Join(fmt.Errorf("handoff %s not queued to %s: %w", g.h.ID, a.Session, perr), g.done(false, time.Now()))
						}
						g.h.Delivery = "message"
						g.h.MessageID = noteKey
						now := time.Now()
						derr := g.done(true, now)
						g.reconcileStoppedAfterSend(c, cmd.ErrOrStderr(), now)
						fmt.Fprintf(cmd.OutOrStdout(), "queued: %s is working; handoff #%s waits in its inbox (cancellable with /stop %s)\n", a.Session, g.h.ID, g.h.ID)
						printBlock(cmd.OutOrStdout(), block)
						if perr == nil {
							fmt.Fprintln(cmd.OutOrStdout(), g.receipt(a.Session))
							g.printNotice(cmd.OutOrStdout())
						}
						return errors.Join(perr, derr)
					}
					if stopped, serr := g.stoppedBeforeDelivery(); serr != nil {
						return errors.Join(serr, g.done(false, time.Now()))
					} else if stopped {
						return fmt.Errorf("handoff #%s was stopped before delivery: %w", g.h.ID, inbox.ErrHandoffStopped)
					}
					if serr == nil {
						curP := 0
						if pStr := strings.TrimSpace(st.Prompts); pStr != "" {
							if n, perr := strconv.Atoi(pStr); perr == nil {
								curP = n
							}
						}
						g.h.BossPrompts = &curP
						g.h.BossConv = strings.TrimSpace(st.Session)
						inbox.MarkBossActiveHandoff(c, a.Pane, g.h.ID, curP+1)
					}
				}
				var queued, sent bool
				switch {
				case g != nil && g.approvalID != "":
					err = g.store.WithApprovalLock(g.approvalID, a.Session, g.approvalBrief, time.Now(), func() (bool, error) {
						cLock := c.WithTimeout(5 * time.Second)
						if verr := verifyApprovalTarget(cLock, a.Pane, a.Session); verr != nil {
							return false, verr
						}
						var perr error
						queued, perr = control.Prompt(cLock, control.RealClock, a.Pane, text)
						sent = !control.NotSent(perr)
						return sent, perr
					})
				case g != nil && g.h.IsNoCardWork() && g.h.ID != "":
					err = g.store.WithNoCardLock(g.h.ID, func() (bool, error) {
						var perr error
						queued, perr = control.Prompt(c, control.RealClock, a.Pane, text)
						sent = !control.NotSent(perr)
						return sent, perr
					})
				default:
					queued, err = control.Prompt(c, control.RealClock, a.Pane, text)
					sent = !control.NotSent(err)
				}
				if g != nil && g.h.IsNoCardWork() && (!sent || queued) {
					inbox.ClearBossActiveHandoff(c, a.Pane)
					if queued {
						g.h.Delivery = "prompt_queued"
					}
				}
				now := time.Now()
				derr := g.done(sent, now)
				if sent {
					g.reconcileStoppedAfterSend(c, cmd.ErrOrStderr(), now)
				}
				if queued {
					fmt.Fprintf(cmd.OutOrStdout(), "queued: %s is working; it reads the prompt at its turn's next step\n", a.Session)
				}
				if sent {
					printBlock(cmd.OutOrStdout(), block)
				}
				if err == nil && g != nil {
					fmt.Fprintln(cmd.OutOrStdout(), g.receipt(a.Session)+typedOnly)
					g.printNotice(cmd.OutOrStdout())
				}
				return errors.Join(g.directSendError(err, sent), derr)
			}
			if g != nil && g.h.IsNoCardWork() && g.h.ID != "" {
				if stopped, serr := g.stoppedBeforeDelivery(); serr != nil {
					return errors.Join(serr, g.done(false, time.Now()))
				} else if stopped {
					return fmt.Errorf("handoff #%s was stopped before delivery: %w", g.h.ID, inbox.ErrHandoffStopped)
				}
				if st, serr := control.ReadChecked(c, a.Pane); serr == nil {
					curP := 0
					if pStr := strings.TrimSpace(st.Prompts); pStr != "" {
						if n, perr := strconv.Atoi(pStr); perr == nil {
							curP = n
						}
					}
					g.h.BossPrompts = &curP
					g.h.BossConv = strings.TrimSpace(st.Session)
					inbox.MarkBossActiveHandoff(c, a.Pane, g.h.ID, curP+1)
				}
			}
			// Recorded once typed: the wait may run long or be cut off
			var gerr error
			var waitAttempted bool
			var wrapSend func(func() error) error
			switch {
			case g != nil && g.approvalID != "":
				wrapSend = func(doSend func() error) error {
					return g.store.WithApprovalLock(g.approvalID, a.Session, g.approvalBrief, time.Now(), func() (bool, error) {
						cLock := c.WithTimeout(5 * time.Second)
						if verr := verifyApprovalTarget(cLock, a.Pane, a.Session); verr != nil {
							return false, verr
						}
						if rerr := control.CheckPromptWaitReady(cLock, a.Pane); rerr != nil {
							return false, rerr
						}
						perr := doSend()
						waitAttempted = !control.NotSent(perr)
						return waitAttempted, perr
					})
				}
			case g != nil && g.h.IsNoCardWork() && g.h.ID != "":
				wrapSend = func(doSend func() error) error {
					return g.store.WithNoCardLock(g.h.ID, func() (bool, error) {
						perr := doSend()
						waitAttempted = !control.NotSent(perr)
						return waitAttempted, perr
					})
				}
			}
			st, err := control.PromptWaitWithLock(c, control.RealClock, a.Pane, text, stall, timeout, wrapSend, func() {
				printBlock(cmd.OutOrStdout(), block)
				now := time.Now()
				gerr = g.done(true, now)
				g.reconcileStoppedAfterSend(c, cmd.ErrOrStderr(), now)
			})
			if control.NotSent(err) || (err != nil && wrapSend != nil && !waitAttempted) {
				if g != nil && g.h.IsNoCardWork() {
					inbox.ClearBossActiveHandoff(c, a.Pane)
				}
				gerr = g.done(false, time.Now())
			}
			// A gated hand-on keeps its error (it says the brief reached the pane), and so does a timeout before the prompt
			// was seen taken
			if gerr == nil && (g == nil || g.pick == nil) && !control.Unpicked(err) && timedOut(cmd, st, err, timeout) {
				if g != nil {
					fmt.Fprintln(cmd.OutOrStdout(), g.receipt(a.Session))
					g.printNotice(cmd.OutOrStdout())
				}
				return nil
			}
			if err != nil || gerr != nil {
				return errors.Join(g.reached(err), gerr)
			}
			if g != nil {
				fmt.Fprintln(cmd.OutOrStdout(), g.receipt(a.Session))
				g.printNotice(cmd.OutOrStdout())
			}
			fmt.Fprintln(cmd.OutOrStdout(), st.Trusted())
			return nil
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "wait until the agent finished its turn")
	cmd.Flags().StringVar(&kind, "kind", "", kindHelp)
	cmd.Flags().StringVar(&words, "go", "", goHelp)
	cmd.Flags().StringVar(&command, "command", "", commandHelp)
	cmd.Flags().StringVar(&why, "why", "", handoffWhyHelp)
	cmd.Flags().BoolVar(&screenshot, "screenshot", false, screenshotHelp)
	cmd.Flags().StringVar(&approvalID, "approval", "", "with --kind work: single-use hand-on approval id issued when the user approved a --hand-on ask")
	cmd.Flags().DurationVar(&stall, "stall", 10*time.Second, "with --wait: give up when the prompt isn't picked up within this")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "with --wait: give up after this")
	return cmd
}

func newAgentWaitCmd() *cobra.Command {
	var until string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wait <target>",
		Short: "Wait until the agent is idle, waiting, or either (settled); prints the state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			done, ok := map[string]func(control.Status) bool{
				"settled":     control.Status.Settled,
				agent.Idle:    func(s control.Status) bool { return s.Trusted() == agent.Idle },
				agent.Waiting: func(s control.Status) bool { return s.Trusted() == agent.Waiting },
			}[until]
			if !ok {
				return fmt.Errorf("unknown --until %q, want idle, waiting or settled", until)
			}
			c := tmux.New()
			a, err := resolveOther(c, args[0])
			if err != nil {
				return err
			}
			st, err := control.Wait(c, control.RealClock, a.Pane, timeout, done)
			if err != nil {
				if timedOut(cmd, st, err, timeout) {
					return nil
				}
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), st.Trusted())
			return nil
		},
	}
	cmd.Flags().StringVar(&until, "until", "settled", "idle, waiting, or settled (idle or waiting)")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "give up after this")
	return cmd
}

func newAgentSendKeysCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "send-keys <target> <key>...",
		Short: "Press keys in the agent's pane: " + strings.Join(control.KeyNames(), ", ") + ", or one character",
		Long: `Press keys in the agent's pane: ` + strings.Join(control.KeyNames(), ", ") + `, or one character.
Esc to a working Claude returns once its screen shows the turn interrupted (up to 3s), recording it idle:
Claude fires no hook for that. A worker's decision dev handed to the manager (its note ends "leave it to the
manager") takes a Claude's keys only from the manager's coordinator pane until it is answered, while the manager runs;
the user's own, outside Claude Code, still pass. A waiting OpenCode worker's permission prompt takes one digit, 1 to
allow once, 2 to reject, answered through its server (no "always": OpenCode would save it for the whole project).`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			c := tmux.New()
			if err := refuseCodexManager(c, "dev agent send-keys"); err != nil {
				return err
			}
			a, err := typeInto(c, args[0])
			if err != nil {
				return err
			}
			if err := gateSendKeys(c, a); err != nil {
				return err
			}
			if n, err := strconv.Atoi(args[1]); err == nil && len(args) == 2 && a.Label == "OpenCode" && a.State == agent.Waiting {
				// Its permission prompt is answered through its server: its TUI's keys for the options aren't digits
				return control.AnswerOpenCode(c, a.Pane, n)
			}
			if err := control.SendKeys(c, a.Pane, args[1:]); err != nil {
				return err
			}
			if a.Label == "Claude" && a.State == agent.Working && slices.ContainsFunc(args[1:], func(k string) bool { return strings.EqualFold(k, "esc") }) {
				if err := control.AfterEsc(c, control.RealClock, a.Pane); err != nil {
					// Not to be retried: a second Esc opens Claude's rewind
					return fmt.Errorf("esc sent; recording the interrupted turn failed: %w", err)
				}
			}
			return nil
		},
	}
}

// addStartFlags adds --model and --effort; who names what they start, for the flag help.
func addStartFlags(cmd *cobra.Command, start *agent.Start, who string) {
	cmd.Flags().StringVar(&start.Model, "model", "", "model a new "+who+" starts with (claude --model: an alias or a model id); default: the user's settings")
	cmd.Flags().StringVar(&start.Effort, "effort", "", "effort a new "+who+" starts with: "+strings.Join(agent.Efforts, ", ")+" (Codex also ultra); default: the user's settings")
}

// effortsOf is the efforts agentCmd takes: Codex's levels, else Claude's.
func effortsOf(agentCmd string) []string {
	if agentCmd == agent.Codex {
		return agent.CodexEfforts
	}
	return agent.Efforts
}

// checkStart refuses a --effort not in efforts and a --model that is empty, has whitespace or a control
// character, starts with "-" (the agent would take it for a flag) or ends in ";" (tmux's command separator): it is
// typed into a shell and kept in tmux options and the tab-separated resurrect state.
func checkStart(cmd *cobra.Command, start agent.Start, efforts []string) error {
	if cmd.Flags().Changed("effort") && !slices.Contains(efforts, start.Effort) {
		return fmt.Errorf("unknown --effort %q, want %s", start.Effort, strings.Join(efforts, ", "))
	}
	if cmd.Flags().Changed("model") {
		return checkModelName(start.Model)
	}
	return nil
}

func checkModelName(m string) error {
	blank := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }
	if m == "" || strings.ContainsFunc(m, blank) || strings.HasPrefix(m, "-") || strings.HasSuffix(m, ";") {
		return fmt.Errorf("invalid --model %q, want a model alias or id", m)
	}
	return nil
}

func newAgentStartCmd() *cobra.Command {
	var asJSON, noQuota bool
	var agentCmd, boss, from, kind, reviewOf, change, reason, area, override, why string
	var item int
	var start agent.Start
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "start <project> [worktree] | --from <worker>",
		Short: "Open a project (or its worktree) in the background and wait until its agent is registered",
		Long: `Open a project's session, or its worktree's (created when missing), without attaching to it, and
wait until its agent's first hook registers it. A Codex or agy pane counts once its input box shows, recorded idle (neither runs
a hook before its first turn; Codex only when a hooks.json (in the CODEX_HOME of tmux's default shell, else ~/.codex, or in a trusted project's .codex)
runs dev state --codex on UserPromptSubmit and Stop and Codex trusts those hooks,
else no state: send with plain prompt and read); dev confirms agy's trust dialog only in a worktree this start made, and leaves any other
screen (a login, a dialog) to the user, saying so on stderr. An existing session is reused; one running another
agent than an explicit --agent or the agent --kind starts is an error. A new session started from a tmux pane, or with --boss, is that
session's worker.

--model and --effort start a new session's Claude (or agy) with them (list --json and get --json show them, and
a Claude keeps them when dev restarts it); agy's --model must be one agy models lists. With an existing session
they are an error unless they equal what it was started with. With --agent codex
they start codex with -m and -c model_reasoning_effort= (efforts: ` + strings.Join(agent.CodexEfforts, ", ") + `);
--model must be one codex debug models lists, and --effort one that model takes (a new Codex session's --effort
needs --model unless only one model is allowed). Without --kind or --review-of a new session uses the sole
allowed model when --model is omitted.

--from <worker> hands a worker's half-done branch to a fresh agent (--agent or --kind): refused unless this session
(or --boss's) started the worker, it is idle (or waiting only because it sat idle) or its agent has exited, and no
other session has a pane in its worktree. Its session is closed without dev agent close's delivered and changes checks, its worktree,
branch and uncommitted changes kept, and a new session of the same name starts there with the chosen agent, --model
and --effort; its to do items stay linked to it. It takes no <project> or [worktree].

--kind <kind> picks agent, model and effort from dev's one table (dev agent pick shows it): the first option of the
kind's row the project allows (projects.toml's agents entry; none, Claude only) and its allowed models ([selector.models]
and optional per-project [project.models]) with quota left (10% or less of a week lowers the effort one step; --no-quota skips both) and within the
Codex worker cap (default max_codex_workers = 3, max_codex_high = 1). When Codex is out or over cap, dev falls back
automatically to Google (Antigravity's Gemini) and then Claude, printing one line on stderr naming what it skipped (or
which running Codex workers fill the cap) and why; this also applies when --agent names an option in the row whose pool
is out or over cap and the row has no other one of that agent left, unless --no-quota (for quota) or
--override "<why>" is passed. --agent, --model and --effort choose
another option of that row (with no --agent, of the pick's agent; --effort alone keeps its model); one outside the row
is refused unless --override "<why>". An agent the project doesn't allow, or a model off [selector.models], is refused,
--override or not, with or without --kind. Without --kind, the flags as given (subject to allowed agents, models and the
Codex worker cap).

` + kindEffortHelp + `

--review-of <author> [--change simple|normal|hard] starts a cross-model reviewer in place of --kind, the one dev agent pick
shows for them; --agent, --model, --effort and --override work as with --kind. A Codex review runs on medium at most:
--effort high needs --override "<why>" (access, secrets, data loss).

Each start and takeover writes a line to the selector log
($XDG_STATE_HOME/dev/selector.jsonl: kind, review-of:<author's family> or none, the agent, model and effort it starts with (reused: true when the
session ran already, which keeps its own: no pick, reason or override then), the table's pick, the reason, the override, --item <n>, the to do item it works on,
and a takeover's --why limit|stuck|wrong|other, which a takeover without it reminds of); so
does each dev agent close of a worker that killed its session (pr: the PR/MR its commits were found in; rounds and
not_fixed: from the line "review: rounds=<n> not_fixed=<n>" its final note ends with, left out without that line), a --from takeover's close of the worker (delivered:
false), and, of a worker a coordinator started, a close by the sidebar, the boss previews or its agent's exit (no
delivered) and a rate limit.

Prints the agent like get (with --from, --json adds took_over: session, worktree, branch, base, ahead, dirty, transcript).`,
		Args:              cobra.RangeArgs(0, 2),
		ValidArgsFunction: completeArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManager(tmux.New(), "dev agent start"); err != nil {
				return err
			}
			if from != "" && len(args) > 0 {
				return fmt.Errorf("--from takes no <project> or [worktree]: the new session takes %s's", from)
			}
			if from == "" && len(args) == 0 {
				return errors.New("requires <project> [worktree], or --from <worker>")
			}
			if !slices.Contains([]string{agent.Claude, agent.Codex, agent.Agy, agent.OpenCode}, agentCmd) {
				return fmt.Errorf("unknown --agent %q, want claude, codex, agy or opencode", agentCmd)
			}
			if agentCmd == agent.OpenCode && cmd.Flags().Changed("effort") {
				return errors.New("--effort: OpenCode workers run the plan model's own level; give --model alone")
			}
			if cmd.Flags().Changed("kind") && kind == "" {
				return fmt.Errorf("--kind needs a kind: %s", kindList())
			}
			if cmd.Flags().Changed("review-of") && reviewOf == "" {
				return errors.New("--review-of needs the code's author: claude, codex, gemini or agent:model")
			}
			if kind == "" && reviewOf == "" && (cmd.Flags().Changed("change") || cmd.Flags().Changed("reason") || cmd.Flags().Changed("area")) {
				return errors.New("--change and --area need --kind or --review-of, --reason needs --kind")
			}
			pick := startPick{kind: kind, reviewOf: reviewOf, change: change, reason: reason, area: area, override: override, noQuota: noQuota}
			if cmd.Flags().Changed("agent") {
				pick.agent = agentCmd
			}
			if cmd.Flags().Changed("override") && (!pick.given() || strings.TrimSpace(override) == "") {
				return errors.New(`--override "<why>" goes with --kind or --review-of, and needs a reason`)
			}
			if item < 0 {
				return fmt.Errorf("--item %d: want a to do item's number", item)
			}
			if cmd.Flags().Changed("why") && (from == "" || !slices.Contains(selector.Whys, why)) {
				return fmt.Errorf("--why goes with --from, and is one of %s", strings.Join(selector.Whys, ", "))
			}
			efforts := effortsOf(agentCmd)
			if pick.given() && pick.agent == "" {
				// The table may pick Codex: its levels hold Claude's; checked again for the resolved agent
				efforts = agent.CodexEfforts
			}
			// The flags as given, before the pick fills them from its row
			if err := checkStart(cmd, start, efforts); err != nil {
				return err
			}
			if from != "" {
				return startFrom(cmd, from, why, boss, agentCmd, pick, item, start, timeout, asJSON)
			}
			wt, err := worktreeArg(args)
			if err != nil {
				return err
			}
			c, session := tmux.New(), sidebar.SessionName(args[0], wt)
			pane, err := callerPane(c, boss)
			if err != nil {
				return err
			}
			_, missing := c.Run("has-session", "-t", tmux.SessionTarget(session))

			var sel *selector.Result
			var plainCfg config.SelectorConfig
			if pick.given() {
				useQuota, capped := !noQuota, c
				if missing == nil && pick.agent != "" && override == "" {
					// A start run again uses no new limit: it finds the agent named, or (limits on) the one it fell back to
					if a, err := control.Resolve(c, session); err == nil && strings.EqualFold(a.Label, pick.agent) {
						useQuota, capped = false, nil
						if reviewOf != "" && start.Model == "" && !openCodeStandIn(a) {
							// The fallback's, which must still be one of the reviewers
							start.Model = a.Model
						}
					}
				}
				if sel, err = pick.resolve(cmd, args[0], start, useQuota, capped, session); err != nil {
					return err
				}
				agentCmd, start = sel.Start.Agent, agent.Start{Model: sel.Start.Model, Effort: sel.Start.Effort}
				if missing == nil && reviewOf != "" && agentCmd == agent.OpenCode && start.Model == opencode.WorkerModel.ID {
					// A reviewer checkOpenCodeModel started on the stand-in is still the row's, while the project allows it
					if a, err := control.Resolve(c, session); err == nil && openCodeStandIn(a) {
						if err := planModelAllowed(cmd, args[0])(opencode.FallbackModel); err != nil {
							return err
						}
						start.Model = opencode.FallbackModel
					}
				}
			} else if plainCfg, err = checkProjectAllowed(cmd, args[0], agentCmd, &start, missing == nil); err != nil {
				return err
			}
			// Again: reading the limits took seconds
			ran := missing == nil
			if _, missing = c.Run("has-session", "-t", tmux.SessionTarget(session)); ran && missing != nil {
				// A new one needs the checks this one skipped
				return fmt.Errorf("session %s closed during the start: run it again", session)
			}
			agentChosen := cmd.Flags().Changed("agent") || sel != nil
			// Before openProject, which would fetch for the worktree first
			if missing == nil {
				if reviewOf == "" {
					// Compare only explicit flags, even if the session appeared during selection.
					// A review's are all compared: its model may be the author's family, its effort over the limit
					if !cmd.Flags().Changed("model") {
						start.Model = ""
					}
					if !cmd.Flags().Changed("effort") && !(agentCmd == agent.Codex && cmd.Flags().Changed("change")) {
						start.Effort = ""
					}
				}
				if err := start.CheckExisting(c, session); err != nil {
					return err
				}
				// Before openProject, which may make the worktree; one not registered yet is checked below
				if agentChosen {
					a, err := control.Resolve(c, session)
					if err == nil {
						err = checkRuns(a, agentCmd)
					}
					if err != nil && !control.NoAgent(err) {
						return err
					}
				}
			} else if selector.Pool(agentCmd, start.Model) == "local" {
				unlock, err := reserveLocal(cmd, c, "", start.Model)
				if err != nil {
					return err
				}
				defer unlock()
			} else if agentCmd == agent.Codex {
				if err := checkCodexFlags(start, timeout); err != nil {
					return err
				}
				if sel == nil {
					if err := checkCodexCap(c, plainCfg, args[0], session, start); err != nil {
						return err
					}
				}
			} else if agentCmd == agent.OpenCode {
				if err := checkOpenCodeModel(cmd, &start, timeout, planModelAllowed(cmd, args[0])); err != nil {
					return err
				}
			}
			// A new agy session: its --model checked, and whether this start makes its worktree, where alone dev
			// confirms agy's trust dialog
			made := false
			if missing != nil && agentCmd == agent.Agy {
				if start.Model != "" {
					if err := checkAgyModel(start.Model, timeout); err != nil {
						return err
					}
				}
				if made, err = worktreeMissing(cmd, args[0], wt); err != nil {
					return err
				}
			}
			// A herd's x only kills workers its coordinator started, never a reused session; workers start
			// without Remote Control
			var mark func(string) error
			if missing != nil && pane != "" {
				mark = marker(c, pane, boss)
			}
			if mark != nil && item != 0 {
				// As soon as the worker's session exists, before its windows: a bot's close checks it. Never a mark
				// of its own: one makes the session a worker
				starter := mark
				mark = func(s string) error {
					if err := starter(s); err != nil {
						return err
					}
					markItem(cmd, c, s, pane, boss, item)
					return nil
				}
			}
			created, openErr := openProject(cmd, args[0], wt, true, missing != nil, mark, agentCmd, boss, start)
			entry := selector.Entry{Event: "start", Session: session, Project: args[0], Item: item, Reused: missing == nil}
			if _, gone := c.Run("has-session", "-t", tmux.SessionTarget(session)); gone == nil && (created || openErr == nil) {
				// Before the wait and any later failure: the session runs from here
				if missing != nil {
					logStart(cmd, entry, sel, agentCmd, start)
				}
				markItem(cmd, c, session, pane, boss, item)
			}
			if openErr != nil {
				return openErr
			}
			began := time.Now()
			a, err := control.AwaitAgent(c, control.RealClock, session, timeout)
			if err != nil {
				if b, gone := control.ResolveExited(c, session); gone == nil && b.Exited {
					return fmt.Errorf("%w\n%s's agent has exited: dev agent start --from %[2]s starts a new one in its worktree, dev agent close %[2]s closes it", err, session)
				}
				return err
			}
			if missing == nil && agentChosen {
				if err := checkRuns(a, agentCmd); err != nil {
					return err
				}
			}
			a, err = finishNonClaudeReady(cmd, c, a, made, missing == nil, "this start", timeLeft(timeout, began))
			if err != nil {
				return err
			}
			if missing == nil {
				// What it runs, not what was asked
				logStart(cmd, entry, sel, strings.ToLower(a.Label), agent.Start{Model: a.Model, Effort: a.Effort})
				// Not a.StartedBy, "" for a closed starter too
				by, err := c.Run("display-message", "-p", "-t", a.Pane, "#{@dev_started_by}")
				if err != nil {
					return err
				}
				if pane != "" && strings.TrimSpace(by) == "" {
					rules := "worker-rules"
					switch a.Label {
					case "Claude":
						rules = "worker-rules-claude"
					case "Agy":
						rules = "worker-rules-agy"
					case "Codex":
						rules = "worker-rules-codex"
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "⚠ %s has no mark of a coordinator that started it, so dev gives it no standing rules: its brief carries what dev agent skill %s prints\n", a.Session, rules)
				}
			}
			return printAgent(cmd.OutOrStdout(), asJSON, a)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON object")
	cmd.Flags().StringVar(&agentCmd, "agent", agent.Claude, "agent a new session starts: claude, codex, agy or opencode (workers only)")
	cmd.Flags().DurationVar(&timeout, "timeout", time.Minute, "give up when no agent registered, or no Codex or agy input box showed, within this (Codex's 5s check of its box may run past it)")
	cmd.Flags().StringVar(&from, "from", "", "worker whose worktree and branch a fresh session takes over (closes the worker, keeps its work)")
	addKindFlag(cmd, &kind)
	cmd.Flags().StringVar(&reviewOf, "review-of", "", "start a cross-model reviewer, in place of --kind, for code by <claude|codex|gemini|agent:model>")
	addChangeFlags(cmd, &change, &reason, &area)
	cmd.MarkFlagsMutuallyExclusive("kind", "review-of")
	cmd.Flags().BoolVar(&noQuota, "no-quota", false, "ignore remaining quota pools when --kind or --review-of picks an agent")
	cmd.Flags().StringVar(&override, "override", "", "with --kind or --review-of, why the start leaves the row, or keeps its effort on a low pool (logged)")
	cmd.Flags().IntVar(&item, "item", 0, "number of the to do item the worker works on, for the selector log and dev bot todo done")
	cmd.Flags().StringVar(&why, "why", "", "with --from, why the worker is taken over, for the selector log: "+strings.Join(selector.Whys, ", "))
	addBossFlag(cmd, &boss)
	addStartFlags(cmd, &start, "session's Claude")
	return cmd
}

// checkAgyModel refuses a --model that agy models doesn't list within timeout: agy would start on its stored
// model instead, saying so only on its screen.
func checkAgyModel(model string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, agent.Agy, "models").Output()
	if e, ok := errors.AsType[*exec.ExitError](err); ok && len(e.Stderr) > 0 {
		return fmt.Errorf("checking --model: agy models: %s", strings.TrimSpace(string(e.Stderr)))
	}
	if err != nil {
		return fmt.Errorf("checking --model: agy models: %w", err)
	}
	models := agent.AgyModels(string(out))
	if models == nil {
		return fmt.Errorf("checking --model: agy models listed no model: %q", strings.TrimSpace(string(out)))
	}
	if !slices.Contains(models, model) {
		return fmt.Errorf("unknown --model %q for agy, want one agy models lists: %s", model, strings.Join(models, ", "))
	}
	return nil
}

// agyHookCoverage reports which events have an enabled dev state --agy hook and whether an enabled
// PreToolUse hook covers agent.AgyQuestionTool (ask_question).
type agyHookCoverage struct {
	Events      map[string]bool
	AskQuestion bool
}

// agyHookEvents returns the set of agy hook events (PreInvocation, Stop, PreToolUse, ...) that run an enabled
// dev state --agy hook in dir's .agents/hooks.json or ~/.gemini/config/hooks.json; unreadable or malformed files
// are returned in err while the other file is still read.
func agyHookEvents(dir string) (cov agyHookCoverage, err error) {
	files := []string{filepath.Join(dir, ".agents", "hooks.json")}
	if home, herr := os.UserHomeDir(); herr == nil {
		files = append(files, filepath.Join(home, ".gemini", "config", "hooks.json"))
	}
	cov.Events = map[string]bool{}
	for _, f := range files {
		raw, rerr := os.ReadFile(f)
		if errors.Is(rerr, fs.ErrNotExist) {
			continue
		}
		events, askQ, perr := agyStateHookCoverage(raw, agent.AgyQuestionTool)
		if perr = cmp.Or(rerr, perr); perr != nil {
			err = errors.Join(err, fmt.Errorf("agy hooks file %s: %w", f, perr))
		}
		for _, event := range events {
			cov.Events[event] = true
		}
		if askQ {
			cov.AskQuestion = true
		}
	}
	return cov, err
}

// agyHooked reports agy's global hooks file or the workspace's at dir running dev state --agy at a turn's start
// (PreInvocation) and end (Stop), enabled: else no turn would count, and prompt --wait would stall. dev only reads
// them; one it can't read or parse is err, the other still read.
func agyHooked(dir string) (hooked bool, err error) {
	cov, err := agyHookEvents(dir)
	return cov.Events["PreInvocation"] && cov.Events["Stop"], err
}

// agyStateHooks are the events an agy hooks file (named groups of events, each a list of hooks or of matchers
// holding hooks) runs an enabled dev state --agy hook for; a group, matcher or hook "enabled": false runs none.
// Other keys and values that aren't such lists are skipped; a file that isn't a JSON object is an error.
func agyStateHooks(raw []byte) ([]string, error) {
	events, _, err := agyStateHookCoverage(raw, "")
	return events, err
}

func agyStateHookCoverage(raw []byte, tool string) (events []string, preToolUseCovers bool, err error) {
	type hook struct {
		Matcher string          `json:"matcher"`
		Command string          `json:"command"`
		Enabled json.RawMessage `json:"enabled"`
		Hooks   json.RawMessage `json:"hooks"`
	}
	on := func(enabled json.RawMessage) bool { return string(enabled) != "false" }
	// The entries of a list that are hooks; none for a value that isn't a list
	hooks := func(list json.RawMessage) []hook {
		var raws []json.RawMessage
		_ = json.Unmarshal(list, &raws)
		var hs []hook
		for _, raw := range raws {
			var h hook
			if json.Unmarshal(raw, &h) == nil {
				hs = append(hs, h)
			}
		}
		return hs
	}
	var groups map[string]json.RawMessage
	if err := json.Unmarshal(raw, &groups); err != nil {
		return nil, false, err
	}
	if groups == nil {
		return nil, false, errors.New("null, not an object")
	}
	for _, rawGroup := range groups {
		var group map[string]json.RawMessage
		if json.Unmarshal(rawGroup, &group) != nil || !on(group["enabled"]) {
			continue
		}
		for event, list := range group {
			hasEvent := false
			for _, h := range hooks(list) {
				if !on(h.Enabled) {
					continue
				}
				if strings.Contains(h.Command, "state --agy") {
					hasEvent = true
					if event == "PreToolUse" && tool != "" && agyMatcherCovers(h.Matcher, tool) {
						preToolUseCovers = true
					}
				}
				for _, sub := range hooks(h.Hooks) {
					if on(sub.Enabled) && strings.Contains(sub.Command, "state --agy") {
						hasEvent = true
						if event == "PreToolUse" && tool != "" && agyMatcherCovers(h.Matcher, tool) && agyMatcherCovers(sub.Matcher, tool) {
							preToolUseCovers = true
						}
					}
				}
			}
			if hasEvent {
				events = append(events, event)
			}
		}
	}
	return events, preToolUseCovers, nil
}

// agyMatcherCovers reports whether an agy PreToolUse matcher string covers tool:
// empty or "*" matches all tools, otherwise Antigravity evaluates matcher as a full tool-name regex.
func agyMatcherCovers(matcher, tool string) bool {
	m := strings.TrimSpace(matcher)
	if m == "" || m == "*" {
		return true
	}
	re, err := regexp.Compile("^(?:" + m + ")$")
	return err == nil && re.MatchString(tool)
}

// worktreeMissing reports that project's worktree wt isn't on disk, so the start that follows makes it; false
// for the main checkout (no wt) and an unknown project, which openProject reports.
func worktreeMissing(cmd *cobra.Command, project, wt string) (bool, error) {
	if wt == "" {
		return false, nil
	}
	projects, _, err := loadProjects(cmd)
	if err != nil {
		return false, err
	}
	p, ok := config.Find(projects, project)
	if !ok {
		return false, nil
	}
	dir, err := p.Dir()
	if err != nil {
		return false, err
	}
	root, ok := worktree.Root(dir)
	if !ok {
		return false, nil
	}
	_, err = os.Stat(filepath.Join(root, ".claude", "worktrees", wt))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return false, err
}

// checkCodexEffort refuses --effort without --model: codex picks the default model, and the levels differ per model.
func checkCodexEffort(start agent.Start) error {
	if start.Effort != "" && start.Model == "" {
		return errors.New("--effort for --agent codex needs --model: each model takes its own efforts")
	}
	return nil
}

func checkCodexFlags(start agent.Start, timeout time.Duration) error {
	if err := checkCodexEffort(start); err != nil || start.Model == "" {
		return err
	}
	return checkCodexStart(start, timeout)
}

// checkCodexStart refuses a --model codex's model catalog doesn't list, and a --effort that model doesn't take:
// codex would start anyway, on an unlisted model with only a warning on its screen, on an effort the model
// doesn't take silently on another model or effort.
func checkCodexStart(start agent.Start, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, agent.Codex, "debug", "models").Output()
	if ctx.Err() != nil {
		return fmt.Errorf("checking --model and --effort: codex debug models didn't answer within %s", timeout)
	}
	if e, ok := errors.AsType[*exec.ExitError](err); ok && len(e.Stderr) > 0 {
		return fmt.Errorf("checking --model and --effort: codex debug models: %s", strings.TrimSpace(string(e.Stderr)))
	}
	if err != nil {
		return fmt.Errorf("checking --model and --effort: codex debug models: %w", err)
	}
	models, err := agent.CodexModels(out)
	if err != nil {
		return err
	}
	efforts, ok := models[start.Model]
	if !ok {
		return fmt.Errorf("unknown --model %q for codex, want one codex debug models lists: %s", start.Model, strings.Join(slices.Sorted(maps.Keys(models)), ", "))
	}
	if start.Effort != "" && len(efforts) == 0 {
		return fmt.Errorf("--model %s takes no --effort", start.Model)
	}
	if start.Effort != "" && !slices.Contains(efforts, start.Effort) {
		return fmt.Errorf("--model %s doesn't take --effort %s, want %s", start.Model, start.Effort, strings.Join(efforts, ", "))
	}
	return nil
}

// finalNote is the review line worker a's last finished turn ended with, for the selector log: its own pane's
// (inbox.OptReview), so no inbox lock or file is waited for; "" when its pane shows no finished note or holds no line.
func finalNote(c *tmux.Client, a control.Agent) (string, error) {
	own := a.Note
	if a.Exited {
		// An exited agent's Agent carries no note
		out, err := c.Run("show-options", "-pqv", "-t", a.Pane, inbox.OptNote)
		if err != nil {
			return "", err
		}
		own = strings.TrimSpace(out)
	}
	if !strings.HasPrefix(own, inbox.Finished) {
		return "", nil
	}
	return c.Run("show-options", "-pqv", "-t", a.Pane, inbox.OptReview)
}

var startFromTmux = tmux.New

// startFrom is dev agent start --from: worker from's session closed by the coordinator in this (or boss's) pane,
// keeping its worktree, and a fresh agent (Claude, Codex or agy) started in it under the same name, with the
// worker's to do items.
func startFrom(cmd *cobra.Command, from, why, boss, agentCmd string, pick startPick, item int, start agent.Start, timeout time.Duration, asJSON bool) error {
	c := startFromTmux()
	pane, err := callerPane(c, boss)
	if err != nil {
		return err
	}
	if pane == "" {
		return errors.New("--from takes over workers of the session it runs in: run it inside tmux, or pass --boss <session>")
	}
	a, err := resolveWorker(c, from)
	if err != nil {
		return err
	}
	if a.Outside && !outsideBoss(boss) {
		return fmt.Errorf("%s was started by a coordinator outside tmux (--boss): leave it to that coordinator", a.Session)
	}
	var sel *selector.Result
	var plainCfg config.SelectorConfig
	if pick.given() {
		if sel, err = pick.resolve(cmd, a.Project, start, !pick.noQuota, c, a.Session); err != nil {
			return err
		}
		agentCmd, start = sel.Start.Agent, agent.Start{Model: sel.Start.Model, Effort: sel.Start.Effort}
	} else if plainCfg, err = checkProjectAllowed(cmd, a.Project, agentCmd, &start, false); err != nil {
		return err
	}
	// The retry asks for this, not for a stand-in checkOpenCodeModel moves the start to: its row may not hold that
	asked := start.Model
	// Validate target agent flags before TakeOver kills the worker session.
	if selector.Pool(agentCmd, start.Model) == "local" {
		unlock, err := reserveLocal(cmd, c, a.Session, start.Model)
		if err != nil {
			return err
		}
		defer unlock()
	}
	switch agentCmd {
	case agent.Codex:
		if err := checkCodexFlags(start, timeout); err != nil {
			return err
		}
		if sel == nil {
			if err := checkCodexCap(c, plainCfg, a.Project, a.Session, start); err != nil {
				return err
			}
		}
		// A config.toml dev can't read fails the start; its warnings come then. No worktree: TakeOver refuses
		if _, wt, ok := worktree.SessionWorktree(a.Path); ok {
			if _, err := codexSessionRules(c, io.Discard, wt, a.Project); err != nil {
				return fmt.Errorf("codex rules: %w", err)
			}
		}
	case agent.Agy:
		if start.Model != "" {
			if err := checkAgyModel(start.Model, timeout); err != nil {
				return err
			}
		}
	case agent.OpenCode:
		if selector.Pool(agentCmd, start.Model) != "local" {
			if err := checkOpenCodeModel(cmd, &start, timeout, planModelAllowed(cmd, a.Project)); err != nil {
				return err
			}
		}
	}
	took, err := control.TakeOver(c, pane, a, func(name string) (string, error) {
		projects, path, err := loadProjects(cmd)
		if err != nil {
			return "", err
		}
		p, ok := config.Find(projects, name)
		if !ok {
			return "", fmt.Errorf("%s's project %q isn't in %s", a.Session, name, path)
		}
		return p.Dir()
	})
	if err == nil || errors.Is(err, control.ErrKilled) {
		logEntry(cmd, selector.Entry{Event: "close", Session: a.Session, Project: a.Project, Delivered: new(false), Cost: a.CostUSD})
	}
	stderr := cmd.ErrOrStderr()
	branch := "detached HEAD"
	if took.Branch != "" {
		branch = "branch " + took.Branch
	}
	// failed is err after the worker's session closed, naming the plain start that brings it back
	failed := func(err error) error {
		retry := []string{"dev", "agent", "start", a.Project, took.Name}
		model, effort := asked, start.Effort
		if sel != nil {
			model, effort = sel.Full.Model, sel.Full.Effort
		}
		flags := [][2]string{{"--model", model}, {"--effort", effort}, {"--boss", boss}, {"--kind", pick.kind}, {"--review-of", pick.reviewOf}, {"--override", pick.override}}
		if pick.given() {
			flags = append(flags, [2]string{"--change", pick.change}, [2]string{"--reason", pick.reason})
		}
		if pick.given() || agentCmd != agent.Claude {
			flags = append(flags, [2]string{"--agent", agentCmd})
		}
		if item != 0 {
			flags = append(flags, [2]string{"--item", strconv.Itoa(item)})
		}
		for _, f := range flags {
			if f[1] != "" {
				retry = append(retry, f[0], f[1])
			}
		}
		if pick.noQuota {
			retry = append(retry, "--no-quota")
		}
		msg := fmt.Sprintf("closed %s and kept its worktree and %s, but the new session failed: retry with\n   %s", a.Session, branch, shellLine(retry))
		if _, gone := c.Run("has-session", "-t", tmux.SessionTarget(a.Session)); gone == nil {
			// A retry would only wait on it again
			msg = fmt.Sprintf("closed %s and kept its worktree and %s, but the new session's agent didn't register: answer its screen (dev agent read %s), "+
				"or have the user close it (× → keep worktree) and retry with\n   %s", a.Session, branch, a.Session, shellLine(retry))
		}
		// open.Run printed err already, so Execute prints nothing
		if errors.Is(err, open.ErrShown) {
			fmt.Fprintln(stderr, "❌ "+msg)
		}
		return fmt.Errorf("%s: %w", msg, err)
	}
	if errors.Is(err, control.ErrKilled) {
		return failed(err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "ℹ  Taking over %s (%s, %s): %s, %s ahead of %s, %s (kept)\n", a.Session, cmp.Or(a.Model, "default model"),
		cmp.Or(a.Effort, "default effort"), branch, plural(took.Ahead, "commit"), took.Base, plural(len(took.Dirty), "uncommitted file"))
	fmt.Fprintf(stderr, "Closed %s, kept worktree %s\n", a.Session, took.Worktree)
	if took.Transcript != "" {
		fmt.Fprintf(stderr, "Handover: its transcript %s\n", took.Transcript)
	}
	if why == "" {
		fmt.Fprintf(stderr, "ℹ  Next time add --why %s: the selector log then says why the worker was taken over\n", strings.Join(selector.Whys, "|"))
	}
	opened := func() {
		logStart(cmd, selector.Entry{Event: "takeover", Session: took.Session, Project: a.Project, Item: item, Why: why}, sel, agentCmd, start)
		markItem(cmd, c, took.Session, pane, boss, item)
	}
	b, err := startTaken(cmd, c, pane, a.Project, took, boss, agentCmd, start, timeout, opened)
	if err != nil {
		return failed(err)
	}
	// A --kind pick may differ from the old worker's
	fmt.Fprintf(stderr, "New session: %s %s %s\n", strings.ToLower(b.Label), cmp.Or(b.Model, "default model"), cmp.Or(b.Effort, "default effort"))
	if asJSON {
		return printJSON(cmd.OutOrStdout(), struct {
			control.Agent
			TookOver control.TookOver `json:"took_over"`
		}{b, took})
	}
	return printAgent(cmd.OutOrStdout(), false, b)
}

// startTaken starts the session took closed again in its worktree, as the worker of the coordinator in pane, calling
// opened once it made the session, also when a later step fails. Its to do items stay linked: a tmux worker's link is its session name.
func startTaken(cmd *cobra.Command, c *tmux.Client, pane, project string, took control.TookOver, boss, agentCmd string, start agent.Start, timeout time.Duration, opened func()) (control.Agent, error) {
	target := tmux.SessionTarget(took.Session)
	if _, err := c.Run("has-session", "-t", target); err == nil {
		return control.Agent{}, fmt.Errorf("a session %s was opened again meanwhile, not by this takeover", took.Session)
	}
	created, openErr := openProject(cmd, project, took.Name, true, true, marker(c, pane, boss), agentCmd, boss, start)
	if _, gone := c.Run("has-session", "-t", target); gone == nil && created {
		opened()
	}
	if openErr != nil {
		return control.Agent{}, openErr
	}
	began := time.Now()
	a, err := control.AwaitAgent(c, control.RealClock, took.Session, timeout)
	if err != nil {
		return control.Agent{}, err
	}
	// Takeover reuses the worktree, so its trust dialog needs the user's answer.
	// Repeating --from would be refused: the plain start reuses the new session.
	again := shellLine([]string{"dev", "agent", "start", project, took.Name, "--agent", agentCmd})
	return finishNonClaudeReady(cmd, c, a, false, false, again, timeLeft(timeout, began))
}

// marker marks a new session as the worker of pane's coordinator (or --boss's), and carries all active no-card
// handoff IDs from the starting boss pane onto the worker session so /stop <id> interrupts every worker assigned by
// that handoff (including multi-handoff inbox batches).
func marker(c *tmux.Client, pane, boss string) func(string) error {
	return func(session string) error {
		if err := herd.MarkStartedBy(c, session, pane, outsideBoss(boss)); err != nil {
			return err
		}
		if hids := inbox.ActiveHandoffIDs(c, pane); len(hids) > 0 {
			_, _ = c.Run("set-option", "-t", tmux.SessionTarget(session), inbox.OptWorkerHandoff, strings.Join(hids, ","))
		}
		return nil
	}
}

// markItem records --item on worker session, for dev bot todo done to see the item worked on (herd.MarkItem): of
// --boss's list, else the list of pane's boss; a failure is said on stderr.
func markItem(cmd *cobra.Command, c *tmux.Client, session, pane, boss string, item int) {
	if item == 0 {
		return
	}
	if err := herd.MarkItem(c, session, cmp.Or(boss, bossOfPane(c, pane)), item); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "⚠ --item %d not marked on %s: %v\n", item, session, err)
	}
}

// checkRuns refuses a running session's agent a unless it is agentCmd.
func checkRuns(a control.Agent, agentCmd string) error {
	if !strings.EqualFold(a.Label, agentCmd) {
		return fmt.Errorf("session %s already runs %s, not %s", a.Session, a.Label, agentCmd)
	}
	return nil
}

// timeLeft is what remains of a start's one --timeout since began.
func timeLeft(timeout time.Duration, began time.Time) time.Duration {
	// Whole seconds, rounded up, and at least one look at the screen
	return max((timeout - time.Since(began) + time.Second - 1).Truncate(time.Second), time.Second)
}

// finishNonClaudeReady records an agy or Codex with no state idle at its input box; again is the command to run after a screen left
// to the user. A reused Codex without hooks only gets the warning: its box may stay full for the whole timeout.
func finishNonClaudeReady(cmd *cobra.Command, c *tmux.Client, a control.Agent, trustAgy, reused bool, again string, timeout time.Duration) (control.Agent, error) {
	if a.State == "" && a.Label == "OpenCode" {
		return openCodeReady(c, a, timeout)
	}
	if a.State != "" || a.Label != "Agy" && a.Label != "Codex" {
		return a, nil
	}
	warn := func(msg string) { fmt.Fprintln(cmd.ErrOrStderr(), "⚠ "+msg) }
	var left string
	var err error
	if a.Label == "Agy" {
		hooked, herr := agyHooked(a.Path)
		if herr != nil {
			// Read as no hooks: its start records nothing, and says so
			warn(herr.Error())
		}
		left, err = control.AgyReady(c, control.RealClock, a.Pane, trustAgy, hooked, timeout)
	} else {
		unhooked, herr := codexUnhooked(c, cmd.ErrOrStderr(), a.Path, "UserPromptSubmit", "Stop")
		if herr != nil {
			// Unchecked hooks are not counted on
			warn(herr.Error())
			unhooked = "dev couldn't check the codex hooks"
		}
		if reused && unhooked != "" {
			left = unhooked + control.CodexNoState
		} else {
			left, err = control.CodexReady(c, control.RealClock, a.Pane, unhooked, timeout)
		}
	}
	if err != nil {
		return control.Agent{}, err
	}
	if left != "" {
		warn(strings.Replace(left, "run this start again", "run "+again+" again", 1))
	}
	return control.Resolve(c, a.Session)
}

// shellLine joins words into a command line to paste into a shell, quoting only the words that need it.
func shellLine(words []string) string {
	plain := func(r rune) bool {
		return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_./=:@%+,", r))
	}
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = w
		if w == "" || strings.ContainsFunc(w, func(r rune) bool { return !plain(r) }) {
			quoted[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}

// plural is n with one, made plural with an s unless n is 1.
func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + one + "s"
}

func newAgentCloseCmd() *cobra.Command {
	var asJSON bool
	var boss string
	var local, force, stopped bool
	var ifFree string
	cmd := &cobra.Command{
		Use:   "close <target>",
		Short: "Close a finished worker this session (or --boss's) started, or nobody running did: kill its session, remove its worktree and branch",
		Long: `Close a worker this session (or --boss's) started with dev agent start, once its work is delivered. A worker nobody
started (from a plain terminal or the desktop app) is closed by any coordinator, or from a plain terminal, and so is one whose starter
is closed: a plain session that is gone, or a boss dev recorded the close of since its last start. One another running
session started is refused, and so is one whose boss is missing without a recorded close, or may be running renamed.
From a plain terminal, clients watching it are detached.
Refused, naming the failed check, unless the worker is idle (or waiting only because it sat idle) or its agent has exited, its worktree has
no changes to tracked files and its HEAD is in origin's default branch (fetched first; without an origin remote, the
branch checked out in the main checkout), or is the head commit of a PR (gh) or MR (glab) found through origin's
repository (on GitHub also origin's PR to its upstream) that is open, or merged into that branch. A worker started
with --boss outside tmux is closed only that way, while its boss runs: a closed boss doesn't free it.
It also refuses a worker that isn't finished: in a planned wait (end it with dev agent wait-until --cancel --on <worker>),
with a resume ahead or a turn its usage limit stopped (prompt it, dev agent start --from <worker>, or --stopped when its
work isn't wanted), or with typed text dev can read in its input box (not OpenCode's; send or clear it).
Its untracked, not ignored files (e.g. RESULT.md) are copied to $XDG_STATE_HOME/dev/results/<session>/ first. A
RESULT.md that git ignores is refused unless that folder already holds the same text: copy it there, then close again.
Then clients watching it move to this (or --boss's) session, its session is killed, its worktree removed and its
branch force-deleted. A reload canary running in it (a pane first on a release just installed) is waited for up to 40 s
first, so it can confirm the release rather than the others starting a new canary; a boss's close waits the same way.
--local, for an origin that can't be reached, skips the fetch and the PR/MR lookup: instead it is refused when its
HEAD has commits on no remote branch (as of the last fetch; without an origin remote, commits not in the main checkout's
branch), as closing loses them, unless --force, which loses them and says how many.
A boss (dev boss) is closed only by the manager (unless opted out with @dev_boss_inbox=off), as the sidebar's × closes it: refused
unless it is idle, its screen shows its input box with no typed text and no session it started is left; its list stays, open asks too. dev's watch loop notes the
manager a boss of its that rested long enough with no workers and no open asks ("may be closed", dev agent clear
--help), which the manager closes itself with the command the note names: --if-free <stretch> also refuses unless the
boss still rests in that idle stretch (no prompt since), with no workers, no inbox note waiting, no open ask on its list, no question of
its last turn unanswered, no open message thread it started that was active in the last 24 h, and no planned wait or
rate-limit resume ahead. It prints the
open message threads it leaves, those quiet over 24 h (open questions) only counted (--json: open_threads, all of them).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if force && !local {
				return errors.New("--force goes with --local")
			}
			if ifFree != "" && local {
				return errors.New("--if-free is for a boss, --local for a worker")
			}
			c := agentTmux()
			if boss != "" {
				if err := refuseCodexManager(c, "dev agent close --boss"); err != nil {
					return err
				}
			}
			pane, err := callerPane(c, boss)
			if err != nil {
				return err
			}
			a, err := resolveWorker(c, args[0])
			if err != nil {
				return err
			}
			if pane == "" && (a.StartedBy != "" || a.Boss) {
				return errors.New("close only closes workers of the session it runs in (or ones nobody running started): run it inside tmux, or pass --boss <session>")
			}
			if a.Outside && !outsideBoss(boss) {
				return fmt.Errorf("%s was started by a coordinator outside tmux (--boss): leave it to that coordinator", a.Session)
			}
			if a.Boss {
				if local {
					return errors.New("--local is for workers: a boss has no worktree")
				}
				if stopped {
					return errors.New("--stopped is for workers")
				}
				return closeBoss(cmd, c, pane, a, ifFree, asJSON)
			}
			if ifFree != "" {
				return fmt.Errorf("--if-free is for a boss's close offer: %s is a worker", a.Session)
			}
			if err := refuseCodexManager(c, "dev agent close "+a.Session); err != nil {
				return err
			}
			// Before the close kills the pane that names its boss
			note, noteErr := finalNote(c, a)
			done, closeErr := control.Close(c, pane, a, local, force, func() error { return inbox.CheckFinished(c, a, stopped, time.Now()) })
			if done.Killed {
				e := selector.Entry{Event: "close", Session: a.Session, Project: a.Project, Delivered: new(!local), Cost: a.CostUSD, Lost: done.Unpushed, PR: done.PR}
				if noteErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "⚠ selector log: no rounds or not_fixed, %s's final note can't be read: %v\n", a.Session, noteErr)
				} else if rounds, notFixed, ok := selector.ReviewFields(note); ok {
					e.Rounds, e.NotFixed = &rounds, &notFixed
				}
				logEntry(cmd, e)
			}
			// Once files are archived, print where even if a later step failed
			if closeErr != nil && done.Results == "" {
				return closeErr
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return cmp.Or(printJSON(out, done), closeErr)
			}
			if done.Results != "" {
				fmt.Fprintf(out, "Saved %s's untracked files to %s: %s\n", done.Session, done.Results, strings.Join(done.Files, ", "))
			}
			if done.Unpushed > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ lost %d commit(s) on no remote branch in %s\n", done.Unpushed, done.Worktree)
			}
			if closeErr != nil {
				return closeErr
			}
			fmt.Fprintf(out, "Closed %s, removed worktree %s", done.Session, done.Worktree)
			if done.Branch != "" {
				fmt.Fprintf(out, " and branch %s", done.Branch)
			}
			fmt.Fprintln(out)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON object")
	cmd.Flags().BoolVar(&local, "local", false, "origin unreachable: skip the fetch and PR/MR lookup; refused when commits are on no remote branch")
	cmd.Flags().BoolVar(&force, "force", false, "with --local, close despite commits on no remote branch, losing them")
	cmd.Flags().BoolVar(&stopped, "stopped", false, "close a worker despite a resume ahead or a turn its usage limit stopped: its unfinished work isn't wanted")
	cmd.Flags().StringVar(&ifFree, "if-free", "", "a boss's close offer: refused unless it still rests in this idle stretch and its close loses nothing")
	addBossFlag(cmd, &boss)
	return cmd
}

// closeBoss is dev agent close of boss a, run in pane, the manager's; with ifFree, only as its close offer still holds
// (bossclear.CheckFree).
func closeBoss(cmd *cobra.Command, c *tmux.Client, pane string, a control.Agent, ifFree string, asJSON bool) error {
	own, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(own) != herd.Manager {
		return fmt.Errorf("%s is a boss: only the manager closes a boss; the user closes it with × on its sidebar row", a.Session)
	}
	var free func() error
	if ifFree != "" {
		free = func() error { return bossclear.CheckFree(c, a, ifFree, time.Now()) }
	}
	// Before the kill: what it leaves open goes in the output
	// Only listed: a store it can't read doesn't stop the close
	open, openErr := inbox.OpenThreads(c, a.Session, time.Now())
	if err := control.CloseBoss(c, pane, a, free); err != nil {
		return err
	}
	done := control.Closed{Session: a.Session, OpenThreads: inbox.Briefs(open, a.Session)}
	out := cmd.OutOrStdout()
	if asJSON {
		return printJSON(out, done)
	}
	fmt.Fprintf(out, "Closed %s; its to do list stays\n", a.Session)
	if openErr != nil {
		fmt.Fprintf(out, "Its open threads aren't listed (%v): check dev agent messages\n", openErr)
	}
	printLeft(out, open, a.Session, time.Now())
	return nil
}

// printLeft prints the open threads closed boss session left, those idle too long only counted (inbox.FreshThreads).
func printLeft(out io.Writer, open []inbox.Thread, session string, now time.Time) {
	fresh, left := inbox.FreshThreads(open, now)
	if len(fresh) > 0 {
		fmt.Fprintln(out, "Open threads it left (in its last-session file; a reply to it is refused until it starts again):")
		for _, line := range inbox.Briefs(fresh, session) {
			fmt.Fprintf(out, "- %s\n", line)
		}
	}
	if left != "" {
		fmt.Fprintln(out, "Open threads it left: "+left)
	}
}

func newAgentSkillCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "skill [dev-agents|dev-agents-manager|panes-and-memory|desktop-boss|second-reader|draft-reply|list-cleaner|worker-rules|worker-rules-claude|worker-rules-agy|worker-rules-codex]",
		Short: "Print a coordinator skill (SKILL.md): dev-agents (default) drives others with dev agent, dev-agents-manager is its manager section, panes-and-memory covers Codex/agy panes and shared memory, desktop-boss uses the desktop app's tools, second-reader for important texts to people, draft-reply for preparing replies to them, list-cleaner for the weekly check of a project's list; or the standing rules (worker-rules, Claude's worker-rules-claude, agy's worker-rules-agy, Codex's worker-rules-codex) for the brief of a worker dev gives none",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := skill.Default
			if len(args) == 1 {
				name = args[0]
			}
			text, err := skill.Text(name)
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), text)
			return nil
		},
	}
}
