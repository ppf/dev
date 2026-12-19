// Package sidebar is the session sidebar: a Bubble Tea list of tmux sessions running in its own pane
// (sidebar.sh), its keys and clicks (sidebar-action.sh), showing and hiding it per session
// (toggle-sidebar.sh), and dev goto.
package sidebar

import (
	"fmt"
	"os"
	"strings"

	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/spent"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

// Options shared with the bash scripts, which read and write the same ones while both coexist.
const (
	optSidebarPane = "@sidebar_pane"             // session: the sidebar's pane id
	optSelected    = "@sidebar_selected_session" // global: the highlighted session, shared by every sidebar
	optHidden      = "@sidebar_hidden"           // global: "1" while prefix+S has hidden every sidebar
	optOrder       = "@sidebar_session_order"    // global: session names in sidebar order, one per line
	optProject     = "@project"                  // session: the project key the sidebar groups by
)

// OptHerd marks a dev boss session ("1").
const OptHerd = "@dev_herd"

// OptBossPane holds a boss pane's role (RolePreviews for its board); OptNeedsFocus on its board asks it to focus
// TO DO, which the board does on its next refresh, clearing it.
const (
	OptBossPane   = "@dev_boss_pane"
	RolePreviews  = "previews"
	OptNeedsFocus = "@dev_needs_focus"
)

// OptMade marks a pane dev made beside a session's agent with what dev started in it: MadeShell for a shell, else the
// program's name. A pane without it isn't dev's own to close unasked (control.RestPanes).
const (
	OptMade   = "@dev_made"
	MadeShell = "shell"
)

// Starter is the @dev_started_by value dev agent start writes for a worker started from a session: a
// boss's name, which outlives its session id across a reopen and a tmux restart, else the session id ($N),
// which every reader still takes, as older versions wrote it for bosses too.
func Starter(id, name string, boss bool) string {
	if boss {
		return name
	}
	return id
}

// Names reports whether the @dev_started_by value v names the session id/name, a boss when boss.
func Names(v, id, name string, boss bool) bool {
	return v != "" && (v == id || boss && v == name)
}

// IsSessionID reports a @dev_started_by value that is a session id ($N) rather than a boss's name.
func IsSessionID(v string) bool {
	return strings.HasPrefix(v, "$")
}

// Session is one sidebar entry.
type Session struct {
	Name     string
	Group    string    // see Group, regrouped under its starter's root by Order
	Project  string    // Group before Order regroups it
	Parent   string    // Group's group in projects.toml (SetParents), "" for none
	Branch   string    // the agent pane's branch; "" without an agent pane
	Named    bool      // Name is SessionName(Group before Order regroups it, Branch), so the row leaves the branch out
	Agent    string    // "Claude", "Codex", "Agy", "OpenCode", or "" for no agent
	State    string    // trusted hook state (working, waiting, idle) or ""
	Deciding bool      // State is waiting on a permission prompt or question, not Claude's idle reminder
	Question string    // its dialog's @agent_question as recorded (JSON); "" when none
	Title    string    // the agent pane's cleaned title, "" when generic
	PR       PR        // Branch's pull request; none without a branch or while no client views this sidebar
	Cost     string    // the agent's estimated session cost, e.g. "$1.24"; "" when unknown or hidden (@dev_cost off)
	CostUSD  float64   // the cost in USD whatever @dev_cost says: the boss roll-up's total
	HasCost  bool      // CostUSD is known
	Wait     wait.Wait // its planned wait (dev agent wait-until); zero when none
	Resume   bool      // a rate limit stopped it and dev resumes it (@dev_resume_at)
	Note     string    // its latest boss inbox note (@dev_boss_note), "<kind>: <text>"

	ID        string // tmux session id ($N)
	Boss      bool   // a dev boss session (OptHerd)
	StartedBy string // @dev_started_by: see Starter
	BossRuns  bool   // the boss that started it has its agent running and its inbox on, no outside coordinator started it (MarkBossRuns)
	Outside   bool   // a coordinator outside tmux started it with --boss (@dev_started_outside)
	InboxOff  bool   // a boss whose inbox is off (@dev_boss_inbox): its workers' notes don't reach it
	Depth     int    // how deep Order nested it under the session that started it
	Root      string // the manager (its name) whose group the row is in, the manager's own row included; "" outside one

	Conversation string             // the agent pane's Claude conversation (@agent_session); "" when none
	Transcript   string             // the agent's transcript (@agent_transcript); "" when unknown
	Doing        string             // what it is doing now, as dev todo --json's now says it (set by dev todo, not Live)
	Progress     *progress.Progress // its self-reported progress (dev agent progress, @dev_progress); nil when none
	SpentUSD     float64            // what ended under it (its spent ledger), see Spend
	SpentErr     string             // why its ledger couldn't be read: its boss's total misses it
}

// LoadSpent sets each session's SpentUSD and SpentErr from its ledger on socket (spent.Read), created holding each
// session id's creation time.
func LoadSpent(sessions []Session, socket string, created map[string]string) error {
	ledgers, errs, err := spent.Read(socket, created)
	if err != nil {
		return err
	}
	for i, s := range sessions {
		if err := errs[s.ID]; err != nil {
			sessions[i].SpentErr = err.Error()
		}
	}
	Spend(sessions, ledgers)
	return nil
}

// Spend sets each session's SpentUSD from its ledger by session id, leaving out the conversations whose cost a pane
// in sessions shows again: Claude's --resume brings it back.
func Spend(sessions []Session, ledgers map[string]spent.Ledger) {
	live := map[string]bool{}
	for _, s := range sessions {
		if s.Conversation != "" && s.HasCost {
			live[s.Conversation] = true
		}
	}
	for i, s := range sessions {
		sessions[i].SpentUSD = ledgers[s.ID].Closed(live)
	}
}

// Client is an attached client as list-clients reports it.
type Client struct {
	TTY      string `tmux:"client_tty"`
	Session  string `tmux:"client_session"`
	Activity int    `tmux:"client_activity"`
}

// Origin is where a command came from: the session and pane bash's `display-message -p` resolved.
type Origin struct {
	Session string
	Pane    string
}

// frame is one rendered screen: at most height lines, where each session row starts and where its PR tags and board links are.
type frame struct {
	lines  []string
	rows   []rowStart // display order
	links  []link
	needs  []needHit // TO DO's rows, above the header
	header int       // the line of the SESSIONS header
}

// link is a clickable PR tag, or a web board (board): columns [from, to) of line.
type link struct {
	line, from, to int
	url            string
	board          bool
}

// rowStart is the line a session's name row is drawn on (bash's @sidebar_row_map entry).
type rowStart struct {
	line    int
	session string
}

// selfCommand returns a shell command line running this binary with args.
func selfCommand(args ...string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("sidebar: %w", err)
	}
	return tmux.ShellJoin(append([]string{exe}, args...)...), nil
}

// setSelected makes name the selected session of every sidebar; an empty name changes nothing.
func setSelected(c *tmux.Client, name string) error {
	if name == "" {
		return nil
	}
	_, err := c.Run("set-option", "-gq", optSelected, name)
	return err
}

// showMessage flashes msg on client's status line (tmux's current client when client is "").
func showMessage(c *tmux.Client, client, msg string) {
	args := []string{"display-message"}
	if client != "" {
		args = append(args, "-c", client)
	}
	// Like bash's `|| true`: a client that detached meanwhile has nowhere to show it.
	_, _ = c.Run(append(args, msg)...)
}

// firstContentPane returns the first pane of session's active window that isn't its sidebar ("" if none).
func firstContentPane(c *tmux.Client, session string) (string, error) {
	panes, err := tmux.Query[struct {
		ID      string `tmux:"pane_id"`
		Sidebar string `tmux:"@sidebar_pane"`
	}](c, "list-panes", "-t", tmux.SessionTarget(session))
	if err != nil {
		return "", err
	}
	for _, p := range panes {
		if p.ID != p.Sidebar {
			return p.ID, nil
		}
	}
	return "", nil
}

// activeClient returns the most recently active client viewing session (any session when session is "").
func activeClient(clients []Client, session string) (Client, bool) {
	var best Client
	found := false
	for _, c := range clients {
		if session != "" && c.Session != session {
			continue
		}
		// Strictly newer, so equal activity keeps list-clients order
		if !found || c.Activity > best.Activity {
			best, found = c, true
		}
	}
	return best, found
}
