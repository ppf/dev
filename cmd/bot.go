package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

type botExit struct {
	code int
	error
}

func (e botExit) Unwrap() error { return e.error }

// Shared machine-readable error codes for `dev bot` JSON failure responses.
const (
	botErrDisabled          = "disabled"
	botErrForbiddenCaller   = "forbidden_caller"
	botErrForbiddenProject  = "forbidden_project"
	botErrRequestIDConflict = "request_id_conflict"
)

func botFailure(cmd *cobra.Command, code int, err error) error {
	return botFailureCode(cmd, code, "", err)
}

func botFailureCode(cmd *cobra.Command, exitCode int, errCode string, err error) error {
	var committed *bool
	if exitCode != 1 {
		value := false
		committed = &value
	}
	return botFailureCodeCommitted(cmd, exitCode, errCode, committed, err)
}

func botFailureCodeCommitted(cmd *cobra.Command, exitCode int, errCode string, committed *bool, err error) error {
	if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		Error     string `json:"error"`
		Code      string `json:"code,omitempty"`
		Committed *bool  `json:"committed"`
	}{err.Error(), errCode, committed}); writeErr != nil {
		return writeErr
	}
	return botExit{exitCode, err}
}

func newBotCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bot",
		Short: "Read a project's OpenBot journal, pass on the user's answers or message its boss",
		RunE: func(cmd *cobra.Command, args []string) error {
			return botFailure(cmd, 2, errors.New("use dev bot projects, status, events, relay, message, reply, todo, triage, decisions or auto"))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.AddCommand(newBotProjectsCmd(), newBotReadCmd(false), newBotReadCmd(true), newBotRelayCmd(), newBotMessageCmd(false), newBotMessageCmd(true), newBotTodoCmd(), newBotTriageCmd(), newBotDecisionsCmd(), newBotAutoCmd())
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
			return readBot(cmd, tmux.New(), args[0], after, limit)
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

func readBot(cmd *cobra.Command, c *tmux.Client, project string, after uint64, limit int) error {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	p, err := todo.BotProject(project)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	s, err := botList(c, project, socket, p.BotEnabled())
	if err != nil {
		return botReadFailure(cmd, err)
	}
	now := time.Now()
	page, err := s.BotRead(after, limit, now)
	if p.BotEnabled() && !page.Empty && (page.Enabled || err != nil) &&
		!errors.Is(err, openbot.ErrSource) && !errors.Is(err, openbot.ErrAlias) && !errors.Is(err, todo.ErrBotDisabled) && !errors.As(err, new(todo.BotConfigError)) {
		messages, queueErr := inbox.OpenMessages(socket)
		if queueErr == nil {
			queueErr = messages.RecoverBotDelivery(project, now, func() (inbox.Boss, error) { return inbox.Recipient(c, s.Boss()) })
		}
		if queueErr != nil && !errors.Is(queueErr, inbox.ErrNoRecipient) && !tmux.IsNoServer(queueErr) {
			fmt.Fprintln(cmd.ErrOrStderr(), "OpenBot inbox recovery:", queueErr)
		}
	}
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

func botList(c *tmux.Client, project, socket string, enabled bool) (todo.Store, error) {
	s, err := todo.BotStore(project, socket)
	if err != nil || !enabled {
		return s, err
	}
	return s.MigrateBotList(c)
}

func botReadFailure(cmd *cobra.Command, err error) error {
	if errors.Is(err, todo.ErrUnknownBotProject) || errors.Is(err, todo.ErrBotDisabled) || errors.Is(err, openbot.ErrSource) ||
		errors.Is(err, openbot.ErrNoSource) || errors.Is(err, openbot.ErrAlias) || errors.Is(err, todo.ErrNotBoss) {
		return botFailure(cmd, 3, err)
	}
	return botFailure(cmd, 1, err)
}
