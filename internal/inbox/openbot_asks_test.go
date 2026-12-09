package inbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestOpenBotManagerNoticesAndReminders(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := config.DefaultPath()
	mustBotTest(t, err)
	mustBotTest(t, os.MkdirAll(filepath.Dir(path), 0o700))
	setBot := func(on bool) {
		t.Helper()
		mustBotTest(t, os.WriteFile(path, fmt.Appendf(nil,
			"[[project]]\nname = \"one\"\npath = \"/x\"\nbot = %t\n[[project]]\nname = \"two\"\npath = \"/y\"\nbot = %t\n[[project]]\nname = \"plain\"\npath = \"/z\"\n", on, on), 0o600))
	}
	now := time.Now()
	b := testBox(t)
	for _, boss := range []string{"boss-one", "boss-two", "boss-plain"} {
		for _, n := range []Note{
			{Worker: boss, Kind: WaitsOnYou, Text: "#1 Go?" + askOptions + "Yes / No)", Key: boss + "ask"},
			{Worker: boss, Kind: WaitsOnYou, Text: "#2 Send the mail", Key: boss + "item"},
			{Worker: boss, Kind: WaitsOnYou, Text: "#4 Check display (options: dark mode)", Key: boss + "work", Item: itemWork},
			{Worker: boss, Kind: WaitsOnYou, Text: "#5 Marked?", Key: boss + "marked", Item: itemAsk},
			{Worker: boss, Kind: AskAnswered, Text: "#3 done: \"Ship?\": Yes", Key: boss + "answered"},
			{Worker: boss, Kind: Finished, Text: "status", Key: boss + "finished"},
		} {
			_, err := b.Add(n, time.Time{})
			mustBotTest(t, err)
		}
	}
	waiting := func() string {
		t.Helper()
		s, err := b.read()
		mustBotTest(t, err)
		var keys []string
		for _, n := range s.Notes {
			keys = append(keys, strings.TrimPrefix(n.Key, "boss-"))
		}
		return strings.Join(keys, " ")
	}
	setBot(false)
	all := waiting()
	mustBotTest(t, b.withdrawBotAsks())
	if got := waiting(); got != all {
		t.Fatalf("bot off dropped notes: %s", got)
	}

	asks := []agent.Pick{{Question: "one #1: Go?", Answer: "Yes"}, {Question: "boss-two #1: Go?", Answer: "Yes"}, {Question: "plain #1: Go?", Answer: "Yes"}}
	mustBotTest(t, b.Picked(asks, now))
	mustBotTest(t, b.SetAsking([]Asking{{Boss: "boss-one", ID: 4, Text: "Marked?", At: now.Unix()}, {Boss: "boss-plain", ID: 5, Text: "Marked?", At: now.Unix()}}))
	owed := func(want ...string) {
		t.Helper()
		got, err := owedLines(b, now)
		mustBotTest(t, err)
		for _, line := range []string{`"one #1: Go?"`, `"boss-two #1: Go?"`, `"plain #1: Go?"`, "boss-one #4", "boss-plain #5"} {
			if strings.Contains(got, line) != strings.Contains(strings.Join(want, "\n"), line) {
				t.Errorf("reminder of %s: %s", line, got)
			}
		}
	}
	owed(`"one #1: Go?"`, `"boss-two #1: Go?"`, `"plain #1: Go?"`, "boss-one #4", "boss-plain #5")
	setBot(true)
	owed(`"plain #1: Go?"`, "boss-plain #5")
	mustBotTest(t, b.withdrawBotAsks())
	if got, want := waiting(), "oneitem onework onefinished twoitem twowork twofinished plainask plainitem plainwork plainmarked plainanswered plainfinished"; got != want {
		t.Fatalf("notes left with bot on:\n%s\nwant\n%s", got, want)
	}
	setBot(false)
	owed(`"one #1: Go?"`, `"boss-two #1: Go?"`, `"plain #1: Go?"`, "boss-one #4", "boss-plain #5")
}

// With projects.toml gone, the manager gets nothing of a list enrolled on its own server.
func TestOpenBotManagerRemindersWithoutConfig(t *testing.T) {
	_, s, _, now := botMessageFixture(t)
	_, err := s.Add(todo.Item{Text: "Go?", Options: []string{"Yes", "No"}}, now)
	mustBotTest(t, err)
	b, err := Open(botTestSocket, "$3-1")
	mustBotTest(t, err)
	for _, boss := range []string{"boss-trial", "boss-off"} {
		_, err = b.Add(Note{Worker: boss, Kind: WaitsOnYou, Text: "#1 Go?" + askOptions + "Yes / No)", Key: boss}, time.Time{})
		mustBotTest(t, err)
	}
	mustBotTest(t, b.Picked([]agent.Pick{{Question: "trial #1: Go?", Answer: "Yes"}, {Question: "off #1: Go?", Answer: "Yes"}}, now))
	mustBotTest(t, b.SetAsking([]Asking{{Boss: "boss-trial", ID: 4, Text: "Marked?", At: now.Unix()}, {Boss: "boss-off", ID: 5, Text: "Marked?", At: now.Unix()}}))
	path, err := config.DefaultPath()
	mustBotTest(t, err)
	mustBotTest(t, os.Remove(path))

	got, err := owedLines(b, now)
	mustBotTest(t, err)
	for line, want := range map[string]bool{`"trial #1: Go?"`: false, `"off #1: Go?"`: true, "boss-trial #4": false, "boss-off #5": true} {
		if strings.Contains(got, line) != want {
			t.Errorf("reminder of %s, want %t: %s", line, want, got)
		}
	}
	mustBotTest(t, b.withdrawBotAsks())
	st, err := b.read()
	mustBotTest(t, err)
	if len(st.Notes) != 1 || st.Notes[0].Worker != "boss-off" {
		t.Errorf("notes left: %+v", st.Notes)
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch {
		case args[0] == "display-message" && args[3] == "%5":
			return tmux.FormatRow(Manager, "boss-trial", "", "", "", "", "1"), nil
		case args[0] == "display-message":
			return tmux.FormatRow("$3", "1", Manager, "1", "", botTestSocket), nil
		}
		return "", nil
	})
	if queued, _, err := WaitsOn(c, control.RealClock, "%5", 1, "Go?", []string{"Yes", "No"}, true); queued || err != nil {
		t.Errorf("WaitsOn = %t, %v", queued, err)
	}
	if queued, _, err := AnsweredUp(c, control.RealClock, "%5", todo.Item{ID: 1, Text: "Go?"}, Note{Text: "#1 Go?: Yes"}); queued || err != nil {
		t.Errorf("AnsweredUp = %t, %v", queued, err)
	}
	if as, err := ManagerAsking(c, now); err != nil || len(as) != 1 || as[0].Boss != "boss-off" {
		t.Errorf("ManagerAsking = %+v, %v", as, err)
	}
}
