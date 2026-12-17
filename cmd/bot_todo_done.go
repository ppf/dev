package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/text/unicode/norm"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/herd"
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

// botProjects are projects.toml's projects, whose switches say what a bot may do; none without the file.
func botProjects() ([]config.Project, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	projects, err := config.Load(path, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return projects, err
}

// botTidier is --by, validated, and the projects, when a bot runs cmd and bot_todo_done is on for any project; else the
// botFailure written. Which project a list is in is the caller's to check (botListErr).
func botTidier(cmd *cobra.Command, rawBy string) (string, []config.Project, error) {
	if err := botCallerErr(cmd); err != nil {
		return "", nil, botFailure(cmd, 3, err)
	}
	by, err := todo.CheckBotBy(rawBy)
	if err != nil {
		return "", nil, botFailure(cmd, 2, err)
	}
	projects, err := botProjects()
	if err != nil {
		return "", nil, botFailure(cmd, 1, err)
	}
	off := fmt.Errorf("%s is off for every project in projects.toml", config.BotTodoDone)
	for _, p := range projects {
		if p.BotSwitchErr(config.BotTodoDone) == nil {
			return by, projects, nil
		}
		if old := p.OldBotKeyErr(config.BotTodoDone); old != nil {
			off = old
		}
	}
	return "", nil, botFailure(cmd, 3, off)
}

// errBotAbsent is a list in no project, or in one where no bot switch is on: its refusal answers as for what isn't
// there, so it names nothing a bot may not see.
var errBotAbsent = errors.New("in no project with a bot switch on")

// botListErr is why bot switch key is off for a list of project; nil when it is on, errBotAbsent (BotSwitchOn) when the
// bot is told nothing more.
func botListErr(projects []config.Project, project, key string) error {
	p, ok := config.Find(projects, project)
	if !ok || !p.BotSwitchOn() {
		return errBotAbsent
	}
	return p.BotSwitchErr(key)
}

func newBotTodoDoneCmd() *cobra.Command {
	var rawBy, list, text, rawReason string
	cmd := &cobra.Command{
		Use:   "done <n> --list <boss-project|local_id> --by <agent> --text <title> --reason <why>",
		Short: "Close one open item no longer needed on a boss's list, live or closed, or a desktop app session's",
		Long: `Close open item n of list --list (boss-<project>, live or closed, or a desktop app session's local_… id) for
a bot, signed --by, in a project with bot_todo_done = true in projects.toml (off by default). An app session's project is
its folder's; a list in no known project is refused.
One item a call, only while it reads --text exactly; --reason (5–300 characters) is kept on it with who closed it.
--list is the name as dev bot todo lists prints it, exactly. Refused: the manager's list, a list with no file, a
question with options, an item in progress (started, someone doing it, its GitHub PR open now or not looked up now, a
worker on it running: linked, named by --on or started with --item, or not known to be stopped). Its boss isn't told;
the user can reopen it within a day (dev todo reopen).
` + botCallerHelp,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			by, projects, err := botTidier(cmd, rawBy)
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
			return runBotTodoDone(cmd, todoTmux(), projects, list, id, text, by, reason)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "the bot's name, its signature (required)")
	cmd.Flags().StringVar(&list, "list", "", "the list: boss-<project> or a desktop app session's local_… id (required)")
	cmd.Flags().StringVar(&text, "text", "", "the item's title as read: refused when it reads otherwise (required)")
	cmd.Flags().StringVar(&rawReason, "reason", "", "why it is no longer needed, 5–300 characters (required)")
	return cmd
}

// botTarget is a list a bot closes an item on: its store, canonical name (as stored), kind (todo.KindTmux,
// todo.KindDesktop) and project ("" unknown).
type botTarget struct {
	store   todo.Store
	name    string
	kind    string
	project string
}

// botNamed is the list on this server named exactly name, as dev bot todo lists names it (todo.BotLists): a file under
// that name's own key, never one a case-insensitive volume or a name's cleaning finds for another spelling.
func botNamed(socket, name string) (todo.BotList, bool, error) {
	lists, err := todo.BotLists(socket)
	if err != nil {
		return todo.BotList{}, false, err
	}
	i := slices.IndexFunc(lists, func(bl todo.BotList) bool { return bl.Name == name })
	if i < 0 {
		return todo.BotList{}, false, nil
	}
	return lists[i], true, nil
}

// botListTarget is list as a bot names it: boss-<project> on this server, live or closed, or a desktop app session's
// local_… id; only one with a file, by its exact name, its project read from that name.
func botListTarget(cmd *cobra.Command, projects []config.Project, socket, list string) (botTarget, error) {
	list = strings.TrimSpace(list)
	switch {
	case list == "":
		return botTarget{}, botFailure(cmd, 2, errors.New("--list <boss-project|local_id> is required"))
	case strings.EqualFold(list, sidebar.Manager):
		return botTarget{}, botFailure(cmd, 3, errors.New("the manager's list is not open to bot todo done"))
	case !(strings.HasPrefix(list, "boss-") && len(list) > len("boss-")) && !(strings.HasPrefix(list, "local_") && len(list) > len("local_")):
		return botTarget{}, botFailure(cmd, 2, fmt.Errorf("--list %q: want boss-<project> or a desktop app session's local_… id", list))
	}
	bl, ok, err := botNamed(socket, list)
	switch {
	case err != nil:
		return botTarget{}, botFailure(cmd, 1, err)
	case !ok:
		return botTarget{}, botFailure(cmd, 3, fmt.Errorf("no list %s", list))
	}
	t := botTarget{store: bl.Store, name: bl.Name, kind: bl.Kind}
	if t.project, err = botListProject(projects, bl.Name); err != nil {
		return t, botFailure(cmd, 3, fmt.Errorf("%s's project not known: %w", list, err))
	}
	return t, nil
}

// errStatesUnread is app sessions' records not read; the reason may name other sessions, so a bot isn't told it.
var errStatesUnread = errors.New("app sessions not read")

// botListProject is the project of list among projects, "" unknown: from a boss's name, or an app session's folder
// (botFolders).
func botListProject(projects []config.Project, list string) (string, error) {
	if project, ok := strings.CutPrefix(list, "boss-"); ok {
		return project, nil
	}
	if !strings.HasPrefix(list, "local_") {
		return "", nil
	}
	states, err := botDesktopStates([]string{list})
	if err != nil {
		return "", errStatesUnread
	}
	return botFolders(projects)(states[list].OriginCwd), nil
}

// botFolders is the project of an app session's folder among projects, for a bot's rights: the deepest one it is in
// by real path, "" when that isn't certain (a relative or .. path, a link that doesn't resolve, a project in another
// letter case or Unicode form, or on the same folder; any folder when a project's path is relative, has .., or can't
// be read or resolved). A folder since deleted is placed by its deepest ancestor still there.
func botFolders(projects []config.Project) func(dir string) string {
	type root struct{ name, dir, loose string }
	var roots []root
	for _, p := range projects {
		dir, err := p.Dir()
		if err == nil {
			dir, err = realDir(dir)
		}
		if err != nil {
			return func(string) string { return "" }
		}
		roots = append(roots, root{p.Name, dir, looseDir(dir)})
	}
	return func(dir string) string {
		dir, err := realDir(dir)
		if err != nil {
			return ""
		}
		loose := looseDir(dir)
		in := func(dir, root string) bool {
			rest, ok := strings.CutPrefix(dir, root)
			return ok && (rest == "" || rest[0] == filepath.Separator || strings.HasSuffix(root, string(filepath.Separator)))
		}
		var best root
		sure := true
		for _, r := range roots {
			switch {
			case !in(loose, r.loose):
			case len(r.loose) > len(best.loose):
				best, sure = r, in(dir, r.dir)
			case len(r.loose) == len(best.loose):
				sure = false
			}
		}
		if !sure {
			return ""
		}
		return best.name
	}
}

// looseDir is dir as a file system that ignores letter case and Unicode form may take it.
func looseDir(dir string) string {
	return strings.ToLower(strings.ToUpper(norm.NFC.String(dir)))
}

// realDir is absolute dir with its links resolved; the part of it that is gone is kept as written, below its deepest
// ancestor still there. A relative or .. path, or a link on it that doesn't resolve, is an error.
func realDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) || slices.Contains(strings.Split(filepath.ToSlash(dir), "/"), "..") {
		return "", fmt.Errorf("folder %q is relative or has ..", dir)
	}
	dir = filepath.Clean(dir)
	for tail := ""; ; {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(real, tail), nil
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || parent == dir {
			return "", err
		}
		// Gone only if nothing is there: a link left behind doesn't resolve
		if _, lerr := os.Lstat(dir); !errors.Is(lerr, fs.ErrNotExist) {
			return "", cmp.Or(lerr, err)
		}
		dir, tail = parent, filepath.Join(filepath.Base(dir), tail)
	}
}

// botLive is what a bot's close checks of running sessions on this server (err: not read): their names, and the to do
// item each worker started with --item works on (herd.OptItem).
type botLive struct {
	names map[string]bool
	items []herd.ItemMark
	err   error
}

// readBotLive reads the tmux sessions on c's server; none without a server or tmux.
func readBotLive(c *tmux.Client) botLive {
	type session struct {
		Name string `tmux:"session_name"`
		Item string `tmux:"@dev_item"` // herd.OptItem
	}
	rows, err := tmux.Query[session](c, "list-sessions")
	if tmux.IsNoServer(err) || errors.Is(err, exec.ErrNotFound) {
		return botLive{names: map[string]bool{}}
	}
	l := botLive{names: map[string]bool{}, err: err}
	for _, r := range rows {
		l.names[r.Name] = true
		if m, ok := herd.ParseItemMark(r.Name, r.Item); ok {
			l.items = append(l.items, m)
		}
	}
	return l
}

// block is why open item sh of list (its kind) is no bot's to close: BotCloseBlock, else a worker started on it with
// --item for that list (or for no known list) runs, or one its session or on names runs (an unlinked on in any case,
// as the board matches it), or that isn't known (fails closed).
func (l botLive) block(kind, list string, sh todo.Shown) error {
	if err := todo.BotCloseBlock(sh); err != nil {
		return err
	}
	if l.err != nil {
		return fmt.Errorf("item %d: sessions not read, so whether a worker on it runs isn't known: %w", sh.ID, l.err)
	}
	for _, m := range l.items {
		if m.Item == sh.ID && (m.List == "" || strings.EqualFold(m.List, list)) {
			return fmt.Errorf("item %d is in progress: %s works on it (--item %d)", sh.ID, m.Session, sh.ID)
		}
	}
	var names []string
	if sh.Session != nil {
		names = append(names, sh.Session.Name, sh.Session.ID)
	}
	if sh.On != "" && !todo.OnBoss(sh.On, sh.Session) {
		names = append(names, sh.On)
	}
	for _, n := range names {
		n = strings.TrimSpace(n)
		for live := range l.names {
			if n != "" && strings.EqualFold(live, n) {
				return fmt.Errorf("item %d is in progress: %s runs", sh.ID, live)
			}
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

func runBotTodoDone(cmd *cobra.Command, c *tmux.Client, projects []config.Project, list string, id int, text, by, reason string) error {
	socket, err := tmuxEnvSocket()
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	t, err := botListTarget(cmd, projects, socket, list)
	if err != nil {
		return err
	}
	if err := botListErr(projects, t.project, config.BotTodoDone); errors.Is(err, errBotAbsent) {
		return botFailure(cmd, 3, fmt.Errorf("no list %s", t.name))
	} else if err != nil {
		return botFailure(cmd, 3, err)
	}
	now := time.Now()
	l, err := t.store.Read(now)
	if err != nil {
		return botFailure(cmd, 1, err)
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && !it.Done })
	if i < 0 {
		return botFailure(cmd, 3, fmt.Errorf("no open item %d on %s", id, t.name))
	}
	sh := l.Items[i]
	if sh.Text != text {
		return botFailure(cmd, 3, fmt.Errorf("item %d is %q now, not %q: look at the list again", id, sh.Text, text))
	}
	// Its PR's state now, not the last lookup's: a cached merged or closed one may have been reopened since
	var prState string
	if sh.GitHubPR() != 0 {
		p, err := viewPR(sh.Link)
		if err != nil {
			return botFailure(cmd, 1, fmt.Errorf("item %d: its PR's state not looked up, so whether it is open isn't known: %w", id, err))
		}
		prState = strings.ToLower(p.State)
	}
	s := t.store.WithJournalActor("bot:"+by, todo.ViaBot)
	closedBy := todo.Origin{Kind: "bot", Name: by}
	live := func(cur todo.Shown) error { return readBotLive(c).block(t.kind, t.name, cur) }
	if err := s.DoneBot(sh, todo.BotClose{Text: text, By: closedBy, Reason: reason, PRState: prState, Live: live}, now); err != nil {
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
	}{id, t.name, &closedBy, reason, true})
}

func newBotTodoListsCmd() *cobra.Command {
	var rawBy string
	cmd := &cobra.Command{
		Use:   "lists --by <agent>",
		Short: "List the open lists a bot may tidy, with their open items: bosses' live or closed, desktop app sessions'",
		Long: `Print one JSON object: lists, each with list (boss-<project> or local_…), kind (tmux or desktop), project,
state (running, closed, stopped or unknown), error (when not read) and items: each open item with id, text, on, session,
uid (when assigned), link, details, created, added, until (unix seconds), origin, closable and why_not (why dev bot todo done refuses it now).
Only lists of projects with bot_todo_done = true in projects.toml (off by default), never the manager's; error beside lists
says why app sessions' are left out, when those weren't read.
` + botCallerHelp,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return botFailure(cmd, 2, err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, projects, err := botTidier(cmd, rawBy)
			if err != nil {
				return err
			}
			return runBotTodoLists(cmd, todoTmux(), projects)
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return botFailure(cmd, 2, err)
	})
	cmd.Flags().StringVar(&rawBy, "by", "", "the bot's name, its signature (required)")
	return cmd
}

type botListItem struct {
	UID      string        `json:"uid,omitempty"`
	ID       int           `json:"id"`
	Text     string        `json:"text"`
	On       string        `json:"on,omitempty"`
	Session  *todo.Session `json:"session,omitempty"`
	Link     string        `json:"link,omitempty"`
	Details  string        `json:"details,omitempty"`
	Created  int64         `json:"created"`
	Added    int64         `json:"added"`
	Until    int64         `json:"until,omitempty"`
	Priority string        `json:"priority,omitempty"`
	StartAt  int64         `json:"start_at,omitempty"`
	Due      int64         `json:"due,omitempty"`
	Overdue  bool          `json:"overdue,omitempty"`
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

// listUnread is lists' note on a list of an enabled project not read, without its name.
const listUnread = "a list of a project with bot_todo_done on was not read"

func runBotTodoLists(cmd *cobra.Command, c *tmux.Client, projects []config.Project) error {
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
	find := botFolders(projects)
	var unread []string
	if statesErr != nil {
		unread = append(unread, "app sessions not read, so their lists are left out")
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
				row.Project = find(st.OriginCwd)
			}
		}
		if botListErr(projects, row.Project, config.BotTodoDone) != nil {
			// A list not read keeps its file's key for a name: an unsafe project name's is hashed
			if slices.ContainsFunc(projects, func(p config.Project) bool {
				return p.BotSwitchErr(config.BotTodoDone) == nil && todo.SessionKey(herd.SessionName(p.Name)) == bl.Name && herd.SessionName(p.Name) != bl.Name
			}) && !slices.Contains(unread, listUnread) {
				unread = append(unread, listUnread)
			}
			continue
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
			item := botListItem{UID: it.UID, ID: it.ID, Text: it.Text, On: it.On, Session: it.Session, Link: it.Link, Details: it.Details,
				Created: cmp.Or(it.Created, it.Added), Added: it.Added, Until: it.Until, Priority: it.Priority, StartAt: it.StartAt, Due: it.Due, Overdue: it.Overdue, Origin: it.Origin, Closable: true}
			if err := live.block(bl.Kind, bl.Name, it); err != nil {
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
		Error string       `json:"error,omitempty"`
	}{rows, strings.Join(unread, "; ")})
}
