package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// clearCaller applies @dev_boss_inbox=off and session_attached!=0 only to auto-adopted bosses (StartedBy == ""),
// leaving manager-started bosses (StartedBy == "manager") allowed as before.
func TestClearCallerAutoAdoptedGuards(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("TMUX_PANE", "%1")

	makeFake := func(inboxOff, attached, errOn string) *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			if args[0] != "display-message" {
				return "", nil
			}
			switch args[len(args)-1] {
			case "#{session_name}":
				return "manager\n", nil
			case "#{@dev_boss_inbox}":
				if errOn == "inbox" {
					return "", errors.New("tmux inbox error")
				}
				return inboxOff + "\n", nil
			case "#{session_attached}":
				if errOn == "attached" {
					return "", errors.New("tmux attached error")
				}
				return attached + "\n", nil
			}
			return "", nil
		})
	}

	unstarted := control.Agent{Session: "boss-app", Pane: "%2", Boss: true}
	if err := clearCaller(makeFake("off", "0", ""), unstarted); err == nil || !strings.Contains(err.Error(), "@dev_boss_inbox=off") {
		t.Errorf("unstarted inbox=off: got %v, want @dev_boss_inbox=off", err)
	}
	if err := clearCaller(makeFake("", "1", ""), unstarted); err == nil || !strings.Contains(err.Error(), "client attached") {
		t.Errorf("unstarted attached=1: got %v, want client attached", err)
	}
	if err := clearCaller(makeFake("", "0", "attached"), unstarted); err == nil || !strings.Contains(err.Error(), "tmux attached error") {
		t.Errorf("unstarted attached error: got %v, want fail-closed error", err)
	}
	if err := clearCaller(makeFake("", "0", ""), unstarted); err != nil {
		t.Errorf("unstarted detached & inbox on: got %v, want nil", err)
	}

	started := control.Agent{Session: "boss-app", Pane: "%2", Boss: true, StartedBy: "manager"}
	if err := clearCaller(makeFake("off", "1", ""), started); err != nil {
		t.Errorf("manager-started boss with inbox=off & attached=1: got %v, want nil", err)
	}
}

// tellWorkDone skips @dev_boss_inbox=off only for auto-adopted bosses (StartedBy == ""), not manager-started bosses.
func TestTellWorkDoneInboxOffScope(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	sock := "/tmp/tmux-test/workdone-scope"

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	at := time.Unix(10_000, 0)
	runCase := func(startedBy, inboxOff, on string, options ...string) bool {
		c := tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "#{@dev_started_by}"):
				return tmux.FormatRow(startedBy, inboxOff), nil
			case args[0] == "display-message" && strings.Contains(joined, "#{socket_path}") && !strings.Contains(joined, "@dev_boss_inbox"):
				return sock + "\n", nil
			case args[0] == "has-session" && strings.Contains(joined, "=manager:"):
				// Manager closed -> ErrNoRecipient -> AddPendingNote path
				return "", errors.New("can't find session: manager")
			}
			return "", nil
		})
		var warn bytes.Buffer
		at = at.Add(time.Second)
		tellWorkDone(c, "boss-app", []todo.Shown{{ID: 1, Text: "Ship it", On: on, Options: options}}, "done", at, &warn)
		if warn.Len() > 0 {
			t.Fatalf("unexpected warn: %s", warn.String())
		}
		var got int
		if err := inbox.DrainPending(sock, inbox.Manager, func(notes []inbox.Note) error {
			got = len(notes)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got > 0
	}

	if runCase("", "off", "") {
		t.Error("auto-adopted boss with inbox=off should NOT send WorkDone")
	}
	if !runCase("manager", "off", "") {
		t.Error("manager-started boss with inbox=off SHOULD still send WorkDone")
	}
	// An ask that goes to OpenBot is kept from the manager, its answer too
	for _, bot := range []bool{false, true} {
		path, err := config.DefaultPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755),
			os.WriteFile(path, fmt.Appendf(nil, "[[project]]\nname = \"app\"\npath = %q\nbot = %t\n", t.TempDir(), bot), 0o600)); err != nil {
			t.Fatal(err)
		}
		if got := runCase("manager", "", "", "Yes", "No"); got == bot {
			t.Errorf("bot = %t: an ask's tick told the manager: %t", bot, got)
		}
		if !runCase("manager", "", "worker-x", "Yes", "No") {
			t.Errorf("bot = %t: the tick of an ask on a worker SHOULD tell the manager", bot)
		}
		if !runCase("manager", "", "") {
			t.Errorf("bot = %t: a plain item's tick SHOULD tell the manager", bot)
		}
	}
}
