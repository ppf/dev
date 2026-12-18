package sidebar

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/tmux"
)

// you is the user as a card's assignee.
var you = NeedAssignee{Kind: AssigneeYou}

type answerCall struct {
	boss     string
	id       int
	question string
	option   string
}

// needsModel has boss-dev's list (project dev) with two asks, a ticked one and one on a worker, a worker (deciding sets
// it waiting on a dialog, sorted first), and a recording answer func; boss-dev isn't marked a boss, so the sidebar
// shows the whole section.
// deciding is m with its worker waiting on a dialog.
func deciding(m Model) Model {
	m.snap.sessions = slices.Clone(m.snap.sessions)
	m.snap.sessions[1].Deciding = true
	return m
}

func needsModel(calls *[]answerCall) Model {
	return Model{
		c: tmux.NewFake(func([]string) (string, error) { return "", nil }),
		snap: snapshot{width: 40, height: 30, current: "boss-dev", focused: true, sessions: []Session{
			{Name: "boss-dev", Group: "dev", Project: "dev", ID: "$1", Agent: "Claude", State: "idle"},
			{Name: "w1", Group: "dev", Project: "dev", ID: "$2", StartedBy: "boss-dev", Depth: 1, Agent: "Claude", State: "waiting"},
		}},
		needs: []NeedList{{Boss: "boss-dev", Items: []NeedItem{
			{ID: 1, Text: "Merge #148?", Options: []string{"Merge (Recommended)", "Wait"}, Status: StatusDecide, Column: ColumnTodo, Assignee: you, NeedsYou: true},
			{ID: 2, Text: "Ticked", Done: true},
			{ID: 3, Text: "Staging", On: "Marek", Status: StatusWaiting, Column: ColumnWaiting, StatusOn: "Marek"},
			{ID: 4, Text: "Call Vince", Status: StatusYours, Column: ColumnTodo, Assignee: you},
		}}},
		needsAnswer: func(boss string, id int, question, option string) (string, error) {
			*calls = append(*calls, answerCall{boss, id, question, option})
			return "", nil
		},
	}
}

func key(m Model, s string) (Model, tea.Cmd) {
	var k tea.KeyMsg
	switch s {
	case "enter":
		k = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		k = tea.KeyMsg{Type: tea.KeyEsc}
	default:
		k = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
	next, cmd := m.handleKey(k)
	return next.(Model), cmd
}

func TestNeedsRows(t *testing.T) {
	var calls []answerCall
	got := deciding(needsModel(&calls)).needRows()
	want := []NeedRow{
		{Kind: NeedDialog, Project: "dev", Who: "w1", Text: "w1", Session: "w1"},
		{Kind: NeedListAsk, Project: "dev", Who: "boss", Boss: "boss-dev", ID: 1, Text: "Merge #148?", Options: []string{"Merge (Recommended)", "Wait"}, Session: "boss-dev"},
		{Kind: NeedPlain, Project: "dev", Who: "boss", Boss: "boss-dev", ID: 4, Text: "Call Vince", Session: "boss-dev"},
	}
	if !slices.EqualFunc(got, want, func(a, b NeedRow) bool {
		return a.key() == b.key() && a.Project == b.Project && a.Who == b.Who && slices.Equal(a.Options, b.Options) && a.Session == b.Session
	}) {
		t.Errorf("rows = %+v\nwant %+v", got, want)
	}
	// A list not read is a row saying why, ⏎ going to its boss
	m := deciding(needsModel(&calls))
	m.needs = append(m.needs, NeedList{Boss: "boss-web", Error: "list not read: bad JSON"})
	if r := m.needRows(); len(r) != 4 || r[3].Kind != NeedUnread || r[3].Text != "list not read: bad JSON" || r[3].Session != "boss-web" || !strings.Contains(m.needLine(r[3], 40, false), "⚠") {
		t.Errorf("rows with a list not read = %+v", r)
	}
	// A boss no session carries is shown by its name without "boss-"
	m = needsModel(&calls)
	m.snap.sessions = nil
	if r := m.needRows(); r[0].Project != "dev" {
		t.Errorf("project without a session = %q", r[0].Project)
	}
}

func TestNeedsRender(t *testing.T) {
	var calls []answerCall
	m := deciding(withBoards(needsModel(&calls), boardsMsg{}))
	f := m.render()
	plain := func(i int) string { return strings.TrimRight(ansi.Strip(f.lines[i]), " ") }
	for i, want := range []string{" TO DO  Mac off · Tailscale off · n", "", " w1  ● w1", " dev  ? Merge #148?", " dev  ☐ Call Vince", "", " SESSIONS                           +"} {
		if got := plain(i); got != want {
			t.Errorf("line %d = %q, want %q", i, got, want)
		}
	}
	if f.header != 6 || len(f.needs) != 3 || f.needs[1] != (needHit{line: 3, idx: 1}) {
		t.Errorf("header %d, hits %v", f.header, f.needs)
	}
	if !strings.Contains(f.lines[0], bold+"TO DO") || !strings.Contains(f.lines[0], faint+"Mac off") || !strings.Contains(f.lines[2], red+"●") {
		t.Errorf("colours: %q %q", f.lines[0], f.lines[2])
	}

	m = needsModel(&calls)
	m.needMode, m.needOpen, m.needIdx, m.needKey = true, true, 0, m.needRows()[0].key()
	f = m.render()
	for i, want := range map[int]string{3: "    1 ★ Merge", 4: "    2 Wait"} {
		if got := strings.TrimRight(ansi.Strip(f.lines[i]), " "); got != want {
			t.Errorf("line %d = %q, want %q", i, got, want)
		}
	}
	if !strings.HasPrefix(f.lines[2], selectedBG) || !strings.HasPrefix(f.lines[4], selectedBG) || f.header != 7 {
		t.Errorf("selected ask: %q %q header %d", f.lines[2], f.lines[3], f.header)
	}
	for i, l := range f.lines {
		if ansi.StringWidth(l) > 40 {
			t.Errorf("line %d is %d wide", i, ansi.StringWidth(l))
		}
	}
}

func TestNeedsRenderNothing(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.needs, m.snap.sessions[1].Deciding = nil, false
	f := m.render()
	if f.header != 0 || len(f.needs) != 0 || !strings.Contains(f.lines[0], "SESSIONS") {
		t.Errorf("no rows: header %d, %v, %q", f.header, f.needs, f.lines[0])
	}
}

// Many rows leave sessions their room and keep the cursor on screen.
func TestNeedsRenderBudget(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	var items []NeedItem
	for i := 1; i <= 30; i++ {
		items = append(items, NeedItem{ID: i, Text: "item", Status: StatusYours, Column: ColumnTodo, Assignee: you})
	}
	m.needs = []NeedList{{Boss: "boss-dev", Items: items}}
	m.snap.height = 20
	f := m.render()
	if f.header > needsBudget(20) || len(f.lines) != 20 {
		t.Errorf("header at %d of %d lines, budget %d", f.header, len(f.lines), needsBudget(20))
	}
	m.needMode, m.needIdx = true, 25
	m.needKey = m.needRows()[25].key()
	f = m.render()
	if !slices.ContainsFunc(f.needs, func(h needHit) bool { return h.idx == 25 }) || f.header > needsBudget(20) {
		t.Errorf("cursor row 25 not drawn: %v, header %d", f.needs, f.header)
	}
	m.needOpen = true
	f = m.render()
	if !slices.ContainsFunc(f.needs, func(h needHit) bool { return h.idx == 25 }) {
		t.Errorf("open cursor row dropped: %v", f.needs)
	}
}

func TestNeedsKeys(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m, _ = key(m, "n")
	if !m.needMode || m.needIdx != 0 {
		t.Fatalf("n: mode %v idx %d", m.needMode, m.needIdx)
	}
	// Not shown yet: a digit answers nothing
	if _, cmd := key(m, "1"); cmd != nil {
		t.Error("digit answered before ⏎ showed the options")
	}
	m, _ = key(m, "enter")
	if !m.needOpen {
		t.Fatal("⏎ didn't show the options")
	}
	if _, cmd := key(m, "3"); cmd != nil {
		t.Error("option 3 of 2 answered")
	}
	// x, r, o, d don't reach the session under the cursor
	for _, k := range []string{"x", "r", "o", "d"} {
		if _, cmd := key(m, k); cmd != nil {
			t.Errorf("%s acted while in TO DO", k)
		}
	}
	_, cmd := key(m, "1")
	if cmd == nil {
		t.Fatal("1 didn't answer")
	}
	msg := cmd().(answeredMsg)
	if msg.err != nil || !slices.Equal(calls, []answerCall{{"boss-dev", 1, "Merge #148?", "Merge (Recommended)"}}) {
		t.Errorf("answer = %+v, calls %+v", msg, calls)
	}
	m, _ = key(m, "esc")
	if !m.needMode || m.needOpen {
		t.Errorf("first esc: mode %v open %v", m.needMode, m.needOpen)
	}
	m, _ = key(m, "esc")
	if m.needMode {
		t.Error("second esc stayed in TO DO")
	}
}

func TestNeedsKeysMove(t *testing.T) {
	var calls []answerCall
	m, _ := key(needsModel(&calls), "n")
	m, _ = key(m, "enter")
	m, _ = key(m, "j")
	if m.needIdx != 1 || m.needOpen {
		t.Errorf("j: idx %d open %v, want 1 shut", m.needIdx, m.needOpen)
	}
	// A plain item has no options: no answer keys
	if _, cmd := key(m, "1"); cmd != nil {
		t.Error("plain item answered")
	}
	m, _ = key(m, "k")
	m, _ = key(m, "k")
	if m.needIdx != 1 {
		t.Errorf("k wraps: idx %d, want 1", m.needIdx)
	}
}

// ⏎ on a dialog row goes to its worker: tmux switches the client there.
func TestNeedsEnterDialog(t *testing.T) {
	var calls []answerCall
	var tmuxCalls []string
	m := deciding(needsModel(&calls))
	m.c = tmux.NewFake(func(args []string) (string, error) {
		tmuxCalls = append(tmuxCalls, strings.Join(args, " "))
		return "", nil
	})
	m, _ = key(m, "n")
	if m.needIdx != 0 || m.needRows()[0].Kind != NeedDialog {
		t.Fatalf("idx %d", m.needIdx)
	}
	if m, _ = key(m, "enter"); !m.needOpen || m.selected != "" {
		t.Fatalf("first ⏎ must expand: open %v selected %q", m.needOpen, m.selected)
	}
	m, cmd := key(m, "enter")
	if m.needMode || m.selected != "w1" || cmd == nil {
		t.Fatalf("mode %v selected %q cmd %v", m.needMode, m.selected, cmd)
	}
	cmd()
	if !slices.ContainsFunc(tmuxCalls, func(c string) bool { return strings.Contains(c, "switch-client") && strings.Contains(c, "w1") }) {
		t.Errorf("no switch to w1: %q", tmuxCalls)
	}
}

// The list changed under the cursor: the options shut and a digit answers nothing, so an answer is only ever to the ask shown.
func TestNeedsStaleRow(t *testing.T) {
	var calls []answerCall
	m, _ := key(needsModel(&calls), "n")
	m, _ = key(m, "enter")
	// The boss's list emptied and #1 is a newer ask
	next, _ := m.Update(needsMsg{lists: []NeedList{{Boss: "boss-dev", Items: []NeedItem{{ID: 1, Text: "Release now?", Options: []string{"Now", "Later"}, Status: StatusDecide, Column: ColumnTodo, Assignee: you, NeedsYou: true}}}}})
	m = next.(Model)
	if m.needOpen {
		t.Error("options stayed open on a different ask")
	}
	if _, cmd := key(m, "1"); cmd != nil {
		t.Error("answered a newer ask from a stale view")
	}
	if rows := m.needRows(); m.needKey != rows[m.needIdx].key() {
		t.Errorf("cursor key %q, row %q", m.needKey, rows[m.needIdx].key())
	}
}

func TestNeedsLeaveWhenUnfocusedOrEmpty(t *testing.T) {
	var calls []answerCall
	m, _ := key(needsModel(&calls), "n")
	m.snap.focused = false
	m.fixNeeds()
	if m.needMode {
		t.Error("stayed in TO DO unfocused")
	}
	m, _ = key(needsModel(&calls), "n")
	m.needs, m.snap.sessions[1].Deciding = nil, false
	m.fixNeeds()
	if m.needMode {
		t.Error("stayed in an empty TO DO")
	}
}

func TestNeedsReadFailure(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	next, _ := m.Update(needsMsg{err: errors.New("dev todo --all: boom")})
	m = next.(Model)
	if len(m.needs) != 1 || m.needRows()[0].Text != "Merge #148?" {
		t.Error("a failed read dropped the lists")
	}
	if got := ansi.Strip(m.bottomRow()); !strings.Contains(got, "boom") {
		t.Errorf("bottom row = %q", got)
	}
	if got := len(m.render().lines); got != 30 {
		t.Errorf("%d lines", got)
	}
}

func TestNeedsAnswerError(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.needMode, m.needOpen = true, true
	var shown []string
	m.c = tmux.NewFake(func(args []string) (string, error) {
		shown = append(shown, strings.Join(args, " "))
		return "", nil
	})
	next, _ := m.Update(answeredMsg{err: errors.New("item 1 is \"Release now?\" now"), client: "/dev/x"})
	m = next.(Model)
	if m.needOpen || len(shown) != 1 || !strings.Contains(shown[0], "❌") {
		t.Errorf("open %v, shown %q", m.needOpen, shown)
	}
}

// A click on a row acts like ⏎ on it; the + button stays on the SESSIONS header, wherever it is.
func TestNeedsMouse(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	f := m.render()
	click := func(m Model, x, y int) (Model, tea.Cmd) {
		next, cmd := m.handleMouse(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: x, Y: y})
		return next.(Model), cmd
	}
	m2, _ := click(m, 3, f.needs[0].line)
	if !m2.needMode || !m2.needOpen || m2.needIdx != 0 {
		t.Errorf("click on the ask: mode %v open %v idx %d", m2.needMode, m2.needOpen, m2.needIdx)
	}
	// A line of TO DO that isn't a row selects no session
	if m3, cmd := click(m, 3, 0); cmd != nil || m3.selected != "" {
		t.Errorf("click on the TO DO header: selected %q cmd %v", m3.selected, cmd)
	}
	if _, cmd := click(m, 36, f.header); cmd == nil {
		t.Error("+ on the SESSIONS header opened nothing")
	}
}

// A list item's option shows its label only; a session's choice keeps a " | " in it.
func TestOptionLabel(t *testing.T) {
	for _, tt := range []struct {
		list    bool
		in, out string
		rec     bool
	}{
		{true, "Merge (Recommended)", "Merge", true},
		{true, "Wait", "Wait", false},
		{true, "A (recommended) ", "A", true},
		{true, "(Recommended)", "", true},
		{true, "Merge | CI green (Recommended)", "Merge", true},
		{true, "Merge (Recommended) | CI green", "Merge", true},
		{false, "Run | staging (Recommended)", "Run | staging", true},
	} {
		if got, rec := optionLabel(tt.list, tt.in); got != tt.out || rec != tt.rec {
			t.Errorf("optionLabel(%v, %q) = %q %v, want %q %v", tt.list, tt.in, got, rec, tt.out, tt.rec)
		}
	}
}

// An item above the cursor leaves: the cursor stays on its own row, options as they were.
func TestNeedsCursorFollowsRow(t *testing.T) {
	var calls []answerCall
	m, _ := key(needsModel(&calls), "n")
	m, _ = key(m, "j")
	want := m.needKey
	next, _ := m.Update(needsMsg{lists: []NeedList{{Boss: "boss-dev", Items: []NeedItem{{ID: 4, Text: "Call Vince", Status: StatusYours, Column: ColumnTodo, Assignee: you}}}}})
	m = next.(Model)
	if m.needIdx != 0 || m.needKey != want {
		t.Errorf("idx %d key %q, want 0 and %q", m.needIdx, m.needKey, want)
	}
}

func TestNeedsAnswered(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.needsLoad = func() ([]NeedList, error) { return nil, nil }
	m.needMode, m.needOpen = true, true
	next, cmd := m.Update(answeredMsg{out: "#1 answered, sent to boss-dev"})
	m = next.(Model)
	if m.needOpen || m.answerErr != nil || cmd == nil {
		t.Errorf("open %v err %v cmd %v: want options shut and the lists read again", m.needOpen, m.answerErr, cmd)
	}
}

// A failed answer stays on the bottom row until the next key, past the flash.
func TestNeedsAnswerErrorStays(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	next, _ := m.Update(answeredMsg{err: errors.New("ticked, not sent")})
	m = next.(Model)
	if got := ansi.Strip(m.bottomRow()); !strings.Contains(got, "not sent") {
		t.Errorf("bottom row = %q", got)
	}
	m, _ = key(m, "j")
	if m.answerErr != nil {
		t.Error("error stayed after a key")
	}
}

func TestNeedsStaleHeader(t *testing.T) {
	var calls []answerCall
	m := withBoards(needsModel(&calls), boardsMsg{})
	m.needsErr = errors.New("boom")
	if got := ansi.Strip(m.render().lines[0]); !strings.Contains(got, "TO DO  Mac off · Tailscale off (stale)") {
		t.Errorf("header = %q", got)
	}
}

// Only the polling chain's own read schedules the next one: an answer's extra read must not start a second chain.
func TestNeedsOneChain(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	if _, cmd := m.Update(needsMsg{chain: true}); cmd == nil {
		t.Error("the chain's read didn't schedule the next")
	}
	if _, cmd := m.Update(needsMsg{}); cmd != nil {
		t.Error("an extra read scheduled another tick")
	}
}

// A second digit while the first answer runs sends nothing.
func TestNeedsAnswerOnce(t *testing.T) {
	var calls []answerCall
	m, _ := key(needsModel(&calls), "n")
	m, _ = key(m, "enter")
	m, cmd := key(m, "1")
	if cmd == nil || !m.answering {
		t.Fatal("1 didn't start an answer")
	}
	if _, cmd := key(m, "2"); cmd != nil {
		t.Error("a second answer started while the first ran")
	}
	next, _ := m.Update(answeredMsg{})
	if next.(Model).answering {
		t.Error("answering stayed set after the answer")
	}
}

func TestNeedsShortPane(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.snap.height = 9
	if f := m.render(); f.header != 0 || len(f.needs) != 0 {
		t.Errorf("short pane: header %d, rows %v", f.header, f.needs)
	}
}

// A long question shows whole once open, and every option has its own line: none hides behind another.
func TestNeedsOpenLong(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.needs[0].Items[0].Text = "Deploy after the maintenance window or right now while traffic is low?"
	m.needs[0].Items[0].Options = []string{"Deploy after the maintenance window (Recommended)", "Now"}
	m, _ = key(m, "n")
	m, _ = key(m, "enter")
	f := m.render()
	var plain []string
	for _, l := range f.lines[:f.header] {
		plain = append(plain, ansi.Strip(l))
		if ansi.StringWidth(l) > 40 {
			t.Errorf("%q is wider than the pane", l)
		}
	}
	all := strings.Join(plain, "\n")
	for _, want := range []string{"traffic is low?", "1 ★ Deploy after", "2 Now"} {
		if !strings.Contains(all, want) {
			t.Errorf("%q missing:\n%s", want, all)
		}
	}
}

// A pane too short to show TO DO takes no keys for it.
func TestNeedsHiddenTakesNoKeys(t *testing.T) {
	var calls []answerCall
	m, _ := key(needsModel(&calls), "n")
	m, _ = key(m, "enter")
	m.snap.height = 9
	m.fixNeeds()
	if m.needMode || m.needOpen {
		t.Error("mode stayed on in a pane that hides the section")
	}
	if m, _ = key(m, "n"); m.needMode {
		t.Error("n entered a hidden section")
	}
}

// A boss under a manager keeps its own group, and TO DO rows show that project, not the manager's.
func TestNeedsLabelIsProject(t *testing.T) {
	sessions := Order([]Session{
		{Name: "manager", Group: "manager", ID: "$1", Boss: true},
		{Name: "boss-nocworx-core", Group: "nocworx-core", ID: "$2", Boss: true, StartedBy: "$1"},
	})
	if sessions[1].Group != "nocworx-core" || sessions[1].Project != "nocworx-core" || sessions[1].Root != "manager" {
		t.Fatalf("order: %+v", sessions[1])
	}
	lists := []NeedList{{Boss: "boss-nocworx-core", Items: []NeedItem{{ID: 1, Text: "Call", Status: StatusYours, Column: ColumnTodo, Assignee: you}}}}
	if r := NeedRows(sessions, lists, "manager"); len(r) != 1 || r[0].Project != "nocworx-core" || r[0].Who != "boss" {
		t.Errorf("rows = %+v", r)
	}
}

func dialogModel(q string) Model {
	var calls []answerCall
	m := needsModel(&calls)
	m.needs = nil
	m.snap.sessions = []Session{{Name: "w1", Group: "dev", Project: "dev", Deciding: true, Question: q}}
	return m
}

func TestNeedsDialogText(t *testing.T) {
	for _, tc := range []struct {
		q, text string
		options []string
	}{
		{`{"tool":"Bash","command":"echo hi"}`, "Bash: echo hi", nil},
		{`{"tool":"Bash","command":"echo a\necho  b"}`, "Bash: echo a echo b", nil},
		{`{"tool":"Read","file":"/a"}`, "Read", nil},
		{`{"tool":"AskUserQuestion","questions":[{"question":"Which?","options":[{"label":"A (Recommended)"},{"label":"B"}]}]}`, "Which?", []string{"A (Recommended)", "B"}},
		{`{"tool":"AskUserQuestion"}`, "AskUserQuestion", nil},
		{"", "w1", nil},
		{"junk", "w1", nil},
	} {
		r := dialogModel(tc.q).needRows()
		if len(r) != 1 || r[0].Text != tc.text || r[0].label() != "w1" || !slices.Equal(r[0].Options, tc.options) {
			t.Errorf("%q → %+v, want text %q options %v", tc.q, r, tc.text, tc.options)
		}
	}
}

// ⏎ expands a plain item with its full text, then goes to its boss; a dialog's choices are shown, and a digit sends nothing.
func TestNeedsExpandPlainAndDialog(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.needs[0].Items = []NeedItem{{ID: 4, Text: "Be reachable Tuesday night and Wednesday morning for the rollout", Status: StatusYours, Column: ColumnTodo, Assignee: you}}
	m, _ = key(m, "n")
	m, _ = key(m, "enter")
	all := ansi.Strip(strings.Join(m.render().lines, "\n"))
	if !m.needOpen || !strings.Contains(all, "rollout") || strings.Contains(m.needsHint(), "1-9") {
		t.Fatalf("not expanded (open %v, hint %q):\n%s", m.needOpen, m.needsHint(), all)
	}
	if _, cmd := key(m, "enter"); cmd == nil {
		t.Error("second ⏎ must go to the boss")
	}

	m = dialogModel(`{"tool":"AskUserQuestion","questions":[{"question":"Which database should the new service use for storage?","options":[{"label":"Postgres (Recommended)"},{"label":"SQLite"}]}]}`)
	m, _ = key(m, "n")
	m, _ = key(m, "enter")
	all = ansi.Strip(strings.Join(m.render().lines, "\n"))
	for _, want := range []string{"storage?", "★ Postgres", "· SQLite"} {
		if !strings.Contains(all, want) {
			t.Errorf("%q missing:\n%s", want, all)
		}
	}
	for _, l := range m.render().lines {
		if ansi.StringWidth(l) > 40 {
			t.Errorf("%q wider than 40", l)
		}
	}
	m.needsAnswer = func(string, int, string, string) (string, error) {
		t.Error("a dialog's choice was answered from the sidebar")
		return "", nil
	}
	if m, cmd := key(m, "1"); cmd != nil || m.answering {
		t.Error("a digit on a dialog did something")
	}
}

// A list not read: ⏎ shows the whole error, then goes to the boss.
func TestNeedsBrokenRowExpands(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.needs = []NeedList{{Boss: "boss-web", Error: "list not read: a long reason that does not fit in one line"}}
	m.snap.sessions = nil
	m, _ = key(m, "n")
	m, cmd := key(m, "enter")
	if !m.needOpen || cmd != nil || !strings.Contains(ansi.Strip(strings.Join(m.render().lines, "\n")), "one line") {
		t.Fatalf("first ⏎: open %v cmd %v", m.needOpen, cmd)
	}
	if _, cmd := key(m, "enter"); cmd == nil {
		t.Error("second ⏎ must go to the boss")
	}
}

// Clicks follow ⏎: the first expands a plain row, the second on it goes to its boss.
func TestNeedsMouseSecondClickGoes(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	click := func(m Model) (Model, tea.Cmd) {
		next, cmd := m.handleMouse(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 3, Y: m.render().needs[1].line})
		return next.(Model), cmd
	}
	m, cmd := click(m)
	if !m.needOpen || cmd != nil {
		t.Fatalf("first click: open %v cmd %v", m.needOpen, cmd)
	}
	if m, cmd = click(m); m.needMode || cmd == nil {
		t.Errorf("second click: mode %v cmd %v", m.needMode, cmd)
	}
}

// A second click on an open ask keeps its options open: it has answers to pick, not a session to go to.
func TestNeedsMouseOpenAskStaysOpen(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	for range 2 {
		next, cmd := m.handleMouse(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 3, Y: m.render().needs[0].line})
		m = next.(Model)
		if cmd != nil || !m.needOpen {
			t.Fatalf("open %v cmd %v", m.needOpen, cmd)
		}
	}
}

// boardModel is a manager over boss-dev (its worker w1 on a dialog, its list with an ask) and boss-web with
// nothing under it, plus a boss of its own (boss-solo) whose list waits on the user.
func boardModel(calls *[]answerCall) Model {
	m := needsModel(calls)
	m.snap.current = "vitay"
	m.snap.sessions = Order([]Session{
		{Name: "manager", Group: "manager", ID: "$1", Boss: true},
		{Name: "boss-dev", Group: "dev", ID: "$2", Boss: true, StartedBy: "manager"},
		{Name: "w1", Group: "dev", ID: "$3", StartedBy: "boss-dev", Agent: "Claude", State: "waiting", Deciding: true},
		{Name: "boss-web", Group: "web", ID: "$4", Boss: true, StartedBy: "manager"},
		{Name: "boss-solo", Group: "solo", ID: "$5", Boss: true},
		{Name: "vitay", Group: "vitay", ID: "$6", Agent: "Claude", State: "waiting", Deciding: true},
	})
	m.needs = []NeedList{
		{Boss: "boss-dev", Items: []NeedItem{{ID: 1, Text: "Merge?", Options: []string{"Yes", "No"}, Status: StatusDecide, Column: ColumnTodo, Assignee: you, NeedsYou: true}}},
		{Boss: "boss-solo", Items: []NeedItem{{ID: 1, Text: "Call Vince", Status: StatusYours, Column: ColumnTodo, Assignee: you}}},
	}
	return m
}

// A manager and a boss in no manager's group have boards; a boss under the manager doesn't.
func TestBoards(t *testing.T) {
	var calls []answerCall
	if got := Boards(boardModel(&calls).snap.sessions); !slices.Equal(got, []string{"manager", "boss-solo"}) {
		t.Errorf("boards %q", got)
	}
}

// With a boss on the server TO DO leaves out what the boards show: all on them, it is the header alone, for its links;
// b goes to the first board with any and asks it to focus its block, in TO DO too.
func TestNeedsAllOnBoards(t *testing.T) {
	var calls []answerCall
	m := boardModel(&calls)
	m.snap.sessions[5].Deciding = false
	m = withBoards(m, boardsMsg{urls: BoardURLs{Mac: LocalBoard}})
	if r := m.needRows(); len(r) != 0 {
		t.Fatalf("rows = %+v", r)
	}
	f := m.render()
	if got := strings.TrimRight(ansi.Strip(f.lines[0]), " "); got != " TO DO  Mac · Tailscale off" || f.header != 2 || len(f.links) != 1 {
		t.Errorf("line %q header %d links %v", got, f.header, f.links)
	}
	var ran []string
	m.c = tmux.NewFake(func(args []string) (string, error) {
		ran = append(ran, strings.Join(args, " "))
		if args[0] == "list-panes" {
			return "%10\tcoordinator\n%11\tpreviews\n", nil
		}
		return "", nil
	})
	if m, _ := key(m, "n"); m.needMode {
		t.Error("n: TO DO mode with no rows")
	}
	m.openBoard = func(string, []string) error { t.Error("b opened the popup"); return nil }
	ran = nil
	_, cmd := key(m, "b")
	if cmd == nil {
		t.Fatal("b: no jump")
	}
	cmd()
	if len(ran) < 3 || ran[0] != "list-panes -s -t =manager: -F #{pane_id}\t#{@dev_boss_pane}" || !slices.ContainsFunc(ran, func(c string) bool { return strings.HasPrefix(c, "switch-client") && strings.Contains(c, "=manager:") }) ||
		!slices.Contains(ran, "set-option -p -t %11 @dev_needs_focus 1 ; select-window -t %11 ; select-pane -t %11") {
		t.Errorf("b ran %q", ran)
	}
	// B opens the popup though boards exist, and runs no tmux
	var popped [][]string
	m.openBoard = func(_ string, bosses []string) error { popped = append(popped, bosses); return nil }
	ran = nil
	if _, cmd = key(m, "B"); cmd == nil {
		t.Fatal("B: no popup")
	}
	cmd()
	if len(popped) != 1 || popped[0] != nil || slices.ContainsFunc(ran, func(c string) bool { return strings.HasPrefix(c, "switch-client") }) {
		t.Errorf("B opened %q, ran %q", popped, ran)
	}
	m.openBoard = func(string, []string) error { t.Error("b opened the popup"); return nil }
	// A session under no boss shows here; b in TO DO goes to the board too
	m.snap.sessions[5].Deciding = true
	f = m.render()
	for i, want := range []string{" TO DO  Mac · Tailscale off · n", "", " vitay  ● vitay", "", " SESSIONS"} {
		if got := strings.TrimRight(ansi.Strip(f.lines[i]), " "); !strings.HasPrefix(got, want) {
			t.Errorf("line %d = %q, want %q", i, got, want)
		}
	}
	m, _ = key(m, "n")
	if !m.needMode || !strings.Contains(m.needsHint(), "b board") {
		t.Fatalf("n: mode %v hint %q", m.needMode, m.needsHint())
	}
	ran = nil
	m, _ = key(m, "enter") // b from an open row leaves it closed: an open row holds a reload
	var next tea.Model
	if next, cmd = m.handleNeedsKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}}); cmd == nil || next.(Model).needOpen || next.(Model).needMode {
		t.Fatal("b in TO DO: no jump, or TO DO left open")
	}
	cmd()
	if len(ran) < 1 || !strings.Contains(ran[0], "=manager:") {
		t.Errorf("b in TO DO ran %q", ran)
	}
	// Nothing on any board nor off them: no section, b still goes to the first board
	m.needMode = false
	m.needs, m.snap.sessions[2].Deciding, m.snap.sessions[5].Deciding = nil, false, false
	if f := m.render(); f.header != 0 {
		t.Errorf("no rows: header %d", f.header)
	}
	ran = nil
	if _, cmd = key(m, "b"); cmd == nil {
		t.Fatal("b with nothing on the boards: no jump")
	}
	cmd()
	if !slices.Contains(ran, "select-window -t %11 ; select-pane -t %11") ||
		slices.ContainsFunc(ran, func(c string) bool { return strings.Contains(c, OptNeedsFocus) }) {
		t.Errorf("b with nothing on the boards ran %q", ran)
	}
}

// d ticks a plain item as dev todo done does, never an ask; a failure shows on the bottom row.
func TestNeedsTick(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	var ticked [][2]any
	m.needsDone = func(boss string, id int, text string) (string, error) {
		ticked = append(ticked, [2]any{boss, id})
		return "done 4", nil
	}
	m, _ = key(m, "n")
	if m, cmd := key(m, "d"); cmd != nil || m.answering {
		t.Error("d on an ask did something")
	}
	m, _ = key(m, "j")
	if hint := ansi.Strip(m.needsHint()); !strings.Contains(hint, "d tick (stays till ticked)") {
		t.Errorf("hint %q", hint)
	}
	// b, B, K and space, each where it fits whole
	for _, c := range []struct {
		width int
		want  string
	}{{40, " d tick (stays till ticked) · esc leave"}, {50, " d tick (stays till ticked) · b board · esc leave"}, {66, " d tick (stays till ticked) · b board · space open · esc leave"}, {76, " d tick (stays till ticked) · b board · space open · B popup · esc leave"}, {90, " d tick (stays till ticked) · b board · space open · B popup · K web · esc leave"}} {
		wide := m
		wide.snap.width = c.width
		if hint := ansi.Strip(wide.needsHint()); hint != c.want {
			t.Errorf("%d wide: hint %q, want %q", c.width, hint, c.want)
		}
	}
	m, cmd := key(m, "d")
	if cmd == nil || !m.answering {
		t.Fatal("d on a plain item sent nothing")
	}
	if _, again := key(m, "d"); again != nil {
		t.Error("a second d while the tick is out sent another")
	}
	next, _ := m.Update(cmd())
	if m = next.(Model); m.answering || m.answerErr != nil || len(ticked) != 1 || ticked[0] != [2]any{"boss-dev", 4} || len(calls) != 0 {
		t.Errorf("answering %v err %v ticked %v answers %v", m.answering, m.answerErr, ticked, calls)
	}
	if _, again := key(m, "d"); again != nil {
		t.Error("d took the ticked row before a read showed it gone")
	}
	gone := slices.Clone(m.needs)
	gone[0].Items = slices.Clone(gone[0].Items)
	gone[0].Items[3].Done = true
	next, _ = m.Update(needsMsg{lists: gone})
	if m = next.(Model); m.ticked != "" {
		t.Errorf("ticked %q after the row went", m.ticked)
	}

	m = needsModel(&calls)
	m.needsDone = func(string, int, string) (string, error) { return "", errors.New("timed out") }
	m, _ = key(m, "n")
	m, _ = key(m, "j")
	m, cmd = key(m, "d")
	next, _ = m.Update(cmd())
	if m = next.(Model); m.answerErr == nil || !strings.Contains(m.answerErr.Error(), "timed out") {
		t.Errorf("failure not kept: %v", m.answerErr)
	}
	if _, again := key(m, "d"); again == nil {
		t.Error("the row didn't take d again after a failed tick")
	}
}

// An open ask wraps a long option under its number instead of cutting it.
func TestNeedsOpenLongOption(t *testing.T) {
	var calls []answerCall
	r := NeedRow{Kind: NeedListAsk, Project: "dev", Text: "Pick?", Options: []string{"Keep the grouping, add the items under their boss", "Wait"}, Session: "boss-dev"}
	var got []string
	lines, _ := needsModel(&calls).openLines(r, 30)
	for _, l := range lines {
		if ansi.StringWidth(l) > 30 {
			t.Errorf("%q is wider than 30", l)
		}
		got = append(got, strings.TrimRight(ansi.Strip(l), " "))
	}
	text := strings.Join(got, "\n")
	for _, want := range []string{"1 Keep the grouping, add", "the items under their", "boss", "2 Wait"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q missing:\n%s", want, text)
		}
	}
}

// An open ask with long wrapped options is cut to the pane, so TO DO's header stays on screen.
func TestNeedsOpenLongOptionsFitPane(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	long := strings.Repeat("a long option ", 6)
	m.needs[0].Items[0].Options = []string{long, long, long, long}
	m.snap.height = 12
	m.needMode, m.needOpen, m.needIdx, m.needKey = true, true, 0, m.needRows()[0].key()
	lines, _, _ := m.renderNeeds(40, 12)
	if len(lines) > 12 || !strings.Contains(ansi.Strip(lines[0]), "TO DO") {
		t.Errorf("%d lines, first %q", len(lines), lines[0])
	}
}

// A row of a stale list shows its list's age at the right edge, unless the text would keep under MinTextAfterAge.
func TestNeedLineStaleAge(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.needs[0].Stale, m.needs[0].Updated = true, time.Now().Add(-18*time.Hour-30*time.Second).Unix()
	rows := m.needRows()
	line := ansi.Strip(m.needLine(rows[0], 40, false))
	if !strings.HasSuffix(line, " 18h") || ansi.StringWidth(line) != 39 {
		t.Errorf("line = %q (%d wide)", line, ansi.StringWidth(line))
	}
	if line := ansi.Strip(m.needLine(rows[0], 22, false)); strings.Contains(line, "18h") {
		t.Errorf("narrow line = %q", line)
	}
	openAsk, _ := m.openLines(rows[0], 40)
	if open := ansi.Strip(strings.Join(openAsk, "\n")); strings.Contains(open, "18h") {
		t.Errorf("open ask marked:\n%s", open)
	}
	m.needs[0].Error = "list not read: bad JSON"
	if r := m.needRows(); r[len(r)-1].Kind != NeedUnread || r[len(r)-1].Age(time.Now()) != "" {
		t.Errorf("unread row marked: %+v", r[len(r)-1])
	}
	m.needs[0].Error, m.needs[0].Stale = "", false
	if line := ansi.Strip(m.needLine(m.needRows()[0], 40, false)); strings.Contains(line, "18h") {
		t.Errorf("fresh list marked: %q", line)
	}
}

// A click on an open ask's option answers it as its key does; one on a closed ask's row only opens it.
func TestNeedsMouseOption(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	press := func(m Model, y int) (Model, tea.Cmd) {
		next, cmd := m.handleMouse(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 8, Y: y})
		return next.(Model), cmd
	}
	m, _ = press(m, m.render().needs[0].line)
	var y int
	for _, h := range m.render().needs {
		if h.opt == 2 {
			y = h.line
		}
	}
	if y == 0 {
		t.Fatalf("no target for option 2: %v", m.render().needs)
	}
	m, cmd := press(m, y)
	if cmd == nil || !m.answering {
		t.Fatalf("click on option 2: cmd %v answering %v", cmd, m.answering)
	}
	cmd()
	if len(calls) != 1 || calls[0].option != "Wait" {
		t.Errorf("answered %+v, want Wait", calls)
	}
}

// d ticks a closed boss's item by its list; ⏎ and 1-9 say how to reopen it.
func TestNeedsTickClosed(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.snap.sessions = nil
	m.needs = []NeedList{{Boss: "boss-kite", Closed: true, Items: []NeedItem{{ID: 3, Text: "Ask Mara", Status: StatusBossClosed, Column: ColumnTodo, Assignee: you}}}}
	var ticked [][2]any
	m.needsDone = func(boss string, id int, text string) (string, error) {
		ticked = append(ticked, [2]any{boss, id})
		return "done 3", nil
	}
	m, _ = key(m, "n")
	for _, k := range []string{"enter", "1"} {
		if _, cmd := key(m, k); cmd != nil {
			t.Errorf("%s on a closed boss's row acted", k)
		}
	}
	m, cmd := key(m, "d")
	if cmd == nil {
		t.Fatal("d on a closed boss's item sent nothing")
	}
	cmd()
	if !slices.Equal(ticked, [][2]any{{"boss-kite", 3}}) {
		t.Errorf("ticked %v, want boss-kite #3", ticked)
	}
}

// Every status is in exactly one group; the groups go in the order of their first status in Statuses.
func TestGroupsCoverStatuses(t *testing.T) {
	for _, st := range Statuses {
		n := 0
		for _, g := range Groups {
			if slices.Contains(g.Statuses, st) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%q in %d groups", st, n)
		}
	}
	for i := 1; i < len(Groups); i++ {
		if slices.Index(Statuses, Groups[i-1].Statuses[0]) > slices.Index(Statuses, Groups[i].Statuses[0]) {
			t.Errorf("%s before %s", Groups[i-1].Title, Groups[i].Title)
		}
	}
	// A parked item groups as its card's column: To do
	if g := Groups[GroupOf(StatusParked)]; g.Title != ColumnTitles[ColumnTodo] {
		t.Errorf("parked in %q, want To do", g.Title)
	}
}

// space opens the list item under the cursor in its popup, with its text to check it by.
func TestNeedsOpenItem(t *testing.T) {
	var calls []answerCall
	m, _ := key(needsModel(&calls), "n")
	var opened []answerCall
	m.openItem = func(_, boss string, id int, text string) error {
		opened = append(opened, answerCall{boss, id, text, ""})
		return nil
	}
	_, cmd := key(m, " ")
	if cmd == nil {
		t.Fatal("space opened nothing")
	}
	cmd()
	if !slices.Equal(opened, []answerCall{{"boss-dev", 1, "Merge #148?", ""}}) {
		t.Errorf("opened %+v", opened)
	}
	// A session's row and an unread list's open nothing
	m.needs = append(m.needs, NeedList{Boss: "boss-x", Error: "list not read"})
	rows, n := m.needRows(), 0
	for i, r := range rows {
		if r.Boss != "" && r.Kind != NeedUnread {
			continue
		}
		n++
		m.needIdx, m.needKey = i, r.key()
		if _, cmd := key(m, " "); cmd != nil {
			t.Errorf("space on %+v ran a command", r)
		}
	}
	if n == 0 || len(opened) != 1 {
		t.Errorf("checked %d rows, opened %+v", n, opened)
	}
}

// With no boss on the server b opens the board popup for every list.
func TestNeedsOpenBoard(t *testing.T) {
	var calls []answerCall
	var opened [][]string
	m := needsModel(&calls)
	m.openBoard = func(client string, bosses []string) error {
		opened = append(opened, bosses)
		return nil
	}
	inTodo, _ := key(m, "n")
	for _, m := range []Model{m, inTodo} {
		_, cmd := key(m, "b")
		if cmd == nil {
			t.Fatal("b opened nothing")
		}
		cmd()
	}
	if len(opened) != 2 || opened[0] != nil || opened[1] != nil {
		t.Errorf("opened %q, want every boss's board, from the sidebar and from TO DO", opened)
	}
}

// B opens the board popup for every list from the sidebar and from TO DO.
func TestNeedsOpenPopupBoard(t *testing.T) {
	var calls []answerCall
	var opened [][]string
	m := needsModel(&calls)
	m.openBoard = func(client string, bosses []string) error {
		opened = append(opened, bosses)
		return nil
	}
	inTodo, _ := key(m, "n")
	if !inTodo.needMode {
		t.Fatal("n: not in TO DO")
	}
	openedAsk, _ := key(inTodo, "enter")
	if !openedAsk.needOpen {
		t.Fatal("enter did not open the ask")
	}
	for _, m := range []Model{m, inTodo, openedAsk} {
		_, cmd := key(m, "B")
		if cmd == nil {
			t.Fatal("B opened nothing")
		}
		cmd()
	}
	if len(opened) != 3 || opened[0] != nil || opened[1] != nil || opened[2] != nil {
		t.Errorf("opened %q, want every boss's board from the sidebar, TO DO and an opened ask", opened)
	}
}

// K opens the Mac web board like the header's Mac link, from the sidebar and from TO DO; with none answering it opens nothing.
func TestNeedsOpenWebBoard(t *testing.T) {
	var opened []string
	defer func(f func(string) error) { openURL = f }(openURL)
	openURL = func(u string) error { opened = append(opened, u); return nil }
	var calls []answerCall
	m := withBoards(needsModel(&calls), boardsMsg{urls: BoardURLs{Mac: "http://127.0.0.1:9999/"}})
	inTodo, _ := key(m, "n")
	if !inTodo.needMode {
		t.Fatal("n: not in TO DO")
	}
	openedAsk, _ := key(inTodo, "enter")
	if !openedAsk.needOpen {
		t.Fatal("enter did not open the ask")
	}
	for _, m := range []Model{m, inTodo, openedAsk} {
		_, cmd := key(m, "K")
		if cmd == nil {
			t.Fatal("K opened nothing")
		}
		cmd()
	}
	m = withBoards(m, boardsMsg{err: errors.New("lookup")})
	_, cmd := key(m, "K")
	cmd()
	if want := []string{"http://127.0.0.1:9999/", "http://127.0.0.1:9999/", "http://127.0.0.1:9999/", LocalBoard}; !slices.Equal(opened, want) {
		t.Errorf("opened %q, want %q", opened, want)
	}
}

func TestNeedsAskBoardHints(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	m.snap.width = 90
	m, _ = key(m, "n")
	if got, want := ansi.Strip(m.needsHint()), " j/k ⏎ options · b board · space open · B popup · K web · esc leave"; got != want {
		t.Errorf("ask hint = %q, want %q", got, want)
	}
	m, _ = key(m, "enter")
	if got, want := ansi.Strip(m.needsHint()), " 1-9 answer · esc back"; got != want {
		t.Errorf("opened ask hint = %q, want %q", got, want)
	}
}

// A test ask's long question wraps with its TEST tag, no word lost to the tag.
func TestNeedsOpenQuietWraps(t *testing.T) {
	var calls []answerCall
	r := NeedRow{Kind: NeedListAsk, Project: "dev", Text: "Should the page keep its filters across reloads?", Options: []string{"Yes", "No"}, Session: "boss-dev", Quiet: true}
	lines, _ := needsModel(&calls).openLines(r, 30)
	var words []string
	for _, l := range lines {
		words = append(words, strings.Fields(ansi.Strip(l))...)
	}
	if got := strings.Join(words, " "); !strings.Contains(got, "TEST Should the page keep its filters across reloads?") {
		t.Errorf("lines = %q", got)
	}
}

// The sidebar's TO DO is the user's cards (assignee you) in any column, a closed boss's too, after the sessions: the
// ones needing the user first; a started item, the boss's own, a worker's or a person's are not in it.
func TestNeedsYourCards(t *testing.T) {
	var calls []answerCall
	m := deciding(needsModel(&calls))
	boss := NeedAssignee{Kind: AssigneeBoss, Name: "boss-dev"}
	m.needs = []NeedList{
		{Boss: "boss-dev", Items: []NeedItem{
			{ID: 1, Text: "Plain", Status: StatusYours, Column: ColumnTodo, Assignee: you},
			{ID: 2, Text: "Doing", Status: StatusYours, Column: ColumnProgress, Assignee: you, Doing: &NeedDoing{"x"}},
			{ID: 3, Text: "Merged", Status: StatusCheck, Column: ColumnReview, Assignee: you, NeedsYou: true},
			{ID: 4, Text: "Started", Status: StatusStarting, StatusOn: "boss-dev", Column: ColumnProgress, Assignee: boss, Started: &NeedStarted{1, "boss-dev"}},
			{ID: 5, Text: "Parked", On: "boss", Status: StatusIdle, StatusOn: "boss-dev", Column: ColumnTodo, Assignee: boss},
			{ID: 6, Text: "Marek", On: "Marek", Status: StatusWaiting, StatusOn: "Marek", Column: ColumnWaiting, Assignee: boss, WaitingFor: "Marek"},
			{ID: 7, Text: "Worker", On: "w1", Status: StatusWorking, StatusOn: "w1", Column: ColumnProgress, Assignee: NeedAssignee{Kind: AssigneeWorker, Name: "w1"}},
			{ID: 8, Text: "Ticked", Done: true, Column: ColumnDone, Assignee: you},
		}},
		{Boss: "boss-kite", Closed: true, Items: []NeedItem{{ID: 1, Text: "Closed", Status: StatusBossClosed, Column: ColumnTodo, Assignee: you}}},
	}
	var got []string
	for _, r := range m.needRows() {
		got = append(got, r.Text)
	}
	if want := []string{"w1", "Merged", "Plain", "Closed", "Doing"}; !slices.Equal(got, want) {
		t.Errorf("rows %q, want %q", got, want)
	}
	if c := Count(m.yourRows("")); c.NeedYou != 2 || c.Mine != 4 {
		t.Errorf("counts %+v", c)
	}
}

// d ticks the user's card or their own started item, never an ask; s starts a To do card or a late start, not an ask,
// on the manager's list only the user's, a closed boss's only while the manager runs.
func TestNeedRowGates(t *testing.T) {
	mine := NeedRow{Kind: NeedPlain, Boss: "boss-dev", Column: ColumnTodo, Assignee: you}
	boss := NeedRow{Kind: NeedOn, Boss: "boss-dev", Column: ColumnTodo, On: "boss", Assignee: NeedAssignee{Kind: AssigneeBoss, Name: "boss-dev"}}
	with := func(r NeedRow, f func(*NeedRow)) NeedRow { f(&r); return r }
	for _, tt := range []struct {
		name        string
		r           NeedRow
		tick, start bool
		managerRuns bool
	}{
		{"mine", mine, true, true, false},
		{"mine in review", with(mine, func(r *NeedRow) { r.Column = ColumnReview }), true, false, false},
		{"ask", with(mine, func(r *NeedRow) { r.Kind, r.Options = NeedListAsk, []string{"a", "b"} }), false, false, false},
		{"boss's own", boss, false, true, false},
		{"own started", with(boss, func(r *NeedRow) { r.On, r.Status, r.StartedAt, r.Column = "", StatusStarting, 1, ColumnProgress }), true, false, false},
		{"own started late", with(boss, func(r *NeedRow) {
			r.On, r.Status, r.StartedAt, r.StartLate, r.Column = "", StatusStarting, 1, true, ColumnProgress
		}), true, true, false},
		{"worker's", with(boss, func(r *NeedRow) { r.Column, r.Assignee = ColumnProgress, NeedAssignee{Kind: AssigneeWorker, Name: "w"} }), false, false, false},
		{"manager's own", with(boss, func(r *NeedRow) { r.Boss = Manager }), false, false, false},
		{"mine on the manager's", with(mine, func(r *NeedRow) { r.Boss = Manager }), true, true, false},
		{"closed, no manager", with(mine, func(r *NeedRow) { r.Closed = true }), true, false, false},
		{"legacy own started (on its boss's name)", with(boss, func(r *NeedRow) {
			r.On, r.Status, r.StartedAt, r.Column = "boss-dev", StatusStarting, 1, ColumnProgress
		}), true, false, false},
		{"mine started late on the manager's", with(boss, func(r *NeedRow) {
			r.Boss, r.On, r.Status, r.StartedAt, r.StartLate = Manager, "", StatusStarting, 1, true
		}), true, true, false},
		{"closed, manager runs", with(mine, func(r *NeedRow) { r.Closed = true }), true, true, true},
		{"session", NeedRow{Kind: NeedDialog, Session: "w"}, false, false, true},
	} {
		if got := tt.r.Tickable(); got != tt.tick {
			t.Errorf("%s: tickable %v", tt.name, got)
		}
		if got := tt.r.Startable(tt.managerRuns); got != tt.start {
			t.Errorf("%s: startable %v", tt.name, got)
		}
	}
}

// Need you counts a session waiting on the user once: its worker's blocked card counts by the session's row; a card of
// the user's or a late start counts by itself.
func TestCountNeedYouOnce(t *testing.T) {
	worker := NeedAssignee{Kind: AssigneeWorker, Name: "w1"}
	rows := []NeedRow{
		{Kind: NeedDialog, Session: "w1"},
		{Kind: NeedOn, Boss: "b", Column: ColumnProgress, Assignee: worker, NeedsYou: true},
		{Kind: NeedListAsk, Boss: "b", Column: ColumnTodo, Assignee: you, NeedsYou: true, Options: []string{"a"}},
		{Kind: NeedOn, Boss: "b", Column: ColumnProgress, Assignee: NeedAssignee{Kind: AssigneeBoss, Name: "b"}, NeedsYou: true, StartLate: true},
	}
	if c := Count(rows); c != (Tally{NeedYou: 3, Mine: 1}) {
		t.Errorf("tally %+v, want 3 need you, 1 mine", c)
	}
	// A worker resting after a failed turn has no session row: its card counts
	failed := NeedRow{Kind: NeedOn, Boss: "b", Column: ColumnProgress, Assignee: NeedAssignee{Kind: AssigneeWorker, Name: "w2"}, NeedsYou: true}
	if c := Count(append(rows, failed)); c.NeedYou != 4 {
		t.Errorf("tally %+v, want 4 need you", c)
	}
	// A column a board doesn't know sits in In progress, as on the web board
	if g := (NeedRow{Kind: NeedOn, Boss: "b", Column: "later"}).Group(); g != slices.Index(Columns, ColumnProgress) {
		t.Errorf("unknown column's group %d", g)
	}
}

// 1-9 on an open row answer a closed boss's ask too; on a hand-on ask, closed or not, they open its popup.
func TestNeedsAnswerClosedAndHandOn(t *testing.T) {
	for _, closed := range []bool{false, true} {
		for _, handOn := range []bool{false, true} {
			var calls, opened []answerCall
			m := needsModel(&calls)
			m.snap.sessions = nil
			it := NeedItem{ID: 3, Text: "Ship it?", Options: []string{"Hand it on", "Drop it"}, Status: StatusDecide, Column: ColumnTodo, Assignee: you, NeedsYou: true}
			if handOn {
				it.HandOn = &struct{}{}
			}
			m.needs = []NeedList{{Boss: "boss-kite", Closed: closed, Items: []NeedItem{it}}}
			m.openItem = func(_, boss string, id int, text string) error {
				opened = append(opened, answerCall{boss, id, text, ""})
				return nil
			}
			m, _ = key(m, "n")
			m, _ = key(m, "enter")
			m, cmd := key(m, "1")
			if cmd == nil {
				t.Fatalf("closed %v, hand-on %v: 1 did nothing", closed, handOn)
			}
			cmd()
			wantCalls, wantOpened := []answerCall{{"boss-kite", 3, "Ship it?", "Hand it on"}}, []answerCall(nil)
			if handOn {
				wantCalls, wantOpened = nil, []answerCall{{"boss-kite", 3, "Ship it?", ""}}
			}
			if !slices.Equal(calls, wantCalls) || !slices.Equal(opened, wantOpened) || m.answering == handOn {
				t.Errorf("closed %v, hand-on %v: answered %v opened %v answering %v", closed, handOn, calls, opened, m.answering)
			}
		}
	}
}

func TestSidebarUncheckedDraftBadge(t *testing.T) {
	m := Model{}
	r := NeedRow{
		Kind:               NeedListAsk,
		Project:            "alpha",
		Boss:               "boss-alpha",
		ID:                 1,
		Text:               "Reply to Bob?",
		Options:            []string{"Save draft (Recommended)", "Ask user"},
		UncheckedByManager: true,
	}
	if line := ansi.Strip(m.needLine(r, 80, false)); !strings.Contains(line, "[niesprawdzony przez managera]") {
		t.Errorf("sidebar needLine missing unchecked badge: %q", line)
	}
}

// An OpenCode worker's form shows its first question, and no options: a key doesn't answer it.
func TestDialogTextOpenCodeForm(t *testing.T) {
	text, options := dialogText(Session{Name: "w", Question: `{"tool":"question","questions":[{"question":"Which\n style?","options":[{"label":"Diff"}]}]}`})
	if text != "Which style?" || options != nil {
		t.Errorf("text %q, options %q", text, options)
	}
}
