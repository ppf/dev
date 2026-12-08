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
