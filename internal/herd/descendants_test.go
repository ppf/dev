package herd

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// A manager's board tiles the sessions it started, plus those its bosses started (deeper too) while they need the
// user (a dialog, or a question its hook recorded, for the capture to tell; not one its running boss answers), each tagged
// with the boss that started it; never in started. A worker's own sessions and a cycle outside aren't followed.
func TestSnapshotDescendants(t *testing.T) {
	agentRow := func(name, id, pane, by, state string) row {
		return row{Session: name, SessionID: id, ID: pane, Window: 1, Command: "claude", State: state, StateCmd: "claude", StartedBy: by}
	}
	deciding := agentRow("w-dialog", "$3", "%3", "boss-a", agent.Waiting)
	deciding.WaitingFor, deciding.Question = "permission_prompt", `{"tool":"Bash","command":"echo hi"}`
	asks := agentRow("w-asks", "$4", "%4", "boss-a", agent.Idle)
	asks.Note = inbox.Note{Kind: inbox.Asks, Text: "Merge?"}.Summary()
	bossA, bossB := agentRow("boss-a", "$2", "%2", "manager", agent.Idle), agentRow("boss-b", "$6", "%6", "boss-a", agent.Idle)
	bossA.Herd, bossB.Herd = "1", "1"
	deep := agentRow("w-deep", "$7", "%7", "boss-b", agent.Waiting)
	deep.WaitingFor = "permission_prompt"
	outside := agentRow("w-outside", "$8", "%8", "boss-x", agent.Waiting)
	outside.WaitingFor = "permission_prompt"
	asking := agentRow("w-asking", "$10", "%10", "boss-b", agent.Working)
	asking.Question = `{"tool":"AskUserQuestion"}`
	sub := agentRow("w-sub", "$11", "%11", "$3", agent.Waiting) // started by w-dialog, a worker
	sub.WaitingFor = "permission_prompt"
	cycleX, cycleY := agentRow("x", "$12", "%12", "y", agent.Waiting), agentRow("y", "$13", "%13", "x", agent.Waiting)
	cycleX.Herd, cycleY.Herd, cycleX.WaitingFor = "1", "1", "permission_prompt"
	rows := []row{{Session: "manager", SessionID: "$1", ID: "%1", Herd: "1"}, bossA, deciding, asks,
		agentRow("w-busy", "$5", "%5", "boss-a", agent.Working), bossB, deep, outside,
		agentRow("w-idle-prompt", "$9", "%9", "boss-b", agent.Idle), asking, sub, cycleX, cycleY}
	s, err := buildSnapshot(rows, nil, "%1", "", &fakeLookups{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tl := range s.tiles {
		got = append(got, tl.sess.Name+" via "+tl.via)
	}
	if want := []string{"w-deep via boss-b", "w-dialog via boss-a", "w-asking via boss-b", "boss-a via "}; !slices.Equal(got, want) {
		t.Errorf("tiles = %q, want %q", got, want)
	}
	// boss-a's inbox off: no one answers w-asks, so the manager's board tiles it
	rows[1].InboxOff = "off"
	if s, err := buildSnapshot(rows, nil, "%1", "", &fakeLookups{}); err != nil || index(s.tiles, "w-asks") >= len(s.tiles) || s.tiles[index(s.tiles, "w-asks")].sess.Name != "w-asks" {
		t.Errorf("w-asks under a boss with its inbox off: not tiled (%v)", err)
	}
	if q := s.tiles[index(s.tiles, "w-dialog")].question; q.Tool != "Bash" || q.Command != "echo hi" {
		t.Errorf("w-dialog's question = %+v", q)
	}
	if len(s.started) != 1 || !s.started["boss-a"] {
		t.Errorf("started = %v, want only boss-a", s.started)
	}
	if !slices.Equal(s.bosses, []string{"boss-a", "boss-b"}) {
		t.Errorf("bosses = %q", s.bosses)
	}
}

// dialogScreen is a pane showing a Bash permission dialog.
var dialogScreen = strings.Repeat("─", 40) + "\n Bash command\n\n   rm -rf build\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel\n"

// viaBoard is board4 with a session boss-a started waiting on a dialog, captured.
func viaBoard() Model {
	m := board4()
	q := agent.Question{Tool: "Bash", Command: "rm -rf build"}
	d, _ := parseDialog(dialogScreen)
	p := newPick(d, q, dialogScreen)
	via := tile{sess: sidebar.Session{Name: "w-dialog", Agent: "Claude", State: agent.Waiting}, deciding: true, via: "boss-a",
		question: q, pick: &p}
	m.snap.tiles = append([]tile{via}, m.snap.tiles...)
	m.selected = "w-dialog"
	return m
}

// A deeper session's card folds to a row pointing at TO DO; it's answered as an own one is (1-9 through its
// picker), but not closed: no × or Message…, x says where it is closed, ⏎ still goes to it.
func TestViaCard(t *testing.T) {
	m := viaBoard()
	rows, _ := m.card(m.snap.tiles[0], 70)
	if len(rows) != 1 || !strings.Contains(ansi.Strip(rows[0]), "w-dialog  via boss-a  Bash prompt") {
		t.Errorf("folded card = %q", ansi.Strip(strings.Join(rows, "\n")))
	}
	m.folds = map[string]bool{"w-dialog": false}
	rows, hits := m.card(m.snap.tiles[0], 70)
	if buttons := ansi.Strip(rows[len(rows)-2]); strings.Contains(buttons, "Message…") || strings.Contains(buttons, "×") || !strings.Contains(buttons, "Open") {
		t.Errorf("buttons %q: want Open only", buttons)
	}
	for _, h := range hits {
		if h.kind == hitMessage || h.kind == hitClose {
			t.Errorf("hit %+v on a deeper session's card", h)
		}
	}
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if n := next.(Model); cmd != nil || n.confirm != "" || !strings.Contains(n.msg.text, "boss-a's: close it there") {
		t.Errorf("x: confirm %q, msg %q", n.confirm, n.msg.text)
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("1")})
	if n := next.(Model); cmd == nil || n.answering != "w-dialog" {
		t.Errorf("1: answering %q, want its picker's answer", n.answering)
	}
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil {
		t.Error("⏎: want a switch to the session")
	}
	if hint := ansi.Strip(m.bottom()[0]); !strings.Contains(hint, "boss-a's") || strings.Contains(hint, "x kill") {
		t.Errorf("hint = %q", hint)
	}
}

// A deeper session's card leaves the board once its capture shows no dialog; one still showing it keeps its picker.
func TestRefreshViaDialogGone(t *testing.T) {
	rule := strings.Repeat("─", 40)
	gone := "  ⎿  Interrupted · What should Claude do instead?\n\n" + rule + "\n❯ \n" + rule + "\n  ? for shortcuts\n"
	r := tmux.FormatRow
	rows := r("herd", "$1", "1", "1", "1", "%2", "/h", "", "dev", "", "", "", "", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "") +
		r("boss-a", "$3", "1", "1", "1", "%4", "/b", "", "sleep", "", "", "", "", "", "1", "herd", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "") +
		r("w1", "$2", "1", "1", "1", "%3", "/w1", "", "claude", "waiting", "claude", "", "", "", "", "boss-a", "permission_prompt", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "")
	for _, screen := range []string{gone, dialogScreen} {
		state := "waiting"
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "list-panes":
				return rows, nil
			case "list-clients":
				return r("/dev/ttys1", "herd", "5"), nil
			case "list-sessions":
				return "", nil
			case "display-message":
				return r("claude", state, "claude", "1", "permission_prompt", "50", "", ""), nil
			case "if-shell":
				state = "idle"
			}
			return screen, nil
		})
		m := Model{c: c, pane: "%2", look: &fakeLookups{}, width: 80, height: 20, clk: control.RealClock}
		msg := m.refresh()().(refreshMsg)
		if msg.err != nil {
			t.Fatal(msg.err)
		}
		i := slices.IndexFunc(msg.snap.tiles, func(t tile) bool { return t.sess.Name == "w1" })
		switch {
		case screen == gone && i >= 0:
			t.Errorf("dialog gone: w1 still on the board: %+v", msg.snap.tiles[i])
		case screen != gone && (i < 0 || msg.snap.tiles[i].via != "boss-a" || msg.snap.tiles[i].pick == nil):
			t.Errorf("dialog open: tiles %+v, want w1 via boss-a with its picker", msg.snap.tiles)
		}
	}
}

// bossLists keeps the bosses asked for, each with its open items (on no one or on others), a list not read with its
// error, and leaves out one with none.
func TestBossLists(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var read []string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-a", "1") + tmux.FormatRow("boss-b", "1") + tmux.FormatRow("boss-x", "1") + tmux.FormatRow("boss-bad", "1"), nil
		case "display-message":
			name := strings.Trim(args[3], "=:")
			read = append(read, name)
			return tmux.FormatRow("/tmp/tmux-1/default", name, "1", "$1", "1700000000"), nil
		}
		return "", nil
	})
	now := time.Now()
	add := func(boss string, its ...todo.Item) todo.Store {
		s, err := todo.ForPane(c, tmux.SessionTarget(boss))
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range its {
			if _, err := s.Add(it, now); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	a := add("boss-a", todo.Item{Text: "Merge?", Options: []string{"Yes", "No"}}, todo.Item{Text: "done"}, todo.Item{Text: "on w1", On: "w1"})
	if err := a.Done([]int{2}, now); err != nil {
		t.Fatal(err)
	}
	add("boss-b", todo.Item{Text: "on w2", On: "w2"})
	add("boss-x", todo.Item{Text: "not ours"})
	add("boss-bad", todo.Item{Text: "x"})
	matches, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "*boss-bad.json"))
	if err := os.WriteFile(matches[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	read = nil
	got, err := bossLists(c, []string{"boss-a", "boss-b", "boss-bad"}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Boss != "boss-a" || len(got[0].Items) != 2 || got[0].Items[0].Text != "Merge?" || got[0].Items[1].Text != "on w1" ||
		got[1].Boss != "boss-b" || len(got[1].Items) != 1 || got[2].Boss != "boss-bad" || got[2].Err == nil {
		t.Errorf("bossLists = %+v, want boss-a's open items, boss-b's and boss-bad's error", got)
	}
	if slices.Contains(read, "boss-x") {
		t.Errorf("read %q: boss-x isn't asked for", read)
	}
}

// bossLists leaves out a live and a closed boss whose lists hold only finished items (ticked over 5 s ago).
func TestBossListsFinishedOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sessions := []string{"boss-a", "boss-shut"}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			var out string
			for _, n := range sessions {
				out += tmux.FormatRow(n, "1")
			}
			return out, nil
		case "display-message":
			return tmux.FormatRow("/tmp/tmux-1/default", strings.Trim(args[3], "=:"), "1", "$1", "1700000000"), nil
		}
		return "", nil
	})
	t0 := time.Now().Add(-time.Minute)
	for _, n := range sessions {
		s, err := todo.ForPane(c, tmux.SessionTarget(n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(todo.Item{Text: n + "'s"}, t0); err != nil {
			t.Fatal(err)
		}
		if err := s.Done([]int{1}, t0); err != nil {
			t.Fatal(err)
		}
	}
	sessions = []string{"boss-a"}
	if all, err := todo.All(c, time.Now(), nil, true, true); err != nil || len(all) != 2 || len(all[0].Finished) != 1 || len(all[1].Finished) != 1 {
		t.Fatalf("setup: All with finished = %+v, %v: want both lists, one finished item each", all, err)
	}
	got, err := bossLists(c, []string{"boss-a"}, true, time.Now())
	if err != nil || len(got) != 0 {
		t.Errorf("bossLists = %+v, %v: want none", got, err)
	}
}

// A plain worker's question to this boss, while its coordinator runs, is the boss's: its card rests and says
// "asks its boss", with no NEEDS YOU row; with no coordinator agent it asks the user.
func TestSnapshotAsksBoss(t *testing.T) {
	for _, c := range []struct {
		name                     string
		command, off, from, note string
		want                     section
		rows                     int
	}{
		{"coordinator runs", "claude", "", "", "", restingSection, 0},
		{"repeated unanswered", "claude", "", "", "asks: Merge? (unanswered for 30m)", needsYouSection, 1},
		{"no coordinator", "zsh", "", "", "", needsYouSection, 1},
		{"its inbox off", "claude", "off", "", "", needsYouSection, 1},
		{"started by a coordinator outside tmux", "claude", "", "1", "", needsYouSection, 1},
	} {
		boss := row{Session: "boss-a", SessionID: "$1", ID: "%1", Window: 1, Command: c.command, State: agent.Idle, StateCmd: "claude", Herd: "1", InboxOff: c.off}
		w := row{Session: "w", SessionID: "$2", ID: "%2", Window: 1, Command: "claude", State: agent.Idle, StateCmd: "claude", StartedBy: "$1", Outside: c.from,
			Note: cmp.Or(c.note, inbox.Note{Kind: inbox.Asks, Text: "Merge?"}.Summary())}
		s, err := buildSnapshot([]row{boss, w}, nil, "%1", "", &fakeLookups{})
		if err != nil {
			t.Fatal(err)
		}
		tl := s.tiles[index(s.tiles, "w")]
		if tl.section() != c.want {
			t.Errorf("%s: section %d, want %d", c.name, tl.section(), c.want)
		}
		if c.want == restingSection && statusText(tl, restingSection) != "asks its boss" {
			t.Errorf("%s: says %q, want asks its boss", c.name, statusText(tl, restingSection))
		}
		if rows := sidebar.NeedRows(s.all, nil, s.name); len(rows) != c.rows {
			t.Errorf("%s: %d NEEDS YOU rows, want %d", c.name, len(rows), c.rows)
		}
	}
}
