package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// openCodeLog is the file in dev's state directory that dev opencode-bridge's errors and a worker's start problems go to.
const openCodeLog = "opencode-bridge.log"

func newOpenCodeRunCmd() *cobra.Command {
	var model string
	cmd := &cobra.Command{
		Use:   "opencode-run <dir>",
		Short: "OpenCode worker pane: make (or reuse) its session with dev's permission rules, follow it, run the TUI on it",
		Long: `Run in an OpenCode worker's pane: starts an OpenCode server of the worker's own, which loads none of your
global files (~/.claude, ~/.config/opencode), creates a session in <dir> on it, with dev's permission rules and the
Google AI Ultra plan's model (--model), or reuses the one the pane ran; starts dev opencode-bridge for it, then runs
the OpenCode TUI on that session in its place. The bridge stops the server once the TUI exits.`,
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			if err := refuseCodexManager(tmux.New(), "dev opencode-run"); err != nil {
				return err
			}
			pane := os.Getenv("TMUX_PANE")
			if pane == "" {
				return errors.New("dev opencode-run runs in a tmux pane")
			}
			dir, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			path, err := exec.LookPath(opencode.Command)
			if err != nil {
				return err
			}
			// Its server is in no terminal's reach: closing the pane or Ctrl-C must end it from here until its bridge runs
			ctx, reset := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer reset()
			local, err := opencode.LoadLocal(model)
			if err != nil {
				return err
			}
			server, err := opencode.StartWorkerServer(ctx, path, local)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, server.Stop()) }()
			api := opencode.NewFor(server)
			if local == nil {
				if err := api.SignedIn(dir); err != nil {
					return err
				}
			} else {
				for _, key := range []string{"OPENCODE_DISABLE_MODELS_FETCH", "OPENCODE_DISABLE_AUTOUPDATE"} {
					if err := os.Setenv(key, "1"); err != nil {
						return err
					}
				}
			}
			id, err := openCodeSession(tmux.New(), api, pane, dir, model)
			if err != nil {
				return err
			}
			// Left by a bridge that was killed; its record, the only trace of it, stays while it can't be stopped
			if old, err := opencode.ReadService(id); err == nil {
				if err := old.Stop(); err != nil {
					return fmt.Errorf("the session's last server, process %d, may still run: %w", old.PID, err)
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := server.Save(id); err != nil {
				return err
			}
			if err := startOpenCodeBridge(id); err != nil {
				return err
			}
			if err := os.Setenv(opencode.PasswordEnv, server.Password); err != nil {
				return err
			}
			// Its bridge's parent from here: the bridge ends once the TUI exits
			return syscall.Exec(path, []string{opencode.Command, "--server", server.URL, "-s", id, dir}, os.Environ())
		},
	}
	cmd.Flags().StringVar(&model, "model", "", "Google AI Ultra plan model a new session runs (default "+opencode.WorkerModel.ID+")")
	return cmd
}

// checkOpenCodeModel keeps start's plan model when opencode models lists it within timeout, or moves a start on
// opencode.WorkerModel, named or by default, to opencode.FallbackModel, noted on stderr, while OpenCode lacks it
// and allowed (the project's allowed models) takes the fallback; anything else is an error.
func checkOpenCodeModel(cmd *cobra.Command, start *agent.Start, timeout time.Duration, allowed func(model string) error) error {
	path, err := exec.LookPath(opencode.Command)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	listed, err := opencode.PlanModels(ctx, path)
	if err != nil {
		return fmt.Errorf("checking --model: %w", err)
	}
	model, err := opencode.PlanModel(start.Model, listed)
	if err != nil {
		return err
	}
	if model != start.Model {
		if err := allowed(model); err != nil {
			return fmt.Errorf("opencode models lists no %s yet, and its stand-in can't start: %w", opencode.WorkerModel.ID, err)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "note: opencode models lists no %s yet: the worker starts on %s\n", opencode.WorkerModel.ID, model)
		start.Model = model
	}
	return nil
}

// planModelAllowed is checkOpenCodeModel's check of a fallback model against project's allowed models.
func planModelAllowed(cmd *cobra.Command, project string) func(string) error {
	return func(model string) error {
		_, err := checkProjectAllowed(cmd, project, agent.OpenCode, &agent.Start{Model: model}, false)
		return err
	}
}

// openCodeStandIn reports an OpenCode worker that checkOpenCodeModel started on opencode.FallbackModel.
func openCodeStandIn(a control.Agent) bool {
	return strings.EqualFold(a.Label, agent.OpenCode) && a.Model == opencode.FallbackModel
}

// openCodeSession is the id of the session pane's TUI shows: the one it showed before, while the server still
// has it, else a new one in dir.
func openCodeSession(c *tmux.Client, api *opencode.Client, pane, dir, model string) (string, error) {
	out, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}\t#{"+opencode.OptSession+"}")
	if err != nil {
		return "", err
	}
	name, id, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\t")
	if id != "" {
		ok, err := api.SessionExists(id)
		if err != nil {
			return "", err
		}
		if ok {
			return id, nil
		}
	}
	id, logErr, err := newOpenCodeSession(api, pane, name, dir, model)
	if err != nil {
		return "", err
	}
	// The pane names the session first: a start that fails on the log finds it again
	if _, err := c.Run("set-option", "-p", "-t", pane, opencode.OptSession, id); err != nil {
		return "", err
	}
	return id, logErr
}

// newOpenCodeSession creates the session of the worker in pane and writes to openCodeLog why it can't read its
// own command output unasked, if it can't; logErr is that reason with why it wasn't written.
func newOpenCodeSession(api *opencode.Client, pane, name, dir, model string) (id string, logErr, err error) {
	id, unread, err := api.NewWorkerSession(name, dir, model)
	if err != nil || unread == nil {
		return id, nil, err
	}
	if err := logOpenCode(pane, id, unread); err != nil {
		return id, errors.Join(unread, err), nil
	}
	return id, nil, nil
}

// logOpenCode adds err to openCodeLog, as dev opencode-bridge writes its own.
func logOpenCode(pane, id string, err error) error {
	log, logErr := openCodeLogFile()
	if logErr != nil {
		return logErr
	}
	_, logErr = fmt.Fprintf(log, "%s %s %s: %v\n", time.Now().Format(time.DateTime), pane, id, err)
	return errors.Join(logErr, log.Close())
}

// openCodeLogFile opens openCodeLog in dev's state directory to add to it.
func openCodeLogFile() (*os.File, error) {
	dir, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, openCodeLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
}

// startOpenCodeBridge starts dev opencode-bridge for session id in its own process group, its errors going to
// openCodeLog in dev's state directory.
func startOpenCodeBridge(id string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	log, err := openCodeLogFile()
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	bg := exec.Command(self, "opencode-bridge", id)
	bg.Stdout, bg.Stderr = log, log
	bg.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := bg.Start(); err != nil {
		return err
	}
	return bg.Process.Release()
}

// bridgeRetry is how long dev opencode-bridge waits before it follows the server's events again once they broke,
// and bridgeTick how often it checks its TUI is still there and ends a turn its subagents held. A read of the server's
// state that failed is made again after bridgeRetry, then each time twice as long, up to resyncRetryMax.
const (
	bridgeRetry = 3 * time.Second
	bridgeTick  = time.Second

	resyncRetryMax = time.Minute
)

// tuiWait is how long dev opencode-bridge waits for the TUI to run in its pane, polled every tuiPoll.
const (
	tuiWait = 30 * time.Second
	tuiPoll = 100 * time.Millisecond
)

func newOpenCodeBridgeCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "opencode-bridge <session>",
		Short:  "OpenCode worker helper: record its session's turns and permission requests on its pane, tell its boss",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pane := os.Getenv("TMUX_PANE")
			if pane == "" {
				return errors.New("dev opencode-bridge runs in a tmux pane")
			}
			id, parent := args[0], os.Getppid()
			logf := func(err error) {
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s %s %s: %v\n", time.Now().Format(time.DateTime), pane, id, err)
				}
			}
			// Caught until the server is stopped, as only this process ends it
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer cancel()
			// Held from here: a TUI started in the pane after this one has a server of its own
			server, err := opencode.ReadService(id)
			if err != nil {
				return err
			}
			defer func() {
				err := server.Stop()
				if err == nil {
					err = server.Forget(id)
				}
				logf(err)
			}()
			c, api := tmux.New(), opencode.NewFor(server)
			fx := &openCodeEffects{c: c, pane: pane, session: id}
			b := opencode.NewBridge(id, fx)
			events := make(chan opencode.Event, 64)
			// What became of the event stream, in order
			type link int
			const (
				firstUp link = iota
				up
				down
			)
			stream, gone := make(chan link, 1), make(chan struct{})
			go func() {
				next := firstUp
				for ctx.Err() == nil {
					err := api.Events(ctx, func() { stream <- next; next = up }, func(e opencode.Event) { events <- e })
					if ctx.Err() != nil {
						return
					}
					logf(err)
					if errors.Is(err, syscall.ECONNREFUSED) {
						// Nothing starts it again
						close(gone)
						return
					}
					if next == up {
						stream <- down
					}
					select {
					case <-ctx.Done():
					case <-time.After(bridgeRetry):
					}
				}
			}()
			tick := time.NewTicker(bridgeTick)
			defer tick.Stop()
			// Read once the worker is ready: an event before would be recorded while its TUI doesn't run yet
			var follow <-chan opencode.Event
			var again <-chan time.Time
			var back resyncBackoff
			// Those the stream gave so far first, a turn's last text among them; then those missed meanwhile, or a turn
			// of a session the TUI came back to. Those the stream gives again after change nothing (Bridge.Handle)
			sync := func() {
				handleQueued(b, events, logf)
				behind, err := resync(api, b)
				logf(err)
				again = back.next(behind)
			}
			for {
				select {
				case l := <-stream:
					if l == down {
						b.Lost()
						continue
					}
					b.Back()
					if l == firstUp {
						if err := fx.ready(api, parent, logf); err != nil {
							// No TUI: no state, so dev agent start times out naming this log
							logf(err)
							return nil
						}
					}
					sync()
					follow = events
				case <-again:
					// Also with the stream broken: it fails once more, and the next connection reads anyway
					sync()
				case <-ctx.Done():
					return nil
				case <-gone:
					handleQueued(b, events, logf)
					logf(fx.Failed("OpenCode's server ended: close the worker and start it again", ""))
					return nil
				case e := <-follow:
					logf(b.Handle(e, time.Now()))
				case now := <-tick.C:
					if os.Getppid() != parent {
						// Its TUI exited
						return nil
					}
					tickBridge(b, follow, now, logf)
				}
			}
		},
	}
}

// handleQueued gives b the events the stream gave so far.
func handleQueued(b *opencode.Bridge, events <-chan opencode.Event, logf func(error)) {
	for len(events) > 0 {
		logf(b.Handle(<-events, time.Now()))
	}
}

// tickBridge ticks b at now, after the queued events: the server's next turn may be among them.
func tickBridge(b *opencode.Bridge, events <-chan opencode.Event, now time.Time, logf func(error)) {
	handleQueued(b, events, logf)
	logf(b.Tick(now))
}

// openCodeEffects records an OpenCode worker's state on its pane and tells its boss and the user, as the hooks of
// Claude's do: each with the hook input Claude would give.
type openCodeEffects struct {
	c       *tmux.Client
	pane    string
	session string
}

// resyncBackoff spaces the reads of the server's state made again after one failed.
type resyncBackoff struct{ wait time.Duration }

// next is when to read again after a read that left the bridge behind the server; nil, and the wait starts over, after
// one that didn't.
func (r *resyncBackoff) next(behind bool) <-chan time.Time {
	if !behind {
		r.wait = 0
		return nil
	}
	r.wait = min(max(2*r.wait, bridgeRetry), resyncRetryMax)
	return time.After(r.wait)
}

// resync gives b the server's word on what runs and waits in the worker's sessions. behind: a read failed, so b may
// not have all of it.
func resync(api *opencode.Client, b *opencode.Bridge) (behind bool, err error) {
	kids, err := api.Children(b.Root)
	if err != nil {
		return true, err
	}
	// What starts after the question isn't in the answer, and the reads after it may take long
	asked := time.Now()
	running, err := api.Active()
	if err != nil {
		return true, err
	}
	sessions := append(kids, b.Root)
	pending, err := api.PendingOf(sessions)
	if err != nil {
		return true, err
	}
	// A session whose forms can't be read keeps those the bridge has: the turns, the requests and the other sessions'
	// forms are still set right
	forms, failed, err := api.FormsOf(sessions)
	for _, f := range b.Forms() {
		if failed[f.SessionID] {
			forms = append(forms, f)
		}
	}
	return err != nil, errors.Join(err, b.Resync(kids, running, pending, forms, asked))
}

// ready gives the worker its start text (standing rules, shared memory) as an instruction entry, as OpenCode runs no
// hook dev could print it from, then records it idle with its session once its TUI runs.
func (fx *openCodeEffects) ready(api *opencode.Client, tui int, logf func(error)) error {
	// Recorded before the TUI runs, the state would name dev's process, not OpenCode's (agent.Trusted)
	for start := time.Now(); ; time.Sleep(tuiPoll) {
		out, err := fx.c.Run("display-message", "-p", "-t", fx.pane, "#{pane_current_command}")
		if err != nil {
			return err
		}
		if agent.OpenCodeCommand(strings.TrimSpace(out)) {
			break
		}
		if time.Since(start) > tuiWait || os.Getppid() != tui {
			return fmt.Errorf("the OpenCode TUI didn't start within %s: pane runs %q", tuiWait, strings.TrimSpace(out))
		}
	}
	// Given before the worker is recorded idle, so no prompt comes first; failed, it runs without them rather than
	// untracked
	text, err := inbox.WorkerStart(fx.c, fx.pane, agent.OpenCode)
	if err == nil && text != "" {
		err = api.Instruct(fx.session, "dev-worker", text)
	}
	if err != nil {
		logf(fmt.Errorf("no standing rules for the worker: %w", err))
	}
	return fx.record(agent.Idle, map[string]string{"hook_event_name": "SessionStart", "source": "startup"}, false)
}

// record writes state with the hook input fields on the pane, and with tell the input goes to the boss's inbox and
// the user's notifications.
func (fx *openCodeEffects) record(state string, fields map[string]string, tell bool) error {
	if live, err := fx.live(); !live {
		return paneError(err)
	}
	fields["session_id"] = fx.session
	input, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if err := agent.Record(fx.c, fx.pane, state, agent.Session{ID: fx.session}, agent.ParseHook(input)); err != nil {
		return paneError(err)
	}
	if !tell {
		return nil
	}
	return errors.Join(
		notify.Run(fx.c, fx.pane, input, os.Getenv("__CFBundleIdentifier")),
		inbox.WorkerHook(fx.c, control.RealClock, fx.pane, input),
	)
}

// paneError is err as one of a pane that wasn't written: the bridge writes it again (opencode.PaneError).
func paneError(err error) error {
	if err == nil {
		return nil
	}
	return opencode.PaneError{Err: err}
}

func (fx *openCodeEffects) Started() error {
	return fx.record(agent.Working, map[string]string{"hook_event_name": "UserPromptSubmit"}, true)
}

func (fx *openCodeEffects) Asked(p opencode.Permission) error {
	if live, err := fx.live(); !live {
		return paneError(err)
	}
	q := agent.OpenCodeQuestion(p.Action, p.Resources)
	if err := agent.RecordQuestion(fx.c, fx.pane, q); err != nil {
		return paneError(err)
	}
	if _, err := fx.c.Run("set-option", "-p", "-t", fx.pane, opencode.OptAsk, p.SessionID+" "+p.ID, ";", "set-option", "-pu", "-t", fx.pane, opencode.OptForm); err != nil {
		return paneError(err)
	}
	fields := map[string]string{"hook_event_name": "Notification", "notification_type": agent.PermissionPrompt,
		"title": "Needs approval", "message": q.Ask()}
	onPage, err := fx.onPage(p)
	if onPage {
		fields[inbox.OnPageField] = "1"
	}
	return errors.Join(err, fx.record(agent.Waiting, fields, true))
}

// onPage reports that the user can answer p on /manager: a paired device has the right, and the page has all of p
// to show, so its card has buttons. p is read from the server again, as the page does: its event has no edit's change.
// Not whether dev serve runs.
func (fx *openCodeEffects) onPage(p opencode.Permission) (bool, error) {
	device, err := answersDevice()
	if !device || err != nil {
		return false, err
	}
	api := opencode.New(fx.session)
	api.HTTP.Timeout = openCodePageWait
	p, ok, err := api.PendingRequest(p.SessionID, p.ID)
	if !ok || err != nil {
		return false, err
	}
	card, err := openCodePrompt(api, p)
	return card.whole, err
}

// answersDevice reports a paired device with the right to answer permission prompts on /manager.
func answersDevice() (bool, error) {
	dir, err := authDir()
	if err != nil {
		return false, err
	}
	devices, err := serve.Devices(dir)
	return slices.ContainsFunc(devices, func(d serve.PairedDeviceInfo) bool { return d.Answers }), err
}

// AskedForm records the form's questions as what the pane waits on, and tells the boss whether the user can answer
// them on /manager.
func (fx *openCodeEffects) AskedForm(f opencode.Form) error {
	if live, err := fx.live(); !live {
		return paneError(err)
	}
	q := formQuestion(f)
	big := agent.RecordQuestion(fx.c, fx.pane, q)
	if big != nil && len(q.Questions) == 0 {
		return paneError(big)
	}
	if big != nil && len(q.Questions) > 0 {
		// More than tmux takes in a command: the pane has its first question alone, the page reads the form from the server
		q.Questions = []agent.Ask{{Question: q.Questions[0].Question, Header: q.Questions[0].Header}}
		if err := agent.RecordQuestion(fx.c, fx.pane, q); err != nil {
			return errors.Join(big, paneError(err))
		}
	}
	if _, err := fx.c.Run("set-option", "-p", "-t", fx.pane, opencode.OptForm, f.SessionID+" "+f.ID, ";", "set-option", "-pu", "-t", fx.pane, opencode.OptAsk); err != nil {
		return errors.Join(big, paneError(err))
	}
	fields := map[string]string{"hook_event_name": "Notification", "notification_type": agent.PermissionPrompt,
		"title": "Asks a question", "message": q.Ask()}
	onPage, err := formOnPage(f)
	if onPage {
		fields[inbox.OnPageField] = "1"
	}
	return errors.Join(big, err, fx.record(agent.Waiting, fields, true))
}

func formQuestion(f opencode.Form) agent.Question {
	var asks []agent.Ask
	for _, field := range f.Fields {
		a := agent.Ask{Question: field.Description, Header: field.Title, MultiSelect: field.Type == "multiselect"}
		for _, o := range field.Options {
			a.Options = append(a.Options, agent.Choice{Label: o.Label, Description: o.Description})
		}
		asks = append(asks, a)
	}
	return agent.OpenCodeForm(asks)
}

func (fx *openCodeEffects) Answered() error {
	if _, err := fx.c.Run("set-option", "-pu", "-t", fx.pane, agent.OptQuestion, ";", "set-option", "-pu", "-t", fx.pane, opencode.OptAsk,
		";", "set-option", "-pu", "-t", fx.pane, opencode.OptForm); err != nil {
		return paneError(err)
	}
	return fx.record(agent.Working, map[string]string{"hook_event_name": "PostToolUse"}, false)
}

func (fx *openCodeEffects) Finished(last string) error {
	return fx.ended(map[string]string{"hook_event_name": "Stop", "last_assistant_message": last}, true)
}

func (fx *openCodeEffects) Failed(why, last string) error {
	return fx.ended(map[string]string{"hook_event_name": "StopFailure", "error": why, "last_assistant_message": last}, true)
}

// Interrupted: as Claude's Esc, no note.
func (fx *openCodeEffects) Interrupted() error {
	return fx.ended(map[string]string{"hook_event_name": "Stop"}, false)
}

func (fx *openCodeEffects) ended(fields map[string]string, tell bool) error {
	if live, err := fx.live(); !live {
		return paneError(err)
	}
	if _, err := fx.c.Run("set-option", "-pu", "-t", fx.pane, opencode.OptAsk, ";", "set-option", "-pu", "-t", fx.pane, opencode.OptForm); err != nil {
		return paneError(err)
	}
	return fx.record(agent.Idle, fields, tell)
}

// openCodeReady waits, up to timeout, for the bridge of OpenCode worker a to record it idle.
func openCodeReady(c *tmux.Client, a control.Agent, timeout time.Duration) (control.Agent, error) {
	clk := control.RealClock
	for start := clk.Now(); ; clk.Sleep(tuiPoll) {
		st, err := control.ReadStatus(c, a.Pane)
		if err != nil {
			return control.Agent{}, err
		}
		if st.Trusted() != "" {
			return control.Resolve(c, a.Session)
		}
		if clk.Now().Sub(start) >= timeout {
			return control.Agent{}, fmt.Errorf("%w after %s: OpenCode runs but dev opencode-bridge recorded no state: see %s in dev's state directory", control.ErrTimeout, timeout, openCodeLog)
		}
	}
}

// live reports the worker's TUI still running in its pane: gone (the bridge ends within bridgeTick), a state recorded
// would name the shell's command, taken for a Claude's.
func (fx *openCodeEffects) live() (bool, error) {
	out, err := fx.c.Run("display-message", "-p", "-t", fx.pane, "#{pane_current_command}")
	return err == nil && agent.OpenCodeCommand(strings.TrimSpace(out)), err
}
