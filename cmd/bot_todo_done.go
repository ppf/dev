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

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// botDesktopStates are the desktop app sessions' states by id (desktop.States); a test swaps it.
var botDesktopStates = func(ids []string) (map[string]desktop.State, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return desktop.States(desktop.DefaultPaths(home, os.Getenv("CLAUDE_CONFIG_DIR")), ids)
}

// botDoneAgent is --by, validated, when OpenBot runs it and projects.toml's bot_todo_done_agents names it; else the
// botFailure written.
func botDoneAgent(cmd *cobra.Command, rawBy string) (string, error) {
	if !agent.InOpenBot() {
		return "", botFailure(cmd, 3, fmt.Errorf("dev %s requires OPENBOT_AGENT_PROCESS", strings.TrimPrefix(cmd.CommandPath(), "dev ")))
	}
	by, err := validateBotBy(rawBy)
	if err != nil {
		return "", botFailure(cmd, 2, err)
	}
	path, err := config.DefaultPath()
	if err != nil {
		return "", botFailure(cmd, 1, err)
	}
	agents, err := config.BotTodoDoneAgents(path)
	if err != nil {
		return "", botFailure(cmd, 1, err)
	}
	if !slices.ContainsFunc(agents, func(a string) bool { return strings.TrimSpace(a) == by }) {
		return "", botFailure(cmd, 3, fmt.Errorf("agent %q is not in bot_todo_done_agents in projects.toml", by))
	}
	return by, nil
}

func newBotTodoDoneCmd() *cobra.Command {
	var rawBy, list, text, rawReason string
	cmd := &cobra.Command{
		Use:   "done <n> --list <boss-project|local_id> --by <agent> --text <title> --reason <why>",
		Short: "Close one open item no longer needed on a boss's list, live or closed, or a desktop app session's",
		Long: `Close open item n of list --list (boss-<project>, live or closed, or a desktop app session's local_… id) for
bot --by, named in projects.toml's top-level bot_todo_done_agents, unless the project sets bot_todo_done = false.
One item a call, only while it reads --text exactly; --reason (5–300 characters) is kept on it with who closed it.
Refused: the manager's list, a list with no file, a question with options, an item in progress (started, someone
doing it, its PR open, its worker running or not known to be stopped). Its boss isn't told; the user can reopen it
within a day.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			by, err := botDoneAgent(cmd, rawBy)
			if err != nil {
				return err
			}
			id, err := strconv.Atoi(args[0])
			if err != nil || id < 1 {
				return botFailure(cmd, 2, fmt.Errorf("item number %q: want a positive number", args[0]))
			}
			if text == "" {
				return botFailure(cmd, 2, errors.New("--text <the item's title> is required"))
			}
			reason, err := todo.CheckBotReason(rawReason)
			if err != nil {
				return botFailure(cmd, 2, err)
			}
			return runBotTodoDone(cmd, todoTmux(), list, id, text, by, reason)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_todo_done_agents (required)")
	cmd.Flags().StringVar(&list, "list", "", "the list: boss-<project> or a desktop app session's local_… id (required)")
	cmd.Flags().StringVar(&text, "text", "", "the item's title as read: refused when it reads otherwise (required)")
	cmd.Flags().StringVar(&rawReason, "reason", "", "why it is no longer needed, 5–300 characters (required)")
	return cmd
}

// botTarget is a list a bot closes an item on: its store, kind (todo.KindTmux, todo.KindDesktop) and project ("" unknown).
type botTarget struct {
	store   todo.Store
	kind    string
	project string
}

// botListTarget is list as a bot names it: boss-<project> on this server, live or closed, or a desktop app session's
// local_… id; only one with a file.
func botListTarget(cmd *cobra.Command, socket, list string) (botTarget, error) {
	list = strings.TrimSpace(list)
	var t botTarget
	var err error
	switch {
	case list == "":
		return t, botFailure(cmd, 2, errors.New("--list <boss-project|local_id> is required"))
	case strings.EqualFold(list, sidebar.Manager):
		return t, botFailure(cmd, 3, errors.New("the manager's list is not open to bot todo done"))
	case strings.HasPrefix(list, "boss-") && len(list) > len("boss-"):
		t.kind, t.project = todo.KindTmux, strings.TrimPrefix(list, "boss-")
		t.store, err = todo.BotStore(t.project, socket)
	case strings.HasPrefix(list, "local_") && len(list) > len("local_"):
		t.kind = todo.KindDesktop
		t.store, err = todo.Desktop(list)
	default:
		return t, botFailure(cmd, 2, fmt.Errorf("--list %q: want boss-<project> or a desktop app session's local_… id", list))
	}
	if err != nil {
		return t, botFailure(cmd, 1, err)
	}
	ok, err := t.store.Exists()
	switch {
	case err != nil:
		return t, botFailure(cmd, 1, err)
	case !ok:
		return t, botFailure(cmd, 3, fmt.Errorf("no list %s", list))
	}
	if t.kind == todo.KindDesktop {
		if t.project, err = desktopProject(cmd, list); err != nil {
			return t, botFailure(cmd, 3, fmt.Errorf("%s's project not known: %w", list, err))
		}
	}
	return t, nil
}

// desktopProject is the projects.toml project of desktop app session id's folder, "" for none or no record.
func desktopProject(cmd *cobra.Command, id string) (string, error) {
	states, err := botDesktopStates([]string{id})
	if err != nil {
		return "", err
	}
	dir := states[id].OriginCwd
	if dir == "" {
		return "", nil
	}
	find, err := projectFinder(cmd)
	if err != nil {
		return "", err
	}
	if p := find(dir); p != dir {
		return p, nil
	}
	return "", nil
}

// botLive is what a bot's close checks of running sessions: tmux session names on this server (Err: not read), and
// desktop app sessions' states.
type botLive struct {
	names map[string]bool
	err   error
}

// readBotLive reads the tmux sessions on c's server; none without a server.
func readBotLive(c *tmux.Client) botLive {
	type session struct {
		Name string `tmux:"session_name"`
	}
	rows, err := tmux.Query[session](c, "list-sessions")
	if tmux.IsNoServer(err) {
		return botLive{names: map[string]bool{}}
	}
	l := botLive{names: map[string]bool{}, err: err}
	for _, r := range rows {
		l.names[r.Name] = true
	}
	return l
}

// block is why open item sh of a list of kind is no bot's to close: BotCloseBlock, else its worker may run (a tmux
// session by its session's or on's name, a desktop app session by its id), or that isn't known (fails closed).
func (l botLive) block(kind string, sh todo.Shown) error {
	if err := todo.BotCloseBlock(sh); err != nil {
		return err
	}
	var names []string
	if sh.Session != nil {
		names = append(names, sh.Session.Name, sh.Session.ID)
	}
	if sh.On != "" && !todo.OnBoss(sh.On, sh.Session) {
		names = append(names, sh.On)
	}
	if len(names) == 0 {
		return nil
	}
	if l.err != nil {
		return fmt.Errorf("item %d is on %s: sessions not read, so whether it runs isn't known: %w", sh.ID, names[0], l.err)
	}
	for _, n := range names {
		if n != "" && l.names[n] {
			return fmt.Errorf("item %d is in progress: %s runs", sh.ID, n)
		}
	}
	if kind != todo.KindDesktop || sh.Session == nil {
		return nil
	}
	states, err := botDesktopStates([]string{sh.Session.ID})
	switch {
	case err != nil:
		return fmt.Errorf("item %d is on %s: app sessions not read, so whether it runs isn't known: %w", sh.ID, sh.Session.Name, err)
	case states[sh.Session.ID].Running:
		return fmt.Errorf("item %d is in progress: %s runs", sh.ID, sh.Session.Name)
	}
	return nil
}

func runBotTodoDone(cmd *cobra.Command, c *tmux.Client, list string, id int, text, by, reason string) error {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	t, err := botListTarget(cmd, socket, list)
	if err != nil {
		return err
	}
	if t.project != "" {
		projects, err := todo.BotProjects()
		if err != nil {
			return botFailure(cmd, 1, err)
		}
		if p, ok := config.Find(projects, t.project); ok && p.BotTodoDoneOff() {
			return botFailure(cmd, 3, fmt.Errorf("bot_todo_done is off for project %q", p.Name))
		}
	}
	now := time.Now()
	l, err := t.store.Read(now)
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && !it.Done })
	if i < 0 {
		return botFailure(cmd, 3, fmt.Errorf("no open item %d on %s", id, list))
	}
	sh := l.Items[i]
	if sh.Text != text {
		return botFailure(cmd, 3, fmt.Errorf("item %d is %q now, not %q: look at the list again", id, sh.Text, text))
	}
	if err := readBotLive(c).block(t.kind, sh); err != nil {
		return botFailure(cmd, 3, err)
	}
	s := t.store.WithJournalActor("bot:"+by, todo.ViaBot)
	closedBy := todo.Origin{Kind: "bot", Name: by}
	if err := s.DoneBot(sh, text, closedBy, reason, now); err != nil {
		if errors.As(err, new(todo.Refused)) {
			return botFailure(cmd, 3, err)
		}
		return botFailure(cmd, 1, err)
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		ID        int          `json:"id"`
		List      string       `json:"list"`
		ClosedBy  *todo.Origin `json:"closed_by"`
		Reason    string       `json:"reason"`
		Committed bool         `json:"committed"`
	}{id, strings.TrimSpace(list), &closedBy, reason, true})
}

func newBotTodoListsCmd() *cobra.Command {
	var rawBy string
	cmd := &cobra.Command{
		Use:   "lists --by <agent>",
		Short: "List the open lists a bot may tidy, with their open items: bosses' live or closed, desktop app sessions'",
		Long: `Print one JSON object: lists, each with list (boss-<project> or local_…), kind (tmux or desktop), project ("" unknown),
state (running, closed, stopped or unknown), error (when not read) and items: each open item with id, text, on, session,
link, details, created, added, until (unix seconds), origin, closable and why_not (why dev bot todo done refuses it now).
Never the manager's list. --by must be in projects.toml's bot_todo_done_agents.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := botDoneAgent(cmd, rawBy); err != nil {
				return err
			}
			return runBotTodoLists(cmd, todoTmux())
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "bot agent name, in bot_todo_done_agents (required)")
	return cmd
}

type botListItem struct {
	ID       int           `json:"id"`
	Text     string        `json:"text"`
	On       string        `json:"on,omitempty"`
	Session  *todo.Session `json:"session,omitempty"`
	Link     string        `json:"link,omitempty"`
	Details  string        `json:"details,omitempty"`
	Created  int64         `json:"created"`
	Added    int64         `json:"added"`
	Until    int64         `json:"until,omitempty"`
	Origin   *todo.Origin  `json:"origin,omitempty"`
	Closable bool          `json:"closable"`
	WhyNot   string        `json:"why_not,omitempty"`
}

type botListRow struct {
	List    string        `json:"list"`
	Kind    string        `json:"kind"`
	Project string        `json:"project"`
	State   string        `json:"state"`
	Error   string        `json:"error,omitempty"`
	Items   []botListItem `json:"items"`
}

func runBotTodoLists(cmd *cobra.Command, c *tmux.Client) error {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	lists, err := todo.BotLists(socket)
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	live := readBotLive(c)
	var ids []string
	for _, bl := range lists {
		if bl.Kind == todo.KindDesktop {
			ids = append(ids, bl.Name)
		}
	}
	var states map[string]desktop.State
	var statesErr error
	if len(ids) > 0 {
		states, statesErr = botDesktopStates(ids)
	}
	find, err := projectFinder(cmd)
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	projects, err := todo.BotProjects()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	off := map[string]bool{}
	for _, p := range projects {
		off[p.Name] = p.BotTodoDoneOff()
	}
	now := time.Now()
	rows := []botListRow{}
	for _, bl := range lists {
		row := botListRow{List: bl.Name, Kind: bl.Kind, State: "unknown", Items: []botListItem{}}
		switch bl.Kind {
		case todo.KindTmux:
			row.Project = strings.TrimPrefix(bl.Name, "boss-")
			if live.err == nil {
				row.State = todo.StateClosed
				if live.names[bl.Name] {
					row.State = todo.StateRunning
				}
			}
		case todo.KindDesktop:
			if statesErr == nil {
				st := states[bl.Name]
				row.State = todo.StateStopped
				if st.Running {
					row.State = todo.StateRunning
				}
				if p := find(st.OriginCwd); st.OriginCwd != "" && p != st.OriginCwd {
					row.Project = p
				}
			}
		}
		l, err := bl.Store.Read(now)
		if err != nil {
			row.Error = err.Error()
			rows = append(rows, row)
			continue
		}
		for _, it := range l.Items {
			if it.Done {
				continue
			}
			item := botListItem{ID: it.ID, Text: it.Text, On: it.On, Session: it.Session, Link: it.Link, Details: it.Details,
				Created: cmp.Or(it.Created, it.Added), Added: it.Added, Until: it.Until, Origin: it.Origin, Closable: true}
			if off[row.Project] {
				item.Closable, item.WhyNot = false, fmt.Sprintf("bot_todo_done is off for project %q", row.Project)
			} else if err := live.block(bl.Kind, it); err != nil {
				item.Closable, item.WhyNot = false, err.Error()
			}
			row.Items = append(row.Items, item)
		}
		if len(row.Items) > 0 {
			rows = append(rows, row)
		}
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		Lists []botListRow `json:"lists"`
	}{rows})
}
