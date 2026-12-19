package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/picker"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/worktree"
)

func newRootCmd() *cobra.Command {
	return newRootCmdWith(false)
}

func newRootCmdWith(skipManagerProfileCheck bool) *cobra.Command {
	root := &cobra.Command{
		Use:               "dev [project [worktree]]",
		Short:             "tmux workspace launcher for Claude Code agents",
		Args:              cobra.MaximumNArgs(2),
		SilenceUsage:      true,
		SilenceErrors:     true,
		ValidArgsFunction: completeArgs,
		Version:           selfreload.Version(),
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if mark := os.Getenv(agent.CodexManagerEnv); mark != "" && !managerStateHook(cmd, mark) && !managerMCPCmd(cmd) {
				if os.Getenv(agent.MarkerEnv) != agent.Codex {
					return errors.New("Codex manager requires DEV_AGENT=codex")
				}
				for _, key := range []string{"TMUX", "TMUX_PANE", "HOME", "CODEX_HOME", "PATH"} {
					if os.Getenv(key) == "" {
						return fmt.Errorf("Codex manager requires %s", key)
					}
				}
				// A removed hook cannot report its own absence.
				if !skipManagerProfileCheck {
					if err := checkCurrentManagerProfile(false); err != nil {
						return fmt.Errorf("Codex manager profile: %w", err)
					}
				}
			}
			if agent.InBot() && !inBotCommand(cmd) {
				if openBotNoopHook(cmd) {
					cmd.RunE = func(*cobra.Command, []string) error { return nil }
					return nil
				}
				if openBotReadAllowed(cmd) {
					return nil
				}
				if cmd.Parent() != nil && cmd.Parent().Name() == "agent" &&
					(cmd.Name() == "message" || cmd.Name() == "reply") && agentBotForm(cmd, args) {
					return botFailure(cmd, 3, errOpenBotAccess)
				}
				return botExit{3, errOpenBotAccess}
			}
			return nil
		},
	}
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if agent.InBot() && !inBotCommand(cmd) && !openBotNoopHook(cmd) {
			return botExit{3, fmt.Errorf("%w (%w)", errOpenBotAccess, err)}
		}
		return err
	})
	root.SetVersionTemplate("{{.Version}}\n")
	root.RunE = func(cmd *cobra.Command, args []string) error {
		if err := refuseCodexManager(tmux.New(), "dev"); err != nil {
			return err
		}
		if len(args) == 0 {
			return runPicker(cmd, agent.Start{})
		}
		wt, err := worktreeArg(args)
		if err != nil {
			return err
		}
		_, err = openProject(cmd, args[0], wt, false, false, nil, "", "", agent.Start{})
		return err
	}
	root.AddCommand(newCallCmd(), newListCmd(), newImportCmd(), newStateCmd(), newSidebarCmd(), newGotoCmd(), newNewCmd(),
		newResurrectCmd(), newCompactCmd(), newAgentCmd(), newStatuslineCmd(), newHerdCmd(), newPtyWrapCmd(), newQuestionCmd(),
		newDeliveredCmd(), newDesktopCmd(), newTodoCmd(), newServeCmd(), newAgyDialogCmd(), newOpenCodeRunCmd(), newOpenCodeBridgeCmd(), newNotifyUnansweredCmd(), newNotifyCardCmd(), newMemoryCmd(), newLimitsCmd(), newBotCmd(), newAutoCmd(), newRulesCmd(), newChannelsCmd(), newRoutinesCmd(), newManagerCmd(), newOversightCmd(), newStatusCmd())
	return root
}

// managerMCPCmd reports whether cmd is `dev manager mcp`, which runs its own stronger live verification.
func managerMCPCmd(cmd *cobra.Command) bool {
	return cmd.Name() == "mcp" && cmd.Parent() != nil && cmd.Parent().Name() == "manager" && cmd.Parent().Parent() == cmd.Root()
}

// Let state --codex verify the launch marker and return structured refusals.
func managerStateHook(cmd *cobra.Command, mark string) bool {
	if mark == herd.Manager || cmd.Parent() != cmd.Root() || cmd.Name() != "state" {
		return false
	}
	codex, err := cmd.Flags().GetBool("codex")
	return err == nil && codex
}

func openBotNoopHook(cmd *cobra.Command) bool {
	return cmd.Parent() == cmd.Root() && (cmd.Name() == "state" || cmd.Name() == "statusline")
}

func inBotCommand(cmd *cobra.Command) bool {
	for cmd.Parent() != nil && cmd.Parent() != cmd.Root() {
		cmd = cmd.Parent()
	}
	return cmd.Parent() != nil && cmd.Name() == "bot"
}

// worktreeArg is the optional second argument of `dev <project> [worktree]`: "" when absent.
func worktreeArg(args []string) (string, error) {
	if len(args) < 2 {
		return "", nil
	}
	if args[1] == "" {
		return "", errors.New("empty worktree name")
	}
	return args[1], nil
}

// Execute runs dev; errors are printed as "❌ <err>" (unless already shown) and exit with exitCode.
func Execute() {
	// Every close of a boss, whichever path, writes its last-session file
	sidebar.BossEnding = inbox.BossClosing
	// Any wake-urgent note added to a closed manager's pending queue triggers a non-blocking wake
	inbox.OnManagerPendingWake = func(socket string, n inbox.Note) {
		triggerManagerWake(tmux.New(), socket, false, n.Kind)
	}
	inbox.AgyCardOnPage = cardOnPage
	// A bad DEV_INBOX_COLLECT stops every command; its error is printed below, with the pause in a popup
	err := parseCollect()
	if err == nil {
		err = newRootCmd().Execute()
	}
	if err == nil {
		return
	}
	if !errors.Is(err, open.ErrShown) {
		fmt.Fprintln(os.Stderr, "❌ "+err.Error())
		// The popup closes as soon as dev exits, taking the message with it.
		if os.Getenv(picker.PopupGuard) != "" || os.Getenv(showGuard) != "" || os.Getenv(boardGuard) != "" || os.Getenv(pairGuard) != "" {
			open.Pause(os.Stderr, "Press enter to close…")
		}
	}
	os.Exit(exitCode(err))
}

// runPicker opens the chosen project's boss, or with ctrl-o its plain session, either one's Claude with start.
func runPicker(cmd *cobra.Command, start agent.Start) error {
	if os.Getenv("TMUX") != "" && os.Getenv(picker.PopupGuard) == "" {
		code, err := tmux.New().ReexecInPopup(picker.PopupGuard, "80%", "60%")
		if err != nil {
			return err
		}
		if code != 0 {
			os.Exit(code)
		}
		return nil
	}
	projects, path, err := loadProjects(cmd)
	if err != nil {
		return err
	}
	res, err := picker.Run(projects)
	if err != nil || !res.Chosen {
		return err
	}
	dir, err := res.Project.Dir()
	if err != nil {
		return err
	}
	c := tmux.New()
	if res.Session {
		return open.Run(c, open.Options{Path: dir, Name: res.Project.Name, Start: start}, cmd.OutOrStdout())
	}
	if err := open.RestoreOnce(c, os.Getenv("HOME"), cmd.OutOrStdout()); err != nil {
		return err
	}
	fresh := start
	if _, missing := c.Run("has-session", "-t", tmux.SessionTarget(herd.SessionName(res.Project.Name))); missing != nil {
		cfg, err := config.Selector(path)
		if err != nil {
			return err
		}
		if fresh, err = bossOnFable(cmd, cfg, config.MergeModels(cfg.Models, res.Project.Models), "", start); err != nil {
			return err
		}
	}
	return herd.Open(c, res.Project.Name, dir, "", start, new(herd.BossStart("", res.Project.BossEffort, fresh)))
}

// openProject opens project name, or its worktree wt (created when missing) when wt is set; detach
// creates the session without attaching and sends messages to stderr, keeping stdout for results;
// agentCmd starts in a new session's Agent pane ("" = claude), a claude with start's model and effort; with fresh
// (the caller saw no session) one that exists by now is refused. created is whether this call made the session, also
// with an error.
func openProject(cmd *cobra.Command, name, wt string, detach, fresh bool, mark func(string) error, agentCmd, boss string, start agent.Start) (created bool, err error) {
	return openProjectWith(tmux.New(), cmd, name, wt, detach, fresh, mark, agentCmd, boss, start)
}

func openProjectWith(c *tmux.Client, cmd *cobra.Command, name, wt string, detach, fresh bool, mark func(string) error, agentCmd, boss string, start agent.Start) (created bool, err error) {
	// Rejected rather than sanitized: a typo must not become a different branch.
	if wt != "" && worktree.Sanitize(wt) != wt {
		return false, fmt.Errorf("invalid worktree name %q: only A-Za-z0-9._/- allowed", wt)
	}
	projects, path, err := loadProjects(cmd)
	if err != nil {
		return false, err
	}
	p, ok := config.Find(projects, name)
	if !ok {
		stderr := cmd.ErrOrStderr()
		fmt.Fprintf(stderr, "❌ Project '%s' not found in %s\n", name, path)
		printAvailable(stderr, projects)
		return false, fmt.Errorf("%w: project %q not found", open.ErrShown, name)
	}
	dir, err := p.Dir()
	if err != nil {
		return false, err
	}
	out := cmd.OutOrStdout()
	if detach {
		out = cmd.ErrOrStderr()
		// The worktree's git and rsync write to os.Stdout
		stdout := os.Stdout
		os.Stdout = os.Stderr
		defer func() { os.Stdout = stdout }()
	}
	rules := func(dir string) (string, error) {
		var workerProject string
		if mark != nil {
			workerProject = p.Name
		}
		return codexSessionRules(c, cmd.ErrOrStderr(), dir, workerProject)
	}
	subagent := ""
	codexApprovalHook := false
	if mark != nil {
		if subagent, err = workerSubagent(cmd, path, agentCmd, start); err != nil {
			return false, err
		}
		if agentCmd == agent.Codex {
			codexApprovalHook = useCodexApprovalHook(c, cmd.ErrOrStderr())
		}
	}
	err = open.Run(c, open.Options{Path: dir, Name: p.Name, Worktree: wt, Detach: detach, New: fresh, Created: &created, Agent: agentCmd, Mark: mark,
		WorkerGoTrimpath: p.WorkerGoTrimpath, CodexRules: rules, CodexApprovalHook: codexApprovalHook, Boss: boss, Start: start, SubagentModel: subagent}, out)
	return created, err
}

// printAvailable lists the project names.
func printAvailable(w io.Writer, projects []config.Project) {
	fmt.Fprintln(w, "Available:")
	for _, p := range projects {
		fmt.Fprintln(w, "  "+p.Name)
	}
}

// completeArgs completes project names (with descriptions), then that project's worktree names.
func completeArgs(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 1 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	projects, _, err := loadProjects(cmd)
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	if len(args) == 0 {
		names := make([]string, len(projects))
		for i, p := range projects {
			names[i] = p.Name
			if p.Description != "" {
				names[i] = cobra.CompletionWithDesc(p.Name, p.Description)
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
	p, ok := config.Find(projects, args[0])
	if !ok {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	dir, err := p.Dir()
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	root, ok := worktree.Root(dir)
	if !ok {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	names, err := worktree.List(root)
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	return names, cobra.ShellCompDirectiveNoFileComp
}

// loadProjects reads projects.toml with every subcommand name reserved; also returns its path.
func loadProjects(cmd *cobra.Command) ([]config.Project, string, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return nil, "", err
	}
	projects, err := config.Load(path, reservedNames(cmd))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", fmt.Errorf("%w (create it with: dev import-projects)", err)
	}
	return projects, path, err
}

// reservedNames are the names `dev <name>` can't reach, every subcommand and alias and help, and the manager/global scopes.
func reservedNames(cmd *cobra.Command) []string {
	reserved := []string{"help", herd.Manager, memory.GlobalScope}
	for _, c := range cmd.Root().Commands() {
		reserved = append(reserved, c.Name())
		reserved = append(reserved, c.Aliases...)
	}
	return reserved
}
