package sidebar

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

func TestModelAgentPane(t *testing.T) {
	r := paneRow{Session: "app", Window: 1, ID: "%1", Path: "/r", Title: "t", Command: "claude", State: "idle", StateCmd: "claude", Cost: "0.5",
		Active: true, Width: 40, Height: 20, Project: "p", Sidebar: "%0", Selected: "app"}
	want := agent.Pane{Session: "app", Window: 1, ID: "%1", Path: "/r", Title: "t", Command: "claude", State: "idle", StateCmd: "claude", Cost: "0.5"}
	if got := r.agentPane(); got != want {
		t.Errorf("agentPane = %+v, want %+v", got, want)
	}
}

// modelRows is one server: app (claude, lazygit, nvim in window 2), app-2 (lazygit and nvim only),
// web (codex, grouped by @project), stale (claude exited, its state left behind), gen (generic title),
// side (an agent-looking sidebar) and w2 (agent only in window 2).
func modelRows() []paneRow {
	return []paneRow{
		{Session: "app", Window: 1, ID: "%0", Command: "dev", Sidebar: "%0", Active: true, Width: 40, Height: 30},
		{Session: "app", Window: 1, ID: "%1", Path: "/app", Title: "✳ Fix login", Command: "claude", State: "working", StateCmd: "claude", Cost: "1.5", Sidebar: "%0", PR: "stored", PRGen: "3"},
		{Session: "app", Window: 1, ID: "%2", Path: "/app", Command: "lazygit", Sidebar: "%0"},
		{Session: "app", Window: 2, ID: "%3", Path: "/app", Command: "nvim", Sidebar: "%0"},
		{Session: "app-2", Window: 1, ID: "%4", Path: "/app2", Command: "lazygit"},
		{Session: "app-2", Window: 1, ID: "%5", Path: "/app2", Command: "nvim"},
		{Session: "web", Window: 1, ID: "%6", Path: "/web", Title: "repo | task", Command: "codex", State: "idle", StateCmd: "claude", Cost: "4", Project: "zz"},
		{Session: "stale", Window: 1, ID: "%7", Path: "/stale", Title: "✳ Old", Command: "zsh", State: "waiting", StateCmd: "claude", Cost: "3"},
		{Session: "gen", Window: 1, ID: "%8", Path: "/gen", Title: "✳ gen", Command: "claude", State: "idle", StateCmd: "claude", WaitUntil: "1700000000", WaitReason: "CI reruns"},
		{Session: "side", Window: 1, ID: "%9", Path: "/side", Command: "claude", StateCmd: "claude", Sidebar: "%9"},
		{Session: "w2", Window: 2, ID: "%10", Path: "/w2", Command: "claude", StateCmd: "claude"},
	}
}

func TestModelBuildSnapshot(t *testing.T) {
	var branched []string
	branch := func(path string) string {
		branched = append(branched, path)
		return "br" + path
	}
	pr := func(pane, stored, gen, path, branch string) PR {
		if pane != "%1" || stored != "stored" || gen != "3" || path != "/app" || branch != "br/app" {
			return PR{}
		}
		return PR{Number: 7, State: "open", URL: "u"}
	}
	clients := []Client{{TTY: "/dev/a", Session: "app"}}
	s, err := buildSnapshot(modelRows(), clients, "%0", "host", branch, pr)
	if err != nil {
		t.Fatal(err)
	}
	want := []Session{
		{Name: "app", Group: "app", Project: "app", Branch: "br/app", Agent: "Claude", State: "working", Title: "Fix login", PR: PR{Number: 7, State: "open", URL: "u"}, Cost: "$1.50", CostUSD: 1.5, HasCost: true},
		{Name: "app-2", Group: "app", Project: "app"},
		{Name: "gen", Group: "gen", Project: "gen", Branch: "br/gen", Agent: "Claude", State: "idle", Wait: wait.Wait{Until: time.Unix(1700000000, 0), Reason: "CI reruns"}},
		{Name: "side", Group: "side", Project: "side"},
		{Name: "stale", Group: "stale", Project: "stale"},
		{Name: "w2", Group: "w2", Project: "w2"},
		{Name: "web", Group: "zz", Project: "zz", Branch: "br/web", Agent: "Codex", Title: "task on repo"},
	}
	if !slices.Equal(s.sessions, want) {
		t.Errorf("sessions =\n%+v\nwant\n%+v", s.sessions, want)
	}
	if want := []string{"/app", "/web", "/gen"}; !slices.Equal(branched, want) {
		t.Errorf("branch lookups = %q, want %q (agent panes only)", branched, want)
	}
	if s.current != "app" || s.width != 40 || s.height != 30 || !s.focused || !slices.Equal(s.clients, clients) {
		t.Errorf("own pane: %+v", s)
	}

	// No client views app: no PR lookups, as another session's sidebar is out of sight
	s, err = buildSnapshot(modelRows(), []Client{{TTY: "/dev/a", Session: "web"}}, "%0", "host", branch,
		func(string, string, string, string, string) PR {
			t.Error("PR looked up for an unviewed sidebar")
			return PR{}
		})
	if err != nil || s.sessions[0].PR != (PR{}) {
		t.Errorf("unviewed: %v, %+v", err, s.sessions[0])
	}

	if _, err := buildSnapshot(modelRows(), nil, "%99", "host", branch, pr); err == nil {
		t.Error("missing own pane: want an error")
	}
}

// A session named <project>-<branch> is Named by its own project, also once Order nests it under a
// starter of another group.
func TestModelBuildSnapshotNamed(t *testing.T) {
	agentRow := func(session, id, pane, project, startedBy string) paneRow {
		return paneRow{Session: session, SessionID: id, Window: 1, ID: pane, Path: "/" + session, Command: "claude", StateCmd: "claude",
			Project: project, StartedBy: startedBy}
	}
	rows := []paneRow{
		{Session: "lead", SessionID: "$1", Window: 1, ID: "%0", Command: "dev", Sidebar: "%0", Active: true, Width: 40, Height: 30, Project: "app"},
		agentRow("lead", "$1", "%1", "app", ""),
		agentRow("api-fix", "$2", "%2", "api", "$1"),
		agentRow("api-feat-x", "$3", "%3", "api", ""),
		agentRow("api-old", "$4", "%4", "api", ""),
		agentRow("web-main", "$5", "%5", "zz", ""),
	}
	branches := map[string]string{"/lead": "main", "/api-fix": "fix", "/api-feat-x": "feat/x", "/api-old": "new", "/web-main": "main"}
	s, err := buildSnapshot(rows, nil, "%0", "host", func(path string) string { return branches[path] },
		func(string, string, string, string, string) PR { return PR{} })
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range s.sessions {
		if x.Named {
			got = append(got, x.Group+"/"+x.Name)
		}
	}
	if want := []string{"api/api-feat-x", "app/api-fix"}; !slices.Equal(got, want) {
		t.Errorf("named = %q, want %q", got, want)
	}
}

func TestModelSyncSelection(t *testing.T) {
	sessions := []Session{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	viewing := func(session string) []Client { return []Client{{TTY: "/dev/x", Session: session, Activity: 1}} }
	for _, tt := range []struct {
		name     string
		selected string
		s        snapshot
		want     string
	}{
		{"unfocused, client viewing own session adopts it", "a",
			snapshot{sessions: sessions, current: "b", clients: viewing("b")}, "b"},
		{"focused keeps selection", "a",
			snapshot{sessions: sessions, current: "b", focused: true, clients: viewing("b")}, "a"},
		{"client elsewhere keeps selection", "a",
			snapshot{sessions: sessions, current: "b", clients: viewing("c")}, "a"},
		{"most recently active client decides", "a",
			snapshot{sessions: sessions, current: "b", clients: []Client{{Session: "b", Activity: 1}, {Session: "c", Activity: 2}}}, "a"},
		{"no client keeps selection", "a", snapshot{sessions: sessions, current: "b"}, "a"},
		{"empty takes current", "", snapshot{sessions: sessions, current: "b", focused: true}, "b"},
		{"vanished falls back to current", "gone", snapshot{sessions: sessions, current: "c", focused: true}, "c"},
		{"current unlisted falls back to first", "gone", snapshot{sessions: sessions, current: "x", focused: true}, "a"},
		{"no sessions", "gone", snapshot{current: "x", focused: true}, ""},
	} {
		if got := syncSelection(tt.selected, tt.s); got != tt.want {
			t.Errorf("%s: syncSelection(%q) = %q, want %q", tt.name, tt.selected, got, tt.want)
		}
	}
}

func TestModelOrderOption(t *testing.T) {
	if got := orderOption(nil); got != "" {
		t.Errorf("no sessions: %q", got)
	}
	if got := orderOption([]Session{{Name: "a"}, {Name: "b"}}); got != "a\nb\n" {
		t.Errorf("orderOption = %q", got)
	}
}

// modelFakeServer answers the refresh queries: sessions app (own pane %0) and web, @sidebar_selected_session
// as selected, one client viewing app; listErr fails list-panes.
type modelFakeServer struct {
	selected string
	focused  bool
	listErr  error
	calls    [][]string
}

func (f *modelFakeServer) client() *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		f.calls = append(f.calls, args)
		switch args[0] {
		case "list-panes":
			if f.listErr != nil {
				return "", f.listErr
			}
			active := "0"
			if f.focused {
				active = "1"
			}
			return modelPaneLine("app", "%0", active, "%0", f.selected) + modelPaneLine("web", "%1", "1", "", f.selected), nil
		case "list-clients":
			return tmux.FormatRow("/dev/ttys001", "app", "5"), nil
		}
		return "", nil
	})
}

func modelPaneLine(session, id, active, sidebar, selected string) string {
	return tmux.FormatRow(session, "1", id, "/", "", "zsh", "", "", "", "", "", active, "40", "30", "", sidebar, selected, "$"+session, "", "", "120", "3", "0", "40", "", "", "", "", "", "", "", "", "", "", "", "", "", "")
}

func modelTestModel(c *tmux.Client) Model {
	return Model{c: c, pane: "%0", host: "host",
		branches: &branchCache{git: (&modelFakeGit{}).run, now: time.Now, entries: map[string]branchEntry{}},
		prs:      &prCache{gh: (&prFakeGH{}).run, branch: prOnBranch(""), store: newPRFakeStore().store, now: time.Now, sem: make(chan struct{}, prLookups), entries: map[prKey]prEntry{}}}
}

func TestModelRefresh(t *testing.T) {
	f := &modelFakeServer{focused: true}
	m := modelTestModel(f.client())
	msg := m.refresh()().(refreshMsg)
	if msg.err != nil {
		t.Fatal(msg.err)
	}
	want := [][]string{
		{"list-panes", "-a", "-F", "#{session_name}\x1f#{window_index}\x1f#{pane_id}\x1f#{pane_current_path}\x1f#{pane_title}\x1f" +
			"#{pane_current_command}\x1f#{@agent_state}\x1f#{@agent_cmd}\x1f#{@agent_cost}\x1f#{@agent_waiting_for}\x1f#{@agent_question}\x1f#{pane_active}\x1f#{pane_width}\x1f#{pane_height}\x1f" +
			"#{@project}\x1f#{@sidebar_pane}\x1f#{@sidebar_selected_session}\x1f#{session_id}\x1f#{@dev_started_by}\x1f#{@dev_herd}\x1f#{window_width}\x1f#{window_panes}\x1f#{window_zoomed_flag}\x1f#{@sidebar_width}\x1f#{@dev_cost}\x1f#{@dev_pr}\x1f#{@dev_pr_gen}\x1f#{@dev_wait_until}\x1f#{@dev_wait_reason}\x1f#{@dev_resume_at}\x1f#{@dev_boss_note}\x1f#{socket_path}\x1f#{session_created}\x1f#{@agent_session}\x1f#{@agent_transcript}\x1f#{@dev_boss_inbox}\x1f#{@dev_started_outside}\x1f#{@dev_progress}\x1f"},
		{"list-clients", "-F", "#{client_tty}\x1f#{client_session}\x1f#{client_activity}\x1f"},
		{"set-option", "-gq", "@sidebar_session_order", "app\nweb\n"},
	}
	if !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Errorf("first refresh calls =\n%q\nwant\n%q", f.calls, want)
	}
	if msg.selected != "app" || msg.read != "" || msg.order != "app\nweb\n" || msg.snap.current != "app" || len(msg.snap.sessions) != 2 {
		t.Errorf("msg = %+v", msg)
	}

	// apply writes the synced selection
	f.calls = nil
	m = m.apply(msg)
	if want := []string{"set-option", "-gq", "@sidebar_selected_session", "app"}; len(f.calls) != 1 || !slices.Equal(f.calls[0], want) {
		t.Errorf("apply calls = %q", f.calls)
	}

	// Nothing changed: only the two queries
	f.selected, f.calls = "app", nil
	if msg := m.refresh()().(refreshMsg); msg.err != nil || len(f.calls) != 2 {
		t.Errorf("unchanged refresh: err %v, calls %q", msg.err, f.calls)
	}

	// Another sidebar selected web: kept while focused, replaced by the viewed session once not
	f.selected, f.calls = "web", nil
	if msg := m.refresh()().(refreshMsg); msg.selected != "web" || len(f.calls) != 2 {
		t.Errorf("focused: selected %q, calls %q", msg.selected, f.calls)
	}
	f.focused, f.calls = false, nil
	msg = m.refresh()().(refreshMsg)
	if msg.selected != "app" || msg.read != "web" || len(f.calls) != 2 {
		t.Errorf("unfocused: selected %q, calls %q", msg.selected, f.calls)
	}

	f.listErr = errors.New("boom")
	if msg := m.refresh()().(refreshMsg); msg.err == nil {
		t.Error("list-panes failure: want an error")
	}
}

func TestModelApply(t *testing.T) {
	old := snapshot{current: "app", sessions: []Session{{Name: "app"}}}
	c, calls := recorder(nil)
	m := Model{c: c, snap: old, selected: "app", order: "app\n"}
	if err := m.setSelection("web"); err != nil {
		t.Fatal(err)
	}
	*calls = nil

	// A refresh started before the key: its snapshot lands, its selection sync is neither applied nor written
	next := snapshot{current: "app", sessions: []Session{{Name: "app"}, {Name: "web"}}}
	got := m.apply(refreshMsg{snap: next, selected: "app", read: "other", order: "app\nweb\n", gen: 0})
	if got.selected != "web" || len(got.snap.sessions) != 2 || got.order != "app\nweb\n" || len(*calls) != 0 {
		t.Errorf("stale gen: %+v, calls %q", got, *calls)
	}
	got = got.apply(refreshMsg{snap: next, selected: "app", read: "other", order: "app\nweb\n", gen: m.gen})
	if want := []string{"set-option", "-gq", "@sidebar_selected_session", "app"}; got.selected != "app" || len(*calls) != 1 || !slices.Equal((*calls)[0], want) {
		t.Errorf("current gen: selected %q, calls %q", got.selected, *calls)
	}

	boom := errors.New("boom")
	failed := got.apply(refreshMsg{err: boom, gen: m.gen})
	if failed.err != boom || failed.selected != "app" || len(failed.snap.sessions) != 2 || failed.order != "app\nweb\n" {
		t.Errorf("failed refresh: %+v", failed)
	}
	if ok := failed.apply(refreshMsg{snap: next, selected: "app", order: "app\nweb\n", gen: m.gen}); ok.err != nil {
		t.Errorf("success after failure kept err %v", ok.err)
	}
}

func TestModelSetSelection(t *testing.T) {
	c, calls := recorder(nil)
	m := Model{c: c, selected: "a", gen: 3}
	if err := m.setSelection("b"); err != nil {
		t.Fatal(err)
	}
	if m.selected != "b" || m.gen != 4 {
		t.Errorf("selected %q gen %d", m.selected, m.gen)
	}
	if want := []string{"set-option", "-gq", "@sidebar_selected_session", "b"}; len(*calls) != 1 || !slices.Equal((*calls)[0], want) {
		t.Errorf("calls = %q", *calls)
	}
}

func TestModelClient(t *testing.T) {
	m := Model{snap: snapshot{current: "app", clients: []Client{
		{TTY: "/dev/a", Session: "app", Activity: 1},
		{TTY: "/dev/b", Session: "web", Activity: 9},
		{TTY: "/dev/c", Session: "app", Activity: 2},
	}}}
	if got := m.client(); got != "/dev/c" {
		t.Errorf("client = %q, want /dev/c", got)
	}
	m.snap.current = "none"
	if got := m.client(); got != "" {
		t.Errorf("no client viewing: %q", got)
	}
}

func TestModelBuildSnapshotCostOff(t *testing.T) {
	branch, pr := func(string) string { return "" }, func(string, string, string, string, string) PR { return PR{} }
	on, err := buildSnapshot(modelRows(), nil, "%0", "host", branch, pr)
	if err != nil {
		t.Fatal(err)
	}
	rows := modelRows()
	for i := range rows {
		rows[i].CostOpt = "off"
	}
	off, err := buildSnapshot(rows, nil, "%0", "host", branch, pr)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(on.sessions)
	for i := range want {
		want[i].Cost = ""
	}
	if !slices.Equal(off.sessions, want) || slices.Equal(on.sessions, want) {
		t.Errorf("@dev_cost off sessions =\n%+v\nwant\n%+v (costs dropped, all else kept)", off.sessions, want)
	}
}

func TestModelDeciding(t *testing.T) {
	rows := []paneRow{
		{Session: "app", Window: 1, ID: "%0", Command: "dev", Sidebar: "%0", Active: true, Width: 40, Height: 30},
		{Session: "ask", Window: 1, ID: "%1", Command: "claude", State: "waiting", StateCmd: "claude", WaitingFor: "permission_prompt", Question: `{"tool":"Bash"}`, Sidebar: "%0"},
		{Session: "rest", Window: 1, ID: "%2", Command: "claude", State: "waiting", StateCmd: "claude", WaitingFor: agent.IdlePrompt, Question: `{"tool":"Bash"}`, Sidebar: "%0"},
	}
	snap, err := buildSnapshot(rows, nil, "%0", "host", func(string) string { return "" }, func(_, _, _, _, _ string) PR { return PR{} })
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range snap.sessions {
		got[s.Name] = s.Deciding
		// Only a dialog carries its question
		if want := s.Name == "ask"; (s.Question != "") != want {
			t.Errorf("%s: Question %q", s.Name, s.Question)
		}
	}
	if !got["ask"] || got["rest"] {
		t.Errorf("Deciding = %v, want ask only", got)
	}
}

func TestModelCostHidden(t *testing.T) {
	rows := []paneRow{
		{Session: "app", Window: 1, ID: "%0", Command: "dev", Sidebar: "%0", Active: true, Width: 40, Height: 30},
		{Session: "w", Window: 1, ID: "%1", Command: "claude", State: "idle", StateCmd: "claude", Cost: "2.5", CostOpt: "off", Sidebar: "%0"},
	}
	snap, err := buildSnapshot(rows, nil, "%0", "host", func(string) string { return "" }, func(_, _, _, _, _ string) PR { return PR{} })
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snap.sessions {
		if s.Name == "w" && (s.Cost != "" || s.CostUSD != 2.5 || !s.HasCost) {
			t.Errorf("hidden cost: Cost %q, CostUSD %v, HasCost %t; want \"\", 2.5, true", s.Cost, s.CostUSD, s.HasCost)
		}
	}
}

func TestLiveNoSession(t *testing.T) {
	failing := func(stderr string) *tmux.Client {
		return tmux.NewFake(func([]string) (string, error) {
			return "", &tmux.Error{Stderr: stderr, Err: errors.New("exit status 1")}
		})
	}
	for _, stderr := range []string{"no server running on /tmp/tmux-501/default", "no current target"} {
		if got, err := Live(failing(stderr)); got != nil || err != nil {
			t.Errorf("Live on %q = %v, %v; want none, no error", stderr, got, err)
		}
	}
	if _, err := Live(failing("can't find session: =x:")); err == nil {
		t.Error("Live on another failure: no error")
	}
}
