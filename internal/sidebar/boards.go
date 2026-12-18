package sidebar

import (
	"cmp"
	"fmt"
	"os/exec"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// LocalBoard is the web board on dev serve's default loopback bind.
const LocalBoard = "http://127.0.0.1:8417/manager"

// boardsInterval is how often the web boards are looked up again: each lookup is a health call.
const boardsInterval = 30 * time.Second

const underline = "\033[4m"

// BoardURLs are the web boards a dev serve answers on: this Mac's loopback and the tailnet; "" for none.
type BoardURLs struct{ Mac, Tailnet string }

// boardsMsg is a finished lookup, or why it failed.
type boardsMsg struct {
	urls BoardURLs
	err  error
}

type boardsTickMsg struct{}

// readBoards looks the web boards up off the update loop; none without a lookup.
func (m Model) readBoards() tea.Cmd {
	if m.boards == nil {
		return nil
	}
	lookup := m.boards
	return func() tea.Msg {
		urls, err := lookup()
		return boardsMsg{urls: urls, err: err}
	}
}

func boardsTick() tea.Cmd {
	return tea.Tick(boardsInterval, func(time.Time) tea.Msg { return boardsTickMsg{} })
}

// openURL shows url in the default browser (a test seam).
var openURL = func(url string) error {
	if out, err := exec.Command("open", url).CombinedOutput(); err != nil {
		return fmt.Errorf("open %s: %s", url, cmp.Or(strings.TrimSpace(string(out)), err.Error()))
	}
	return nil
}

// macBoard uses the default until a lookup gives the Mac board's URL, or a successful one confirms it is off.
func (m Model) macBoard() string {
	if !m.boardsRead || (m.boardsErr != nil && m.boardURLs.Mac == "") {
		return LocalBoard
	}
	return m.boardURLs.Mac
}

// webBoard opens the Mac web board as the header's Mac link does; with none answering it shows that on the bottom row.
func (m Model) webBoard() (tea.Model, tea.Cmd) {
	url, client := m.macBoard(), m.client()
	if url == "" {
		showMessage(m.c, client, "Mac web board is off")
		return m, nil
	}
	return m, m.runAction(client, func() error { return openURL(url) })
}

// boardLinks is the TO DO header's links after head: the Mac board and the tailnet board, each greyed "off" while
// none answers there; a failed lookup links the Mac board it found, else the default (LocalBoard), and mutes "Tailscale error".
func (m Model) boardLinks(head string) (string, []link) {
	var links []link
	add := func(label, url string) {
		if url == "" {
			head += faint + label + " off" + reset
			return
		}
		from := ansi.StringWidth(head)
		links = append(links, link{from: from, to: from + ansi.StringWidth(label), url: url, board: true})
		head += underline + label + reset
	}
	head += "  "
	add("Mac", m.macBoard())
	if m.boardsErr != nil {
		return head + muted + " · Tailscale error" + reset, links
	}
	head += muted + " · " + reset
	add("Tailscale", m.boardURLs.Tailnet)
	return head, links
}
