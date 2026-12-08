package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// relayCLI is a trial project with the bot on, its closed boss's list, and its switch.
func relayCLI(t *testing.T) (list todo.Store, state string, setBot func(bool)) {
	t.Helper()
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	state = t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	setBot = func(on bool) {
		t.Helper()
		withConfig(t, fmt.Sprintf("[[project]]\nname = \"trial\"\npath = \"/tmp/trial\"\nbot = %t\n", on))
	}
	setBot(true)
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	if list, err = todo.BotStore("trial", socket); err != nil {
		t.Fatal(err)
	}
	return list, state, setBot
}

func addAsk(t *testing.T, list todo.Store) {
	t.Helper()
	if _, err := list.Add(todo.Item{Text: "Run checks?", Options: []string{"Run", "Wait"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func lastEvent(t *testing.T) openbot.Event {
	t.Helper()
	out, _, err := execute(t, "", "bot", "events", "trial", "--after", "0")
	var page struct {
		Events []openbot.Event `json:"events"`
	}
	if err != nil || json.Unmarshal([]byte(out), &page) != nil || len(page.Events) == 0 {
		t.Fatalf("events: %q, %v", out, err)
	}
	return page.Events[len(page.Events)-1]
}

func relayOut(t *testing.T, e openbot.Event, code int, want string) {
	t.Helper()
	out, _, err := execute(t, "", "bot", "relay", "trial", "--ask", e.AskKey, "--rev", fmt.Sprint(e.Rev), "--pick", "Run", "--quote", "Yes")
	got := 0
	if err != nil {
		got = exitCode(err)
	}
	if got != code || out != want+"\n" {
		t.Fatalf("relay of revision %d: exit %d, %s, want exit %d, %s", e.Rev, got, out, code, want)
	}
}

// relayClosed is relay on a list whose boss's tmux server isn't running.
func relayClosed(t *testing.T, list todo.Store, e openbot.Event, code int, want string) {
	t.Helper()
	c := tmux.NewFake(func([]string) (string, error) {
		return "", &tmux.Error{Stderr: "no server running on /x", Err: errors.New("exit status 1")}
	})
	cmd, out := &cobra.Command{}, &strings.Builder{}
	cmd.SetOut(out)
	err := relayTo(cmd, c, list, todo.Relay{Key: e.AskKey, Rev: e.Rev, Pick: "Run", Quote: "Yes"})
	got := 0
	if err != nil {
		got = exitCode(err)
	}
	if got != code || out.String() != want+"\n" {
		t.Fatalf("relay of revision %d: exit %d, %s, want exit %d, %s", e.Rev, got, out, code, want)
	}
}

const relayOff = `{"error":"OpenBot is off for this project","committed":false}`

// A relay refused as the bot is off is enough for the ask to get a new revision once it is on.
func TestOpenBotRelayRefusedWhileOff(t *testing.T) {
	list, _, setBot := relayCLI(t)
	addAsk(t, list)
	old := lastEvent(t)
	setBot(false)
	relayOut(t, old, 3, relayOff)
	setBot(true)
	relayOut(t, old, 3, `{"error":"stale ask","committed":false}`)
	fresh := lastEvent(t)
	if fresh.AskKey != old.AskKey || fresh.Rev != old.Rev+1 {
		t.Fatalf("after the switch: %+v, was %+v", fresh, old)
	}
	relayClosed(t, list, fresh, 0, `{"seq":3,"delivery":"queued"}`)
}

func TestOpenBotRelayWhileOffEnrolsNothing(t *testing.T) {
	list, state, setBot := relayCLI(t)
	setBot(false)
	e := openbot.Event{AskKey: "key", Rev: 1}
	files := func() string {
		t.Helper()
		var b strings.Builder
		if err := filepath.WalkDir(state, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			fmt.Fprintf(&b, "%s: %s\n", path, data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	relayOut(t, e, 3, relayOff)
	if got := files(); got != "" {
		t.Fatalf("no list yet, the refused relay left:\n%s", got)
	}
	addAsk(t, list)
	before := files()
	relayOut(t, e, 3, relayOff)
	if got := files(); got != before {
		t.Fatalf("a list never enrolled changed:\n%s\nwas\n%s", got, before)
	}
}

// The answer is in and its journal row isn't: the receipt says committed, and the same relay again gives the plain one.
func TestOpenBotRelayCommittedBeforeItsRow(t *testing.T) {
	list, _, _ := relayCLI(t)
	addAsk(t, list)
	e := lastEvent(t)
	faulty := list.WithFault(func(phase string) error {
		if phase == "append" {
			return errors.New("journal full")
		}
		return nil
	})
	relayClosed(t, faulty, e, 1, `{"seq":2,"delivery":"queued","error":"journal full","committed":true}`)
	relayClosed(t, list, e, 0, `{"seq":2,"delivery":"queued"}`)
	if last := lastEvent(t); last.Seq != 2 || last.Type != "answer" {
		t.Fatalf("journal after the retry: %+v", last)
	}
}
