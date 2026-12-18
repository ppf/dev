package sidebar

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

// pollInterval is bash's POLL_INTERVAL: focus, size and sessions follow tmux within one tick, while a client views the
// sidebar's session; else it sleeps (SleepInterval).
const pollInterval = 120 * time.Millisecond

// paneRow is one row of the per-tick `list-panes -a` query: agent.Pane's fields, the session and
// global options every row resolves, and the geometry and focus the sidebar reads off its own pane.
type paneRow struct {
	Session  string `tmux:"session_name"`
	Window   int    `tmux:"window_index"`
	ID       string `tmux:"pane_id"`
	Path     string `tmux:"pane_current_path"`
	Title    string `tmux:"pane_title"`
	Command  string `tmux:"pane_current_command"`
	State    string `tmux:"@agent_state"`
	StateCmd string `tmux:"@agent_cmd"`
	Cost     string `tmux:"@agent_cost"`
	// Why a waiting agent waits: Claude's idle reminder is not a decision
	WaitingFor string `tmux:"@agent_waiting_for"`
	Question   string `tmux:"@agent_question"`
	Active     bool   `tmux:"pane_active"`
	Width      int    `tmux:"pane_width"`
	Height     int    `tmux:"pane_height"`
	Project    string `tmux:"@project"`
	Sidebar    string `tmux:"@sidebar_pane"`
	Selected   string `tmux:"@sidebar_selected_session"`
	// Session id and options: who started it (dev agent start from a coordinator)
	SessionID string `tmux:"session_id"`
	StartedBy string `tmux:"@dev_started_by"`
	Herd      string `tmux:"@dev_herd"`
	// For the shared width: own window's width and zoom, and the global @sidebar_width
	WindowWidth int    `tmux:"window_width"`
	WindowPanes int    `tmux:"window_panes"`
	Zoomed      bool   `tmux:"window_zoomed_flag"`
	StoredWidth string `tmux:"@sidebar_width"`
	CostOpt     string `tmux:"@dev_cost"`
	PR          string `tmux:"@dev_pr"`
	PRGen       string `tmux:"@dev_pr_gen"`
	WaitUntil   string `tmux:"@dev_wait_until"`
	WaitReason  string `tmux:"@dev_wait_reason"`
	ResumeAt    string `tmux:"@dev_resume_at"`
	Note        string `tmux:"@dev_boss_note"`
	// The key of its spent ledger, and the agent pane's conversation
	Socket       string `tmux:"socket_path"`
	Created      string `tmux:"session_created"`
	Conversation string `tmux:"@agent_session"`
	Transcript   string `tmux:"@agent_transcript"`
	InboxOff     string `tmux:"@dev_boss_inbox"` // inbox.OptOff, "off" when a boss hears nothing
	Outside      string `tmux:"@dev_started_outside"`
	Progress     string `tmux:"@dev_progress"` // progress.Opt: JSON self-reported progress
}

// agentPane returns the fields agent.Detect reads.
func (r paneRow) agentPane() agent.Pane {
	return agent.Pane{
		Session: r.Session, Window: r.Window, ID: r.ID, Path: r.Path,
		Title: r.Title, Command: r.Command, State: r.State, StateCmd: r.StateCmd, Cost: r.Cost,
	}
}

// snapshot is what one refresh saw.
type snapshot struct {
	sessions  []Session // display order (Order)
	current   string    // the sidebar's own session
	width     int       // own pane
	height    int
	focused   bool // own pane is its window's active pane
	viewed    bool // a client views own session
	clients   []Client
	groupsErr error // projects.toml's groups not read: the rows show ungrouped
}

// Model is the Bubble Tea sidebar.
type Model struct {
	c         *tmux.Client
	pane      string // this sidebar's pane id (TMUX_PANE)
	host      string // hostname: tmux's default pane title, so a generic title
	branches  *branchCache
	prs       *prCache
	snap      snapshot
	selected  string     // local copy of @sidebar_selected_session
	gen       int        // bumped by each local selection change, so a refresh already running can't undo it
	order     string     // @sidebar_session_order as this sidebar last wrote it
	widthSeen widthState // own width as of the last refresh
	err       error      // last refresh failure; nil once a refresh succeeds

	winWidth, winHeight int // Bubble Tea's window size: where an error shows before the first snapshot

	// TO DO: every boss's open list items (dev todo --all), read apart from the tick; nil funcs mean none
	needs       []NeedList
	needsErr    error
	needsLoad   func() ([]NeedList, error)
	needsAnswer func(boss string, id int, question, option string) (string, error)
	needsDone   func(boss string, id int, text string) (string, error)
	openItem    func(client, boss string, id int, text string) error // dev todo show
	openBoard   func(client string, bosses []string) error           // dev todo board
	boards      func() (BoardURLs, error)                            // the web boards' lookup; nil: none
	boardURLs   BoardURLs                                            // its last result
	boardsErr   error
	boardsRead  bool
	// The cursor is local: @sidebar_selected_session only names sessions. needKey keeps it on its row across reads.
	answering          bool   // an answer is running: a second key would send another
	ticked             string // the key of the row d ticked: it takes no second d until a read shows it gone
	answerErr          error  // the last answer's failure, kept on the bottom row until the next key: a flash can be missed
	needMode, needOpen bool
	needIdx            int
	needKey            string

	reload selfreload.Pane // a held Ready waits for idle; Busy counts the actions running off the update loop

	chain       Chain
	needsAsleep bool // the TO DO chain stopped while asleep: waking up reads at once
	listenWake  func() tea.Cmd
	armWake     func() error // ArmWake for this pane; nil in tests
	wakeErr     error
}

// tickMsg starts a refresh, unless a wake replaced it (see Chain).
type tickMsg struct{ seq int }

// wakeArmedMsg is ArmWake's outcome.
type wakeArmedMsg struct{ err error }

// refreshMsg is a finished refresh.
type refreshMsg struct {
	snap     snapshot
	selected string // after the selection sync
	read     string // @sidebar_selected_session as the refresh read it
	order    string // @sidebar_session_order after the refresh
	width    widthState
	gen      int // Model.gen when the refresh started
	err      error
}

// newModel returns the sidebar for pane, before its first refresh.
func newModel(c *tmux.Client, pane string, boards func() (BoardURLs, error)) Model {
	host, err := os.Hostname()
	if err != nil {
		// Only the hostname check in isGenericTitle is lost
		host = ""
	}
	return Model{c: c, pane: pane, host: host, branches: newBranchCache(), prs: newPRCache(c), needsLoad: loadNeeds, needsAnswer: AnswerNeed, needsDone: TickNeed(WhereSidebar), openItem: OpenItem, openBoard: OpenBoard, boards: boards,
		reload: selfreload.NewPane(selfreload.Version()), chain: NewChain(), listenWake: ListenWake,
		armWake: func() error { return ArmWake(c, pane) }}
}

// Init starts the first refresh at once, as bash refreshed before its first render.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.refresh(), m.readNeeds(true), m.readBoards(), m.reload.Init(), m.listen())
}

// asleep: no client views the sidebar's session (unknown before the first refresh: awake).
func (m Model) asleep() bool {
	return m.snap.current != "" && !m.snap.viewed
}

func (m Model) listen() tea.Cmd {
	if m.listenWake == nil {
		return nil
	}
	return m.listenWake()
}

// arm runs ArmWake off the update loop.
func (m Model) arm() tea.Cmd {
	if m.armWake == nil {
		return nil
	}
	arm := m.armWake
	return func() tea.Msg { return wakeArmedMsg{arm()} }
}

// refreshed schedules what follows a refresh: another at once for a wake during it, else the next tick (slower while
// asleep); going to sleep arms the hook again (each sleeping refresh after a failed arm), waking restarts the TO DO
// chain.
func (m Model) refreshed(wasAsleep bool) (Model, tea.Cmd) {
	again, seq := m.chain.Done()
	var cmds []tea.Cmd
	if again {
		cmds = append(cmds, m.refresh())
	} else {
		cmds = append(cmds, tick(seq, m.interval()))
	}
	if m.asleep() && (!wasAsleep || m.wakeErr != nil) {
		cmds = append(cmds, m.arm())
	}
	if !m.asleep() && m.needsAsleep {
		m.needsAsleep = false
		cmds = append(cmds, m.readNeeds(true))
	}
	return m, tea.Batch(cmds...)
}

func (m Model) interval() time.Duration {
	if m.asleep() {
		return SleepInterval
	}
	return pollInterval
}

// Update routes refreshes to the model and input to the actions.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	msg = selfreload.Done(msg)
	if cmd, ok := m.reload.Update(msg); ok {
		if quit := m.reload.Reload(m.idle()); quit != nil {
			return m, quit
		}
		return m, cmd
	}
	switch msg := msg.(type) {
	case tickMsg:
		if !m.chain.Due(msg.seq) {
			return m, nil
		}
		return m, m.refresh()
	case WakeMsg:
		if m.chain.Wake() {
			return m, tea.Batch(m.refresh(), m.listen())
		}
		return m, m.listen()
	case wakeArmedMsg:
		m.wakeErr = msg.err
		// A client switching here before the pane was marked got no signal: look once more
		if msg.err == nil && m.chain.Wake() {
			return m, m.refresh()
		}
		return m, nil
	case refreshMsg:
		wasAsleep := m.asleep()
		m = m.apply(msg)
		m.fixNeeds()
		if quit := m.reload.Reload(m.idle()); quit != nil {
			return m, quit
		}
		return m.refreshed(wasAsleep)
	case needsTickMsg:
		if m.asleep() {
			m.needsAsleep = true
			return m, nil
		}
		return m, m.readNeeds(true)
	case boardsTickMsg:
		return m, m.readBoards()
	case boardsMsg:
		m.boardURLs, m.boardsErr, m.boardsRead = msg.urls, msg.err, true
		return m, boardsTick()
	case needsMsg:
		// A failed read keeps the last lists: the section and SESSIONS stay, the bottom row says why
		m.needsErr = msg.err
		if msg.err == nil {
			m.needs = msg.lists
		}
		m.fixNeeds()
		if m.ticked != "" && !slices.ContainsFunc(m.needRows(), func(r NeedRow) bool { return r.key() == m.ticked }) {
			m.ticked = ""
		}
		if !msg.chain {
			return m, nil
		}
		return m, needsTick()
	case answeredMsg:
		m.answering, m.answerErr = false, msg.err
		if msg.err != nil {
			m.ticked = ""
			showMessage(m.c, msg.client, "❌ "+msg.err.Error())
		} else {
			showMessage(m.c, msg.client, "✅ "+msg.out)
		}
		m.needOpen = false
		return m, m.readNeeds(false)
	case tea.WindowSizeMsg:
		m.winWidth, m.winHeight = msg.Width, msg.Height
		return m, nil
	case tea.KeyMsg, tea.MouseMsg:
		// Quitting to reload: tea.Quit lands later, and an action started meanwhile would be cut off by the exec
		if m.reload.Quitting() {
			return m, nil
		}
		if k, ok := msg.(tea.KeyMsg); ok {
			return m.handleKey(k)
		}
		return m.handleMouse(msg.(tea.MouseMsg))
	}
	return m, nil
}

// tick schedules the next refresh.
func tick(seq int, d time.Duration) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg { return tickMsg{seq} })
}

// refresh queries tmux once (list-panes -a, list-clients), builds the snapshot, writes
// @sidebar_session_order when it changed and computes the selection sync (refresh_sessions); apply writes it.
func (m Model) refresh() tea.Cmd {
	return func() tea.Msg {
		fail := func(err error) tea.Msg { return refreshMsg{gen: m.gen, err: err} }
		rows, err := tmux.Query[paneRow](m.c, "list-panes", "-a")
		if err != nil {
			return fail(err)
		}
		clients, err := tmux.Query[Client](m.c, "list-clients")
		if err != nil {
			return fail(err)
		}
		snap, err := buildSnapshot(rows, clients, m.pane, m.host, m.branches.get, m.prs.get)
		if err != nil {
			return fail(err)
		}
		order := orderOption(snap.sessions)
		if order != m.order {
			if _, err := m.c.Run("set-option", "-gq", optOrder, order); err != nil {
				return fail(err)
			}
		}
		width, err := m.syncWidth(rows)
		if err != nil {
			return fail(err)
		}
		// A global option: every row carries the same value, and buildSnapshot found at least one row
		read := rows[0].Selected
		return refreshMsg{snap: snap, selected: syncSelection(read, snap), read: read, order: order, width: width, gen: m.gen}
	}
}

// apply takes a refresh's result, keeping a local selection made after the refresh started: a stale
// selection sync is neither applied nor written, so it can't overwrite a newer key press on the server.
func (m Model) apply(msg refreshMsg) Model {
	if msg.err != nil {
		// Keep the last snapshot; the view shows the error until a refresh succeeds
		m.err = msg.err
		return m
	}
	m.snap, m.order, m.widthSeen, m.err = msg.snap, msg.order, msg.width, nil
	if msg.gen != m.gen {
		return m
	}
	m.selected = msg.selected
	if msg.selected != msg.read {
		if err := setSelected(m.c, msg.selected); err != nil {
			m.err = err
		}
	}
	return m
}

// buildSnapshot turns the query rows into sessions in display order, own pane geometry and focus.
// branch returns a path's branch and pr a branch's PR given the agent pane's prOption (the caches in
// production); pr is only asked while a client views this sidebar's session, as every session's sidebar
// would query every PR.
func buildSnapshot(rows []paneRow, clients []Client, pane, host string, branch func(path string) string, pr func(pane, stored, gen, path, branch string) PR) (snapshot, error) {
	s := snapshot{clients: clients}
	own := false
	var names []string
	panes := map[string][]paneRow{}
	for _, r := range rows {
		if r.ID == pane {
			s.current, s.width, s.height, s.focused, own = r.Session, r.Width, r.Height, r.Active, true
		}
		if _, seen := panes[r.Session]; !seen {
			names = append(names, r.Session)
		}
		panes[r.Session] = append(panes[r.Session], r)
	}
	if !own {
		return snapshot{}, fmt.Errorf("sidebar: pane %s not listed", pane)
	}
	_, viewed := activeClient(clients, s.current)
	s.viewed = viewed
	sessions := make([]Session, 0, len(names))
	created, socket := map[string]string{}, ""
	for _, name := range names {
		rs := panes[name]
		sess, a, i, ok := liveSession(name, rs)
		created[rs[0].SessionID], socket = rs[0].Created, rs[0].Socket
		if ok {
			sess.Title = PaneTitle(a.Label, a.Pane.Title, name, host)
			sess.CostUSD, sess.HasCost = a.Cost, a.CostOK
			if a.CostOK && !CostHidden(rs[0].CostOpt) {
				sess.Cost = FormatCost(a.Cost)
			}
			sess.Conversation = rs[i].Conversation
			if sess.Deciding {
				sess.Question = rs[i].Question
			}
			sess.Branch = branch(a.Pane.Path)
			// Before Order moves a worker into its starter's group
			sess.Named = sess.Branch != "" && name == SessionName(sess.Group, sess.Branch)
			if viewed {
				sess.PR = pr(a.Pane.ID, rs[i].PR, rs[i].PRGen, a.Pane.Path, sess.Branch)
			}
		}
		sessions = append(sessions, sess)
	}
	MarkBossRuns(sessions)
	if err := LoadSpent(sessions, socket, created); err != nil {
		return snapshot{}, err
	}
	// A broken projects.toml shows on the bottom row; the rows go on, ungrouped, as LoadOrder has them
	groups, groupsErr := ProjectGroups()
	SetParents(sessions, groups)
	s.sessions, s.groupsErr = Order(sessions), groupsErr
	return s, nil
}

// liveSession is session name's own state from its panes' rows: who it is, and its agent's (a, the row of its pane
// at i; ok false for none) state, dialog, planned wait, resume and note.
func liveSession(name string, rs []paneRow) (sess Session, a agent.Agent, i int, ok bool) {
	// Session options: every row of the session carries the same @project and @sidebar_pane
	sess = Session{Name: name, Group: Group(name, rs[0].Project), ID: rs[0].SessionID, Boss: rs[0].Herd != "",
		StartedBy: rs[0].StartedBy, InboxOff: rs[0].InboxOff == "off", Outside: rs[0].Outside != ""}
	ps := make([]agent.Pane, len(rs))
	for j, r := range rs {
		ps[j] = r.agentPane()
	}
	if a, ok = agent.Detect(ps, rs[0].Sidebar); !ok {
		return sess, a, -1, false
	}
	i = slices.IndexFunc(rs, func(r paneRow) bool { return r.ID == a.Pane.ID })
	sess.Agent, sess.State = a.Label, a.State
	sess.Deciding = agent.Deciding(a.State, rs[i].WaitingFor)
	sess.Wait = wait.FromOptions(rs[i].WaitUntil, rs[i].WaitReason)
	sess.Progress = progress.Decode(rs[i].Progress)
	sess.Resume, sess.Note, sess.Transcript = rs[i].ResumeAt != "", rs[i].Note, rs[i].Transcript
	return sess, a, i, true
}

// Live is each session on c's server with its own state as the boards read it (liveSession), in list-panes order;
// none without a server or a session on it.
func Live(c *tmux.Client) ([]Session, error) {
	rows, err := tmux.Query[paneRow](c, "list-panes", "-a")
	if tmux.IsNoServer(err) || tmux.IsNoSession(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	panes := map[string][]paneRow{}
	for _, r := range rows {
		if _, seen := panes[r.Session]; !seen {
			names = append(names, r.Session)
		}
		panes[r.Session] = append(panes[r.Session], r)
	}
	out := make([]Session, len(names))
	for i, name := range names {
		out[i], _, _, _ = liveSession(name, panes[name])
	}
	MarkBossRuns(out)
	return out, nil
}

// syncSelection is the selection after a refresh, given @sidebar_selected_session as read
// (refresh_sessions' auto-sync, then sync_selected_index).
func syncSelection(selected string, s snapshot) string {
	// Only the sidebar of the session the client is viewing adopts it, so background sidebars
	// don't overwrite a switch
	if c, ok := activeClient(s.clients, ""); ok && !s.focused && c.Session == s.current {
		return s.current
	}
	if selected == "" {
		selected = s.current
	}
	listed := func(name string) bool {
		return slices.ContainsFunc(s.sessions, func(x Session) bool { return x.Name == name })
	}
	switch {
	case listed(selected):
		return selected
	case listed(s.current):
		return s.current
	case len(s.sessions) > 0:
		return s.sessions[0].Name
	}
	return ""
}

// orderOption is the @sidebar_session_order value for sessions: each name followed by a newline.
func orderOption(sessions []Session) string {
	var b strings.Builder
	for _, s := range sessions {
		b.WriteString(s.Name + "\n")
	}
	return b.String()
}

// setSelection selects name here and in @sidebar_selected_session, ahead of any refresh in flight.
func (m *Model) setSelection(name string) error {
	m.selected = name
	m.gen++
	return setSelected(m.c, name)
}

// client is the tty of the client the sidebar acts on: the most recently active one viewing its
// session; "" lets tmux pick.
func (m Model) client() string {
	c, _ := activeClient(m.snap.clients, m.snap.current)
	return c.TTY
}

// syncWidth keeps this sidebar at the shared width (see syncWidth in width.go), from its row of the tick.
func (m Model) syncWidth(rows []paneRow) (widthState, error) {
	for _, r := range rows {
		if r.ID != m.pane {
			continue
		}
		next, resizeTo, store := syncWidth(m.widthSeen, r.Width, r.WindowWidth, r.WindowPanes, storedWidth(r.StoredWidth), r.Zoomed)
		if store > 0 {
			if _, err := m.c.Run("set-option", "-g", optWidth, strconv.Itoa(store)); err != nil {
				return m.widthSeen, err
			}
		}
		if resizeTo > 0 {
			if _, err := m.c.Run("resize-pane", "-t", m.pane, "-x", strconv.Itoa(resizeTo)); err != nil {
				return m.widthSeen, err
			}
		}
		return next, nil
	}
	return m.widthSeen, nil
}
