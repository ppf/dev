package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/todo"
)

// botByEnv names the allowlisted bot for one dev boss start. It is not a user order.
const botByEnv = "DEV_BOT_BY"

var errOpenBotAccess = errors.New("bot callers may only use dev bot and these reads: agent list, agent get, agent read, agent messages, limits, todo and todo list with --all or --boss boss-…, todo show --print")

// botCallerErr is why cmd, a bot-only command, refuses its caller: nil for a bot caller (agent.BotCaller).
func botCallerErr(cmd *cobra.Command) error {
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

// openBotManagerStartAllowed is bare `dev boss` or `dev boss manager`, with no flags, from a bot named in
// projects.toml's bot_manager_agents (DEV_BOT_BY). Any other boss start stays refused.
func openBotManagerStartAllowed(cmd *cobra.Command, args []string) bool {
	if cmd.Name() != "boss" || cmd.Parent() != cmd.Root() || cmd.Flags().NFlag() != 0 {
		return false
	}
	if len(args) > 1 || (len(args) == 1 && args[0] != herd.Manager) {
		return false
	}
	by := strings.TrimSpace(os.Getenv(botByEnv))
	if by == "" {
		return false
	}
	ok, err := botManagerAllowed(by)
	return err == nil && ok
}

// botManagerAllowed reports whether name is in projects.toml's bot_manager_agents.
// A missing file is not a match; an unreadable config is an error, not a denial.
func botManagerAllowed(name string) (bool, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return false, err
	}
	agents, err := config.BotManagerAgents(path)
	if err != nil {
		return false, err
	}
	name = strings.TrimSpace(name)
	return slices.ContainsFunc(agents, func(agent string) bool {
		return strings.TrimSpace(agent) == name
	}), nil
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
