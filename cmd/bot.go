package cmd

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

type botExit struct {
	code int
	error
}

func (e botExit) Unwrap() error { return e.error }

func botFailure(cmd *cobra.Command, code int, err error) error {
	var committed *bool
	if code != 1 {
		value := false
		committed = &value
	}
	if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		Error     string `json:"error"`
		Committed *bool  `json:"committed"`
	}{err.Error(), committed}); writeErr != nil {
		return writeErr
	}
	return botExit{code, err}
}

func newBotCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bot",
		Short: "Read a project's OpenBot journal",
		RunE: func(cmd *cobra.Command, args []string) error {
			return botFailure(cmd, 2, errors.New("use dev bot status <project> or dev bot events <project> --after <seq>"))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.AddCommand(newBotReadCmd(false), newBotReadCmd(true))
	return cmd
}

func newBotReadCmd(events bool) *cobra.Command {
	var after uint64
	var limit int
	cmd := &cobra.Command{
		Use:   "status <project>",
		Short: "Show whether OpenBot is enabled and its journal tail",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if events && (!cmd.Flags().Changed("after") || limit < 1 || limit > 500) {
				return botFailure(cmd, 2, errors.New("events requires --after <seq> and --limit in 1–500"))
			}
			return readBot(cmd, args[0], after, limit)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	if events {
		cmd.Use = "events <project> --after <seq> [--limit <n>]"
		cmd.Short = "Read committed OpenBot events in sequence order"
		cmd.Flags().Uint64Var(&after, "after", 0, "return events after this sequence")
		cmd.Flags().IntVar(&limit, "limit", 100, "maximum events to return (1–500)")
	}
	return cmd
}

func readBot(cmd *cobra.Command, project string, after uint64, limit int) error {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	s, err := todo.BotStore(project, socket)
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	// The named list is also the closed boss's list. Let an existing live
	// boss migrate its pre-name list before the first baseline.
	p, err := todo.BotProject(project)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	if p.BotEnabled() {
		c := tmux.New()
		if running(c, s.Boss()) {
			s, err = todo.ForPane(c, tmux.SessionTarget(s.Boss()))
			if err != nil {
				return botReadFailure(cmd, err)
			}
		}
	}
	page, err := s.BotRead(after, limit, time.Now())
	if err != nil {
		return botReadFailure(cmd, err)
	}
	if limit == 0 {
		if !page.Enabled {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Bot bool `json:"bot"`
			}{false})
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			Bot  bool   `json:"bot"`
			Boss string `json:"boss"`
			Tail uint64 `json:"tail"`
		}{true, s.Boss(), page.Tail})
	}
	if len(page.Events) != 0 {
		after = page.Events[len(page.Events)-1].Seq
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		Events    []openbot.Event `json:"events"`
		NextAfter uint64          `json:"next_after"`
	}{page.Events, after})
}

func botReadFailure(cmd *cobra.Command, err error) error {
	if errors.Is(err, todo.ErrUnknownBotProject) || errors.Is(err, todo.ErrBotDisabled) || errors.Is(err, openbot.ErrSource) ||
		errors.Is(err, openbot.ErrNoSource) || errors.Is(err, todo.ErrNotBoss) {
		return botFailure(cmd, 3, err)
	}
	return botFailure(cmd, 1, err)
}
