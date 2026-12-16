package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/ratingbatch"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

func newBotDecisionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "decisions",
		Short: "Propose, apply, and inspect batch decision ratings from OpenBot chat",
		Long:  "List unrated decisions, freeze a rating proposal batch, apply user-confirmed chat ratings, or inspect batch status. Off by default; requires bot_decision_rating_agents and per-project bot_decision_ratings = true in projects.toml.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return botFailure(cmd, 2, errors.New("use dev bot decisions pending, propose, apply or status"))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.AddCommand(
		newBotDecisionsPendingCmd(),
		newBotDecisionsProposeCmd(),
		newBotDecisionsApplyCmd(),
		newBotDecisionsStatusCmd(),
	)
	return cmd
}

func checkBotDecisionAgent(by string) error {
	path, err := config.DefaultPath()
	if err != nil {
		return err
	}
	agents, err := config.BotDecisionRatingAgents(path)
	if err != nil {
		return err
	}
	if len(agents) == 0 {
		return ratingbatch.Refused{
			Code: botErrDisabled,
			Err:  errors.New("bot decision ratings are disabled (bot_decision_rating_agents is empty in projects.toml)"),
		}
	}
	if by != ratingbatch.AllowedBot {
		return ratingbatch.Refused{
			Code: botErrForbiddenBot,
			Err:  fmt.Errorf("only %q may run bot decision ratings, not %q", ratingbatch.AllowedBot, by),
		}
	}
	if !slices.ContainsFunc(agents, func(a string) bool { return strings.TrimSpace(a) == by }) {
		return ratingbatch.Refused{
			Code: botErrForbiddenBot,
			Err:  fmt.Errorf("agent %q is not in bot_decision_rating_agents in projects.toml", by),
		}
	}
	return nil
}

func checkBotDecisionPolicy(project, by string) error {
	if err := checkBotDecisionAgent(by); err != nil {
		return err
	}
	return checkBotDecisionProject(project)
}

func botDecisionAgent(cmd *cobra.Command, rawBy string) (string, error) {
	if err := botWriteCallerErr(cmd); err != nil {
		return "", botFailureCode(cmd, 3, botErrForbiddenCaller, err)
	}
	by, err := validateBotBy(rawBy)
	if err != nil {
		return "", botFailure(cmd, 2, err)
	}
	if err := checkBotDecisionAgent(by); err != nil {
		return "", botDecisionError(cmd, err)
	}
	return by, nil
}

func checkBotDecisionProject(project string) error {
	project = strings.TrimSpace(project)
	if project == "" {
		return ratingbatch.InvalidInput{Err: errors.New("--project is required")}
	}
	if !openbot.ValidProjectName(project) || openbot.SameProjectDir(project, sidebar.Manager) {
		return ratingbatch.Refused{
			Code: botErrForbiddenProject,
			Err:  fmt.Errorf("project %q is not allowed for bot decision ratings", project),
		}
	}
	p, err := todo.BotProject(project)
	if err != nil {
		if errors.Is(err, todo.ErrUnknownBotProject) {
			return ratingbatch.Refused{Code: botErrForbiddenProject, Err: err}
		}
		return err
	}
	if !p.BotDecisionRatings {
		return ratingbatch.Refused{
			Code: botErrForbiddenProject,
			Err:  fmt.Errorf("bot_decision_ratings is off for project %q", p.Name),
		}
	}
	return nil
}

func botDecisionProjectGate(cmd *cobra.Command, project string) (string, error) {
	project = strings.TrimSpace(project)
	if err := checkBotDecisionProject(project); err != nil {
		return "", botDecisionError(cmd, err)
	}
	return project, nil
}

func openRatingBatchStore() (ratingbatch.Store, error) {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return ratingbatch.Store{}, err
	}
	st, err := ratingbatch.Open(socket)
	if err != nil {
		return ratingbatch.Store{}, err
	}
	st.Scrub = homeScrubber()
	return st, nil
}

func botDecisionError(cmd *cobra.Command, err error) error {
	var inv ratingbatch.InvalidInput
	if errors.As(err, &inv) {
		return botFailure(cmd, 2, inv.Err)
	}
	var ref ratingbatch.Refused
	if errors.As(err, &ref) {
		return botFailureCode(cmd, 3, ref.Code, ref.Err)
	}
	var unc ratingbatch.UncertainApply
	if errors.As(err, &unc) {
		if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(unc.Output); writeErr != nil {
			return writeErr
		}
		return botExit{1, unc.Err}
	}
	return botFailure(cmd, 1, err)
}

func newBotDecisionsPendingCmd() *cobra.Command {
	var project, rawBy string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "pending --project <project> --by <bot> [--json]",
		Short: "List unrated decisions and no-card handoffs for an opted-in project (all ages, secret-filtered)",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := botDecisionAgent(cmd, rawBy); err != nil {
				return err
			}
			proj, err := botDecisionProjectGate(cmd, project)
			if err != nil {
				return err
			}
			st, err := openRatingBatchStore()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			out, err := st.Pending(proj, time.Now())
			if err != nil {
				return botDecisionError(cmd, err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&project, "project", "", "opted-in project name (required)")
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_decision_rating_agents (required)")
	cmd.Flags().BoolVar(&asJSON, "json", true, "emit JSON output (always JSON)")
	return cmd
}

func newBotDecisionsProposeCmd() *cobra.Command {
	var project, rawBy, requestID, input string
	cmd := &cobra.Command{
		Use:   "propose --project <project> --by <bot> --request-id <id> --input <file|->",
		Short: "Freeze an immutable proposal batch against live unrated items (24 h TTL)",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			by, err := botDecisionAgent(cmd, rawBy)
			if err != nil {
				return err
			}
			proj, err := botDecisionProjectGate(cmd, project)
			if err != nil {
				return err
			}
			if err := openbot.CheckRequestID(requestID); err != nil {
				return botFailure(cmd, 2, err)
			}
			data, err := readInput(cmd, input)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			payload, err := ratingbatch.ParseProposePayload(data)
			if err != nil {
				return botDecisionError(cmd, err)
			}
			st, err := openRatingBatchStore()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			out, err := st.Propose(ratingbatch.ProposeRequest{
				Project:   proj,
				By:        by,
				RequestID: requestID,
				Items:     payload.Items,
			}, time.Now())
			if err != nil {
				return botDecisionError(cmd, err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&project, "project", "", "opted-in project name (required)")
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_decision_rating_agents (required)")
	cmd.Flags().StringVar(&requestID, "request-id", "", "idempotency key for this proposal (required)")
	cmd.Flags().StringVar(&input, "input", "", "JSON proposal payload file or - for stdin (required)")
	return cmd
}

func newBotDecisionsApplyCmd() *cobra.Command {
	var batchID, batchHash, rawBy, requestID, input string
	cmd := &cobra.Command{
		Use:   "apply --batch <id> --batch-hash <sha256:...> --by <bot> --request-id <id> --input <file|->",
		Short: "Apply user-confirmed chat ratings from a frozen, unexpired batch",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			by, err := botDecisionAgent(cmd, rawBy)
			if err != nil {
				return err
			}
			normID, err := ratingbatch.ParseBatchID(batchID)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			if strings.TrimSpace(batchHash) == "" {
				return botFailure(cmd, 2, errors.New("--batch-hash is required"))
			}
			if err := openbot.CheckRequestID(requestID); err != nil {
				return botFailure(cmd, 2, err)
			}
			data, err := readInput(cmd, input)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			payload, err := ratingbatch.ParseApplyPayload(data)
			if err != nil {
				return botDecisionError(cmd, err)
			}
			st, err := openRatingBatchStore()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			out, err := st.Apply(ratingbatch.ApplyRequest{
				BatchID:             normID,
				BatchHash:           strings.TrimSpace(batchHash),
				By:                  by,
				RequestID:           requestID,
				Payload:             payload,
				CheckProjectAllowed: func(project string) error { return checkBotDecisionPolicy(project, by) },
			}, time.Now())
			if err != nil {
				return botDecisionError(cmd, err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&batchID, "batch", "", "frozen rating batch id, e.g. rb1 (required)")
	cmd.Flags().StringVar(&batchHash, "batch-hash", "", "expected sha256 batch hash from propose (required)")
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_decision_rating_agents (required)")
	cmd.Flags().StringVar(&requestID, "request-id", "", "idempotency key for this apply (required)")
	cmd.Flags().StringVar(&input, "input", "", "JSON confirmation payload file or - for stdin (required)")
	return cmd
}

func newBotDecisionsStatusCmd() *cobra.Command {
	var batchID, rawBy string
	cmd := &cobra.Command{
		Use:   "status --batch <id> --by <bot>",
		Short: "Reconcile a rating batch against live journal and handoff history (read-only)",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			by, err := botDecisionAgent(cmd, rawBy)
			if err != nil {
				return err
			}
			normID, err := ratingbatch.ParseBatchID(batchID)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			st, err := openRatingBatchStore()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			out, err := st.Status(normID, by, true, func(project string) error { return checkBotDecisionPolicy(project, by) }, time.Now())
			if err != nil {
				return botDecisionError(cmd, err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&batchID, "batch", "", "rating batch id, e.g. rb1 (required)")
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_decision_rating_agents (required)")
	return cmd
}
