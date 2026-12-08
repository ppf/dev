package cmd

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

var errOpenBotAccess = errors.New("OpenBot callers may only use dev bot and these reads: agent list, agent get, agent read, agent messages, limits, todo and todo list with --all or --boss boss-…, todo show --print")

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
	"dev todo":           {flags: []string{"json", "all", "boss"}, check: botTodoScope},
	"dev todo list":      {flags: []string{"json", "all", "boss"}, check: botTodoScope},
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
			path, err := config.DefaultPath()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			projects, err := config.Load(path, nil)
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			type row struct {
				Project string `json:"project"`
				Bot     bool   `json:"bot"`
			}
			rows := make([]row, 0, len(projects))
			for _, project := range projects {
				rows = append(rows, row{project.Name, project.BotEnabled() && openbot.ValidProjectName(project.Name)})
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Projects []row `json:"projects"`
			}{rows})
		},
	}
}
