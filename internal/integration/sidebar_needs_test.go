//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// needsBoss starts the dev boss session boss-a on a stub coordinator and returns its pane, its inbox log and a
// runner of dev as that boss (CLAUDECODE cleared, as the user's).
func needsBoss(t *testing.T, d *devServer) (pane, log string, dev func(argv ...string) string) {
	script := filepath.Join(d.tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	log = filepath.Join(d.tmp, "boss-a.log")
	d.T("new-session", "-d", "-x", "200", "-y", "50", "-s", "boss-a", "bash", script, "", log)
	d.T("set-option", "-t", "=boss-a:", "@dev_herd", "1")
	d.T("set-environment", "-g", "CLAUDECODE", "1")
	pane = d.T("display", "-t", "=boss-a:", "-p", "#{pane_id}")
	cmd := exec.Command(devBin, "state", "idle")
	cmd.Env = d.scriptEnv("TMUX_PANE=" + pane)
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart"}`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("❌ register boss-a: %v %s", err, out)
	}
	waitFor(t, "stub box drawn", func() bool { return strings.Contains(d.T("capture-pane", "-p", "-t", pane), "Try") })
	dev = func(argv ...string) string {
		t.Helper()
		c := exec.Command(devBin, argv...)
		c.Env = d.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE=")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("❌ dev %s: %v %s", strings.Join(argv, " "), err, out)
		}
		return string(out)
	}
	return pane, log, dev
}

// A boss asks a decision: the sidebar's TO DO is its header alone (the board shows it), b goes there and focuses the board's block, and 1
// answers it as dev todo answer does: the item ticks and the boss's inbox gets "you answered". The server carries
// CLAUDECODE, as one started from a Claude session does: the board still answers, as the user.
func TestSidebarNeedsYouAnswer(t *testing.T) {
	d := actServer(t)
	pane, log, dev := needsBoss(t, d)
	dev("todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait")

	// A stale board's answer names the question it showed: another one is refused and the item stays open
	stale := exec.Command(devBin, "todo", "answer", "--question", "Release now?", "boss-a", "1", "Merge")
	stale.Env = d.scriptEnv("TMUX_PANE=", "CLAUDECODE=")
	if out, err := stale.CombinedOutput(); err == nil || !strings.Contains(string(out), "look at the list again") {
		t.Fatalf("❌ answer for another question: %v %s, want refused", err, out)
	}

	previews := d.T("split-window", "-t", pane, "-h", "-l", "90", "-PF", "#{pane_id}", devBin+" boss --previews")
	d.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
	d.T("set-option", "-p", "-t", previews, "@dev_boss_pane", "previews")
	sidebar := actEnsure(d, "boss-a")
	waitScreen(t, d.server, sidebar, "TO DO  Mac off · Tailscale off")
	d.T("select-pane", "-t", sidebar)
	d.T("send-keys", "-t", sidebar, "b")
	waitScreen(t, d.server, previews, "esc cards")
	waitScreen(t, d.server, previews, "1 ★ Merge   2 Wait")
	check(t, "the board focused", d.T("display", "-t", previews, "-p", "#{pane_active}"), "1")
	d.T("send-keys", "-t", previews, "1")
	waitFor(t, "boss-a gets the answer", func() bool {
		data, _ := os.ReadFile(log)
		return strings.Contains(string(data), "- you answered #1 \"Merge #148?\": Merge\n")
	})
	check(t, "ticked with its answer", dev("todo"), "1\t☑\tMerge #148?\tanswered: Merge\n")
	// The sidebar sleeps while no client views it: shown, it reads TO DO at once
	actSwitch(d, "boss-a")
	waitFor(t, "TO DO gone", func() bool { return !strings.Contains(d.T("capture-pane", "-p", "-t", sidebar), "TO DO") })
}

// d on a plain item ticks it as dev todo done does, on the board's TO DO (reached by b on the sidebar) and on the
// sidebar's own: a boss started by a session that is no boss has no board, so its list shows in the sidebar.
func TestNeedsYouTick(t *testing.T) {
	d := actServer(t)
	pane, _, dev := needsBoss(t, d)
	dev("todo", "add", "--no-details", "Call Vince")
	dev("todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait")

	previews := d.T("split-window", "-t", pane, "-h", "-l", "90", "-PF", "#{pane_id}", devBin+" boss --previews")
	d.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
	d.T("set-option", "-p", "-t", previews, "@dev_boss_pane", "previews")
	sidebar := actEnsure(d, "boss-a")
	waitScreen(t, d.server, sidebar, "TO DO  Mac off · Tailscale off")
	d.T("select-pane", "-t", sidebar)
	d.T("send-keys", "-t", sidebar, "b")
	waitScreen(t, d.server, previews, "esc cards")
	t.Logf("board, before:\n%s", d.T("capture-pane", "-p", "-t", previews))
	d.T("send-keys", "-t", previews, "d")
	waitFor(t, "the ask isn't ticked", func() bool {
		return strings.Contains(d.T("capture-pane", "-p", "-t", previews), "d ticks your own item, not an ask")
	})
	d.T("send-keys", "-t", previews, "j")
	waitScreen(t, d.server, previews, "d tick (stays till ticked)")
	d.T("send-keys", "-t", previews, "d")
	waitFor(t, "Call Vince ticked", func() bool { return strings.Contains(dev("todo"), "☑\tCall Vince") })
	waitScreen(t, d.server, previews, "1 need you · 1 mine")
	t.Logf("board, after:\n%s", d.T("capture-pane", "-p", "-t", previews))
}

// The sidebar's own TO DO, for a boss no board covers (one a plain session started): d ticks the plain item.
func TestSidebarNeedsYouTick(t *testing.T) {
	d := actServer(t, "app")
	_, _, dev := needsBoss(t, d)
	d.T("set-option", "-t", "=boss-a:", "@dev_started_by", d.T("display", "-t", "=app:", "-p", "#{session_id}"))
	dev("todo", "add", "--no-details", "Call Vince")
	dev("todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait")
	sidebar := actEnsure(d, "boss-a")
	waitScreen(t, d.server, sidebar, "TO DO  Mac off · Tailscale off")
	d.T("select-pane", "-t", sidebar)
	d.T("send-keys", "-t", sidebar, "n")
	d.T("send-keys", "-t", sidebar, "j")
	waitScreen(t, d.server, sidebar, "d tick (stays till ticked)")
	t.Logf("sidebar, before:\n%s", d.T("capture-pane", "-p", "-t", sidebar))
	d.T("send-keys", "-t", sidebar, "d")
	waitFor(t, "Call Vince ticked", func() bool { return strings.Contains(dev("todo"), "☑\tCall Vince") })
	waitFor(t, "Call Vince gone", func() bool { return !strings.Contains(d.T("capture-pane", "-p", "-t", sidebar), "Call Vince") })
	t.Logf("sidebar, after:\n%s", d.T("capture-pane", "-p", "-t", sidebar))
}

// B on the sidebar opens the board popup on the attached client while a boss's tmux board exists; b goes to the tmux board.
func TestSidebarPopupBoard(t *testing.T) {
	d := actServer(t)
	pane, _, dev := needsBoss(t, d)
	dev("todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait")
	previews := d.T("split-window", "-t", pane, "-h", "-l", "90", "-PF", "#{pane_id}", devBin+" boss --previews")
	d.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
	d.T("set-option", "-p", "-t", previews, "@dev_boss_pane", "previews")
	sidebar := actEnsure(d, "boss-a")
	waitScreen(t, d.server, sidebar, "TO DO  Mac off · Tailscale off")
	out := newServer(t, "")
	out.T("new-session", "-d", "-s", "out", "-x", "160", "-y", "40")
	out.T("send-keys", "-t", "out", "TMUX= tmux -L "+d.socket+" attach -t boss-a", "Enter")
	waitFor(t, "the client attached", func() bool {
		c, _ := d.Try("list-clients", "-F", "#{client_session}")
		return strings.Contains(c, "boss-a")
	})
	d.T("select-pane", "-t", sidebar)
	d.T("send-keys", "-t", sidebar, "B")
	waitScreen(t, out, "out", "TO DO board")
	t.Logf("B popup:\n%s", out.T("capture-pane", "-p", "-t", "out"))
	out.T("send-keys", "-t", "out", "Escape")
	waitFor(t, "popup closed", func() bool { return !strings.Contains(out.T("capture-pane", "-p", "-t", "out"), "TO DO board") })
	d.T("set-option", "-g", "display-time", "5000")
	d.T("send-keys", "-t", sidebar, "K")
	waitScreen(t, out, "out", "Mac web board is off")
	d.T("send-keys", "-t", sidebar, "b")
	waitScreen(t, d.server, previews, "1 ★ Merge   2 Wait")
	waitFor(t, "the board focused", func() bool { return d.T("display", "-t", previews, "-p", "#{pane_active}") == "1" })
	if strings.Contains(out.T("capture-pane", "-p", "-t", "out"), "TO DO board") {
		t.Error("❌ b opened the popup")
	}
}
