// Package open starts or attaches a dev session with the default layout (project.sh).
package open

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/term"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/ptywrap"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/worktree"
)

// ErrShown wraps failures Run already printed (and paused on); the caller exits 1 without printing again.
var ErrShown = errors.New("open failed")

// errTaken is a start that saw no session and finds one by now: another start made it meanwhile.
func errTaken(session string) error {
	return fmt.Errorf("session %s was opened by someone else during the start: run it again to use that one", session)
}

// Options select the session to open.
type Options struct {
	Path     string // project directory, ~ already expanded
	Name     string // project key: session base name and @project
	Worktree string // worktree name under .claude/worktrees; empty = main checkout
	Detach   bool   // dev agent start: create the session if missing; no restore, title or attach
	Agent    string // agent.Claude, agent.Codex, agent.Agy or agent.OpenCode, typed into the Agent pane; empty = claude
	// Mark marks a session Run made, before its layout, as a coordinator's worker (dev agent start from a tmux pane or
	// with --boss), whose claude starts without Remote Control; a session that exists by then is refused. nil for the
	// user's own and a reused one.
	Mark func(session string) error
	// New: the caller saw no session and starts one (dev agent start, also outside tmux, where Mark is nil): one that
	// exists by then is refused, as with Mark.
	New bool
	// Created, when set, is true once Run made the session itself, also when a later step fails.
	Created          *bool
	WorkerGoTrimpath bool
	// CodexRules returns a new session's TOML instructions file, or "" to keep Codex's own settings.
	CodexRules        func(dir string) (file string, err error)
	CodexWriteDirs    []string    // additional writable directories for this worker
	CodexApprovalHook bool        // append agent.CodexApprovalHook for a Codex worker
	Boss              string      // dev agent start --boss: the boss session whose window sizes a new session
	Start             agent.Start // dev agent start --model, --effort: what a new session's claude (agy or codex) starts with
	// SubagentModel is the model a Claude worker's subagents run, "" for agent.SonnetSubagentModel.
	SubagentModel string
}

// ensureSidebar makes sure an existing session shows its sidebar before it is attached.
func ensureSidebar(c *tmux.Client, session string) {
	// Best effort, like bash's `>/dev/null 2>&1 || true`: a missing origin only skips the focus
	// give-back, and a failing sidebar never blocks opening the session.
	from, _ := sidebar.ResolveOrigin(c, "")
	_ = sidebar.Ensure(c, session, from)
}

var (
	ensureWorktree  = worktree.Ensure
	stdinIsTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }
)

// Run opens the session: worktree, first-run restore, title, then attach to an
// existing session or create the layout and attach. out receives user-facing messages.
func Run(c *tmux.Client, opts Options, out io.Writer) error {
	home := os.Getenv("HOME")
	inTmux := os.Getenv("TMUX") != ""
	path := opts.Path
	session := sidebar.SessionName(opts.Name, opts.Worktree)

	// Warnings must outlive the switch to the new session, hence display-message.
	notify := func(msg string) {
		fmt.Fprintln(out, msg)
		if inTmux {
			if _, err := c.Run("display-message", msg); err != nil {
				fmt.Fprintln(out, err)
			}
		}
	}
	if opts.Worktree != "" {
		wtPath, err := ensureWorktree(path, opts.Worktree, notify)
		if err != nil {
			fmt.Fprintln(out, "❌ "+err.Error())
			if !opts.Detach {
				Pause(out, "Press enter to close…")
			}
			return fmt.Errorf("%w: %w", ErrShown, err)
		}
		path = wtPath
	}

	width, height := terminalSize(sizeSources(c, inTmux, opts.Boss, os.Getenv)...)
	if opts.Detach {
		width, height = max(width, detachedWidth), max(height, detachedHeight)
	}

	// Detached: tmux-resurrect's restore switches clients, which would pull the user's client away
	if !opts.Detach {
		if err := RestoreOnce(c, home, out); err != nil {
			return err
		}
		fmt.Fprintf(out, "\033]2;%s\007", session)
	}

	found, err := hasSession(c, session)
	if err != nil {
		return err
	}
	if found && (opts.Mark != nil || opts.New) {
		// The caller saw none: neither its worker nor checked for its agent
		return errTaken(session)
	}
	rules := ""
	if opts.Agent == agent.Codex && !found {
		if rules, err = opts.CodexRules(path); err != nil {
			return fmt.Errorf("codex rules: %w", err)
		}
	}
	// A session found keeps the agent it runs: no command to build, nor one to refuse
	agentCmd := ""
	if !found {
		if agentCmd, err = opts.agentCommand(session, path, rules); err != nil {
			return err
		}
	}
	if found {
		if err := opts.Start.CheckExisting(c, session); err != nil {
			return err
		}
	}
	if opts.Detach {
		if found {
			return nil
		}
		return opts.createLayout(c, session, path, agentCmd, width, height, notify)
	}
	if found {
		ensureSidebar(c, session)
	} else if err := opts.createLayout(c, session, path, agentCmd, width, height, notify); err != nil {
		return err
	}
	return attach(c, session, inTmux)
}

// detachedWidth and detachedHeight are the least a session nobody attaches to is made with: with no client the size
// search may end at 80x24, where the sidebar leaves the agent's half 1 column and its input box unread.
const detachedWidth, detachedHeight = 160, 40

// sizeSources is boss's window, which a --boss worker is watched from, then project.sh's order (tmux client,
// stty on /dev/tty, COLUMNS/LINES, tput) with the widest attached client after the tty, for a caller with
// neither (a desktop app's Bash tool).
func sizeSources(c *tmux.Client, inTmux bool, boss string, getenv func(string) string) []sizeSource {
	return []sizeSource{bossSize(c, boss), tmuxSize(c, inTmux), ttySize, widestClient(c), envSize(getenv), tputSize}
}

// sizeSource reports a terminal size; ok=true ends the chain even when the values are unusable.
type sizeSource func() (width, height string, ok bool)

// terminalSize takes the first source that answers; a missing or non-numeric dimension becomes 80x24.
func terminalSize(sources ...sizeSource) (width, height int) {
	for _, src := range sources {
		if w, h, ok := src(); ok {
			return parseDim(w, 80), parseDim(h, 24)
		}
	}
	return 80, 24
}

func parseDim(s string, def int) int {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// tmuxSize asks for the current client's size; inside tmux it ends the chain.
func tmuxSize(c *tmux.Client, inTmux bool) sizeSource {
	return func() (string, string, bool) {
		if !inTmux {
			return "", "", false
		}
		// An unanswerable query falls through to 80x24 like bash's 2>/dev/null.
		res, _ := c.Run("display-message", "-p", "#{client_width}"+tmux.Sep+"#{client_height}")
		w, h, _ := strings.Cut(strings.TrimSpace(res), tmux.Sep)
		return w, h, true
	}
}

// bossSize is boss's window; "" or a missing session doesn't answer.
func bossSize(c *tmux.Client, boss string) sizeSource {
	return func() (string, string, bool) {
		if boss == "" {
			return "", "", false
		}
		res, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(boss), "#{window_width}"+tmux.Sep+"#{window_height}")
		w, h, _ := strings.Cut(strings.TrimSpace(res), tmux.Sep)
		return w, h, err == nil && w != ""
	}
}

// widestClient is the widest attached client of any session; no server or no client doesn't answer.
func widestClient(c *tmux.Client) sizeSource {
	return func() (string, string, bool) {
		res, err := c.Run("list-clients", "-F", "#{client_width}"+tmux.Sep+"#{client_height}")
		if err != nil {
			return "", "", false
		}
		var width, height string
		for line := range strings.Lines(res) {
			w, h, _ := strings.Cut(strings.TrimSpace(line), tmux.Sep)
			if parseDim(w, 0) > parseDim(width, 0) {
				width, height = w, h
			}
		}
		return width, height, width != ""
	}
}

var ttySize sizeSource = func() (string, string, bool) {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return "", "", false
	}
	defer func() { _ = tty.Close() }()
	w, h, err := term.GetSize(int(tty.Fd()))
	if err != nil {
		return "", "", false
	}
	return strconv.Itoa(w), strconv.Itoa(h), true
}

func envSize(getenv func(string) string) sizeSource {
	return func() (string, string, bool) {
		w, h := getenv("COLUMNS"), getenv("LINES")
		return w, h, w != "" && h != ""
	}
}

var tputSize sizeSource = func() (string, string, bool) {
	return tput("cols"), tput("lines"), true
}

func tput(capability string) string {
	res, _ := exec.Command("tput", capability).Output()
	return strings.TrimSpace(string(res))
}

// RestoreOnce restores saved sessions on the first dev of a tmux server, so `dev <name>` attaches to
// the restored session instead of creating a new one. Under DEV_PROOF nothing is restored, only marked.
func RestoreOnce(c *tmux.Client, home string, out io.Writer) error {
	// An error here is usually "no server running": nothing restored yet either.
	if done, err := c.Run("show-option", "-gqv", "@dev_restored"); err == nil && strings.TrimSpace(done) != "" {
		return nil
	}
	cmd := []string{"start-server", ";", "set-option", "-g", "@dev_restored", "1"}
	if os.Getenv(agent.ProofEnv) == "" {
		cmd = append(cmd, ";", "run-shell", home+"/.tmux/plugins/tmux-resurrect/scripts/restore.sh")
	} else {
		fmt.Fprintf(out, "⚠  %s set: saved sessions not restored\n", agent.ProofEnv)
	}
	res, err := c.RunFromHome(cmd...)
	fmt.Fprint(out, res)
	if err != nil {
		// Like bash, a failed restore is reported but doesn't stop the session from opening.
		fmt.Fprintln(out, err)
	}
	// A server left with no sessions after the restore exits at once, taking any warnings with it.
	warnings, _ := c.Run("show-option", "-gqv", "@dev_resurrect_warnings")
	if warnings = strings.TrimSpace(warnings); warnings == "" {
		return nil
	}
	if _, err := c.Run("set-option", "-gu", "@dev_resurrect_warnings"); err != nil {
		return err
	}
	fmt.Fprintln(out, "⚠  Session restore: "+warnings)
	Pause(out, "Press enter to continue…")
	return nil
}

// hasSession matches name exactly; any tmux exit status (no such session, no server) means absent.
func hasSession(c *tmux.Client, name string) (bool, error) {
	_, err := c.Run("has-session", "-t", tmux.SessionTarget(name))
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return false, nil
	}
	return err == nil, err
}

// agentCommand is the line session's Agent pane runs to start kind (bareCommand; typed as agent.Typed has it), agent.MarkerEnv set for it alone: the
// pane's shell runs user-only commands again once it exits or is suspended, and an alias for a bare codex applies.
func (opts Options) agentCommand(session, dir, rules string) (string, error) {
	kind := cmp.Or(opts.Agent, agent.Claude)
	worker := opts.Mark != nil
	cmd, err := bareCommand(kind, opts.Name, session, dir, worker, opts.SubagentModel, opts.Start, opts.CodexWriteDirs, opts.CodexApprovalHook)
	if err != nil {
		return "", err
	}
	if kind == agent.Codex && rules != "" {
		// Inline instructions would put every such start over agent.TypedMax.
		cmd += ` -c "developer_instructions=$_dev_codex_rules"`
		line := agent.Marked(kind, cmd, worker && opts.WorkerGoTrimpath)
		return `_dev_codex_rules=$(command cat ` + tmux.ShellJoin(rules) + `) && ` + line +
			` && unset _dev_codex_rules || { unset _dev_codex_rules; false; }`, nil
	}
	return agent.Marked(kind, cmd, worker && opts.WorkerGoTrimpath), nil
}

// bareCommand starts kind: claude, named session in Remote Control unless a worker's, with start's model and effort,
// under dev pty-wrap so its images get through tmux, its clean exit closing the session; agy with start's model and
// effort, with --remote-control only for non-worker boss-* and manager sessions (unless under DEV_PROOF), a
// linked-worktree worker also with session-scoped --settings allowing read-only access to the repo's shared .git
// directory and the worktree's .git pointer file; codex with them and the marker set in its shells, which its
// shell_environment_policy may filter, and the server saving to shared memory as project's (agent.CodexMemory), a
// worker's also with dir's git directories writable, so it commits in its workspace-write sandbox without an approval.
func bareCommand(kind, project, session, dir string, worker bool, subagent string, start agent.Start, writeDirs []string, approvalHook bool) (string, error) {
	switch kind {
	case agent.Agy:
		args := append([]string{agent.Agy}, start.Args(false)...)
		if !worker && (session == "manager" || strings.HasPrefix(session, "boss-")) && os.Getenv(agent.ProofEnv) == "" {
			args = append(args, "--remote-control")
		}
		if worker {
			wtArgs, err := agent.AgyWorktreeSettings(dir)
			if err != nil {
				return "", err
			}
			args = append(args, wtArgs...)
		}
		return tmux.ShellJoin(args...), nil
	case agent.Codex:
		// codex stays a bare word, so the user's shell alias for it still applies
		args := append([]string{"-c", "shell_environment_policy.set." + agent.MarkerEnv + "=" + kind}, start.CodexArgs()...)
		var memory []string
		var err error
		if worker {
			memory, err = agent.CodexWorkerMemory(project, session)
		} else {
			memory, err = agent.CodexMemory(project, session)
		}
		if err != nil {
			return "", err
		}
		args = append(args, memory...)
		if worker {
			args = append(args, "-c", "agents.default_subagent_reasoning_effort=low")
			args = append(args, "-c", "notice.hide_rate_limit_model_nudge=true")
			dirs, err := worktree.GitDirs(dir)
			if err != nil {
				return "", err
			}
			writable, err := agent.CodexWritable(append(dirs, writeDirs...))
			if err != nil {
				return "", err
			}
			args = append(args, writable...)
			if approvalHook {
				exe, err := os.Executable()
				if err != nil {
					return "", err
				}
				args = append(args, agent.CodexApprovalHook(exe)...)
			}
		}
		return agent.Codex + " " + tmux.ShellJoin(args...), nil
	case agent.OpenCode:
		if !worker {
			return "", errors.New("OpenCode runs workers only: start it from a boss (dev agent start)")
		}
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		args := []string{exe, "opencode-run", dir}
		if start.Model != "" {
			args = append(args, "--model", start.Model)
		}
		return tmux.ShellJoin(args...), nil
	case agent.Claude:
		exe := ""
		if worker {
			var err error
			if exe, err = os.Executable(); err != nil {
				return "", err
			}
		}
		argv, err := ptywrap.ClosingArgv(agent.ClaudeArgv(session, exe, start.Args(false)...)...)
		if err != nil {
			return "", err
		}
		cmd := tmux.ShellJoin(argv...)
		if worker {
			cmd = agent.SubagentEnv(subagent) + cmd
		}
		return cmd, nil
	default:
		return "", fmt.Errorf("unknown agent %q, want claude, codex, agy or opencode", kind)
	}
}

// createLayout builds the default session: Agent (agentCmd | lazygit over a terminal, sidebar on the
// left) and Files (nvim | two terminals), finishing on the agent pane; start is recorded on the session.
func (opts Options) createLayout(c *tmux.Client, session, path, agentCmd string, width, height int, notify func(string)) error {
	target := tmux.SessionTarget(session)
	// A relative project path is the caller's, not the server's (started from home) or a pane's
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	sidebarCmd, err := sidebar.PaneCommand(path)
	if err != nil {
		return err
	}
	run := func(args ...string) string {
		if err != nil {
			return ""
		}
		var res string
		res, err = c.Run(args...)
		return strings.TrimSpace(res)
	}

	// cd first: in a removed server directory tmux 3.8 starts panes there, ignoring -c
	cd := "cd " + tmux.ShellJoin(path) + " && "
	// Before the session: a start file that cannot be written leaves no session without its agent
	typed, remove, err := agent.Typed(config.StateDir, cd+agentCmd)
	if err != nil {
		return fmt.Errorf("agent start file: %w", err)
	}

	// From home: with no server yet, this starts it
	if _, err := c.RunFromHome("new-session", "-d", "-x", strconv.Itoa(width), "-y", strconv.Itoa(height),
		"-s", session, "-c", path, "-n", "Agent"); err != nil {
		if tmux.IsDuplicateSession(err) {
			err = errTaken(session)
		}
		return errors.Join(err, remove())
	}
	if opts.Created != nil {
		*opts.Created = true
	}
	if opts.Mark != nil {
		if err := opts.Mark(session); err != nil {
			// Run again, the start would take it for another's session and never mark it
			_, killErr := c.Run("kill-session", "-t", target)
			return errors.Join(fmt.Errorf("marking %s as a worker: %w", session, err), killErr, remove())
		}
	}
	run("set-option", "-t", target, "@project", opts.Name)
	if dir, err := c.ServerDir(); err != nil {
		notify("⚠  Cannot check the tmux server directory: " + err.Error())
	} else if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		notify("⚠  The tmux server directory is gone: new panes start in a deleted folder; restart tmux.")
	} else if err != nil {
		notify("⚠  Cannot check the tmux server directory: " + err.Error())
	}
	if set := opts.Start.SetOptions(target); set != nil {
		run(set...)
	}
	run("send-keys", "-t", target+"1", typed, "Enter")
	if err != nil {
		// Not typed. Once typed the file stays for the pane's shell, also when a later step fails
		return errors.Join(err, remove())
	}
	claude := run("display-message", "-t", target+"1.1", "-p", "#{pane_id}")
	lazygit := run("split-window", "-t", claude, "-h", "-l", "50%", "-c", path, "-PF", "#{pane_id}")
	// LazyGit checks for updates over the network on startup.
	if opts.Agent != agent.OpenCode || !strings.HasPrefix(opts.Start.Model, "local/") {
		run("send-keys", "-t", lazygit, cd+"lazygit status --screen-mode=half", "Enter")
	}
	shells := []string{run("split-window", "-t", lazygit, "-v", "-c", path, "-PF", "#{pane_id}")}

	run("new-window", "-t", target+"2", "-c", path, "-n", "Files")
	nvim := run("display-message", "-t", target+"2.1", "-p", "#{pane_id}")
	run("send-keys", "-t", nvim, cd+"nvim .", "Enter")
	right := run("split-window", "-t", nvim, "-h", "-l", "80", "-c", path, "-PF", "#{pane_id}")
	shells = append(shells, right, run("split-window", "-t", right, "-v", "-c", path, "-PF", "#{pane_id}"))
	for _, shell := range shells {
		run("send-keys", "-t", shell, cd+"clear", "Enter")
		run("set-option", "-p", "-t", shell, sidebar.OptMade, sidebar.MadeShell)
	}
	run("set-option", "-p", "-t", lazygit, sidebar.OptMade, "lazygit")
	run("set-option", "-p", "-t", nvim, sidebar.OptMade, "nvim")
	run("select-pane", "-t", nvim)

	run("select-window", "-t", target+"1")
	sidebarPane := run("split-window", "-t", claude, "-hb", "-l", "40", "-c", path, "-PF", "#{pane_id}", sidebarCmd)
	run("set-option", "-t", target, "@sidebar_pane", sidebarPane)
	run("select-pane", "-t", claude)
	return err
}

func attach(c *tmux.Client, session string, inTmux bool) error {
	if inTmux {
		_, err := c.Run("switch-client", "-t", tmux.SessionTarget(session))
		return err
	}
	return c.Interactive("attach-session", "-t", tmux.SessionTarget(session))
}

// Pause waits for Enter when a person can press it.
func Pause(out io.Writer, prompt string) {
	if !stdinIsTerminal() {
		return
	}
	fmt.Fprint(out, prompt)
	// Any outcome, EOF included, means go on, as with bash's read.
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

// ClientSize is the size a new session gets: the current client's inside tmux, else the terminal's or the
// widest attached client's.
func ClientSize(c *tmux.Client) (width, height int) {
	return terminalSize(sizeSources(c, os.Getenv("TMUX") != "", "", os.Getenv)...)
}

// Attach switches the current client to session inside tmux, else attaches this terminal to it.
func Attach(c *tmux.Client, session string) error {
	return attach(c, session, os.Getenv("TMUX") != "")
}
