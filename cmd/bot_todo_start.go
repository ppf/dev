package cmd

import (
	"cmp"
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
	botTodoStartNow = func() (time.Time, error) {
		loc, err := todo.HostLocation()
		if err != nil {
			return time.Time{}, err
		}
		return time.Now().In(loc), nil
	}
	botStartNotify = notify.BotStart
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

// checkBotStartPolicy reads projects.toml once and enforces the global kill switch, project dev restriction + opt-in,
// collision rules, and Szef-only allowlist.
func checkBotStartPolicy(project, by string) (p config.Project, code string, exit int, err error) {
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return config.Project{}, "", 1, err
	}
	policy, err := config.LoadBotTodoStartPolicy(cfgPath)
	if err != nil {
		return config.Project{}, "", 1, err
	}
	if !policy.Enabled {
		return config.Project{}, botErrDisabled, 3, errors.New("bot_todo_start_enabled is off in projects.toml")
	}
	if project != "dev" {
		return config.Project{}, botErrForbiddenProject, 3, fmt.Errorf("bot todo start is only allowed for project \"dev\", not %q", project)
	}
	p, ok := config.Find(policy.Projects, project)
	if !ok {
		return config.Project{}, botErrForbiddenProject, 3, todo.ErrUnknownBotProject
	}
	if !p.BotTodoStart {
		return config.Project{}, botErrForbiddenProject, 3, fmt.Errorf("bot_todo_start is off for project %q", p.Name)
	}
	if by != config.BotTodoStartOnlyAgent || !p.BotTodoStartAllowed(by) {
		return config.Project{}, botErrForbiddenBot, 3, fmt.Errorf("agent %q is not allowed to start cards for project %q (only %s when listed in bot_todo_start_agents)", by, p.Name, config.BotTodoStartOnlyAgent)
	}
	return p, "", 0, nil
}

func botStartGate(cmd *cobra.Command, project, by string) (config.Project, error) {
	p, code, exit, err := checkBotStartPolicy(project, by)
	if err != nil {
		return config.Project{}, botFailureCode(cmd, exit, code, err)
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

func computeWorkPhase(sh todo.Shown, boss string, closed, unread bool) string {
	switch {
	case sh.Done:
		return "done"
	case !closed && sh.Doing != nil:
		return "work_began"
	case closed && todo.Own(sh.On, sh.Session, boss) && sh.Doing != nil:
		return "work_began"
	case !closed && sh.Session != nil && unread:
		return "unknown"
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

func verifyBotStoreTarget(s todo.Store, boss, socket string) error {
	if s.Boss() != boss {
		return fmt.Errorf("todo store resolved to %q, not %q; try again", s.Boss(), boss)
	}
	if socket != "" && s.Socket() != socket {
		return fmt.Errorf("todo store resolved on socket %q, not %q; try again", s.Socket(), socket)
	}
	return nil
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
		if err = verifyBotStoreTarget(s, boss, socket); err != nil {
			return s, bossState, boss, closed, false, "", err
		}
		s = s.WithStrictBoss().WithStrictChecks()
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
	s = s.WithStrictBoss().WithStrictChecks()
	if blocked, cerr := botManagerClearErr(boss); blocked {
		if !errors.As(cerr, new(notStarted)) {
			return s, bossState, inbox.Manager, closed, false, "", cerr
		}
		return s, bossState, inbox.Manager, closed, false, cerr.Error(), nil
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
	boss := "boss-" + p.Name
	socket, err := tmuxSocket(c)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	startStore, err := todo.OpenBotStarts()
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	var now time.Time
	var used int
	if err := startStore.WithReadLock(func(st *todo.BotStartState) error {
		var nerr error
		now, nerr = botTodoStartNow()
		if nerr != nil {
			return nerr
		}
		used = st.DayCount(now)
		return nil
	}); err != nil {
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
		o.Live = live
		if lerr != nil && (!closed || !tmux.IsNoServer(lerr)) {
			o.Unread = true
		}
		l.SetStatus(o)
		sh := l.Items[0]

		isAsk := len(sh.Options) > 0 || sh.ClearOffer
		isHandOn := sh.HandOn != nil
		startable := true
		whyNot := ""
		if _, eerr := todo.BotStartEligibility(sh, o, now); eerr != nil {
			startable, whyNot = false, eerr.Error()
		} else if closed && lerr != nil && !tmux.IsNoServer(lerr) {
			startable, whyNot = false, fmt.Sprintf("sessions not read: %v", lerr)
		} else if !receiverReady {
			startable, whyNot = false, receiverErr
		} else if remaining <= 0 {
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
			Column:        sh.Column,
			Status:        sh.Status,
			StatusOn:      sh.StatusOn,
			On:            sh.On,
			Session:       sh.Session,
			Doing:         sh.Doing,
			Started:       sh.Started,
			StartLate:     sh.StartLate,
			WorkPhase:     computeWorkPhase(sh, boss, closed, o.Unread),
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
			Column:        sidebar.ColumnDone,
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
			Column:        sidebar.ColumnDone,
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

func recordMatchesCard(rec todo.BotStartRecord, uid, gen string) bool {
	if rec.UID != "" {
		return uid == rec.UID
	}
	if rec.CardGen != "" {
		return gen == rec.CardGen
	}
	return false
}

// readWorkPhase reports the current work phase of the exact card identified by rec (UID or CardGen).
// Never draws status from a replacement card sharing the same ID, and returns "unknown" whenever
// identity cannot be verified or the list/sessions cannot be read.
func readWorkPhase(c *tmux.Client, rec todo.BotStartRecord, now time.Time) string {
	s, _, _, closed, _, _, err := probeBotStartStoreAndReceiver(c, rec.Project, rec.Boss, rec.Socket)
	if err != nil {
		return "unknown"
	}
	l, err := s.Read(now)
	if err != nil {
		return "unknown"
	}
	if idx := slices.IndexFunc(l.Items, func(it todo.Shown) bool {
		return !it.Done && recordMatchesCard(rec, it.UID, it.Gen)
	}); idx >= 0 {
		l.Items = l.Items[idx : idx+1]
		live, lerr := liveSessions(c, io.Discard)
		if lerr != nil && (!closed || !tmux.IsNoServer(lerr)) {
			return "unknown"
		}
		o := todo.OwnerOf(live, rec.Boss, closed, todo.WorkerCounts(live))
		l.SetStatus(o)
		return computeWorkPhase(l.Items[0], rec.Boss, closed, o.Unread)
	}
	if slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.Done && recordMatchesCard(rec, it.UID, it.Gen) }) ||
		slices.ContainsFunc(l.Finished, func(fin todo.Finished) bool { return recordMatchesCard(rec, fin.UID, fin.Gen) }) {
		return "done"
	}
	return "unknown"
}

func classifyNotStarted(project, boss, socket string, id int, now time.Time, err error) (string, error) {
	if strings.Contains(err.Error(), "sessions not read") {
		return botErrNotStartable, err
	}
	// Check whether the item itself is done or absent before classifying as no_receiver so a closed boss
	// with no manager reports done/not_found accurately instead of a misleading tmux session error.
	if s, serr := todo.BotStore(project, socket); serr == nil {
		s = s.WithStrictBoss().WithStrictChecks()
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

// reconcileReplayBossDelivery ensures that if rec.Boss is now running and the original bot-started card is still open
// and waiting on rec.RequestID without rec.Boss having taken the note (e.g. crash after Handed in askStarts),
// the note is delivered to rec.Boss via DeliverOnce before replay reports success.
func reconcileReplayBossDelivery(c *tmux.Client, rec todo.BotStartRecord, now time.Time, warn io.Writer) error {
	pane, perr := control.BossPane(c, rec.Boss)
	if perr != nil {
		if isMissingBossSessionErr(perr) {
			return nil
		}
		return perr
	}
	taken, terr := inbox.Taken(rec.Socket, rec.Boss, rec.DeliveryID)
	if terr != nil {
		return terr
	}
	if taken {
		return nil
	}
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return err
	}
	if err := verifyBotStoreTarget(s, rec.Boss, rec.Socket); err != nil {
		return err
	}
	s = s.WithStrictBoss().WithStrictChecks()
	l, err := s.Read(now)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(l.Items, func(it todo.Shown) bool {
		return !it.Done && it.ID == rec.ID && recordMatchesCard(rec, it.UID, it.Gen) &&
			it.Started != nil && it.Started.Via == todo.ViaBot && it.Started.RequestID == rec.RequestID
	})
	if idx < 0 {
		return nil
	}
	card := l.Items[idx]
	if card.ContentHash() != rec.ContentHash || (rec.CardAdded != 0 && card.Added != rec.CardAdded) {
		return nil
	}
	sh, perr := placed(c, s, rec.Boss, rec.ID, false, now, warn)
	if perr != nil {
		return perr
	}
	if !botStartCardStillMatches(card, sh) {
		return nil
	}
	to, rerr := inbox.Recipient(c, rec.Boss)
	if rerr != nil {
		return fmt.Errorf("reconciling start to running %s: %w", rec.Boss, rerr)
	}
	note := inbox.Started(rec.Boss, sh, false)
	note.DeliveryID = rec.DeliveryID
	verify := func() (bool, error) {
		return s.VerifyBotStartCard(rec.ID, rec.UID, rec.CardGen, rec.ContentHash, rec.CardAdded, rec.RequestID, now)
	}
	f, _, derr := inbox.DeliverOnce(rec.Socket, rec.Boss, to.Box.Session(), rec.DeliveryID, func() (inbox.Fate, error) {
		return to.PlaceIf(c, control.RealClock, note, verify)
	})
	if errors.Is(derr, inbox.ErrSuperseded) {
		return nil
	}
	if !f.Queued {
		return fmt.Errorf("delivering start to running %s: %w", rec.Boss, derr)
	}
	if sh.Started.To == inbox.Manager {
		if _, herr := s.Handed(rec.ID, sh.Started.At, inbox.Manager, rec.Boss, now); herr != nil {
			return herr
		}
	}
	return nil
}

func collectExtraPendingNotices(st *todo.BotStartState, socket, skipRequestID string) []notify.BotStartNotice {
	var out []notify.BotStartNotice
	for _, pRec := range st.PendingNotices(socket) {
		if pRec.RequestID != skipRequestID {
			out = append(out, *botStartNoticeFromRecord(pRec))
		}
	}
	return out
}

func runBotTodoStart(cmd *cobra.Command, c *tmux.Client, project string, id int, by, contentHash, quote, requestID string) error {
	p, err := botStartGate(cmd, project, by)
	if err != nil {
		return err
	}
	boss := "boss-" + p.Name
	socket, err := tmuxSocket(c)
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	startStore, err := todo.OpenBotStarts()
	if err != nil {
		return botFailureCode(cmd, 1, "", err)
	}
	fp := todo.BotStartFingerprint(by, p.Name, id, contentHash, quote)
	deliveryID := "bot-start:" + requestID

	var resp botTodoStartOutput
	var notifyEv *notify.BotStartNotice
	var extraNotices []notify.BotStartNotice
	var outErr error

	lockErr := startStore.WithLock(func(st *todo.BotStartState) error {
		// Re-check policy under the state-wide lock.
		if _, gateCode, gateExit, gerr := checkBotStartPolicy(project, by); gerr != nil {
			outErr = botFailureCode(cmd, gateExit, gateCode, gerr)
			return nil
		}
		// Sample clock AFTER acquiring the state-wide lock.
		now, nerr := botTodoStartNow()
		if nerr != nil {
			outErr = botFailureCode(cmd, 1, "", nerr)
			return nil
		}

		if rec, exists := st.Get(requestID); exists {
			if rec.Fingerprint != fp || rec.Socket != socket {
				outErr = botFailureCode(cmd, 3, botErrRequestIDConflict, fmt.Errorf("--request-id %q was already used with different input", requestID))
				return nil
			}
			if rec.Delivery == todo.BotStartDeliverySuperseded {
				outErr = botFailureCode(cmd, 3, botErrRequestIDConflict, fmt.Errorf("--request-id %q was superseded and cannot be reused", requestID))
				return nil
			}
			if rec.Committed && (rec.Delivery == todo.BotStartDeliveryQueued || rec.Delivery == todo.BotStartDeliveryPending) {
				if rerr := reconcileReplayBossDelivery(c, rec, now, cmd.ErrOrStderr()); rerr != nil {
					t := true
					outErr = botFailureCodeCommitted(cmd, 1, "", &t, rerr)
					return nil
				}
				resp = botStartOutputFromRecord(rec, readWorkPhase(c, rec, now), true)
				if rec.NoticeState == "" || rec.NoticeState == todo.BotStartNoticePending {
					notifyEv = botStartNoticeFromRecord(rec)
				}
				extraNotices = collectExtraPendingNotices(st, socket, rec.RequestID)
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
				extraNotices = collectExtraPendingNotices(st, socket, rec.RequestID)
				return nil
			}
			if err := st.Delete(requestID); err != nil {
				outErr = botFailureCode(cmd, 1, "", err)
				return nil
			}
		}

		extraNotices = collectExtraPendingNotices(st, socket, "")

		var res startResult
		var pendingRec todo.BotStartRecord
		const maxDayRolloverRetries = 2
		for attempt := 0; attempt < maxDayRolloverRetries; attempt++ {
			if attempt > 0 {
				now, nerr = botTodoStartNow()
				if nerr != nil {
					outErr = botFailureCode(cmd, 1, "", nerr)
					return nil
				}
			}
			used := st.DayCount(now)
			if used >= todo.BotStartDailyLimit {
				outErr = botFailureCode(cmd, 3, botErrDailyLimit, fmt.Errorf("daily limit of %d bot starts reached (resets after midnight)", todo.BotStartDailyLimit))
				return nil
			}
			expectedDay := now.Format("2006-01-02")
			res, err = startItemWith(c, startOpts{
				Boss:        boss,
				ID:          id,
				ContentHash: contentHash,
				Bot: &todo.BotStartMeta{
					By:        by,
					Quote:     quote,
					RequestID: requestID,
				},
				DeliveryID:  deliveryID,
				Socket:      socket,
				Now:         now,
				NowFunc:     botTodoStartNow,
				ExpectedDay: expectedDay,
				Revalidate: func(_ time.Time) error {
					_, gateCode, _, gerr := checkBotStartPolicy(project, by)
					if gerr != nil {
						if gateCode != "" {
							return todo.StartRefusal{Code: gateCode, Err: gerr}
						}
						return gerr
					}
					return nil
				},
				Warn: cmd.ErrOrStderr(),
				BeforeStart: func(sh todo.Shown, receiver string, bossClosed, mgrClosed bool, assignGen string) error {
					cardGen := cmp.Or(sh.Gen, assignGen)
					var prevAt int64
					var prevReq string
					if sh.Started != nil {
						prevAt = sh.Started.At
						prevReq = sh.Started.RequestID
					}
					pendingRec = todo.BotStartRecord{
						RequestID:            requestID,
						Fingerprint:          fp,
						Socket:               socket,
						Project:              p.Name,
						Boss:                 boss,
						ID:                   sh.ID,
						UID:                  sh.UID,
						CardGen:              cardGen,
						CardAdded:            sh.Added,
						PrevStartedAt:        prevAt,
						PrevStartedRequestID: prevReq,
						Title:                sh.Text,
						ContentHash:          contentHash,
						Origin:               sh.Origin,
						By:                   by,
						Quote:                quote,
						StartedAt:            now.Unix(),
						Receiver:             receiver,
						BossClosed:           bossClosed,
						DeliveryID:           deliveryID,
						Delivery:             todo.BotStartDeliveryPendingCommit,
						Committed:            false,
						NoticeState:          todo.BotStartNoticePending,
					}
					return st.Put(pendingRec)
				},
				OnStartRefused: func() {
					_ = st.Delete(requestID)
				},
				OnReceiverChange: func(receiver string, bossClosed bool) error {
					pendingRec.Receiver = receiver
					pendingRec.BossClosed = bossClosed
					pendingRec.Committed = true
					return st.Put(pendingRec)
				},
			})
			if errors.Is(err, todo.ErrDayRolledOver) && attempt+1 < maxDayRolloverRetries {
				continue
			}
			break
		}
		if err != nil {
			var sr todo.StartRefusal
			if errors.As(err, &sr) {
				outErr = botFailureCode(cmd, 3, sr.Code, sr.Err)
				return nil
			}
			var de startDeliveryError
			if errors.As(err, &de) {
				if de.Unstarted {
					if derr := st.Delete(requestID); derr != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: cleaning rolled-back request record failed: %v\n", derr)
					}
					f := false
					outErr = botFailureCodeCommitted(cmd, 1, "", &f, de.Err)
					return nil
				}
				// Unstart failed: keep failed+committed so retry with the same --request-id resumes DeliverOnce.
				pendingRec.Delivery = todo.BotStartDeliveryFailed
				pendingRec.Committed = true
				if perr := st.Put(pendingRec); perr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: saving failed request record failed: %v\n", perr)
				}
				outErr = botFailureCodeCommitted(cmd, 1, "", nil, de.Err)
				return nil
			}
			_ = st.Delete(requestID)
			if errors.As(err, new(notStarted)) {
				code, msgErr := classifyNotStarted(p.Name, boss, socket, id, now, err)
				outErr = botFailureCode(cmd, 3, code, msgErr)
				return nil
			}
			outErr = botFailureCode(cmd, 1, "", err)
			return nil
		}

		commitNow := time.Unix(res.Item.Started.At, 0).In(now.Location())
		rec := todo.BotStartRecord{
			RequestID:            requestID,
			Fingerprint:          fp,
			Socket:               socket,
			Project:              p.Name,
			Boss:                 boss,
			ID:                   res.Item.ID,
			UID:                  res.Item.UID,
			CardGen:              res.Item.Gen,
			CardAdded:            res.Item.Added,
			PrevStartedAt:        pendingRec.PrevStartedAt,
			PrevStartedRequestID: pendingRec.PrevStartedRequestID,
			Title:                res.Item.Text,
			ContentHash:          contentHash,
			Origin:               res.Item.Origin,
			By:                   by,
			Quote:                quote,
			StartedAt:            res.Item.Started.At,
			Receiver:             res.Receiver,
			BossClosed:           res.BossClosed,
			DeliveryID:           deliveryID,
			Delivery:             res.Delivery,
			Committed:            true,
			NoticeState:          todo.BotStartNoticePending,
		}
		if herr := st.AppendHistory(newBotStartHistoryEntry(rec)); herr != nil {
			rec.Delivery = todo.BotStartDeliveryFailed
			_ = st.Put(rec)
			t := true
			outErr = botFailureCodeCommitted(cmd, 1, "", &t, fmt.Errorf("recording bot start history: %w", herr))
			return nil
		}
		rec.TallyRecorded = true
		if terr := res.Store.RecordBotStarted(res.Item, commitNow); terr != nil {
			rec.TallyRecorded = false
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: tally write failed: %v\n", terr)
		}
		rec.DailyUsed = st.DayCount(commitNow)
		if perr := st.Put(rec); perr != nil {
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
		sent, nerr := deliverBotStartNotice(c, startStore, *notifyEv, cmd.ErrOrStderr())
		if nerr == nil {
			resp.Notified = sent
		}
	}
	for _, ev := range extraNotices {
		_, _ = deliverBotStartNotice(c, startStore, ev, cmd.ErrOrStderr())
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(resp)
}

// deliverBotStartNotice invokes botStartNotify and persists NoticeState ("sent" or "suppressed") only after
// submission returns without error. A failure leaves NoticeState="pending" for future retry.
func deliverBotStartNotice(c *tmux.Client, startStore todo.BotStartStore, ev notify.BotStartNotice, warn io.Writer) (bool, error) {
	sent, nerr := botStartNotify(c, ev)
	if nerr != nil {
		if warn != nil {
			fmt.Fprintf(warn, "⚠ dev bot todo start: notification failed: %v\n", nerr)
		}
		return false, nerr
	}
	state := todo.BotStartNoticeSuppressed
	if sent {
		state = todo.BotStartNoticeSent
	}
	if uerr := startStore.WithLock(func(st *todo.BotStartState) error {
		rec, ok := st.Get(ev.RequestID)
		if !ok {
			return nil
		}
		if rec.NoticeState == state {
			return nil
		}
		rec.NoticeState = state
		return st.Put(rec)
	}); uerr != nil && warn != nil {
		fmt.Fprintf(warn, "⚠ dev bot todo start: saving notification state failed: %v\n", uerr)
	}
	return sent, nil
}

type recoveryResult struct {
	resp     botTodoStartOutput
	notifyEv *notify.BotStartNotice
}

// recoverBotTodoStart resumes an interrupted pending_commit or failed bot start without ever starting twice
// or delivering modified/obsolete work. Returns handled=false ONLY when a crash happened after reserving
// pending_commit and before StartWith mutated the card, and the card is still at its exact pre-intent state.
func recoverBotTodoStart(cmd *cobra.Command, c *tmux.Client, st *todo.BotStartState, rec todo.BotStartRecord, socket string, now time.Time) (recoveryResult, bool, error) {
	// Crash Cut B: history row was already appended before final state save crashed.
	if hist, inHist := st.HistoryEntry(rec.RequestID); inHist {
		rec.StartedAt = hist.At
		rec.Receiver = hist.Receiver
		rec.BossClosed = hist.BossClosed
		rec.Delivery = hist.Delivery
		rec.Committed = true
		if rec.NoticeState == "" {
			rec.NoticeState = todo.BotStartNoticePending
		}
		listStore, serr := todo.BotStore(rec.Project, rec.Socket)
		if serr == nil && !rec.TallyRecorded {
			listStore = listStore.WithStrictBoss().WithStrictChecks()
			it := botStartTallyItem(rec)
			if terr := listStore.RecordBotStarted(it, time.Unix(rec.StartedAt, 0).In(now.Location())); terr == nil {
				rec.TallyRecorded = true
			}
		}
		rec.DailyUsed = st.DayCount(time.Unix(rec.StartedAt, 0).In(now.Location()))
		if perr := st.Put(rec); perr != nil {
			t := true
			return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", &t, perr)
		}
		if rerr := reconcileReplayBossDelivery(c, rec, now, cmd.ErrOrStderr()); rerr != nil {
			t := true
			return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", &t, rerr)
		}
		var notifyEv *notify.BotStartNotice
		if rec.NoticeState == "" || rec.NoticeState == todo.BotStartNoticePending {
			notifyEv = botStartNoticeFromRecord(rec)
		}
		return recoveryResult{
			resp:     botStartOutputFromRecord(rec, readWorkPhase(c, rec, now), true),
			notifyEv: notifyEv,
		}, true, nil
	}

	listStore, err := todo.BotStore(rec.Project, rec.Socket)
	if err != nil {
		return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, err)
	}
	listStore = listStore.WithStrictBoss().WithStrictChecks()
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

	bossTaken, berr := inbox.Taken(rec.Socket, rec.Boss, rec.DeliveryID)
	if berr != nil {
		return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, berr)
	}
	mgrTaken, merr := inbox.Taken(rec.Socket, inbox.Manager, rec.DeliveryID)
	if merr != nil {
		return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, merr)
	}
	taken := bossTaken || mgrTaken

	if !taken && !cardStarted {
		// Check whether this is a clean crash-after-intent before StartWith touched the card.
		if !rec.Committed && !st.HasNewerRecordForCard(rec.Socket, rec.Boss, rec.ID, rec.UID, rec.CardGen, rec.RequestID, rec.StartedAt) {
			if idx := slices.IndexFunc(l.Items, func(it todo.Shown) bool {
				return !it.Done && it.ID == rec.ID &&
					(rec.UID == "" || it.UID == rec.UID) &&
					(it.Gen == "" || rec.CardGen == "" || it.Gen == rec.CardGen)
			}); idx >= 0 {
				cand := l.Items[idx]
				samePrevStart := (cand.Started == nil && rec.PrevStartedAt == 0 && rec.PrevStartedRequestID == "") ||
					(cand.Started != nil && cand.Started.At == rec.PrevStartedAt && cand.Started.RequestID == rec.PrevStartedRequestID)
				if samePrevStart && cand.ContentHash() == rec.ContentHash && (rec.CardAdded == 0 || cand.Added == rec.CardAdded) {
					return recoveryResult{}, false, nil
				}
			}
		}
		// Superseded or changed: permanently retain as superseded so this old request can never start anything again.
		rec.Delivery = todo.BotStartDeliverySuperseded
		if perr := st.Put(rec); perr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: marking superseded record failed: %v\n", perr)
		}
		if slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.ID == rec.ID && it.Done && recordMatchesCard(rec, it.UID, it.Gen) }) ||
			slices.ContainsFunc(l.Finished, func(fin todo.Finished) bool { return fin.ID == rec.ID && recordMatchesCard(rec, fin.UID, fin.Gen) }) {
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrDone, fmt.Errorf("item %d is already done; undelivered start aborted", rec.ID))
		}
		openIdx := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == rec.ID && !it.Done })
		if openIdx < 0 {
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrNotFound, fmt.Errorf("no item %d on %s; undelivered start aborted", rec.ID, rec.Boss))
		}
		if open := l.Items[openIdx]; recordMatchesCard(rec, open.UID, open.Gen) && open.ContentHash() != rec.ContentHash {
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrContentChanged, fmt.Errorf("item %d content changed before delivery; undelivered start superseded", rec.ID))
		}
		return recoveryResult{}, false, botFailureCode(cmd, 3, botErrNotStartable, fmt.Errorf("item %d is no longer waiting on request %q; undelivered start superseded", rec.ID, rec.RequestID))
	}

	var delivery, receiver string
	var bossClosed bool
	startedAt := rec.StartedAt
	if cardStarted && shown.Started != nil {
		startedAt = shown.Started.At
		if shown.Gen != "" && rec.CardGen == "" {
			rec.CardGen = shown.Gen
		}
	}

	if taken {
		if bossTaken {
			receiver = rec.Boss
			bossClosed = false
			delivery = todo.BotStartDeliveryQueued
		} else {
			receiver = inbox.Manager
			bossClosed = rec.Boss != inbox.Manager
			if inPending, _ := inbox.HasPendingDelivery(rec.Socket, inbox.Manager, rec.DeliveryID); inPending {
				delivery = todo.BotStartDeliveryPending
			} else {
				delivery = todo.BotStartDeliveryQueued
			}
		}
	} else {
		// Card is open and marked started with rec.RequestID; note not yet delivered.
		// Verify card identity, content hash, Added, and bot provenance before constructing any note!
		if !recordMatchesCard(rec, shown.UID, shown.Gen) ||
			shown.Started.Via != todo.ViaBot || shown.Started.By != rec.By ||
			shown.ContentHash() != rec.ContentHash || (rec.CardAdded != 0 && shown.Added != rec.CardAdded) {
			rec.Delivery = todo.BotStartDeliverySuperseded
			_ = st.Put(rec)
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrContentChanged, fmt.Errorf("item %d content or identity changed before delivery; recovery refused", rec.ID))
		}
		s, to, closed, mgrClosed, rerr := startReceiverWith(c, rec.Boss, rec.Socket, now, true)
		if rerr != nil {
			rec.Committed = true
			rec.Delivery = todo.BotStartDeliveryFailed
			_ = st.Put(rec)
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
		shPlaced, perr := placed(c, s, rec.Boss, rec.ID, closed, now, cmd.ErrOrStderr())
		if perr != nil {
			return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, perr)
		}
		if !recordMatchesCard(rec, shPlaced.UID, shPlaced.Gen) ||
			shPlaced.Started == nil || shPlaced.Started.Via != todo.ViaBot ||
			shPlaced.Started.RequestID != rec.RequestID ||
			shPlaced.ContentHash() != rec.ContentHash || (rec.CardAdded != 0 && shPlaced.Added != rec.CardAdded) {
			rec.Delivery = todo.BotStartDeliverySuperseded
			_ = st.Put(rec)
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrContentChanged, fmt.Errorf("item %d changed during recovery; delivery refused", rec.ID))
		}
		shown = shPlaced
		// Persist the target receiver BEFORE DeliverOnce so a crash after delivery still records who received it.
		if rec.Receiver != newReceiver || rec.BossClosed != closed || !rec.Committed {
			rec.Receiver = newReceiver
			rec.BossClosed = closed
			rec.Committed = true
			if perr := st.Put(rec); perr != nil {
				return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, perr)
			}
		}
		verify := func() (bool, error) {
			return s.VerifyBotStartCard(rec.ID, rec.UID, rec.CardGen, rec.ContentHash, rec.CardAdded, rec.RequestID, now)
		}
		dres, derr := deliverBotStartWithRetry(c, s, rec.Boss, rec.Socket, rec.DeliveryID, rec.ID, shown.Started.At, shown, to, newReceiver, closed, mgrClosed, now, verify, func(nextRec string, nextClosed bool) error {
			rec.Receiver = nextRec
			rec.BossClosed = nextClosed
			return st.Put(rec)
		})
		if errors.Is(derr, inbox.ErrSuperseded) {
			rec.Delivery = todo.BotStartDeliverySuperseded
			_ = st.Put(rec)
			return recoveryResult{}, false, botFailureCode(cmd, 3, botErrContentChanged, fmt.Errorf("item %d changed before recovery delivery", rec.ID))
		}
		if !dres.queued {
			rec.Committed = true
			rec.Delivery = todo.BotStartDeliveryFailed
			_ = st.Put(rec)
			return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", nil, errors.Join(errors.New("delivery retry failed"), derr))
		}
		receiver = dres.receiver
		bossClosed = dres.bossClosed
		delivery = dres.delivery
	}

	commitNow := time.Unix(startedAt, 0).In(now.Location())
	rec.Receiver = receiver
	rec.BossClosed = bossClosed
	rec.Delivery = delivery
	rec.Committed = true
	rec.StartedAt = startedAt
	if rec.NoticeState == "" {
		rec.NoticeState = todo.BotStartNoticePending
	}
	if herr := st.AppendHistory(newBotStartHistoryEntry(rec)); herr != nil {
		rec.Delivery = todo.BotStartDeliveryFailed
		_ = st.Put(rec)
		t := true
		return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", &t, fmt.Errorf("recording bot start history: %w", herr))
	}
	if !rec.TallyRecorded {
		if terr := listStore.RecordBotStarted(botStartTallyItem(rec), commitNow); terr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: tally write failed: %v\n", terr)
		} else {
			rec.TallyRecorded = true
		}
	}
	rec.DailyUsed = st.DayCount(commitNow)
	if perr := st.Put(rec); perr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev bot todo start: saving recovered request record failed: %v\n", perr)
	}
	if mgrTaken && !bossTaken {
		if rerr := reconcileReplayBossDelivery(c, rec, now, cmd.ErrOrStderr()); rerr != nil {
			t := true
			return recoveryResult{}, false, botFailureCodeCommitted(cmd, 1, "", &t, rerr)
		}
	}

	var notifyEv *notify.BotStartNotice
	if rec.NoticeState == "" || rec.NoticeState == todo.BotStartNoticePending {
		notifyEv = botStartNoticeFromRecord(rec)
	}
	return recoveryResult{
		resp:     botStartOutputFromRecord(rec, readWorkPhase(c, rec, now), true),
		notifyEv: notifyEv,
	}, true, nil
}

func botStartTallyItem(rec todo.BotStartRecord) todo.Item {
	return todo.Item{
		ID:     rec.ID,
		UID:    rec.UID,
		Gen:    rec.CardGen,
		Text:   rec.Title,
		Origin: rec.Origin,
		Started: &todo.Started{
			At:          rec.StartedAt,
			To:          rec.Receiver,
			By:          rec.By,
			Via:         todo.ViaBot,
			Quote:       todo.TruncateRunes(rec.Quote, todo.MaxStartedQuoteRunes),
			RequestID:   rec.RequestID,
			ContentHash: rec.ContentHash,
			CardAdded:   rec.CardAdded,
		},
	}
}
