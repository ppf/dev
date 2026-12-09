package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const maxBotByRunes = 40

func newBotTodoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "todo",
		Short: "Add a parked To Do item to an opted-in project's boss list, or close one no longer needed",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return botFailure(cmd, 2, errors.New("use dev bot todo add, done or lists"))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.AddCommand(newBotTodoAddCmd(), newBotTodoDoneCmd(), newBotTodoListsCmd())
	return cmd
}

func newBotTodoAddCmd() *cobra.Command {
	var rawBy, rawDetails, rawLink string
	var rawContext []string
	cmd := &cobra.Command{
		Use:   "add <project> <title>",
		Short: "Add a parked To Do item to an opted-in project's boss list",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(2)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if !agent.InOpenBot() {
				return botFailure(cmd, 3, errors.New("OpenBot todo add requires OPENBOT_AGENT_PROCESS"))
			}
			title := todo.Clean(args[1])
			if title == "" {
				return botFailure(cmd, 2, errors.New("empty title"))
			}
			by, err := validateBotBy(rawBy)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			if !cmd.Flags().Changed("details") {
				return botFailure(cmd, 2, errors.New("--details is required"))
			}
			details, err := detailsFlag(cmd, rawDetails)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			if strings.ContainsFunc(rawLink, unicode.IsControl) {
				return botFailure(cmd, 2, errors.New("--link cannot contain control characters"))
			}
			link := strings.TrimSpace(rawLink)
			if strings.HasPrefix(link, "-") {
				return botFailure(cmd, 2, fmt.Errorf("--link %q cannot start with '-'", link))
			}
			ctxLines, err := contextLines(slices.Clone(rawContext))
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			return runBotTodoAdd(cmd, todoTmux(), args[0], title, by, details, link, ctxLines)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name (required, max 40 characters)")
	cmd.Flags().StringVar(&rawDetails, "details", "", "markdown details for the item (required; - reads stdin)")
	cmd.Flags().StringVar(&rawLink, "link", "", "optional URL link for the item")
	cmd.Flags().StringArrayVar(&rawContext, "context", nil, "optional line of context under the item, in order")
	return cmd
}

func validateBotBy(raw string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", errors.New("--by cannot contain control characters")
	}
	by := todo.Clean(raw)
	n := utf8.RuneCountInString(by)
	if n == 0 {
		return "", errors.New("--by is required")
	}
	if n > maxBotByRunes {
		return "", fmt.Errorf("--by is %d characters, at most %d", n, maxBotByRunes)
	}
	return by, nil
}

func runBotTodoAdd(cmd *cobra.Command, c *tmux.Client, project, title, by, details, link string, ctxLines []string) error {
	if strings.EqualFold(strings.TrimSpace(project), sidebar.Manager) {
		return botFailure(cmd, 3, errors.New("manager list is not open to bot todo add"))
	}
	p, err := todo.BotProject(project)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	if !p.BotTodo {
		return botFailure(cmd, 3, fmt.Errorf("bot_todo is off for project %q", p.Name))
	}
	if !p.BotTodoAllowed(by) {
		return botFailure(cmd, 3, fmt.Errorf("agent %q is not allowed to add todos to project %q", by, p.Name))
	}
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	s, err := botList(c, p.Name, socket, true)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	s = s.WithJournalActor("bot:"+by, todo.ViaBot)
	origin := &todo.Origin{Kind: "bot", Name: by}
	id, err := s.AddBot(todo.Item{
		Text:    title,
		On:      todo.Boss,
		Link:    link,
		Context: ctxLines,
		Details: details,
		Origin:  origin,
	}, time.Now())
	if err != nil {
		var dup todo.DuplicateError
		if errors.As(err, &dup) {
			committed := false
			if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Error      string `json:"error"`
				ExistingID int    `json:"existing_id"`
				Committed  *bool  `json:"committed"`
			}{dup.Error(), dup.ExistingID, &committed}); writeErr != nil {
				return writeErr
			}
			return botExit{3, dup}
		}
		if errors.As(err, new(todo.Refused)) {
			return botFailure(cmd, 3, err)
		}
		return botReadFailure(cmd, err)
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		ID        int          `json:"id"`
		Boss      string       `json:"boss"`
		Origin    *todo.Origin `json:"origin"`
		Committed bool         `json:"committed"`
	}{id, s.Boss(), origin, true})
}
