package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

var errOpenBotAccess = errors.New("bot callers may only use dev bot and these reads: agent list, agent get, agent read, agent messages, limits, todo and todo list with --all or --boss boss-…, todo show --print")

// botCallerErr is why cmd, a bot-only command, refuses its caller: nil for a bot caller (agent.BotCaller).
func botCallerErr(cmd *cobra.Command) error {
	if err := refuseCodexManagerBot(todoTmux(), cmd.CommandPath()); err != nil {
		return err
	}
	if agent.BotCaller() {
		return nil
	}
	if os.Getenv(agent.BotMarkerEnv) != "" {
		return fmt.Errorf("%s is not for dev agents (CLAUDECODE or %s set)", cmd.CommandPath(), agent.MarkerEnv)
	}
	return fmt.Errorf("%s requires a bot caller (%s set)", cmd.CommandPath(), agent.BotMarkerEnv)
}

// botCallerHelp is the help line of the commands botCallerErr guards.
const botCallerHelp = "Runs only for a bot: DEV_BOT_PROCESS set outside a dev agent's session (no CLAUDECODE or DEV_AGENT), or OpenBot's OPENBOT_AGENT_PROCESS."

type botCallerPaneView struct {
	PaneID     string `tmux:"pane_id"`
	Session    string `tmux:"session_name"`
	Herd       string `tmux:"@dev_herd"`
	StartedBy  string `tmux:"@dev_started_by"`
	BossPane   string `tmux:"@dev_boss_pane"`
	BossAgent  string `tmux:"@dev_boss_agent"`
	AgentState string `tmux:"@agent_state"`
	AgentCmd   string `tmux:"@agent_cmd"`
	PaneCmd    string `tmux:"pane_current_command"`
}

// botWriteCallerErr is the stricter caller gate for sensitive bot commands (such as bot todo start and batch ratings):
// it always refuses dev agent sessions (DEV_AGENT, DEV_CODEX_MANAGER, DEV_BOSS_VERSION, or any tmux caller whose pane
// is a dev/agent pane, missing, unknown, or unreadable) regardless of bot markers, while allowing OpenBot
// (OPENBOT_AGENT_PROCESS, including with CLAUDECODE for Claude bots) and DEV_BOT_PROCESS outside any dev agent or
// Claude Code session.
func botWriteCallerErr(cmd *cobra.Command) error {
	return botWriteCallerErrWith(todoTmux(), cmd)
}

func botWriteCallerErrWith(c *tmux.Client, cmd *cobra.Command) error {
	path := cmd.CommandPath()
	switch {
	case os.Getenv(agent.CodexManagerEnv) != "":
		return fmt.Errorf("%s is not for dev agents (%s set)", path, agent.CodexManagerEnv)
	case os.Getenv(agent.MarkerEnv) != "":
		return fmt.Errorf("%s is not for dev agents (%s set)", path, agent.MarkerEnv)
	case os.Getenv(agent.VersionEnv) != "":
		return fmt.Errorf("%s is not for dev agents (%s set)", path, agent.VersionEnv)
	}
	if os.Getenv("TMUX") != "" || os.Getenv("TMUX_PANE") != "" {
		pane := strings.TrimSpace(os.Getenv("TMUX_PANE"))
		if !isValidTmuxPaneID(pane) {
			return fmt.Errorf("%s cannot verify caller tmux pane %q", path, pane)
		}
		if c == nil {
			return fmt.Errorf("%s cannot verify caller tmux pane %s", path, pane)
		}
		row, err := tmux.Display[botCallerPaneView](c, pane)
		if err != nil {
			return fmt.Errorf("%s cannot verify caller tmux pane %s: %w", path, pane, err)
		}
		if row.PaneID != pane || strings.TrimSpace(row.Session) == "" {
			return fmt.Errorf("%s cannot verify caller tmux pane %s (pane not found)", path, pane)
		}
		if isDevOrAgentPane(row) {
			return fmt.Errorf("%s is not for dev agents (caller is in a dev or agent tmux pane)", path)
		}
	}
	if os.Getenv(agent.OpenBotMarkerEnv) != "" {
		return nil
	}
	if os.Getenv(agent.BotMarkerEnv) != "" {
		if os.Getenv("CLAUDECODE") != "" {
			return fmt.Errorf("%s is not for dev agents (CLAUDECODE set)", path)
		}
		return nil
	}
	return fmt.Errorf("%s requires a bot caller (%s or %s set)", path, agent.OpenBotMarkerEnv, agent.BotMarkerEnv)
}

func isValidTmuxPaneID(pane string) bool {
	if len(pane) < 2 || pane[0] != '%' {
		return false
	}
	for i := 1; i < len(pane); i++ {
		if pane[i] < '0' || pane[i] > '9' {
			return false
		}
	}
	return true
}

func isDevOrAgentPane(row botCallerPaneView) bool {
	if strings.TrimSpace(row.Session) == inbox.Manager ||
		row.Herd != "" || row.StartedBy != "" || row.BossPane != "" || row.BossAgent != "" {
		return true
	}
	if agent.Trusted(row.AgentState, row.AgentCmd, row.PaneCmd) != "" {
		return true
	}
	return row.PaneCmd == agent.Claude || agent.CodexCommand(row.PaneCmd) ||
		agent.AgyCommand(row.PaneCmd) || agent.OpenCodeCommand(row.PaneCmd)
}

type botReadRule struct {
	flags []string
	check func(*cobra.Command) bool
}

var botReadRules = map[string]botReadRule{
	"dev agent list":     {flags: []string{"json"}},
	"dev agent get":      {flags: []string{"json"}},
	"dev agent read":     {flags: []string{"lines"}},
	"dev agent messages": {flags: []string{"json"}},
	"dev limits":         {flags: []string{"json"}},
	"dev todo":           {flags: []string{"json", "all", "boss", "disk"}, check: botTodoScope},
	"dev todo list":      {flags: []string{"json", "all", "boss", "disk"}, check: botTodoScope},
	"dev todo show":      {flags: []string{"print", "question"}, check: botTodoPrint},
}

func openBotReadAllowed(cmd *cobra.Command) bool {
	rule, ok := botReadRules[cmd.CommandPath()]
	if !ok {
		return false
	}
	flags := cmd.Flags()
	changed := 0
	for _, name := range rule.flags {
		if flags.Changed(name) {
			changed++
		}
	}
	return changed == flags.NFlag() && (rule.check == nil || rule.check(cmd))
}

func botTodoScope(cmd *cobra.Command) bool {
	flags := cmd.Flags()
	if flags.Changed("all") == flags.Changed("boss") {
		return false
	}
	if flags.Changed("all") {
		all, err := flags.GetBool("all")
		return err == nil && all
	}
	boss, err := flags.GetString("boss")
	return err == nil && strings.HasPrefix(boss, "boss-")
}

func botTodoPrint(cmd *cobra.Command) bool {
	printOnly, err := cmd.Flags().GetBool("print")
	return err == nil && printOnly
}

func newBotProjectsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "projects",
		Short: "List projects and whether OpenBot is enabled",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			projects, err := todo.BotProjects()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			type row struct {
				Project string `json:"project"`
				Bot     bool   `json:"bot"`
			}
			rows := make([]row, 0, len(projects))
			for _, project := range projects {
				rows = append(rows, row{project.Name, project.BotEnabled()})
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Projects []row `json:"projects"`
			}{rows})
		},
	}
}
