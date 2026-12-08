package todo

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

// unreadable are projects.toml contents its OpenBot switch can't be read from; "" for no file.
var unreadable = map[string]string{
	"missing":     "",
	"broken":      "[[project]]\nname = 'x'\n",
	"empty":       "\n",
	"no projects": "bot_all = true\n",
}

func breakConfig(t *testing.T, content string) {
	t.Helper()
	path, err := config.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if content == "" {
		err = os.Remove(path)
	} else {
		err = os.WriteFile(path, []byte(content), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenBotUnreadableConfigKeepsEnrolledListOn(t *testing.T) {
	for name, content := range unreadable {
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(true)
			now := time.Now()
			own := as(s, "boss:boss-trial")
			ask := Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}, Type: "taste"}
			if _, err := own.Add(ask, now); err != nil {
				t.Fatal(err)
			}
			breakConfig(t, content)
			for change, run := range managerChanges(s, now) {
				if err := run(); !errors.Is(err, ErrBotAsk) {
					t.Errorf("manager's %s: %v", change, err)
				}
			}
			untyped := Item{Text: "New?", Options: ask.Options}
			if _, err := own.Add(untyped, now); err == nil || !strings.Contains(err.Error(), "--type") {
				t.Errorf("boss's ask without a type: %v", err)
			}
			if !BotOn("boss-trial", "/tmp/test-socket") || BotOn("boss-trial", "/tmp/other-socket") {
				t.Error("BotOn doesn't follow the enrolled list of its server")
			}
			if _, err := s.BotRead(0, 0, now); !errors.As(err, new(BotConfigError)) {
				t.Errorf("bot read: %v", err)
			}
			if _, err := s.AnswerPick(1, "Go?", "Yes", "", "", 0, now); err != nil {
				t.Fatal(err)
			}
			enable(true)
			readBotRows(t, s, now, "ask", "answer")
		})
	}
}

func TestOpenBotUnreadableConfigWithAnotherServersJournal(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	id, err := s.Add(Item{Text: "Go?", Options: []string{"Yes", "No"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(botDir(s), "source")
	bound, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("other.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	breakConfig(t, unreadable["broken"])
	if _, err := s.AnswerPick(id, "Go?", "Yes", "", "", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, bound, 0o600); err != nil {
		t.Fatal(err)
	}
	enable(true)
	readBotRows(t, s, now, "ask", "answer")
}

func TestOpenBotUnreadableConfigIsLogged(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for _, enrolled := range []bool{true, false} {
		s, enable := botProjectFixture(t, "trial")
		enable(enrolled)
		now := time.Now()
		if _, err := s.Add(Item{Text: "Plain work"}, now); err != nil {
			t.Fatal(err)
		}
		breakConfig(t, unreadable["broken"])
		out.Reset()
		if _, err := s.Add(Item{Text: "More work"}, now); err != nil {
			t.Fatal(err)
		}
		want := 0
		if enrolled {
			want = 1
		}
		if got := out.String(); strings.Count(got, "\n") != want || strings.Count(got, "switch not read") != want {
			t.Errorf("enrolled %t: log %q, want %d line(s)", enrolled, got, want)
		}
	}
}

// Under bot_all a name the journal can't take counts as off: the manager keeps its asks and nothing is enrolled.
func TestOpenBotAllLeavesOutNameTheJournalCannotTake(t *testing.T) {
	s, enable := botProjectFixture(t, "group/one")
	enable(false)
	breakConfig(t, "bot_all = true\n[[project]]\nname = 'group/one'\npath = '/tmp/one'\n")
	now := time.Now()
	if _, err := as(s, "boss:boss-group/one").Add(Item{Text: "Go?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(1, "Go?", "Yes", "Yes", ViaManager, 0, now); err != nil {
		t.Errorf("manager's relay: %v", err)
	}
	if page, err := s.BotRead(0, 0, now); err != nil || page.Enabled || s.BotOn() {
		t.Errorf("bot read: %+v, %v", page, err)
	}
}

func TestOpenBotEmptyAnswerNeedsNoJournalRows(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	if _, err := s.Add(Item{Text: "Go?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(botDir(s), "source"), s.path} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if page, err := s.BotRead(0, 100, now); !errors.Is(err, openbot.ErrNoSource) {
		t.Errorf("rows without a binding: %+v, %v", page, err)
	}
	if err := os.Truncate(botLog(s), 0); err != nil {
		t.Fatal(err)
	}
	if page, err := s.BotRead(0, 100, now); err != nil || !page.Enabled || !page.Empty {
		t.Errorf("empty journal without a binding: %+v, %v", page, err)
	}
}
