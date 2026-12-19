package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

type botAutoPendItem struct {
	Project      string        `json:"project"`
	Boss         string        `json:"boss"`
	ItemID       int           `json:"item_id"`
	AskKey       string        `json:"ask_key,omitempty"`
	Rev          uint64        `json:"rev"`
	Question     string        `json:"question"`
	Options      []todo.Choice `json:"options"`
	Context      []string      `json:"context,omitempty"`
	Details      string        `json:"details,omitempty"`
	Link         string        `json:"link,omitempty"`
	Type         string        `json:"type,omitempty"`
	Obvious      string        `json:"obvious,omitempty"`
	Action       string        `json:"action"`
	AllowActions []string      `json:"allow_actions"`
	SelfEmails   []string      `json:"self_emails,omitempty"`
}

type botAutoPendError struct {
	Project string `json:"project"`
	Error   string `json:"error"`
}

func newBotAutoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auto",
		Short: "Pull eligible Auto Mode todo cards, commit decisions, or escalate cards",
		Long:  "Pull-model Auto Mode V1 API for bots (todo cards only). " + botCallerHelp,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return botFailure(cmd, 2, errors.New("use dev bot auto pending, decide or escalate"))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.AddCommand(newBotAutoPendingCmd(), newBotAutoDecideCmd(), newBotAutoEscalateCmd())
	return cmd
}

func newBotAutoPendingCmd() *cobra.Command {
	var project, botID string
	cmd := &cobra.Command{
		Use:   "pending [--project <project>] [--bot <id>]",
		Short: "List open todo ask cards that pass the Auto Mode deterministic gate (excluding escalated)",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := botWriteCallerErr(cmd); err != nil {
				return botFailureCode(cmd, 3, botErrForbiddenCaller, err)
			}
			return runBotAutoPending(cmd, todoTmux(), strings.TrimSpace(project), strings.TrimSpace(botID))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return botFailure(cmd, 2, err) })
	cmd.Flags().StringVar(&project, "project", "", "optional project filter")
	cmd.Flags().StringVar(&botID, "bot", "", "bot identifier")
	return cmd
}

func runBotAutoPending(cmd *cobra.Command, c *tmux.Client, filterProject, botID string) error {
	store, err := auto.Open()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	st, err := store.Read()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	now := time.Now()
	if err := auto.CheckStateActive(st, botID, now); err != nil {
		var ge auto.GateError
		code := ""
		if errors.As(err, &ge) {
			code = ge.Code
		}
		_ = store.RecordStopped(auto.AuditEntry{
			At:       now,
			Project:  filterProject,
			BotID:    botID,
			GateCode: code,
			Reason:   err.Error(),
			Source:   "pending",
		})
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			Active        bool              `json:"active"`
			StoppedCode   string            `json:"stopped_code,omitempty"`
			StoppedReason string            `json:"stopped_reason,omitempty"`
			Items         []botAutoPendItem `json:"items"`
		}{false, code, err.Error(), []botAutoPendItem{}})
	}

	projects, err := todo.BotProjects()
	if err != nil {
		return botReadFailure(cmd, err)
	}
	var targets []config.Project
	if filterProject != "" {
		p, ok := config.Find(projects, filterProject)
		if !ok {
			return botFailureCode(cmd, 3, botErrForbiddenProject, todo.ErrUnknownBotProject)
		}
		if gerr := auto.CheckProjectTodo(p); gerr != nil {
			var ge auto.GateError
			code := ""
			if errors.As(gerr, &ge) {
				code = ge.Code
			}
			_ = store.RecordStopped(auto.AuditEntry{
				At:       now,
				Project:  p.Name,
				BotID:    botID,
				GateCode: code,
				Reason:   gerr.Error(),
				Source:   "pending",
			})
			return botFailureCode(cmd, 3, code, gerr)
		}
		targets = []config.Project{p}
	} else {
		for _, p := range projects {
			if p.AutoModeEnabled() && p.AutoMode.Todo {
				targets = append(targets, p)
			}
		}
	}

	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}

	out := make([]botAutoPendItem, 0)
	var projErrors []botAutoPendError
	for _, p := range targets {
		listStore, err := botList(c, p.Name, socket, false)
		if err != nil {
			if filterProject != "" {
				return botReadFailure(cmd, err)
			}
			projErrors = append(projErrors, botAutoPendError{Project: p.Name, Error: err.Error()})
			continue
		}
		rawItems, err := listStore.OpenAskItems(time.Now())
		if err != nil {
			if filterProject != "" {
				return botFailure(cmd, 1, err)
			}
			projErrors = append(projErrors, botAutoPendError{Project: p.Name, Error: err.Error()})
			continue
		}
		passed, err := store.FilterPending(p, botID, rawItems, time.Time{})
		if err != nil {
			if filterProject != "" {
				return botFailure(cmd, 1, err)
			}
			projErrors = append(projErrors, botAutoPendError{Project: p.Name, Error: err.Error()})
			continue
		}
		for _, it := range passed {
			choices := make([]todo.Choice, 0, len(it.Options))
			for _, o := range it.Options {
				choices = append(choices, todo.Split(o))
			}
			out = append(out, botAutoPendItem{
				Project:      p.Name,
				Boss:         listStore.Boss(),
				ItemID:       it.ID,
				AskKey:       todo.ItemAskKey(it),
				Rev:          todo.ItemRev(it),
				Question:     it.Text,
				Options:      choices,
				Context:      it.Context,
				Details:      it.Details,
				Link:         it.Link,
				Type:         it.Type,
				Obvious:      it.Obvious,
				Action:       auto.RequiredCardAction(it),
				AllowActions: p.AutoMode.AllowActions,
				SelfEmails:   p.AutoMode.SelfEmails,
			})
		}
	}

	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		Active bool               `json:"active"`
		Until  time.Time          `json:"until"`
		BotID  string             `json:"bot_id,omitempty"`
		Items  []botAutoPendItem  `json:"items"`
		Errors []botAutoPendError `json:"errors,omitempty"`
	}{true, st.Until, st.BotID, out, projErrors})
}

func newBotAutoDecideCmd() *cobra.Command {
	var project, askKey, pick, answer, reason, requestID, botID, action string
	var itemID int
	var rev uint64
	var mailTo string
	var mailCC, mailBCC []string
	cmd := &cobra.Command{
		Use:   "decide [<project> <item-id>] --rev <n> --pick <option> --reason <text> --request-id <id> [--bot <id>] [--action <action>]",
		Short: "Commit an Auto Mode decision on a pending todo ask card",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 && len(args) != 2 {
				return botFailure(cmd, 2, errors.New("pass <project> <item-id> or --project and --item"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := botWriteCallerErr(cmd); err != nil {
				return botFailureCode(cmd, 3, botErrForbiddenCaller, err)
			}
			if len(args) == 2 {
				project = args[0]
				n, err := strconv.Atoi(args[1])
				if err != nil || n < 1 {
					return botFailure(cmd, 2, fmt.Errorf("item id %q: want a positive integer", args[1]))
				}
				itemID = n
			}
			project = strings.TrimSpace(project)
			if project == "" || itemID < 1 {
				return botFailure(cmd, 2, errors.New("project and positive item id are required"))
			}
			if rev == 0 {
				return botFailure(cmd, 2, errors.New("--rev is required"))
			}
			if strings.TrimSpace(pick) == "" {
				pick = answer
			}
			if strings.TrimSpace(pick) == "" {
				return botFailure(cmd, 2, errors.New("--pick is required"))
			}
			if strings.TrimSpace(reason) == "" {
				return botFailure(cmd, 2, errors.New("--reason is required"))
			}
			if err := openbot.CheckRequestID(requestID); err != nil {
				return botFailure(cmd, 2, err)
			}
			if strings.TrimSpace(action) == "" {
				action = auto.ActionTodoAnswer
			}
			req := auto.DecideRequest{
				ItemID:    itemID,
				AskKey:    strings.TrimSpace(askKey),
				Rev:       rev,
				Pick:      pick,
				Reason:    reason,
				BotID:     strings.TrimSpace(botID),
				Action:    strings.TrimSpace(action),
				RequestID: requestID,
				Mail:      auto.MailTarget{To: mailTo, CC: mailCC, BCC: mailBCC},
			}
			return runBotAutoDecide(cmd, todoTmux(), project, req)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return botFailure(cmd, 2, err) })
	cmd.Flags().StringVar(&project, "project", "", "project name")
	cmd.Flags().IntVar(&itemID, "item", 0, "todo item id")
	cmd.Flags().StringVar(&askKey, "ask", "", "optional ask key")
	cmd.Flags().Uint64Var(&rev, "rev", 0, "card revision from pending (required)")
	cmd.Flags().StringVar(&pick, "pick", "", "chosen option label or number (required)")
	cmd.Flags().StringVar(&answer, "answer", "", "alias for --pick")
	cmd.Flags().StringVar(&reason, "reason", "", "short reason for the decision (required)")
	cmd.Flags().StringVar(&requestID, "request-id", "", "idempotency key (required)")
	cmd.Flags().StringVar(&botID, "bot", "", "bot identifier")
	cmd.Flags().StringVar(&action, "action", auto.ActionTodoAnswer, "action name checked against allow_actions")
	cmd.Flags().StringVar(&mailTo, "mail-to", "", "recipient address for mail_self_only")
	cmd.Flags().StringArrayVar(&mailCC, "mail-cc", nil, "CC addresses for mail_self_only (must be empty)")
	cmd.Flags().StringArrayVar(&mailBCC, "mail-bcc", nil, "BCC addresses for mail_self_only (must be empty)")
	return cmd
}

func runBotAutoDecide(cmd *cobra.Command, c *tmux.Client, project string, req auto.DecideRequest) error {
	store, err := auto.Open()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	p, err := todo.BotProject(project)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	listStore, err := botList(c, p.Name, socket, false)
	if err != nil {
		return botReadFailure(cmd, err)
	}

	res, err := store.Decide(p, req, func(decider string, checkItem func(todo.Item) error) (todo.AutoDecisionResult, error) {
		return listStore.AutoDecide(todo.AutoDecision{
			ItemID:    req.ItemID,
			AskKey:    req.AskKey,
			Rev:       req.Rev,
			Pick:      req.Pick,
			Reason:    req.Reason,
			DecidedBy: decider,
			CheckItem: checkItem,
		}, time.Time{})
	}, time.Time{})
	if err != nil {
		if errors.Is(err, auto.ErrRequestIDConflict) {
			return botFailureCode(cmd, 3, botErrRequestIDConflict, err)
		}
		var ge auto.GateError
		if errors.As(err, &ge) {
			return botFailureCode(cmd, 3, ge.Code, err)
		}
		if errors.Is(err, todo.ErrStaleAsk) {
			return botFailureCode(cmd, 3, auto.GateRevMismatch, err)
		}
		if errors.As(err, new(todo.Refused)) {
			return botFailure(cmd, 3, err)
		}
		return botFailure(cmd, 1, err)
	}

	delivery := "none"
	var deliveryErr error
	if !res.Idempotent && res.Item.ID != 0 {
		delivery, deliveryErr = deliverAutoDecisionToBoss(c, socket, listStore, res.Item, res.Receipt.BotID)
	}

	resp := struct {
		OK            bool   `json:"ok"`
		Committed     bool   `json:"committed,omitempty"`
		Idempotent    bool   `json:"idempotent,omitempty"`
		Project       string `json:"project"`
		ItemID        int    `json:"item_id"`
		AskKey        string `json:"ask_key,omitempty"`
		Rev           uint64 `json:"rev"`
		Pick          string `json:"pick"`
		Reason        string `json:"reason"`
		BotID         string `json:"bot_id"`
		Action        string `json:"action"`
		DecisionSeq   uint64 `json:"decision_seq"`
		RequestID     string `json:"request_id"`
		Delivery      string `json:"delivery"`
		DeliveryError string `json:"delivery_error,omitempty"`
		Error         string `json:"error,omitempty"`
	}{
		OK:          delivery != "failed",
		Committed:   true,
		Idempotent:  res.Idempotent,
		Project:     res.Receipt.Project,
		ItemID:      res.Receipt.ItemID,
		AskKey:      res.Receipt.AskKey,
		Rev:         res.Receipt.Rev,
		Pick:        res.Receipt.Pick,
		Reason:      res.Receipt.Reason,
		BotID:       res.Receipt.BotID,
		Action:      res.Receipt.Action,
		DecisionSeq: res.Receipt.DecisionSeq,
		RequestID:   res.Receipt.RequestID,
		Delivery:    delivery,
	}
	if deliveryErr != nil {
		resp.DeliveryError = deliveryErr.Error()
		if delivery == "failed" {
			resp.Error = deliveryErr.Error()
		} else {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot auto: #%d %s for %s: %v\n", res.Receipt.ItemID, delivery, listStore.Boss(), deliveryErr)
		}
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(resp); err != nil {
		return err
	}
	if delivery == "failed" {
		return botExit{1, deliveryErr}
	}
	return nil
}

func deliverAutoDecisionToBoss(c *tmux.Client, socket string, listStore todo.Store, it todo.Item, botID string) (string, error) {
	note := inbox.AnswerAutoSettled(it.ID, it.Text, it.Answer, botID)
	note.AnswerRev = inbox.AnswerRev(it)
	check := func() (bool, error) { return listStore.AnswerCurrent(it, time.Now()) }
	b, closed, err := relayBoss(c, listStore.Boss())
	if err != nil {
		return "failed", err
	}
	if !closed {
		fate, perr := b.PlaceIf(c, control.RealClock, note, check)
		if !fate.Queued {
			if perr == nil {
				perr = errors.New("decision note was not queued to boss")
			}
			return "failed", perr
		}
		if fate.Waits == inbox.KeptForNext {
			return "pending", perr
		}
		return "queued", perr
	}
	if socket == "" {
		return "failed", errors.New("tmux socket unavailable to queue pending boss note")
	}
	if err := inbox.AddPendingNoteIf(socket, listStore.Boss(), note, check); err != nil {
		return "failed", err
	}
	return "pending", nil
}

func newBotAutoEscalateCmd() *cobra.Command {
	var project, askKey, reason, botID string
	var itemID int
	var rev uint64
	cmd := &cobra.Command{
		Use:   "escalate [<project> <item-id>] --rev <n> --reason <text> [--bot <id>]",
		Short: "Escalate a todo ask card so Auto Mode does not return it until rev changes or user intervenes",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 && len(args) != 2 {
				return botFailure(cmd, 2, errors.New("pass <project> <item-id> or --project and --item"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := botWriteCallerErr(cmd); err != nil {
				return botFailureCode(cmd, 3, botErrForbiddenCaller, err)
			}
			if len(args) == 2 {
				project = args[0]
				n, err := strconv.Atoi(args[1])
				if err != nil || n < 1 {
					return botFailure(cmd, 2, fmt.Errorf("item id %q: want a positive integer", args[1]))
				}
				itemID = n
			}
			project = strings.TrimSpace(project)
			if project == "" || itemID < 1 {
				return botFailure(cmd, 2, errors.New("project and positive item id are required"))
			}
			if rev == 0 {
				return botFailure(cmd, 2, errors.New("--rev is required"))
			}
			if strings.TrimSpace(reason) == "" {
				return botFailure(cmd, 2, errors.New("--reason is required"))
			}
			p, err := todo.BotProject(project)
			if err != nil {
				return botReadFailure(cmd, err)
			}
			store, err := auto.Open()
			if err != nil {
				return botFailure(cmd, 1, err)
			}
			req := auto.EscalateRequest{
				ItemID: itemID,
				AskKey: strings.TrimSpace(askKey),
				Rev:    rev,
				BotID:  strings.TrimSpace(botID),
				Reason: reason,
			}
			if err := store.Escalate(p, req, time.Time{}); err != nil {
				var ge auto.GateError
				if errors.As(err, &ge) {
					return botFailureCode(cmd, 3, ge.Code, err)
				}
				return botFailure(cmd, 2, err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				OK        bool   `json:"ok"`
				Escalated bool   `json:"escalated"`
				Project   string `json:"project"`
				ItemID    int    `json:"item_id"`
				Rev       uint64 `json:"rev"`
			}{true, true, p.Name, itemID, rev})
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return botFailure(cmd, 2, err) })
	cmd.Flags().StringVar(&project, "project", "", "project name")
	cmd.Flags().IntVar(&itemID, "item", 0, "todo item id")
	cmd.Flags().StringVar(&askKey, "ask", "", "optional ask key")
	cmd.Flags().Uint64Var(&rev, "rev", 0, "card revision from pending (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "why the bot escalated this card (required)")
	cmd.Flags().StringVar(&botID, "bot", "", "bot identifier")
	return cmd
}
