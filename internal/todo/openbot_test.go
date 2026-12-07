package todo

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

func botProjectFixture(t *testing.T, name string) (Store, func(bool)) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := config.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	switchTo := func(on bool) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, fmt.Appendf(nil, "[[project]]\nname = %q\npath = %q\nbot = %t\n", name, t.TempDir(), on), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := BotStore(name, "/tmp/test-socket")
	if err != nil {
		t.Fatal(err)
	}
	return s, switchTo
}

func readBotRows(t *testing.T, s Store, now time.Time, want ...string) []openbot.Event {
	t.Helper()
	page, err := s.BotRead(0, 500, now)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for i, row := range page.Events {
		types = append(types, row.Type)
		if row.Seq != uint64(i+1) || row.Project != s.botProject() {
			t.Fatalf("row %d: %+v", i+1, row)
		}
	}
	if !slices.Equal(types, want) || page.Tail != uint64(len(want)) {
		t.Fatalf("journal types %v (tail %d), want %v", types, page.Tail, want)
	}
	return page.Events
}

func TestOpenBotJournalTransitions(t *testing.T) {
	s, enable := botProjectFixture(t, "sample")
	now := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	ask := Item{Text: "Choose?", Options: []string{"Yes | initial (Recommended)", "No"}, Details: "First\nsecond"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	enable(false)
	original, err := s.Add(ask, now)
	must(err)
	_, err = s.Decide(Item{Text: "Historical?", Options: ask.Options}, "history reason", now.Add(time.Second))
	must(err)
	enable(true)
	rows := readBotRows(t, s, now.Add(2*time.Second), "ask", "settle")
	key := rows[0].AskKey
	if key == "" || rows[0].Rev != 1 || rows[0].Via != "baseline" ||
		!strings.Contains(string(rows[1].Data), `"baseline":true`) {
		t.Fatalf("unexpected baseline: %s %s", rows[0].Data, rows[1].Data)
	}
	readBotRows(t, s, now.Add(3*time.Second), "ask", "settle")
	ask.Options = []string{"Yes | revised (Recommended)", "No"}
	_, err = s.ReplaceAsk(original, ask, now.Add(4*time.Second))
	must(err)
	_, err = s.ReplaceAsk(original, ask, now.Add(5*time.Second))
	must(err)
	must(s.Withdraw(original, ask.Text, "no longer needed", now.Add(6*time.Second)))
	reopened, err := s.Reopen(original, ask.Text, now.Add(8*time.Second))
	must(err)
	_, err = s.AnswerPick(reopened.ID, ask.Text, "Yes", "", ViaPage, 0, now.Add(9*time.Second))
	must(err)

	other, err := s.Add(Item{Text: "Manager?", Options: ask.Options, Obvious: "pre-agreed"}, now.Add(10*time.Second))
	must(err)
	_, err = s.Settle(other, "Manager?", "Yes", "", func(Item) bool { return false }, now.Add(11*time.Second))
	must(err)
	_, _, err = s.Overrule(other, "Manager?", "No", ViaPage, now.Add(12*time.Second))
	must(err)

	rows = readBotRows(t, s, now.Add(13*time.Second), "ask", "settle", "ask_changed", "ask_changed", "ask_changed", "answer", "ask", "settle", "overrule")
	for index, rev := range map[int]uint64{2: 2, 3: 3, 4: 4, 5: 4} {
		if row := rows[index]; row.AskKey != key || row.Rev != rev {
			t.Fatalf("row %d: key %q rev %d", index+1, row.AskKey, row.Rev)
		}
	}
	for i, fields := range map[int][]string{
		2: {`"detail":"revised"`, `"recommended":false`, `"decision_type":null`},
		3: {`"state":"withdrawn"`, `"detail":"revised"`},
		4: {`"state":"open"`}, 5: {`"pick":"Yes"`, `"reason":null`},
		7: {`"kind":"settle"`, `"reason":"pre-agreed"`, `"obvious":"pre-agreed"`},
		8: {`"decision_seq":8`, `"was":"Yes"`, `"pick":"No"`},
	} {
		for _, field := range fields {
			if !strings.Contains(string(rows[i].Data), field) {
				t.Errorf("row %d missing %s: %s", i+1, field, rows[i].Data)
			}
		}
	}
	if rows[5].Actor != "user" || rows[5].Via != "page" || rows[7].Actor != "manager" || rows[8].Via != "page" {
		t.Fatalf("incorrect provenance: %+v", rows)
	}
	page, err := s.BotRead(3, 2, now.Add(14*time.Second))
	must(err)
	if len(page.Events) != 2 || page.Events[0].Seq != 4 || page.Events[1].Seq != 5 {
		t.Fatalf("unexpected page: %+v", page)
	}
	page, err = s.BotRead(9, 2, now.Add(15*time.Second))
	must(err)
	if page.Events == nil || len(page.Events) != 0 {
		t.Fatalf("unexpected tail: %+v", page)
	}
}

func TestOpenBotJournalFaults(t *testing.T) {
	for _, phase := range []string{"list", "append", "ack", "torn"} {
		t.Run(phase, func(t *testing.T) {
			s, enable := botProjectFixture(t, "fault")
			enable(true)
			now := time.Now()
			readBotRows(t, s, now)
			log := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", "fault", "events.jsonl")
			testError := errors.New("injected fault")
			faulty := s
			faulty.journalHooks = &journalHooks{fault: func(at string) error {
				if at == phase || phase == "torn" && at == "append" {
					return testError
				}
				return nil
			}}
			_, err := faulty.Add(Item{Text: "Durable?", Options: []string{"Yes", "No"}}, now)
			if phase == "list" {
				if !errors.Is(err, testError) {
					t.Fatalf("list failure: %v", err)
				}
				readBotRows(t, s, now)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			f, err := s.read()
			if err != nil || len(f.OpenBot.Pending) != 1 {
				t.Fatalf("expected a committed pending operation: %+v, %v", f.OpenBot, err)
			}
			if phase == "torn" {
				b, err := json.Marshal(f.OpenBot.Pending[0])
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(log, b[:len(b)/2], 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rows := readBotRows(t, s, now, "ask")
			if rows[0].AskKey != f.OpenBot.Pending[0].AskKey {
				t.Fatal("event identity changed during recovery")
			}
			readBotRows(t, s, now, "ask")
			f, err = s.read()
			if err != nil || f.OpenBot.Ack != 1 || len(f.OpenBot.Pending) != 0 {
				t.Fatalf("expected acknowledged row: %+v, %v", f.OpenBot, err)
			}
		})
	}
}

func TestOpenBotOffAndVitay(t *testing.T) {
	for _, name := range []string{"ordinary", "vitay"} {
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, name)
			enable(name == "vitay")
			at := time.Now()
			item := Item{Text: "Question?", Options: []string{"Yes", "No"}}
			unbound := s
			unbound.boss = ""
			unbound.path = filepath.Join(filepath.Dir(s.path), "unbound.json")
			if _, err := unbound.Add(item, at); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Add(item, at); err != nil {
				t.Fatal(err)
			}
			page, err := s.BotRead(0, 0, at)
			if err != nil || page.Enabled {
				t.Fatalf("off status: %+v, %v", page, err)
			}
			if _, err := s.BotRead(0, 100, at); !errors.Is(err, ErrBotDisabled) {
				t.Fatalf("off events: %v", err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot")); !os.IsNotExist(err) {
				t.Fatalf("journal directory exists or is inaccessible: %v", err)
			}
			want, err := unbound.read()
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.read()
			if err != nil {
				t.Fatal(err)
			}
			want.Boss = s.boss
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("disabled list storage changed: got %+v, want %+v", got, want)
			}
		})
	}
}

func TestOpenBotDoneAndTakeOver(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	add := func(it Item) int {
		t.Helper()
		id, err := s.Add(it, now)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	ids := []int{add(Item{Text: "Task 1"}), add(Item{Text: "Task 2", Quiet: true}), add(Item{Text: "Task 3"})}
	user := add(Item{Text: "User task"})
	worker := add(Item{Text: "Worker task"})
	done := s.WithBossTick(func() bool { return true })
	if err := done.Done(append(slices.Clone(ids), 99), now.Add(time.Second)); err == nil {
		t.Fatal("invalid batch succeeded")
	}
	readBotRows(t, s, now)
	if err := s.ByUser().Done([]int{user}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.WithBossTick(func() bool { return false }).Done([]int{worker}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := done.Done(ids, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "done", "done")
	if rows[0].Item != ids[0] || rows[1].Item != ids[2] || string(rows[0].Data) != `{"text":"Task 1","result":null}` {
		t.Fatalf("wrong batch rows: %+v", rows)
	}
	from := deskStore(t, "local_a1").WithProject("trial")
	if _, err := from.Add(Item{Text: "Desktop ask?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TakeOver(from, now); err == nil || !strings.Contains(err.Error(), "while OpenBot is enabled") {
		t.Fatalf("enrolled takeover refusal: %v", err)
	}
}
