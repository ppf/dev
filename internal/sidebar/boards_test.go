package sidebar

import (
	"errors"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

const tailnetURL = "http://100.1.2.3:8417/"

func withBoards(m Model, msg boardsMsg) Model {
	next, _ := m.Update(msg)
	return next.(Model)
}

func TestMacBoardBeforeAndAfterLookup(t *testing.T) {
	var opened []string
	defer func(f func(string) error) { openURL = f }(openURL)
	openURL = func(url string) error { opened = append(opened, url); return nil }
	var calls []answerCall
	m := needsModel(&calls)
	m.boards = func() (BoardURLs, error) { return BoardURLs{}, nil }
	var messages []string
	m.c, _ = recorder(func(args []string) (string, error) {
		if args[0] == "display-message" {
			messages = append(messages, args[len(args)-1])
		}
		return "", nil
	})
	_, links := m.boardLinks(" TO DO")
	if len(links) != 1 || links[0].url != LocalBoard {
		t.Errorf("before lookup, links = %v, want the default Mac link", links)
	}
	if _, cmd := key(m, "K"); cmd != nil {
		cmd()
	}
	if !slices.Equal(opened, []string{LocalBoard}) || len(messages) != 0 {
		t.Errorf("before lookup, opened %q and displayed %q", opened, messages)
	}

	m = withBoards(m, m.readBoards()().(boardsMsg))
	opened, messages = nil, nil
	if _, cmd := key(m, "K"); cmd != nil {
		cmd()
	}
	if len(opened) != 0 || !slices.Equal(messages, []string{"Mac web board is off"}) {
		t.Errorf("after empty lookup, opened %q and displayed %q", opened, messages)
	}
}

// TO DO header board links: a click opens one, off is greyed, a failed lookup links the Mac's default and says why.
func TestBoardLinks(t *testing.T) {
	var opened []string
	t.Cleanup(func(orig func(string) error) func() { return func() { openURL = orig } }(openURL))
	openURL = func(url string) error { opened = append(opened, url); return nil }
	click := func(m Model, x int) {
		t.Helper()
		if _, cmd := m.Update(tea.MouseMsg{X: x, Y: 0, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft}); cmd != nil {
			cmd()
		}
	}
	header := func(f frame) string { return strings.TrimRight(ansi.Strip(f.lines[0]), " ") }

	var calls []answerCall
	both := withBoards(needsModel(&calls), boardsMsg{urls: BoardURLs{Mac: "http://127.0.0.1:9000/", Tailnet: tailnetURL}})
	f := both.render()
	if got := header(f); got != " TO DO  Mac · Tailscale · n" {
		t.Errorf("header %q", got)
	}
	mac, tail := link{0, 8, 11, "http://127.0.0.1:9000/", true}, link{0, 14, 23, tailnetURL, true}
	if len(f.links) != 2 || f.links[0] != mac || f.links[1] != tail {
		t.Errorf("links %v", f.links)
	}
	click(both, 8)
	click(both, 22)
	click(both, 12) // the dot between them
	if len(opened) != 2 || opened[0] != mac.url || opened[1] != tailnetURL {
		t.Errorf("opened %q", opened)
	}

	failed := errors.New("web boards: read addr record")
	for _, c := range []struct {
		msg   boardsMsg
		want  string
		links []link
	}{
		{boardsMsg{}, " TO DO  Mac off · Tailscale off · n", nil},
		{boardsMsg{urls: BoardURLs{Mac: mac.url}}, " TO DO  Mac · Tailscale off · n", []link{mac}},
		{boardsMsg{err: failed}, " TO DO  Mac · Tailscale error · n", []link{{0, 8, 11, LocalBoard, true}}},
		{boardsMsg{urls: BoardURLs{Mac: mac.url}, err: failed}, " TO DO  Mac · Tailscale error · n", []link{mac}},
	} {
		m := withBoards(both, c.msg)
		f := m.render()
		if got := header(f); got != c.want {
			t.Errorf("header %q, want %q", got, c.want)
		}
		if len(f.links) != len(c.links) || len(c.links) > 0 && f.links[0] != c.links[0] {
			t.Errorf("%q: links %v, want %v", c.want, f.links, c.links)
		}
		if bottom := ansi.Strip(m.bottomRow()); (c.msg.err != nil) != strings.Contains(bottom, "read addr record") {
			t.Errorf("%q: bottom row %q", c.want, bottom)
		}
	}
	// With no TO DO drawn the error leaves the bottom row to the keys
	quiet := withBoards(both, boardsMsg{err: failed})
	quiet.needs, quiet.snap.sessions = nil, quiet.snap.sessions[:1]
	if bottom := quiet.bottomRow(); bottom != hint {
		t.Errorf("no TO DO: bottom row %q", ansi.Strip(bottom))
	}
	// A lookup that works again clears the error
	if f := withBoards(withBoards(both, boardsMsg{err: failed}), boardsMsg{urls: both.boardURLs}).render(); len(f.links) != 2 || header(f) != " TO DO  Mac · Tailscale · n" {
		t.Errorf("after the error: %q %v", header(f), f.links)
	}

	// A link the pane cuts off isn't one: past the width, or at it with … in its last column
	for _, c := range []struct {
		width int
		stale bool
		links int
	}{{20, false, 1}, {23, false, 2}, {23, true, 1}} {
		m := both
		m.snap.width = c.width
		if c.stale {
			m.needsErr = errors.New("boom")
		}
		if f := m.render(); len(f.links) != c.links {
			t.Errorf("width %d stale %v: links %v", c.width, c.stale, f.links)
		}
	}
}

// The boards are looked up at start and again after each lookup, every boardsInterval; none without a lookup.
func TestBoardsLookup(t *testing.T) {
	var calls []answerCall
	m := needsModel(&calls)
	if m.readBoards() != nil {
		t.Error("a lookup without one")
	}
	n := 0
	m.boards = func() (BoardURLs, error) { n++; return BoardURLs{Tailnet: tailnetURL}, nil }
	if _, cmd := m.Update(boardsMsg{}); cmd == nil {
		t.Error("a lookup schedules no next one")
	}
	_, cmd := m.Update(boardsTickMsg{})
	if cmd == nil {
		t.Fatal("tick: no lookup")
	}
	if msg, ok := cmd().(boardsMsg); !ok || n != 1 || msg.urls.Tailnet != tailnetURL {
		t.Errorf("tick: %v after %d lookups", msg, n)
	}
}
