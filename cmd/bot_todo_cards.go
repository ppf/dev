package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/todo"
)

// botReportAgent returns the allowed list names, nil for a globally named bot.
// Add permission with no agent list does not authorize an arbitrary reporter.
func botReportAgent(cmd *cobra.Command, by string) (map[string]bool, error) {
	if err := botCallerErr(cmd); err != nil {
		return nil, botFailure(cmd, 3, err)
	}
	if by == "" {
		return nil, botFailure(cmd, 2, errors.New("--by is required"))
	}
	path, err := config.DefaultPath()
	if err != nil {
		return nil, botFailure(cmd, 1, err)
	}
	agents, err := config.BotTodoCardAgents(path)
	if err != nil {
		return nil, botFailure(cmd, 1, err)
	}
	if slices.Contains(agents, by) {
		return nil, nil
	}
	projects, err := config.Load(path, nil)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, botFailure(cmd, 1, err)
	}
	allowed := map[string]bool{}
	for _, p := range projects {
		if p.BotTodo && p.BotTodoAgents != nil && slices.Contains(*p.BotTodoAgents, by) {
			allowed["boss-"+p.Name] = true
		}
	}
	if len(allowed) == 0 {
		return nil, botFailure(cmd, 3, fmt.Errorf("agent %q is not allowed to report cards by projects.toml (check bot_todo_read_agents, bot_todo_done_agents or bot_todo_agents with bot_todo enabled)", by))
	}
	return allowed, nil
}

type cardReport struct {
	By         string         `json:"by"`
	TallySince int64          `json:"tally_since"`
	Truncated  bool           `json:"truncated"`
	Cards      []todo.BotCard `json:"cards"`
}

func newBotTodoCardsCmd() *cobra.Command {
	var by, list, state, since string
	var uids []string
	cmd := &cobra.Command{
		Use:   "cards --by <agent> [--list boss-<project>] [--uid <uid>]... [--since <days|YYYY-MM-DD>] [--state <state>]",
		Short: "Report the state of your own To Do cards from disk",
		Long: `Print JSON for cards added by --by, newest first (up to 500). The exact name must be in
top-level bot_todo_read_agents (cards only) or bot_todo_done_agents for access across lists.
A project with bot_todo enabled grants access to its list only to names in bot_todo_agents.
The manager's list is excluded.
States are open, done, closed_by_bot, removed and unknown. A missing uid or one outside your scope
returns unknown. Explicit uids bypass the default 30-day window. Older cards without a uid match
by list, number and title hash. After a day only the tally remains, without the title.
` + botCallerHelp,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			allowed, err := botReportAgent(cmd, by)
			if err != nil {
				return err
			}
			switch state {
			case "", "open", "done", "closed_by_bot", "removed", "unknown":
			default:
				return botFailure(cmd, 2, fmt.Errorf("invalid --state %q", state))
			}
			if list != "" && !(strings.HasPrefix(list, "boss-") && len(list) > 5 || strings.HasPrefix(list, "local_") && len(list) > 6) {
				return botFailure(cmd, 2, fmt.Errorf("invalid --list %q", list))
			}
			now := time.Now()
			var from int64
			if len(uids) == 0 || cmd.Flags().Changed("since") {
				if days, err := strconv.ParseUint(since, 10, 31); err == nil && days > 0 {
					from = now.AddDate(0, 0, -int(days)).Unix()
				} else if date, err := time.ParseInLocation(time.DateOnly, since, now.Location()); err == nil {
					from = date.Unix()
				} else {
					return botFailure(cmd, 2, fmt.Errorf("--since %q: want positive days or YYYY-MM-DD", since))
				}
			}
			wanted := map[string]bool{}
			for _, uid := range uids {
				if strings.TrimSpace(uid) == "" {
					return botFailure(cmd, 2, errors.New("empty --uid"))
				}
				wanted[uid] = true
			}
			socket, err := tmuxEnvSocket()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			cards, start, err := todo.BotCards(socket, by, allowed, now)
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			out := cardReport{By: by, TallySince: start, Cards: []todo.BotCard{}}
			for _, c := range cards {
				if list != "" && c.List != list || len(uids) > 0 && !wanted[c.UID] {
					continue
				}
				delete(wanted, c.UID)
				if state != "" && c.State != state || cmp.Or(c.AddedAt, c.DoneAt) < from {
					continue
				}
				out.Cards = append(out.Cards, c)
			}
			if state == "" || state == "unknown" {
				for _, uid := range uids {
					if wanted[uid] {
						out.Cards = append(out.Cards, todo.BotCard{UID: uid, State: "unknown"})
						delete(wanted, uid)
					}
				}
			}
			if len(out.Cards) > 500 {
				out.Cards = out.Cards[:500]
				out.Truncated = true
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
		},
	}
	cmd.Flags().StringVar(&by, "by", "", "exact bot agent name (required)")
	cmd.Flags().StringVar(&list, "list", "", "exact boss or desktop list name")
	cmd.Flags().StringArrayVar(&uids, "uid", nil, "card uid from add (repeatable)")
	cmd.Flags().StringVar(&since, "since", "30", "cards added since this many days ago or YYYY-MM-DD")
	cmd.Flags().StringVar(&state, "state", "", "open, done, closed_by_bot, removed or unknown")
	return cmd
}
