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
		Short: "Pull eligible Auto Mode todo cards or permissions, commit decisions, or escalate items",
		Long:  "Pull-model Auto Mode API for bots (todo cards and held permissions/questions). " + botCallerHelp,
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
	var project, botID, kind string
	cmd := &cobra.Command{
		Use:   "pending [--project <project>] [--bot <id>] [--kind <all|todo|permission>]",
		Short: "List open todo ask cards and/or held permissions that pass the Auto Mode deterministic gate",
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
			return runBotAutoPending(cmd, todoTmux(), strings.TrimSpace(project), strings.TrimSpace(botID), strings.ToLower(strings.TrimSpace(kind)))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return botFailure(cmd, 2, err) })
	cmd.Flags().StringVar(&project, "project", "", "optional project filter")
	cmd.Flags().StringVar(&botID, "bot", "", "bot identifier")
	cmd.Flags().StringVar(&kind, "kind", "all", "item kind filter: all, todo, or permission")
	return cmd
}

func runBotAutoPending(cmd *cobra.Command, c *tmux.Client, filterProject, botID, kind string) error {
	switch kind {
	case "", "all", "todo", "permission":
		if kind == "" {
			kind = "all"
		}
	default:
		return botFailure(cmd, 2, fmt.Errorf("unknown --kind %q: want all, todo, or permission", kind))
	}
	wantTodo := kind == "all" || kind == "todo"
	wantPerm := kind == "all" || kind == "permission"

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
			Active        bool                       `json:"active"`
			StoppedCode   string                     `json:"stopped_code,omitempty"`
			StoppedReason string                     `json:"stopped_reason,omitempty"`
			Items         []botAutoPendItem          `json:"items"`
			Permissions   []botAutoPendingPermission `json:"permissions"`
		}{false, code, err.Error(), []botAutoPendItem{}, []botAutoPendingPermission{}})
	}

	projects, err := todo.BotProjects()
	if err != nil {
		return botReadFailure(cmd, err)
	}
	var todoTargets []config.Project
	hasPermTarget := false
	if filterProject != "" {
		p, ok := config.Find(projects, filterProject)
		if !ok {
			return botFailureCode(cmd, 3, botErrForbiddenProject, todo.ErrUnknownBotProject)
		}
		var gerr error
		switch kind {
		case "todo":
			gerr = auto.CheckProjectTodo(p)
		case "permission":
			gerr = auto.CheckProjectPermission(p)
		default:
			if !p.AutoModeEnabled() {
				gerr = auto.CheckProjectTodo(p)
			} else if !p.AutoMode.Todo && !p.AutoMode.Permission {
				gerr = auto.CheckProjectTodo(p)
			}
		}
		if gerr != nil {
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
		if wantTodo && p.AutoMode.Todo && len(p.AutoMode.AllowActions) > 0 {
			todoTargets = []config.Project{p}
		}
		if wantPerm && p.AutoMode.Permission {
			hasPermTarget = true
		}
	} else {
		for _, p := range projects {
			if !p.AutoModeEnabled() {
				continue
			}
			if wantTodo && p.AutoMode.Todo {
				todoTargets = append(todoTargets, p)
			}
			if wantPerm && p.AutoMode.Permission {
				hasPermTarget = true
			}
		}
	}

	out := make([]botAutoPendItem, 0)
	var projErrors []botAutoPendError
	if len(todoTargets) > 0 {
		socket, err := tmuxEnvSocket()
		if err != nil {
			return botFailure(cmd, 1, err)
		}
		for _, p := range todoTargets {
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
				view := todo.BotView(it)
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
					Context:      view.Context,
					Details:      view.Details,
					Link:         view.Link,
					Type:         it.Type,
					Obvious:      it.Obvious,
					Action:       auto.RequiredCardAction(it),
					AllowActions: p.AutoMode.AllowActions,
					SelfEmails:   p.AutoMode.SelfEmails,
				})
			}
		}
	}

	perms := make([]botAutoPendingPermission, 0)
	permErrMsg := ""
	if wantPerm && (hasPermTarget || kind == "permission") {
		dir, err := authDir()
		if err != nil {
			if kind == "permission" {
				return botFailure(cmd, 1, err)
			}
			permErrMsg = err.Error()
		} else {
			resp, err := callAutoPermRPC[autoPermPendingReq, autoPermPendingResp](dir, "/pending", autoPermPendingReq{
				Project: filterProject,
				BotID:   botID,
			})
			if err != nil {
				if kind == "permission" {
					var rpcErr autoPermRPCError
					if errors.As(err, &rpcErr) {
						return botFailureCode(cmd, rpcErr.Exit, rpcErr.Code, rpcErr)
					}
					if autoPermNoServe(err) {
						return botFailure(cmd, 1, errors.New("dev serve is not running: permission auto mode requires dev serve"))
					}
					return botFailure(cmd, 1, err)
				}
				if autoPermNoServe(err) {
					permErrMsg = "dev serve is not running"
				} else {
					permErrMsg = err.Error()
				}
			} else {
				if resp.Permissions != nil {
					perms = resp.Permissions
				}
				if resp.PermissionsError != "" {
					permErrMsg = resp.PermissionsError
				} else if !resp.Active && resp.StoppedReason != "" {
					if kind == "permission" {
						return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
							Active        bool                       `json:"active"`
							StoppedCode   string                     `json:"stopped_code,omitempty"`
							StoppedReason string                     `json:"stopped_reason,omitempty"`
							Items         []botAutoPendItem          `json:"items"`
							Permissions   []botAutoPendingPermission `json:"permissions"`
						}{false, resp.StoppedCode, resp.StoppedReason, []botAutoPendItem{}, []botAutoPendingPermission{}})
					}
					permErrMsg = resp.StoppedReason
				}
			}
		}
	}

	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		Active           bool                       `json:"active"`
		Until            time.Time                  `json:"until"`
		BotID            string                     `json:"bot_id,omitempty"`
		Items            []botAutoPendItem          `json:"items"`
		Permissions      []botAutoPendingPermission `json:"permissions"`
		Errors           []botAutoPendError         `json:"errors,omitempty"`
		PermissionsError string                     `json:"permissions_error,omitempty"`
	}{true, st.Until, st.BotID, out, perms, projErrors, permErrMsg})
}

func newBotAutoDecideCmd() *cobra.Command {
	var project, askKey, pick, answer, reason, requestID, botID, action string
	var itemID int
	var rev uint64
	var mailTo string
	var mailCC, mailBCC []string
	var kind, session, nonce, key, cmdSHA, decision, picksJSON string
	var option int
	cmd := &cobra.Command{
		Use:   "decide [<project> <item-id>] --ask <key> --rev <n> --pick <option> --reason <text> --request-id <id> [--bot <id>] [--action <action>]",
		Short: "Commit an Auto Mode decision on a pending todo ask card or held permission/question",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 && len(args) != 2 {
				return botFailure(cmd, 2, errors.New("pass <project> <item-id> or flags (--project/--item or --project/--session/--nonce/--key)"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := botWriteCallerErr(cmd); err != nil {
				return botFailureCode(cmd, 3, botErrForbiddenCaller, err)
			}
			kind = strings.ToLower(strings.TrimSpace(kind))
			isPerm := kind == auto.KindPermission || kind == auto.KindQuestion ||
				strings.TrimSpace(session) != "" || strings.TrimSpace(nonce) != "" ||
				strings.TrimSpace(decision) != "" || option > 0 || strings.TrimSpace(picksJSON) != ""
			if kind != "" && kind != "todo" && kind != auto.KindPermission && kind != auto.KindQuestion {
				return botFailure(cmd, 2, fmt.Errorf("unknown --kind %q: want todo, permission, or question", kind))
			}
			if isPerm {
				if kind == "todo" || len(args) > 0 || itemID != 0 || rev != 0 || strings.TrimSpace(pick) != "" || strings.TrimSpace(answer) != "" {
					return botFailure(cmd, 2, errors.New("cannot mix todo flags (--item/--rev/--pick) with permission/question flags (--session/--nonce/--decision/--option/--picks)"))
				}
				return runBotAutoDecidePermission(cmd, autoPermDecideReq{
					Project:       strings.TrimSpace(project),
					Kind:          kind,
					Session:       strings.TrimSpace(session),
					Nonce:         strings.TrimSpace(nonce),
					Key:           strings.TrimSpace(key),
					CommandSHA256: strings.TrimSpace(cmdSHA),
					Option:        option,
					Decision:      strings.TrimSpace(decision),
					Reason:        reason,
					BotID:         strings.TrimSpace(botID),
					RequestID:     requestID,
				}, strings.TrimSpace(picksJSON))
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
			if strings.TrimSpace(askKey) == "" {
				return botFailure(cmd, 2, errors.New("--ask is required"))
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
	cmd.Flags().StringVar(&kind, "kind", "", "target kind: todo, permission, or question (inferred when omitted)")
	cmd.Flags().StringVar(&project, "project", "", "project name")
	cmd.Flags().IntVar(&itemID, "item", 0, "todo item id")
	cmd.Flags().StringVar(&askKey, "ask", "", "card ask key from pending (required for todo)")
	cmd.Flags().Uint64Var(&rev, "rev", 0, "card revision from pending (required for todo)")
	cmd.Flags().StringVar(&pick, "pick", "", "chosen option label or number (required for todo)")
	cmd.Flags().StringVar(&answer, "answer", "", "alias for --pick")
	cmd.Flags().StringVar(&session, "session", "", "tmux session name of the held permission/question")
	cmd.Flags().StringVar(&nonce, "nonce", "", "dialog nonce / request id from pending")
	cmd.Flags().StringVar(&key, "key", "", "dialog key / digest from pending")
	cmd.Flags().StringVar(&cmdSHA, "command-sha256", "", "command SHA-256 from pending permission dialog")
	cmd.Flags().IntVar(&option, "option", 0, "1-based one-time option number for permission dialog")
	cmd.Flags().StringVar(&decision, "decision", "", "one-time permission decision: allow_once or deny")
	cmd.Flags().StringVar(&picksJSON, "picks", "", `JSON array of question picks (e.g. '[{"options":[0]}]')`)
	cmd.Flags().StringVar(&reason, "reason", "", "short reason for the decision (required)")
	cmd.Flags().StringVar(&requestID, "request-id", "", "idempotency key (required)")
	cmd.Flags().StringVar(&botID, "bot", "", "bot identifier")
	cmd.Flags().StringVar(&action, "action", auto.ActionTodoAnswer, "action name checked against allow_actions")
	cmd.Flags().StringVar(&mailTo, "mail-to", "", "recipient address for mail_self_only")
	cmd.Flags().StringArrayVar(&mailCC, "mail-cc", nil, "CC addresses for mail_self_only (must be empty)")
	cmd.Flags().StringArrayVar(&mailBCC, "mail-bcc", nil, "BCC addresses for mail_self_only (must be empty)")
	return cmd
}

func runBotAutoDecidePermission(cmd *cobra.Command, req autoPermDecideReq, picksJSON string) error {
	if req.Project == "" || req.Session == "" || req.Nonce == "" || req.Key == "" {
		return botFailure(cmd, 2, errors.New("--project, --session, --nonce, and --key are required"))
	}
	if strings.TrimSpace(req.Reason) == "" {
		return botFailure(cmd, 2, errors.New("--reason is required"))
	}
	if err := openbot.CheckRequestID(req.RequestID); err != nil {
		return botFailure(cmd, 2, err)
	}
	if picksJSON != "" {
		var picks []auto.PermissionPick
		if err := json.Unmarshal([]byte(picksJSON), &picks); err != nil || len(picks) == 0 {
			return botFailure(cmd, 2, errors.New(`--picks must be a non-empty JSON array of {"options":[...],"text":"..."}`))
		}
		req.Picks = picks
		if req.Kind == "" {
			req.Kind = auto.KindQuestion
		}
	}
	if req.Kind == "" {
		req.Kind = auto.KindPermission
	}
	switch req.Kind {
	case auto.KindPermission:
		if len(req.Picks) > 0 {
			return botFailure(cmd, 2, errors.New("permission dialog does not accept --picks"))
		}
		if req.Option <= 0 && req.Decision == "" {
			return botFailure(cmd, 2, errors.New("--decision (allow_once|deny) or --option is required for permission dialog"))
		}
	case auto.KindQuestion:
		if len(req.Picks) == 0 {
			return botFailure(cmd, 2, errors.New("--picks is required for question dialog"))
		}
	}
	dir, err := authDir()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	resp, err := callAutoPermRPC[autoPermDecideReq, autoPermDecideResp](dir, "/decide", req)
	if err != nil {
		var rpcErr autoPermRPCError
		if errors.As(err, &rpcErr) {
			return botFailureCode(cmd, rpcErr.Exit, rpcErr.Code, rpcErr)
		}
		if autoPermNoServe(err) {
			return botFailure(cmd, 1, errors.New("dev serve is not running: permission decisions must execute through dev serve"))
		}
		return botFailure(cmd, 1, err)
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(resp)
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
			RequestID: req.RequestID,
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

	delivery, deliveryErr := deliverAutoDecisionToBoss(c, listStore)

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

// deliverAutoDecisionToBoss passes on the decisions the boss wasn't told of yet. A closed boss gets them at its next
// start, one whose delivery failed at its next turn: its list keeps them until then.
func deliverAutoDecisionToBoss(c *tmux.Client, list todo.Store) (string, error) {
	b, closed, err := relayBoss(c, list.Boss())
	if err != nil {
		return "failed", err
	}
	if closed {
		return "pending", nil
	}
	if err := b.DeliverRelays(list, time.Now()); err != nil {
		return "failed", err
	}
	return "queued", inbox.Deliver(c, control.RealClock, b)
}

func newBotAutoEscalateCmd() *cobra.Command {
	var project, askKey, reason, botID string
	var itemID int
	var rev uint64
	var kind, session, nonce, key, cmdSHA, tool string
	cmd := &cobra.Command{
		Use:   "escalate [<project> <item-id>] --ask <key> --rev <n> --reason <text> [--bot <id>]",
		Short: "Escalate a todo ask card or held permission/question so Auto Mode does not return it again",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 && len(args) != 2 {
				return botFailure(cmd, 2, errors.New("pass <project> <item-id> or flags (--project/--item or --project/--session/--nonce/--key)"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := botWriteCallerErr(cmd); err != nil {
				return botFailureCode(cmd, 3, botErrForbiddenCaller, err)
			}
			kind = strings.ToLower(strings.TrimSpace(kind))
			isPerm := kind == auto.KindPermission || kind == auto.KindQuestion ||
				strings.TrimSpace(session) != "" || strings.TrimSpace(nonce) != ""
			if kind != "" && kind != "todo" && kind != auto.KindPermission && kind != auto.KindQuestion {
				return botFailure(cmd, 2, fmt.Errorf("unknown --kind %q: want todo, permission, or question", kind))
			}
			if isPerm {
				if kind == "todo" || len(args) > 0 || itemID != 0 || rev != 0 {
					return botFailure(cmd, 2, errors.New("cannot mix todo flags (--item/--rev) with permission/question flags (--session/--nonce/--key)"))
				}
				return runBotAutoEscalatePermission(cmd, autoPermEscalateReq{
					Project:       strings.TrimSpace(project),
					Kind:          kind,
					Session:       strings.TrimSpace(session),
					Nonce:         strings.TrimSpace(nonce),
					Key:           strings.TrimSpace(key),
					CommandSHA256: strings.TrimSpace(cmdSHA),
					Tool:          strings.TrimSpace(tool),
					BotID:         strings.TrimSpace(botID),
					Reason:        reason,
				})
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
			if strings.TrimSpace(askKey) == "" {
				return botFailure(cmd, 2, errors.New("--ask is required"))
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
	cmd.Flags().StringVar(&kind, "kind", "", "target kind: todo, permission, or question (inferred when omitted)")
	cmd.Flags().StringVar(&project, "project", "", "project name")
	cmd.Flags().IntVar(&itemID, "item", 0, "todo item id")
	cmd.Flags().StringVar(&askKey, "ask", "", "card ask key from pending (required for todo)")
	cmd.Flags().Uint64Var(&rev, "rev", 0, "card revision from pending (required for todo)")
	cmd.Flags().StringVar(&session, "session", "", "tmux session name of the held permission/question")
	cmd.Flags().StringVar(&nonce, "nonce", "", "dialog nonce / request id from pending")
	cmd.Flags().StringVar(&key, "key", "", "dialog key / digest from pending")
	cmd.Flags().StringVar(&cmdSHA, "command-sha256", "", "optional command SHA-256")
	cmd.Flags().StringVar(&tool, "tool", "", "optional tool name")
	cmd.Flags().StringVar(&reason, "reason", "", "why the bot escalated this item (required)")
	cmd.Flags().StringVar(&botID, "bot", "", "bot identifier")
	return cmd
}

func runBotAutoEscalatePermission(cmd *cobra.Command, req autoPermEscalateReq) error {
	if req.Project == "" || req.Session == "" || req.Nonce == "" || req.Key == "" {
		return botFailure(cmd, 2, errors.New("--project, --session, --nonce, and --key are required"))
	}
	if strings.TrimSpace(req.Reason) == "" {
		return botFailure(cmd, 2, errors.New("--reason is required"))
	}
	if req.Kind == "" {
		req.Kind = auto.KindPermission
	}
	dir, err := authDir()
	if err == nil {
		resp, rpcErr := callAutoPermRPC[autoPermEscalateReq, autoPermEscalateResp](dir, "/escalate", req)
		if rpcErr == nil {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(resp)
		}
		var ae autoPermRPCError
		if errors.As(rpcErr, &ae) {
			return botFailureCode(cmd, ae.Exit, ae.Code, ae)
		}
		if !autoPermNoServe(rpcErr) {
			return botFailure(cmd, 1, rpcErr)
		}
	}
	// Escalation only persists to auto-mode.json / auto-mode-audit.jsonl (never sends keys or touches answers.log).
	p, err := todo.BotProject(req.Project)
	if err != nil {
		return botReadFailure(cmd, err)
	}
	store, err := auto.Open()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	escReq := auto.PermissionEscalateRequest{
		Kind:          req.Kind,
		Session:       req.Session,
		Nonce:         req.Nonce,
		Key:           req.Key,
		CommandSHA256: req.CommandSHA256,
		Tool:          req.Tool,
		BotID:         req.BotID,
		Reason:        req.Reason,
	}
	if err := store.EscalatePermission(p, escReq, time.Now()); err != nil {
		var ge auto.GateError
		if errors.As(err, &ge) {
			return botFailureCode(cmd, 3, ge.Code, err)
		}
		return botFailure(cmd, 2, err)
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(autoPermEscalateResp{
		OK:        true,
		Escalated: true,
		Kind:      req.Kind,
		Project:   p.Name,
		Session:   req.Session,
		Nonce:     req.Nonce,
		Key:       req.Key,
	})
}
