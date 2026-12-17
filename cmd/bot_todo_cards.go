package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/todo"
)

// botHistory says whether a bot may read all of list's history (bot_todo_history on for its project); nil when no
// project has it on. It looks each list up once; one whose project isn't read is left out, and unread says why.
func botHistory(projects []config.Project, unread *string) func(list string) bool {
	if !slices.ContainsFunc(projects, func(p config.Project) bool { return p.BotSwitchErr(config.BotTodoHistory) == nil }) {
		return nil
	}
	known := map[string]bool{}
	return func(list string) bool {
		on, ok := known[list]
		if !ok {
			project, err := botListProject(projects, list)
			if err != nil {
				*unread = "app sessions not read, so their cards are left out"
			}
			on = err == nil && botListErr(projects, project, config.BotTodoHistory) == nil
			known[list] = on
		}
		return on
	}
}

type cardReport struct {
	By         string         `json:"by"`
	TallySince int64          `json:"tally_since"`
	Truncated  bool           `json:"truncated"`
	Cards      []todo.BotCard `json:"cards"`
	Error      string         `json:"error,omitempty"`
}

func newBotTodoCardsCmd() *cobra.Command {
	var rawBy, list, state, since string
	var uids []string
	cmd := &cobra.Command{
		Use:   "cards --by <agent> [--list boss-<project>] [--uid <uid>]... [--since <days|YYYY-MM-DD>] [--state <state>]",
		Short: "Report the state of your own To Do cards from disk",
		Long: `Print JSON for cards added by --by, newest first (up to 500). Never the manager's list.
By default these are the cards dev todo --all --json shows: on bosses' lists, finished ones for a day. A project with
bot_todo_history = true in projects.toml (off by default) adds its full history: older cards, from the tally and without
the title, and cards on its desktop app sessions' lists.
States are open, done, closed_by_bot, removed and unknown. A missing uid or one outside that scope
returns unknown. Explicit uids bypass the default 30-day window. Older cards without a uid match
by list, number and title hash. tally_since is the first history event's time, 0 with none; added_at is left out for a finished card without it.
An old key in projects.toml holds back the history of the projects it covers; one covering all of them refuses the
command. error names the projects held back so that have a bot switch on, and says why app sessions' cards are left out when those weren't read.
` + botCallerHelp,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := botCallerErr(cmd); err != nil {
				return botFailure(cmd, 3, err)
			}
			by, err := todo.CheckBotBy(rawBy)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			projects, err := botProjects()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			// An old key that holds every project back leaves nothing this command was for; one holding some back is told,
			// in the projects with a switch on (BotSwitchOn)
			var heldBack []string
			held := 0
			for _, p := range projects {
				if err := p.OldBotKeyErr(config.BotTodoHistory); err != nil {
					held++
					if p.BotSwitchOn() {
						heldBack = append(heldBack, fmt.Sprintf("project %q: %v", p.Name, err))
					}
				}
			}
			if len(projects) > 0 && held == len(projects) {
				return botFailure(cmd, 3, projects[0].OldBotKeyErr(config.BotTodoHistory))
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
			var unread string
			cards, start, err := todo.BotCards(socket, by, botHistory(projects, &unread), now)
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			out := cardReport{By: by, TallySince: start, Cards: []todo.BotCard{}, Error: strings.Join(append(heldBack, slices.DeleteFunc([]string{unread}, func(s string) bool { return s == "" })...), "; ")}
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
	cmd.Flags().StringVar(&rawBy, "by", "", "the bot's name, exactly as it signed its cards (required)")
	cmd.Flags().StringVar(&list, "list", "", "exact boss or desktop list name")
	cmd.Flags().StringArrayVar(&uids, "uid", nil, "card uid from add (repeatable)")
	cmd.Flags().StringVar(&since, "since", "30", "cards added since this many days ago or YYYY-MM-DD")
	cmd.Flags().StringVar(&state, "state", "", "open, done, closed_by_bot, removed or unknown")
	return cmd
}
