package cmd

import (
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/itemview"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// dev todo show's popup runs a left press on an option as its key; a release or a right press does nothing.
func TestShowClick(t *testing.T) {
	var answered []string
	acts := itemview.Actions{Answer: func(_ string, _ int, _, a string) (string, error) {
		answered = append(answered, a)
		return "answered", nil
	}}
	it := itemview.Item{Boss: "boss-dev", Shown: todo.Shown{ID: 4, Text: "Merge?", Status: sidebar.StatusDecide, Options: []string{"Merge", "Wait"}}}
	var s tea.Model = showModel{m: itemview.New(it, acts, false)}
	s, _ = s.Update(tea.WindowSizeMsg{Width: itemview.Width, Height: 30})
	y := -1
	for i, l := range strings.Split(ansi.Strip(s.View()), "\n") {
		if strings.Contains(l, "2    Wait") {
			y = i
		}
	}
	if y < 0 {
		t.Fatalf("❌ no Wait line:\n%s", ansi.Strip(s.View()))
	}
	for _, ms := range []tea.MouseMsg{{X: 5, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease}, {X: 5, Y: y, Button: tea.MouseButtonRight, Action: tea.MouseActionPress}} {
		if _, cmd := s.Update(ms); cmd != nil {
			t.Errorf("❌ %v acted", ms)
		}
	}
	s, cmd := s.Update(tea.MouseMsg{X: 5, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	if cmd == nil {
		t.Fatal("❌ left press on Wait ran nothing")
	}
	s, cmd = s.Update(cmd())
	if len(answered) != 1 || answered[0] != "Wait" || !s.(showModel).m.Done || cmd == nil {
		t.Errorf("❌ answered %v, done %v", answered, s.(showModel).m.Done)
	}
}

// Outside a terminal and with no --client dev todo show prints at once instead of waiting on a popup; --client keeps it.
// Inside an agent's session (outside its popup) it always prints, even in a PTY or with --client.
func TestShowPrints(t *testing.T) {
	orig := hasTerminal
	t.Cleanup(func() { hasTerminal = orig })
	clearAgent := func(t *testing.T) {
		t.Helper()
		t.Setenv("CLAUDECODE", "")
		t.Setenv(agent.MarkerEnv, "")
		t.Setenv(agent.OpenBotMarkerEnv, "")
		t.Setenv(agent.BotMarkerEnv, "")
		t.Setenv(showGuard, "")
	}
	clearAgent(t)
	for _, tt := range []struct {
		terminal bool
		given    bool
		want     bool
	}{{false, false, true}, {true, false, false}, {false, true, false}, {true, true, false}} {
		hasTerminal = func() bool { return tt.terminal }
		if got := showPrints(tt.given); got != tt.want {
			t.Errorf("❌ terminal %v, --client given %v: prints %v, want %v", tt.terminal, tt.given, got, tt.want)
		}
	}
	for _, mark := range []struct{ key, val string }{
		{"CLAUDECODE", "1"},
		{agent.MarkerEnv, agent.Agy},
		{agent.MarkerEnv, agent.Codex},
		{agent.OpenBotMarkerEnv, "1"},
		{agent.BotMarkerEnv, "1"},
	} {
		t.Run(mark.key+"="+mark.val, func(t *testing.T) {
			clearAgent(t)
			t.Setenv(mark.key, mark.val)
			for _, terminal := range []bool{false, true} {
				hasTerminal = func() bool { return terminal }
				for _, given := range []bool{false, true} {
					if !showPrints(given) {
						t.Errorf("❌ %s=%s terminal=%v --client=%v: got false, want true", mark.key, mark.val, terminal, given)
					}
				}
			}
			// Inside its own popup (showGuard set), inherited agent env vars do not force print mode.
			t.Setenv(showGuard, "1")
			hasTerminal = func() bool { return true }
			if showPrints(false) {
				t.Errorf("❌ %s=%s inside popup: got true, want false", mark.key, mark.val)
			}
		})
	}
}

// dev todo board refuses to open a popup from an agent's session (even in a PTY or with --client).
func TestTodoBoardRefusedInAgent(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv(boardGuard, "")
	for _, mark := range []struct{ key, val string }{
		{"CLAUDECODE", "1"},
		{agent.MarkerEnv, agent.Agy},
		{agent.MarkerEnv, agent.Codex},
	} {
		t.Run(mark.key+"="+mark.val, func(t *testing.T) {
			t.Setenv("CLAUDECODE", "")
			t.Setenv(agent.MarkerEnv, "")
			t.Setenv(agent.OpenBotMarkerEnv, "")
			t.Setenv(mark.key, mark.val)
			for _, args := range [][]string{{"todo", "board"}, {"todo", "board", "--client", "/dev/tty1"}} {
				if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
					t.Errorf("❌ %s=%s dev %s: err = %v, want refused in an agent's session", mark.key, mark.val, strings.Join(args, " "), err)
				}
			}
		})
	}
}

// show with only a desktop app boss's id gets the usage: it reads tmux bosses' lists only.
func TestShowDesktopBoss(t *testing.T) {
	if _, _, err := execute(t, "", "todo", "show", "--boss", "local_x", "1"); err == nil || strings.Contains(err.Error(), "--print local_x") || !strings.Contains(err.Error(), "usage: dev todo show <boss> <n>") {
		t.Errorf("show --boss local_x 1: %v, want the usage", err)
	}
}

// popup sets the guard variable and clears all inherited agent markers so tmux server/session env cannot
// trigger the OpenBot or agent gates inside the popup subprocess.
func TestPopupClearsAgentMarkers(t *testing.T) {
	var got []string
	c := tmux.NewFake(func(args []string) (string, error) {
		got = append([]string(nil), args...)
		return "", nil
	})
	if err := popup(c, "/dev/ttys001", "80", "20", showGuard, "'/bin/dev' 'todo' 'show'"); err != nil {
		t.Fatalf("❌ popup: %v", err)
	}
	want := []string{
		"display-popup", "-c", "/dev/ttys001", "-E", "-B", "-s", "bg=terminal,fg=terminal", "-w", "80", "-h", "20",
		"-e", showGuard + "=1",
		"-e", "CLAUDECODE=",
		"-e", agent.MarkerEnv + "=",
		"-e", agent.OpenBotMarkerEnv + "=",
		"-e", agent.BotMarkerEnv + "=",
		"-e", "CODEX_THREAD_ID=", "-e", "CODEX_SANDBOX=", "-e", "ANTIGRAVITY_AGENT=",
		"--", "'/bin/dev' 'todo' 'show'",
	}
	if !slices.Equal(got, want) {
		t.Errorf("❌ popup args = %q, want %q", got, want)
	}
}
