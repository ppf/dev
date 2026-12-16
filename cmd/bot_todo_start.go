package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const (
	botErrNotFound       = todo.StartErrNotFound
	botErrDone           = todo.StartErrDone
	botErrIsAsk          = todo.StartErrIsAsk
	botErrIsHandOn       = todo.StartErrIsHandOn
	botErrContentChanged = todo.StartErrContentChanged
	botErrAlreadyStarted = todo.StartErrAlreadyStarted
	botErrNotStartable   = todo.StartErrNotStartable
	botErrNoReceiver     = "no_receiver"
	botErrDailyLimit     = "daily_limit"
)

// Test hooks for deterministic clock and notification checks.
var (
	botTodoStartNow = func() time.Time { return time.Now().In(todo.HostLocation()) }
	botStartNotify  = notify.BotStart
)

func newBotTodoShowCmd() *cobra.Command {
	var rawBy string
	cmd := &cobra.Command{
		Use:   "show <project> <n> --by <agent>",
		Short: "Read one To Do card, its content hash, work phase, and startability as a bot",
		Long:  "Narrow read of one card on an opted-in project's boss list (no close permission required). Requires bot_todo_start_enabled = true and project opt-in in projects.toml.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(2)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := botWriteCallerErr(cmd); err != nil {
				return botFailureCode(cmd, 3, botErrForbiddenCaller, err)
			}
			id, err := strconv.Atoi(args[1])
			if err != nil || id < 1 {
				return botFailure(cmd, 2, fmt.Errorf("item number %q: want a positive number", args[1]))
			}
			by, err := validateBotBy(rawBy)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			return runBotTodoShow(cmd, todoTmux(), args[0], id, by)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_todo_start_agents (required)")
	return cmd
}

func newBotTodoStartCmd() *cobra.Command {
	var rawBy, rawHash, rawQuote, requestID string
	cmd := &cobra.Command{
		Use:   "start <project> <n> --by <agent> --hash <sha256> --quote <verbatim|-> --request-id <id>",
		Short: "Start an existing To Do card on the user's chat order (unverified by dev)",
		Long:  "Start an existing open To Do card for an opted-in project (dev only), verified against its content_hash under the list lock, idempotent on --request-id, capped at 5 starts per calendar day.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(2)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := botWriteCallerErr(cmd); err != nil {
				return botFailureCode(cmd, 3, botErrForbiddenCaller, err)
			}
			id, err := strconv.Atoi(args[1])
			if err != nil || id < 1 {
				return botFailure(cmd, 2, fmt.Errorf("item number %q: want a positive number", args[1]))
			}
			by, err := validateBotBy(rawBy)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			if err := validateBotStartHash(rawHash); err != nil {
				return botFailure(cmd, 2, err)
			}
			if !cmd.Flags().Changed("quote") {
				return botFailure(cmd, 2, errors.New("--quote is required"))
			}
			quote, err := validateBotStartQuote(cmd, rawQuote)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			if err := openbot.CheckRequestID(requestID); err != nil {
				return botFailure(cmd, 2, err)
			}
			return runBotTodoStart(cmd, todoTmux(), args[0], id, by, rawHash, quote, requestID)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_todo_start_agents (required)")
	cmd.Flags().StringVar(&rawHash, "hash", "", "64-hex content_hash from dev bot todo show (required)")
	cmd.Flags().StringVar(&rawQuote, "quote", "", "verbatim user order (- reads stdin; required, max 1000 chars)")
	cmd.Flags().StringVar(&requestID, "request-id", "", "stable request ID for idempotent retries (required)")
	return cmd
}

func validateBotStartHash(h string) error {
	if len(h) != 64 {
		return fmt.Errorf("--hash must be a 64-character lowercase hex SHA-256 digest (got %d chars)", len(h))
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return errors.New("--hash must be lowercase hex SHA-256")
		}
	}
	return nil
}

func validateBotStartQuote(cmd *cobra.Command, raw string) (string, error) {
	quote, err := botMessageText(cmd, raw)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(quote) == "" {
		return "", errors.New("--quote is required")
	}
	if err := inbox.CheckBotText(quote); err != nil {
		return "", fmt.Errorf("--quote: %w", err)
	}
	if n := utf8.RuneCountInString(quote); n > todo.MaxBotStartQuoteRunes {
		return "", fmt.Errorf("--quote is %d characters, at most %d", n, todo.MaxBotStartQuoteRunes)
	}
	return quote, nil
}

// botStartGate enforces the global kill switch, project dev restriction + opt-in, and bot allowlist.
func botStartGate(cmd *cobra.Command, project, by string) (config.Project, error) {
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return config.Project{}, botFailureCode(cmd, 1, "", err)
	}
	enabled, err := config.BotTodoStartEnabled(cfgPath)
	if err != nil {
		return config.Project{}, botFailureCode(cmd, 1, "", err)
	}
	if !enabled {
		return config.Project{}, botFailureCode(cmd, 3, botErrDisabled, errors.New("bot_todo_start_enabled is off in projects.toml"))
	}
	if project != "dev" {
		return config.Project{}, botFailureCode(cmd, 3, botErrForbiddenProject, fmt.Errorf("bot todo start is only allowed for project \"dev\", not %q", project))
	}
	p, err := todo.BotProject(project)
	if err != nil {
		if errors.Is(err, todo.ErrUnknownBotProject) {
			return config.Project{}, botFailureCode(cmd, 3, botErrForbiddenProject, err)
		}
		return config.Project{}, botFailureCode(cmd, 1, "", err)
	}
	if !p.BotTodoStart {
		return config.Project{}, botFailureCode(cmd, 3, botErrForbiddenProject, fmt.Errorf("bot_todo_start is off for project %q", p.Name))
	}
	if !p.BotTodoStartAllowed(by) {
		return config.Project{}, botFailureCode(cmd, 3, botErrForbiddenBot, fmt.Errorf("agent %q is not in bot_todo_start_agents for project %q", by, p.Name))
	}
	return p, nil
}

type botTodoShowDailyLimit struct {
	Used      int   `json:"used"`
	Limit     int   `json:"limit"`
	Remaining int   `json:"remaining"`
	ResetsAt  int64 `json:"resets_at"`
}

type botTodoShowOutput struct {
	Project       string                `json:"project"`
	Boss          string                `json:"boss"`
	BossState     string                `json:"boss_state"`
	Receiver      string                `json:"receiver"`
	ReceiverReady bool                  `json:"receiver_ready"`
	ReceiverError string                `json:"receiver_error,omitempty"`
	ID            int                   `json:"id"`
	UID           string                `json:"uid,omitempty"`
	Title         string                `json:"title"`
	TitleHash     string                `json:"title_hash"`
	ContentHash   string                `json:"content_hash"`
	State         string                `json:"state"`
	Column        string                `json:"column"`
	Status        string                `json:"status"`
	StatusOn      string                `json:"status_on"`
	On            string                `json:"on"`
	Session       *todo.Session         `json:"session"`
	Doing         *todo.Doing           `json:"doing"`
	Started       *todo.Started         `json:"started"`
	StartLate     bool                  `json:"start_late"`
	WorkPhase     string                `json:"work_phase"`
	IsAsk         bool                  `json:"is_ask"`
	IsHandOn      bool                  `json:"is_hand_on"`
	Origin        *todo.Origin          `json:"origin"`
	AddedBy       string                `json:"added_by"`
	Context       []string              `json:"context"`
	Details       string                `json:"details"`
	Link          string                `json:"link"`
	Priority      string                `json:"priority"`
	StartAt       int64                 `json:"start_at"`
	Due           int64                 `json:"due"`
	Until         int64                 `json:"until"`
	DoneOn        string                `json:"done_on"`
	Ends          string                `json:"ends"`
	Startable     bool                  `json:"startable"`
	WhyNot        string                `json:"why_not"`
	DailyLimit    botTodoShowDailyLimit `json:"daily_limit"`
}

type botTodoStartOutput struct {
	Project     string       `json:"project"`
	Boss        string       `json:"boss"`
	ID          int          `json:"id"`
	UID         string       `json:"uid,omitempty"`
	Title       string       `json:"title"`
	ContentHash string       `json:"content_hash"`
	RequestID   string       `json:"request_id"`
	By          string       `json:"by"`
	Origin      *todo.Origin `json:"origin"`
	AddedBy     string       `json:"added_by"`
	Receiver    string       `json:"receiver"`
	BossClosed  bool         `json:"boss_closed"`
	Delivery    string       `json:"delivery"`
	WorkPhase   string       `json:"work_phase"`
	Again       bool         `json:"again"`
	StartedAt   int64        `json:"started_at"`
	DailyUsed   int          `json:"daily_used"`
	DailyLimit  int          `json:"daily_limit"`
	Notified    bool         `json:"notified"`
	Committed   bool         `json:"committed"`
}

func computeWorkPhase(sh todo.Shown, closed bool) string {
	switch {
	case sh.Done:
		return "done"
	case sh.Doing != nil:
		return "work_began"
	case !closed && sh.Session != nil && sh.Status != "" &&
		sh.Status != todo.StatusGone && sh.Status != todo.StatusBossClosed && sh.Status != todo.StatusCheck:
		return "work_began"
	case sh.Started != nil:
		return "passed_on"
	default:
		return "not_started"
	}
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func probeBotStartStoreAndReceiver(c *tmux.Client, project, boss, socket string) (s todo.Store, bossState, receiver string, closed, receiverReady bool, receiverErr string, err error) {
	pane, perr := control.BossPane(c, boss)
	if perr == nil {
		bossState = "running"
		closed = false
		s, err = todo.ForPane(c, pane)
		if err != nil {
			return s, bossState, boss, closed, false, "", err
		}
		if to, rerr := inbox.Recipient(c, boss); rerr == nil {
			return s, bossState, to.Name, closed, true, "", nil
		} else {
			return s, bossState, boss, closed, false, rerr.Error(), nil
		}
	}
	if !isMissingBossSessionErr(perr) {
		return s, "", boss, false, false, "", perr
	}
	bossState = "closed"
	closed = true
	s, err = todo.BotStore(project, socket)
	if err != nil {
		return s, bossState, inbox.Manager, closed, false, "", err
	}
	to, rerr := inbox.Recipient(c, inbox.Manager)
	if rerr == nil {
		return s, bossState, to.Name, closed, true, "", nil
	}
	if (errors.Is(rerr, inbox.ErrNoRecipient) || tmux.IsNoServer(rerr)) && managerAutoStartEnabled() {
		return s, bossState, inbox.Manager, closed, true, "", nil
	}
	return s, bossState, inbox.Manager, closed, false, fmt.Sprintf("%s is closed and no manager takes it (%v)", boss, rerr), nil
}

func runBotTodoShow(cmd *cobra.Command, c *tmux.Client, project string, id int, by string) error {
	p, err := botStartGate(cmd, project, by)
	if err != nil {
		return err
	}
	now := botTodoStartNow()
	boss := "boss-" + p.Name
	socket, err := tmuxSocket(c)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	s, bossState, receiver, closed, receiverReady, receiverErr, err := probeBotStartStoreAndReceiver(c, p.Name, boss, socket)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	l, err := s.Read(now)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	used, err := todo.CountBotStartsDay(now)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	_, dayEnd := todo.BotStartDayWindow(now)
	remaining := max(0, todo.BotStartDailyLimit-used)
	daily := botTodoShowDailyLimit{
		Used:      used,
		Limit:     todo.BotStartDailyLimit,
		Remaining: remaining,
		ResetsAt:  dayEnd.Unix(),
	}

	if idx := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && !it.Done }); idx >= 0 {
		l.Items = l.Items[idx : idx+1]
		live, lerr := liveSessions(c, cmd.ErrOrStderr())
		o := todo.OwnerOf(live, boss, closed, todo.WorkerCounts(live))
		o.Unread = o.Unread || lerr != nil
		l.SetStatus(o)
		sh := l.Items[0]

		isAsk := len(sh.Options) > 0 || sh.ClearOffer
		isHandOn := sh.HandOn != nil
		startable := true
		whyNot := ""
		switch {
		case isHandOn:
			startable, whyNot = false, "item is a hand-on card"
		case isAsk:
			startable, whyNot = false, "item is a question or consent card"
		case sh.Started != nil && !sh.StartLate:
			startable, whyNot = false, fmt.Sprintf("already started (sent to %s)", sh.Started.To)
		case lerr != nil && !closed && sh.Session != nil:
			startable, whyNot = false, "sessions not read"
		case sh.Started == nil && sh.Column != sidebar.ColumnTodo:
			startable, whyNot = false, fmt.Sprintf("item is in %s, not To do", sh.Column)
		case !receiverReady:
			startable, whyNot = false, receiverErr
		case remaining <= 0:
			startable, whyNot = false, fmt.Sprintf("daily limit reached (%d/%d)", used, todo.BotStartDailyLimit)
		}
		out := botTodoShowOutput{
			Project:       p.Name,
			Boss:          boss,
			BossState:     bossState,
			Receiver:      receiver,
			ReceiverReady: receiverReady,
			ReceiverError: receiverErr,
			ID:            sh.ID,
			UID:           sh.UID,
			Title:         sh.Text,
			TitleHash:     todo.TextHash(sh.Text),
			ContentHash:   sh.ContentHash(),
			State:         "open",
			Column:        string(sh.Column),
			Status:        sh.Status,
			StatusOn:      sh.StatusOn,
			On:            sh.On,
			Session:       sh.Session,
			Doing:         sh.Doing,
			Started:       sh.Started,
			StartLate:     sh.StartLate,
			WorkPhase:     computeWorkPhase(sh, closed),
			IsAsk:         isAsk,
			IsHandOn:      isHandOn,
			Origin:        sh.Origin,
			AddedBy:       todo.AddedByLabel(sh.Origin),
			Context:       nonNilStrings(sh.Context),
			Details:       sh.Details,
			Link:          sh.Link,
			Priority:      sh.Priority,
			StartAt:       sh.StartAt,
			Due:           sh.Due,
			Until:         sh.Until,
			DoneOn:        sh.DoneOn,
			Ends:          sh.Ends,
			Startable:     startable,
			WhyNot:        whyNot,
			DailyLimit:    daily,
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}

	if idx := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && it.Done }); idx >= 0 {
		sh := l.Items[idx]
		state := "done"
		if sh.ClosedBy != nil {
			state = "closed_by_bot"
		}
		out := botTodoShowOutput{
			Project:       p.Name,
			Boss:          boss,
			BossState:     bossState,
			Receiver:      receiver,
			ReceiverReady: receiverReady,
			ReceiverError: receiverErr,
			ID:            sh.ID,
			UID:           sh.UID,
			Title:         sh.Text,
			TitleHash:     todo.TextHash(sh.Text),
			ContentHash:   sh.ContentHash(),
			State:         state,
			Column:        string(sidebar.ColumnDone),
			On:            sh.On,
			Session:       sh.Session,
			WorkPhase:     "done",
			IsAsk:         len(sh.Options) > 0 || sh.ClearOffer,
			IsHandOn:      sh.HandOn != nil,
			Origin:        sh.Origin,
			AddedBy:       todo.AddedByLabel(sh.Origin),
			Context:       nonNilStrings(sh.Context),
			Details:       sh.Details,
			Link:          sh.Link,
			Priority:      sh.Priority,
			StartAt:       sh.StartAt,
			Due:           sh.Due,
			Until:         sh.Until,
			DoneOn:        sh.DoneOn,
			Ends:          sh.Ends,
			Startable:     false,
			WhyNot:        "item is already done",
			DailyLimit:    daily,
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}

	if idx := slices.IndexFunc(l.Finished, func(fin todo.Finished) bool { return fin.ID == id }); idx >= 0 {
		fin := l.Finished[idx]
		state := "done"
		if fin.ClosedBy != nil {
			state = "closed_by_bot"
		}
		out := botTodoShowOutput{
			Project:       p.Name,
			Boss:          boss,
			BossState:     bossState,
			Receiver:      receiver,
			ReceiverReady: receiverReady,
			ReceiverError: receiverErr,
			ID:            fin.ID,
			UID:           fin.UID,
			Title:         fin.Text,
			TitleHash:     todo.TextHash(fin.Text),
			ContentHash:   "",
			State:         state,
			Column:        string(sidebar.ColumnDone),
			On:            fin.On,
			WorkPhase:     "done",
			IsAsk:         len(fin.Options) > 0,
			IsHandOn:      false,
			Origin:        fin.Origin,
			AddedBy:       todo.AddedByLabel(fin.Origin),
			Context:       nonNilStrings(fin.Context),
			Details:       fin.Details,
			Link:          fin.Link,
			Priority:      fin.Priority,
			StartAt:       fin.StartAt,
			Due:           fin.Due,
			Startable:     false,
			WhyNot:        "item is already done",
			DailyLimit:    daily,
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}

	return botFailureCode(cmd, 3, botErrNotFound, fmt.Errorf("no item %d on %s", id, boss))
}

func readWorkPhaseBestEffort(c *tmux.Client, project, boss, socket string, id int, now time.Time) string {
	s, _, _, closed, _, _, err := probeBotStartStoreAndReceiver(c, project, boss, socket)
	if err != nil {
		return "passed_on"
	}
	l, err := s.Read(now)
	if err != nil {
		return "passed_on"
	}
	if idx := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && !it.Done }); idx >= 0 {
		l.Items = l.Items[idx : idx+1]
		live, lerr := liveSessions(c, io.Discard)
		o := todo.OwnerOf(live, boss, closed, todo.WorkerCounts(live))
		o.Unread = o.Unread || lerr != nil
		l.SetStatus(o)
		return computeWorkPhase(l.Items[0], closed)
	}
	if slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && it.Done }) ||
		slices.ContainsFunc(l.Finished, func(fin todo.Finished) bool { return fin.ID == id }) {
		return "done"
	}
	return "passed_on"
}

func classifyNotStarted(project, boss, socket string, id int, now time.Time, err error) (string, error) {
	if strings.Contains(err.Error(), "sessions not read") {
		return botErrNotStartable, err
	}
	// Check whether the item itself is done or absent before classifying as no_receiver so a closed boss
	// with no manager reports done/not_found accurately instead of a misleading tmux session error.
	if s, serr := todo.BotStore(project, socket); serr == nil {
		if l, lerr := s.Read(now); lerr == nil {
			if !slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && !it.Done }) {
				if slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && it.Done }) ||
					slices.ContainsFunc(l.Finished, func(fin todo.Finished) bool { return fin.ID == id }) {
					return botErrDone, fmt.Errorf("item %d is already done", id)
				}
				return botErrNotFound, fmt.Errorf("no item %d on %s", id, boss)
			}
		}
	}
	return botErrNoReceiver, err
}

func newBotStartHistoryEntry(rec todo.BotStartRecord) todo.BotStartHistoryEntry {
	return todo.BotStartHistoryEntry{
		At:            rec.StartedAt,
		RequestID:     rec.RequestID,
		Project:       rec.Project,
		Boss:          rec.Boss,
		ID:            rec.ID,
		UID:           rec.UID,
		Title:         rec.Title,
		ContentHash:   rec.ContentHash,
		Origin:        rec.Origin,
		AddedBy:       todo.AddedByLabel(rec.Origin),
		StartedBy:     &todo.Origin{Kind: "bot", Name: rec.By},
		Via:           todo.ViaBot,
		VerifiedByDev: false,
		Label:         todo.BotStartLabel(rec.By),
		Quote:         rec.Quote,
		Receiver:      rec.Receiver,
		BossClosed:    rec.BossClosed,
		Delivery:      rec.Delivery,
	}
}

func botStartOutputFromRecord(rec todo.BotStartRecord, workPhase string, again bool) botTodoStartOutput {
	return botTodoStartOutput{
		Project:     rec.Project,
		Boss:        rec.Boss,
		ID:          rec.ID,
		UID:         rec.UID,
		Title:       rec.Title,
		ContentHash: rec.ContentHash,
		RequestID:   rec.RequestID,
		By:          rec.By,
		Origin:      rec.Origin,
		AddedBy:     todo.AddedByLabel(rec.Origin),
		Receiver:    rec.Receiver,
		BossClosed:  rec.BossClosed,
		Delivery:    rec.Delivery,
		WorkPhase:   workPhase,
		Again:       again,
		StartedAt:   rec.StartedAt,
		DailyUsed:   rec.DailyUsed,
		DailyLimit:  todo.BotStartDailyLimit,
		Notified:    false,
		Committed:   true,
	}
}

func botStartNoticeFromRecord(rec todo.BotStartRecord) *notify.BotStartNotice {
	return &notify.BotStartNotice{
		Project:    rec.Project,
		ID:         rec.ID,
		Title:      rec.Title,
		By:         rec.By,
		AddedBy:    todo.AddedByLabel(rec.Origin),
		BossClosed: rec.BossClosed,
		Receiver:   rec.Receiver,
		RequestID:  rec.RequestID,
		BundleID:   os.Getenv("__CFBundleIdentifier"),
	}
}

func runBotTodoStart(cmd *cobra.Command, c *tmux.Client, project string, id int, by, contentHash, quote, requestID string) error {
	p, err := botStartGate(cmd, project, by)
	if err != nil {
		return err
	}
	now := botTodoStartNow()
	boss := "boss-" + p.Name
	socket, err := tmuxSocket(c)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	startStore, err := todo.OpenBotStarts(socket)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	fp := todo.BotStartFingerprint(by, p.Name, id, contentHash, quote)
	deliveryID := "bot-start:" + requestID

	var resp botTodoStartOutput
	var notifyEv *notify.BotStartNotice
	var outErr error

	lockErr := startStore.WithLock(func(st *todo.BotStartState) error {
		if rec, exists := st.Get(requestID); exists {
			if rec.Fingerprint != fp {
				outErr = botFailureCode(cmd, 3, botErrRequestIDConflict, fmt.Errorf("--request-id %q was already used with different input", requestID))
				return nil
			}
			if rec.Committed && (rec.Delivery == todo.BotStartDeliveryQueued || rec.Delivery == todo.BotStartDeliveryPending) {
				resp = botStartOutputFromRecord(rec, readWorkPhaseBestEffort(c, rec.Project, rec.Boss, socket, rec.ID, now), true)
				return nil
			}
			recovered, handled, rerr := recoverBotTodoStart(cmd, c, st, rec, socket, now)
			if rerr != nil {
				outErr = rerr
				return nil
			}
			if handled {
				resp = recovered.resp
				notifyEv = recovered.notifyEv
				return nil
			}
			if err := st.Delete(requestID, now); err != nil {
				outErr = botFailureCode(cmd, 1, "", err)
				return nil
			}
		}

		entries, err := todo.ReadBotStarts()
		if err != nil {
			outErr = botFailureCode(cmd, 1, "", err)
			return nil
		}
		if slices.ContainsFunc(entries, func(e todo.BotStartHistoryEntry) bool { return e.RequestID == requestID }) {
			outErr = botFailureCode(cmd, 3, botErrRequestIDConflict, fmt.Errorf("--request-id %q was already used in bot start history", requestID))
			return nil
		}
		used := todo.CountBotStartsDayFrom(entries, st.UnresolvedDayTimestamps(), now)
		if used >= todo.BotStartDailyLimit {
			outErr = botFailureCode(cmd, 3, botErrDailyLimit, fmt.Errorf("daily limit of %d bot starts reached (resets after midnight)", todo.BotStartDailyLimit))
			return nil
		}

		var pendingRec todo.BotStartRecord
		res, err := startItemWith(c, startOpts{
			Boss:        boss,
			ID:          id,
			ContentHash: contentHash,
			Bot: &todo.BotStartMeta{
				By:        by,
				Quote:     quote,
				RequestID: requestID,
			},
			DeliveryID: deliveryID,
			Socket:     socket,
			Now:        now,
			Warn:       cmd.ErrOrStderr(),
			BeforeStart: func(sh todo.Shown, receiver string, bossClosed, mgrClosed bool) error {
				pendingRec = todo.BotStartRecord{
					RequestID:   requestID,
					Fingerprint: fp,
					Project:     p.Name,
					Boss:        boss,
					ID:          sh.ID,
					UID:         sh.UID,
					Title:       sh.Text,
					ContentHash: contentHash,
					Origin:      sh.Origin,
					By:          by,
					Quote:       quote,
					StartedAt:   now.Unix(),
					Receiver:    receiver,
					BossClosed:  bossClosed,
					DeliveryID:  deliveryID,
					Delivery:    todo.BotStartDeliveryPendingCommit,
					Committed:   false,
				}
				return st.Put(pendingRec, now)
			},
			OnStartRefused: func() {
				_ = st.Delete(requestID, now)
			},
		})
		if err != nil {
			var sr todo.StartRefusal
			if errors.As(err, &sr) {
				outErr = botFailureCode(cmd, 3, sr.Code, sr.Err)
				return nil
			}
			var de startDeliveryError
			if errors.As(err, &de) {
				if de.Unstarted {
					if derr := st.Delete(requestID, now); derr != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: cleaning rolled-back request record failed: %v\n", derr)
					}
					f := false
					outErr = botFailureCodeCommitted(cmd, 1, "", &f, de.Err)
					return nil
				}
				// Unstart failed: keep failed+committed so retry with the same --request-id resumes DeliverOnce.
				pendingRec.Delivery = todo.BotStartDeliveryFailed
				pendingRec.Committed = true
				if perr := st.Put(pendingRec, now); perr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: saving failed request record failed: %v\n", perr)
				}
				outErr = botFailureCodeCommitted(cmd, 1, "", nil, de.Err)
				return nil
			}
			_ = st.Delete(requestID, now)
			if errors.As(err, new(notStarted)) {
				code, msgErr := classifyNotStarted(p.Name, boss, socket, id, now, err)
				outErr = botFailureCode(cmd, 3, code, msgErr)
				return nil
			}
			outErr = botFailureCode(cmd, 1, "", err)
			return nil
		}

		rec := todo.BotStartRecord{
			RequestID:   requestID,
			Fingerprint: fp,
			Project:     p.Name,
			Boss:        boss,
			ID:          res.Item.ID,
			UID:         res.Item.UID,
			Title:       res.Item.Text,
			ContentHash: contentHash,
			Origin:      res.Item.Origin,
			By:          by,
			Quote:       quote,
			StartedAt:   res.Item.Started.At,
			Receiver:    res.Receiver,
			BossClosed:  res.BossClosed,
			DeliveryID:  deliveryID,
			Delivery:    res.Delivery,
			Committed:   true,
		}
		if herr := todo.AppendBotStart(newBotStartHistoryEntry(rec)); herr != nil {
			rec.Delivery = todo.BotStartDeliveryFailed
			_ = st.Put(rec, now)
			t := true
			outErr = botFailureCodeCommitted(cmd, 1, "", &t, fmt.Errorf("recording bot start history: %w", herr))
			return nil
		}
		rec.TallyRecorded = true
		if terr := res.Store.RecordBotStarted(res.Item, now); terr != nil {
			rec.TallyRecorded = false
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: tally write failed: %v\n", terr)
		}
		dailyUsed, cerr := todo.CountBotStartsDay(now)
		if cerr != nil {
			dailyUsed = used + 1
		}
		rec.DailyUsed = dailyUsed
		rec.Notified = true
		if perr := st.Put(rec, now); perr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: saving request record failed: %v\n", perr)
		}
		resp = botStartOutputFromRecord(rec, "passed_on", false)
		notifyEv = botStartNoticeFromRecord(rec)
		return nil
	})
	if lockErr != nil {
		return botFailureCode(cmd, 1, "", lockErr)
	}
	if outErr != nil {
		return outErr
	}
	if notifyEv != nil {
		sent, nerr := botStartNotify(c, *notifyEv)
		if nerr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: notification failed: %v\n", nerr)
			resp.Notified = false
		} else {
			resp.Notified = sent
		}
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(resp)
}

type recoveryResult struct {
	resp     botTodoStartOutput
	notifyEv *notify.BotStartNotice
}

// recoverBotTodoStart resumes an interrupted pending_commit or failed bot start without ever starting twice.
// Returns handled=false if the card was never marked started on disk and nothing was delivered.
func recoverBotTodoStart(cmd *cobra.Command, c *tmux.Client, st *todo.BotStartState, rec todo.BotStartRecord, socket string, now time.Time) (recoveryResult, bool, error) {
	listStore, err := todo.BotStore(rec.Project, socket)
	if err != nil {
		return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, err)
	}
	l, lerr := listStore.Read(now)
	if lerr != nil {
		return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, lerr)
	}
	var cardStarted bool
	var shown todo.Shown
	if idx := slices.IndexFunc(l.Items, func(it todo.Shown) bool {
		return it.ID == rec.ID && !it.Done && it.Started != nil && it.Started.RequestID == rec.RequestID
	}); idx >= 0 {
		cardStarted = true
		shown = l.Items[idx]
	}

	// Check every possible receiver's delivery ledger (boss-dev, manager, recorded receiver, current Started.To)
	// so cross-receiver crash retries and askStarts handoffs never deliver a second copy.
	taken := false
	takenReceiver := ""
	if rec.DeliveryID != "" {
		candidates := []string{rec.Receiver, rec.Boss, inbox.Manager}
		if cardStarted && shown.Started != nil && shown.Started.To != "" {
			candidates = append(candidates, shown.Started.To)
		}
		checked := map[string]bool{}
		for _, cand := range candidates {
			if cand == "" || checked[cand] {
				continue
			}
			checked[cand] = true
			t, terr := inbox.Taken(socket, cand, rec.DeliveryID)
			if terr != nil {
				return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, terr)
			}
			if t {
				taken = true
				takenReceiver = cand
				break
			}
		}
	}

	if !taken && !cardStarted {
		if !rec.Committed {
			return recoveryResult{}, false, nil
		}
		// Previously marked committed=true (e.g. Unstart failed), nothing was ever delivered, and the card is
		// no longer open/started with this RequestID (done, replaced, or cleared). Never fabricate a ghost start.
		if derr := st.Delete(rec.RequestID, now); derr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: cleaning obsolete failed record failed: %v\n", derr)
		}
		if slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.ID == rec.ID && it.Done }) ||
			slices.ContainsFunc(l.Finished, func(fin todo.Finished) bool { return fin.ID == rec.ID }) {
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrDone, fmt.Errorf("item %d is already done; undelivered start aborted", rec.ID))
		}
		if !slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.ID == rec.ID }) {
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrNotFound, fmt.Errorf("no item %d on %s; undelivered start aborted", rec.ID, rec.Boss))
		}
		return recoveryResult{}, false, botFailureCode(cmd, 3, botErrNotStartable, fmt.Errorf("item %d is no longer waiting on request %q; undelivered start aborted", rec.ID, rec.RequestID))
	}

	delivery := rec.Delivery
	receiver := rec.Receiver
	bossClosed := rec.BossClosed
	startedAt := rec.StartedAt
	if cardStarted && shown.Started != nil {
		startedAt = shown.Started.At
	}

	if taken {
		if takenReceiver != "" {
			receiver = takenReceiver
			bossClosed = takenReceiver == inbox.Manager && rec.Boss != inbox.Manager
		}
		if delivery != todo.BotStartDeliveryQueued && delivery != todo.BotStartDeliveryPending {
			if receiver == inbox.Manager {
				if inPending, _ := inbox.HasPendingDelivery(socket, inbox.Manager, rec.DeliveryID); inPending {
					delivery = todo.BotStartDeliveryPending
				} else {
					delivery = todo.BotStartDeliveryQueued
				}
			} else {
				delivery = todo.BotStartDeliveryQueued
			}
		}
	} else {
		// Card is open and marked started with rec.RequestID; note not yet delivered.
		s, to, closed, mgrClosed, rerr := startReceiverWith(c, rec.Boss, socket, now)
		if rerr != nil {
			rec.Committed = true
			rec.Delivery = todo.BotStartDeliveryFailed
			_ = st.Put(rec, now)
			return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, rerr)
		}
		newReceiver := to.Name
		if mgrClosed {
			newReceiver = inbox.Manager
		}
		if shown.Started.To != newReceiver {
			moved, herr := s.Handed(rec.ID, shown.Started.At, shown.Started.To, newReceiver, now)
			if herr != nil {
				return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, herr)
			}
			if !moved {
				return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, fmt.Errorf("item %d start state changed concurrently during recovery", rec.ID))
			}
			shown.Started.To = newReceiver
		}
		if shPlaced, perr := placed(c, s, rec.Boss, rec.ID, closed, now, cmd.ErrOrStderr()); perr == nil &&
			shPlaced.Started != nil && shPlaced.Started.RequestID == rec.RequestID {
			shown = shPlaced
		}
		// Persist the target receiver BEFORE DeliverOnce so a crash after delivery still records who received it.
		if rec.Receiver != newReceiver || rec.BossClosed != closed {
			rec.Receiver = newReceiver
			rec.BossClosed = closed
			rec.Committed = true
			if perr := st.Put(rec, now); perr != nil {
				return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, perr)
			}
		}
		note := inbox.Started(rec.Boss, shown, closed && rec.Boss != inbox.Manager)
		note.DeliveryID = rec.DeliveryID
		var fate inbox.Fate
		var derr error
		if mgrClosed {
			fate, _, derr = inbox.DeliverOnce(socket, inbox.Manager, "", rec.DeliveryID, func() (inbox.Fate, error) {
				err := inbox.AddPendingNote(socket, inbox.Manager, note)
				return inbox.Fate{Queued: err == nil}, err
			})
			delivery = todo.BotStartDeliveryPending
		} else {
			fate, _, derr = inbox.DeliverOnce(socket, to.Name, to.Box.Session(), rec.DeliveryID, func() (inbox.Fate, error) {
				return to.Place(c, control.RealClock, note)
			})
			delivery = todo.BotStartDeliveryQueued
		}
		if !fate.Queued {
			rec.Committed = true
			rec.Delivery = todo.BotStartDeliveryFailed
			_ = st.Put(rec, now)
			return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, errors.Join(errors.New("delivery retry failed"), derr))
		}
		receiver = newReceiver
		bossClosed = closed
	}

	rec.Receiver = receiver
	rec.BossClosed = bossClosed
	rec.Delivery = delivery
	rec.Committed = true
	rec.StartedAt = startedAt
	if herr := todo.AppendBotStart(newBotStartHistoryEntry(rec)); herr != nil {
		rec.Delivery = todo.BotStartDeliveryFailed
		_ = st.Put(rec, now)
		t := true
		return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", &t, fmt.Errorf("recording bot start history: %w", herr))
	}
	if !rec.TallyRecorded {
		it := todo.Item{
			ID:     rec.ID,
			UID:    rec.UID,
			Text:   rec.Title,
			Origin: rec.Origin,
			Started: &todo.Started{
				At:        startedAt,
				To:        receiver,
				By:        rec.By,
				Via:       todo.ViaBot,
				Quote:     todo.TruncateRunes(rec.Quote, todo.MaxStartedQuoteRunes),
				RequestID: rec.RequestID,
			},
		}
		if terr := listStore.RecordBotStarted(it, now); terr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: tally write failed: %v\n", terr)
		} else {
			rec.TallyRecorded = true
		}
	}
	if dailyUsed, cerr := todo.CountBotStartsDay(now); cerr == nil {
		rec.DailyUsed = dailyUsed
	}
	needNotify := !rec.Notified
	rec.Notified = true
	if perr := st.Put(rec, now); perr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: saving recovered request record failed: %v\n", perr)
	}

	var notifyEv *notify.BotStartNotice
	if needNotify {
		notifyEv = botStartNoticeFromRecord(rec)
	}
	return recoveryResult{
		resp:     botStartOutputFromRecord(rec, readWorkPhaseBestEffort(c, rec.Project, rec.Boss, socket, rec.ID, now), true),
		notifyEv: notifyEv,
	}, true, nil
}
