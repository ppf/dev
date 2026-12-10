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

// Trap 2: with recording on everywhere (bot off), an unreadable projects.toml must NOT lock the manager out.
func TestRecordTrap2UnreadableConfigDoesNotLockManagerOut(t *testing.T) {
	for name, content := range unreadable {
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(false)
			now := time.Now()
			ask := Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"}
			if _, err := as(s, "boss:boss-trial").Add(ask, now); err != nil {
				t.Fatal(err)
			}
			// Verify recording is active (Enabled=true) while BotLeads=false.
			f, err := s.read()
			if err != nil || f.OpenBot == nil || !f.OpenBot.Enabled || f.OpenBot.BotLeads {
				t.Fatalf("unexpected flags before outage: %+v, %v", f.OpenBot, err)
			}
			breakConfig(t, content)
			if s.BotOn() || BotOn("boss-trial", "/tmp/test-socket") {
				t.Fatal("BotOn returned true during outage for a bot-off recorded list")
			}
			// Manager can settle and answer during config outage, and both are recorded.
			if _, err := s.Settle(1, "Go?", "Yes", testReason("cheap"), func(Item) bool { return false }, now.Add(time.Second)); err != nil {
				t.Fatalf("manager settle refused during outage: %v", err)
			}
			id2, err := s.Add(Item{Text: "Next?", Options: ask.Options}, now.Add(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.AnswerPick(id2, "Next?", "Yes", "Yes", ViaManager, 0, now.Add(3*time.Second)); err != nil {
				t.Fatalf("manager relay refused during outage: %v", err)
			}
			// Take-over is still allowed during config outage for a bot-off recorded list.
			other, err := BotStore("other", "/tmp/test-socket")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := other.Add(Item{Text: "Other work"}, now.Add(4*time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.TakeOver(other, now.Add(5*time.Second)); err != nil {
				t.Fatalf("take-over refused during outage: %v", err)
			}
			rows := readOffRows(t, s, now.Add(6*time.Second), "ask", "settle", "ask", "answer")
			if rows[1].Actor != "manager" || rows[3].Actor != "manager" {
				t.Fatalf("unexpected actors: %+v", rows)
			}
		})
	}
}

func TestRecordInvalidAndAliasingProjectNames(t *testing.T) {
	t.Run("invalid name", func(t *testing.T) {
		var out bytes.Buffer
		log.SetOutput(&out)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		s, enable := botProjectFixture(t, "group/one")
		enable(false)
		now := time.Now()
		if _, err := s.Add(Item{Text: "Go?", Options: []string{"Yes", "No"}}, now); err != nil {
			t.Fatalf("invalid project name blocked list write: %v", err)
		}
		if !strings.Contains(out.String(), "invalid project name") {
			t.Errorf("expected log for invalid project name, got %q", out.String())
		}
	})

	t.Run("case-only pair in config", func(t *testing.T) {
		var out bytes.Buffer
		log.SetOutput(&out)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		upper, enable := botProjectFixture(t, "Alpha")
		enable(false)
		breakConfig(t, "[[project]]\nname = 'Alpha'\npath = '/tmp/a1'\n[[project]]\nname = 'alpha'\npath = '/tmp/a2'\n")
		lower, err := BotStore("alpha", "/tmp/test-socket")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		for _, s := range []Store{upper, lower} {
			out.Reset()
			if _, err := s.Add(Item{Text: "Go?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatalf("%s write failed: %v", s.boss, err)
			}
			if !strings.Contains(out.String(), "shares journal directory") {
				t.Errorf("%s: expected alias log, got %q", s.boss, out.String())
			}
			if _, err := os.Stat(botLog(s)); !os.IsNotExist(err) {
				t.Errorf("%s should not have created a journal", s.boss)
			}
		}
	})

	t.Run("unicode-equivalent pair in config", func(t *testing.T) {
		var out bytes.Buffer
		log.SetOutput(&out)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		composed := "caf\u00e9"
		decomposed := "cafe\u0301"
		s1, enable := botProjectFixture(t, composed)
		enable(false)
		breakConfig(t, "[[project]]\nname = '"+composed+"'\npath = '/tmp/c1'\n[[project]]\nname = '"+decomposed+"'\npath = '/tmp/c2'\n")
		s2, err := BotStore(decomposed, "/tmp/test-socket")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		for _, s := range []Store{s1, s2} {
			out.Reset()
			if _, err := s.Add(Item{Text: "Go?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatalf("%s write failed: %v", s.boss, err)
			}
			if !strings.Contains(out.String(), "shares journal directory") {
				t.Errorf("%s: expected alias log, got %q", s.boss, out.String())
			}
		}
		if _, err := os.Stat(botLog(s1)); !os.IsNotExist(err) {
			t.Errorf("Unicode-equivalent pair should not create a journal")
		}
	})

	t.Run("unicode-equivalent pair without config returns ErrAlias not ErrSource", func(t *testing.T) {
		composed := "caf\u00e9"
		decomposed := "cafe\u0301"
		s1, enable := botProjectFixture(t, composed)
		enable(false)
		breakConfig(t, "")
		s2, err := BotStore(decomposed, "/tmp/test-socket")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if _, err := s1.Add(Item{Text: "First?", Options: []string{"Yes", "No"}}, now); err != nil {
			t.Fatal(err)
		}
		// Check whether the underlying filesystem folds NFC/NFD (macOS APFS/HFS+).
		st1, err1 := os.Stat(botDir(s1))
		st2, err2 := os.Stat(botDir(s2))
		if err1 == nil && err2 == nil && os.SameFile(st1, st2) {
			var out bytes.Buffer
			log.SetOutput(&out)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			if _, err := s2.Add(Item{Text: "Second?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatalf("second list write failed: %v", err)
			}
			f, err := s2.read()
			if err != nil || f.OpenBot != nil {
				t.Fatalf("aliased list piled up journal state: %+v, %v", f.OpenBot, err)
			}
			if _, err := s2.ReadJournal(now); !errors.Is(err, openbot.ErrAlias) {
				t.Fatalf("expected ErrAlias, got %v", err)
			}
		}
	})
}
