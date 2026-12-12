package todo

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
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
	_, err = s.Decide(Item{Text: "Historical?", Options: ask.Options, Type: "work_order"}, testReason("history reason"), now.Add(time.Second))
	must(err)
	enable(true)
	rows := readBotRows(t, s, now.Add(2*time.Second), "ask", "settle")
	key := rows[0].AskKey
	if key == "" || rows[0].Rev != 1 || rows[0].Via != "cli" ||
		strings.Contains(string(rows[1].Data), `"baseline":true`) {
		t.Fatalf("unexpected bot-off live capture: %s %s", rows[0].Data, rows[1].Data)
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

	other, err := s.Decide(Item{Text: "Boss?", Options: ask.Options, Type: "work_order"}, testReason("pre-agreed"), now.Add(10*time.Second))
	must(err)
	_, _, err = s.Overrule(other, "Boss?", "No", ViaPage, now.Add(12*time.Second))
	must(err)

	rows = readBotRows(t, s, now.Add(13*time.Second), "ask", "settle", "ask_changed", "ask_changed", "ask_changed", "answer", "settle", "overrule")
	for index, rev := range map[int]uint64{2: 2, 3: 3, 4: 4, 5: 4} {
		if row := rows[index]; row.AskKey != key || row.Rev != rev {
			t.Fatalf("row %d: key %q rev %d", index+1, row.AskKey, row.Rev)
		}
	}
	if !rows[3].At.Equal(now.Add(6 * time.Second)) {
		t.Fatalf("withdrawal time came from an older list update: %v", rows[3].At)
	}
	for i, fields := range map[int][]string{
		2: {`"detail":"revised"`, `"recommended":false`, `"decision_type":null`},
		3: {`"state":"withdrawn"`, `"detail":"revised"`},
		4: {`"state":"open"`}, 5: {`"pick":"Yes"`, `"reason":null`},
		6: {`"kind":"decide"`, `"reason":"pre-agreed"`, `"obvious":""`},
		7: {`"decision_seq":7`, `"was":"Yes"`, `"pick":"No"`},
	} {
		for _, field := range fields {
			if !strings.Contains(string(rows[i].Data), field) {
				t.Errorf("row %d missing %s: %s", i+1, field, rows[i].Data)
			}
		}
	}
	if rows[5].Actor != "user" || rows[5].Via != "page" || rows[6].Actor != "boss:boss-sample" || rows[7].Via != "page" {
		t.Fatalf("incorrect provenance: %+v", rows)
	}
	page, err := s.BotRead(3, 2, now.Add(14*time.Second))
	must(err)
	if len(page.Events) != 2 || page.Events[0].Seq != 4 || page.Events[1].Seq != 5 {
		t.Fatalf("unexpected page: %+v", page)
	}
	page, err = s.BotRead(8, 2, now.Add(15*time.Second))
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
			if _, err := s.Add(Item{Text: "Keep on the board"}, now); err != nil {
				t.Fatal(err)
			}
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

func TestOpenBotOffAndOptOut(t *testing.T) {
	for _, name := range []string{"ordinary", "opt-out"} {
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, name)
			enable(false)
			if name == "opt-out" {
				path, err := config.DefaultPath()
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append([]byte("bot_all = true\n"), data...), 0o600); err != nil {
					t.Fatal(err)
				}
			}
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
			rows, err := s.ReadJournal(at)
			if err != nil || len(rows) != 1 || rows[0].Type != "ask" {
				t.Fatalf("bot-off recording: %+v, %v", rows, err)
			}
			want, err := unbound.read()
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(s.path)
			if err != nil {
				t.Fatal(err)
			}
			want.Boss = s.boss
			expected, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if stripped := stripOpenBotList(t, string(got)); stripped != string(expected) {
				t.Fatalf("disabled list bytes (excluding openbot) changed: got %s, want %s", stripped, expected)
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
	done := s.WithBossTick(func() (bool, error) { return true, nil })
	if err := done.Done(append(slices.Clone(ids), 99), now.Add(time.Second)); err == nil {
		t.Fatal("invalid batch succeeded")
	}
	readBotRows(t, s, now)
	if err := done.ByUser().Done([]int{user}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.WithBossTick(func() (bool, error) { return false, nil }).Done([]int{worker}, now.Add(time.Second)); err != nil {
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

func TestOpenBotCutbackAndRenumber(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	start := time.Now()
	ask := Item{Text: "Keep it?", Options: []string{"Yes", "No"}}
	id, err := s.Add(ask, start)
	if err != nil {
		t.Fatal(err)
	}
	first := readBotRows(t, s, start, "ask")[0]
	enable(false)
	if err := s.ByUser().Done([]int{id}, start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "Reuse the display number"}, start.Add(doneShown+2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enable(true)
	rows := readBotRows(t, s, start.Add(time.Minute), "ask", "ask_changed")
	if rows[1].AskKey != first.AskKey || rows[1].Rev != 2 || !strings.Contains(string(rows[1].Data), `"state":"withdrawn"`) {
		t.Fatalf("missing cutback revision: %+v", rows[1])
	}
	it, err := s.Reopen(id, ask.Text, start.Add(time.Minute))
	if err != nil || it.ID == id {
		t.Fatalf("reopened item was not renumbered: %+v, %v", it, err)
	}
	rows = readBotRows(t, s, start.Add(time.Minute), "ask", "ask_changed", "ask_changed")
	if rows[2].AskKey != first.AskKey || rows[2].Rev != 3 || rows[2].Item != it.ID {
		t.Fatalf("reopening lost its lineage: %+v", rows[2])
	}
	enable(false)
	if p, err := s.BotRead(0, 0, start.Add(time.Minute)); err != nil || p.Enabled {
		t.Fatalf("off status: %+v, %v", p, err)
	}
	enable(true)
	rows = readBotRows(t, s, start.Add(time.Minute), "ask", "ask_changed", "ask_changed", "ask_changed")
	if rows[3].AskKey != first.AskKey || rows[3].Rev != 4 || rows[3].Via != "baseline" {
		t.Fatalf("reenrolment did not revise open ask: %+v", rows[3])
	}
}

func TestOpenBotJournalAtomicRename(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	faulty := s
	faulty.journalHooks = &journalHooks{fault: func(phase string) error {
		if phase == "append" {
			return errors.New("stop before publish")
		}
		return nil
	}}
	if _, err := faulty.Add(Item{Text: "Moved?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	initial, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	key := initial.OpenBot.Pending[0].AskKey
	legacy := s
	legacy.path += ".legacy"
	if err := os.Rename(s.path, legacy.path); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.take(legacy); err != nil || !ok {
		t.Fatalf("atomic list rename: %v, %v", ok, err)
	}
	rows := readBotRows(t, s, now, "ask")
	if rows[0].AskKey != key {
		t.Fatalf("ask key changed on rename: %+v", rows[0])
	}
}

func TestOpenBotRejectsCorruptJournal(t *testing.T) {
	for _, change := range []string{"missing", "truncated", "middle", "unmatched torn tail"} {
		t.Run(change, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(true)
			now := time.Now()
			if _, err := s.Add(Item{Text: "First?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Add(Item{Text: "Second?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatal(err)
			}
			readBotRows(t, s, now, "ask", "ask")
			log := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", "trial", "events.jsonl")
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "missing":
				if err := os.Remove(log); err != nil {
					t.Fatal(err)
				}
			case "truncated":
				data = []byte(strings.SplitAfterN(string(data), "\n", 2)[0])
			case "middle":
				data = []byte(strings.Replace(string(data), "First?", "False?", 1))
			case "unmatched torn tail":
				data = append(data, '{')
			}
			if change != "missing" {
				if err := os.WriteFile(log, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.BotRead(0, 500, now); err == nil {
				t.Fatal("damaged journal was accepted")
			}
			if change == "unmatched torn tail" {
				if left, err := os.ReadFile(log); err != nil || !bytes.Equal(left, data) {
					t.Fatalf("the journal was cut to %q, %v", left, err)
				}
			}
		})
	}
}

func TestOpenBotAutomaticAndRepeatedTicks(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	start := time.Now()
	willTick := []Item{
		{Text: "Expires", On: "Someone", Until: start.Add(time.Second).Unix()},
		{Text: "Restarted", Ends: "restart:v1.2.3"},
		{Text: "Merged", Link: prURL, DoneOn: OnMerged},
	}
	for _, it := range willTick {
		if _, err := s.Add(it, start); err != nil {
			t.Fatal(err)
		}
	}
	now := start.Add(3 * time.Second)
	if _, err := s.Expire(now, func() ([]Start, error) {
		return []Start{{Session: "boss-trial", At: now.Unix(), Version: "v1.2.3"}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Lookup(now, LookupTTL, 0, func(string) (sidebar.PRView, error) {
		return sidebar.PRView{State: "MERGED", Ended: now}, nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, who := range []string{DoneByUntil, DoneByDev, DoneByPR} {
		if got := item(t, s, i+1, now); !got.Done || got.DoneBy != who {
			t.Fatalf("automatic tick %d: %+v", i+1, got)
		}
	}
	readBotRows(t, s, now)
	ask, err := s.Add(Item{Text: "Withdraw manually?", Options: []string{"Yes", "No"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	work, err := s.Add(Item{Text: "Repeat task"}, now)
	if err != nil {
		t.Fatal(err)
	}
	boss := s.WithBossTick(func() (bool, error) { return true, nil })
	if err := boss.Trial().Done([]int{work}, now); err != nil {
		t.Fatal(err)
	}
	if err := boss.NeedAskResult("").Done([]int{ask}, now); !errors.As(err, new(Refused)) {
		t.Fatalf("a bare tick of an ask: %v, want it refused", err)
	}
	if err := boss.NeedAskResult("").WithResult("Moot: merged").Done([]int{ask}, now); err != nil {
		t.Fatal(err)
	}
	if err := boss.WithResult("First tick").Done([]int{work}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reopen(work, "Repeat task", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := boss.Done([]int{work}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now.Add(3*time.Second), "ask", "ask_changed", "done", "done")
	if !strings.Contains(string(rows[1].Data), `"reason":"Moot: merged"`) {
		t.Fatalf("the ask's tick lost its result: %s", rows[1].Data)
	}
	if rows[2].Item != rows[3].Item || !strings.Contains(string(rows[2].Data), `"result":"First tick"`) ||
		!strings.Contains(string(rows[3].Data), `"result":null`) {
		t.Fatalf("repeat ticks: %+v", rows[2:])
	}
}

func TestOpenBotConcurrentAnswer(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	id, err := s.Add(Item{Text: "Choose?", Options: []string{"Yes", "No"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for _, answer := range []string{"Yes", "No"} {
		go func() {
			_, err := s.AnswerPick(id, "Choose?", answer, "", "", 0, now)
			errs <- err
		}()
	}
	won := 0
	for range 2 {
		err := <-errs
		if err == nil {
			won++
		} else if !errors.As(err, new(Answered)) {
			t.Fatal(err)
		}
	}
	if won != 1 {
		t.Fatalf("%d accepted answers", won)
	}
	readBotRows(t, s, now, "ask", "answer")
}

func TestOpenBotBaselineKeepsDecidingBossAfterDisabledTakeOver(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	old, err := BotStore("earlier", "/tmp/test-socket")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := old.Add(Item{Text: "Keep on the board"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Decide(Item{Text: "Check first?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"}, testReason("A quick check"), now); err != nil {
		t.Fatal(err)
	}
	// Simulate an unrecorded source list (e.g., written by v0.123.0 before R2) taken over by s.
	legacyOverwrite(t, old)
	if err := os.RemoveAll(botDir(old)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TakeOver(old, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	enable(true)
	row := readBotRows(t, s, now.Add(2*time.Second), "settle")[0]
	if row.Actor != "boss:boss-earlier" || !row.At.Equal(now.Truncate(time.Second)) {
		t.Fatalf("historical decision lost its original provenance: %+v", row)
	}
}

func readOffRows(t *testing.T, s Store, now time.Time, want ...string) []openbot.Event {
	t.Helper()
	events, err := s.ReadJournal(now)
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	var types []string
	for i, row := range events {
		types = append(types, row.Type)
		if row.Seq != uint64(i+1) || row.Project != s.botProject() {
			t.Fatalf("row %d: %+v", i+1, row)
		}
	}
	if !slices.Equal(types, want) {
		t.Fatalf("journal types %v, want %v", types, want)
	}
	return events
}

func TestRecordBotOffAllTransitions(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ask := Item{Text: "Deploy?", Options: []string{"Ship | fast (Recommended)", "Wait"}, Type: "work_order", Details: "Checks passed"}
	id, err := s.Add(ask, now)
	if err != nil {
		t.Fatal(err)
	}
	// Quiet item is never recorded.
	quiet := ask
	quiet.Text, quiet.Quiet = "Test ask?", true
	if _, err := s.Add(quiet, now); err != nil {
		t.Fatal(err)
	}
	// Desktop list is never recorded.
	desk, err := Desktop("local_test123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := desk.Add(ask, now); err != nil {
		t.Fatal(err)
	}
	// User answers with snapshot and identity fields.
	ansIt, err := s.WithReason("ship it").WithJournalActor("user", ViaPage).
		AnswerPick(id, ask.Text, "Ship", "", ViaPage, 0, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// Reopen and withdraw.
	if _, err := s.WithJournalActor("user", "cli").Reopen(id, ask.Text, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.Withdraw(id, ask.Text, "superseded", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	// Boss decides with agent and model.
	decID, err := s.WithJournalDecider("codex", "gpt-6.2-sol").
		Decide(Item{Text: "Run tests?", Options: []string{"Run (Recommended)", "Skip"}, Type: "local_check"}, testReason("cheap local check"), now.Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// Overrule boss's decision.
	if _, _, err := s.WithReason("not now").Overrule(decID, "Run tests?", "Skip", "", now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	// Manager settles a boss's ask (Trap 1: must NOT be refused with ErrBotAsk when bot is off).
	mID, err := s.Add(Item{Text: "Lint first?", Options: []string{"Lint (Recommended)", "Skip"}, Type: "local_check", Obvious: "routine"}, now.Add(6*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	settledIt, err := s.WithJournalDecider("claude", "opus").
		Settle(mID, "Lint first?", "Lint", testReason("fast local check"), func(Item) bool { return false }, now.Add(7*time.Second))
	if err != nil {
		t.Fatalf("manager settle with bot off: %v", err)
	}
	// Manager also relays a user pick with bot off.
	rID, err := s.Add(Item{Text: "Merge PR?", Options: []string{"Merge (Recommended)", "Hold"}}, now.Add(8*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithJournalCaller(func() (string, error) { return "manager", nil }).
		AnswerPick(rID, "Merge PR?", "Merge", "Merge", ViaManager, 0, now.Add(9*time.Second)); err != nil {
		t.Fatalf("manager relay with bot off: %v", err)
	}

	rows := readOffRows(t, s, now.Add(10*time.Second),
		"ask", "answer", "ask_changed", "ask_changed", "settle", "overrule", "ask", "settle", "ask", "answer")

	var ans answerData
	if err := json.Unmarshal(rows[1].Data, &ans); err != nil {
		t.Fatal(err)
	}
	if ans.Snapshot.Question != "Deploy?" || ans.Snapshot.Details != "Checks passed" ||
		ans.ItemAdded != ansIt.Added || ans.ItemDone != ansIt.Done || ans.Pick != "Ship" {
		t.Fatalf("answer row missing snapshot or identity: %+v", ans)
	}
	if strings.Contains(string(rows[4].Data), `"rule"`) {
		t.Fatalf("rule key must never be written yet: %s", rows[4].Data)
	}
	var dec decisionData
	if err := json.Unmarshal(rows[4].Data, &dec); err != nil {
		t.Fatal(err)
	}
	if dec.Agent != "codex" || dec.Model != "gpt-6.2-sol" || dec.Kind != "decide" ||
		dec.ItemAdded != now.Add(4*time.Second).Unix() || dec.ItemDone != now.Add(4*time.Second).Unix() {
		t.Fatalf("boss settle row: %+v", dec)
	}
	var mgrDec decisionData
	if err := json.Unmarshal(rows[7].Data, &mgrDec); err != nil {
		t.Fatal(err)
	}
	if rows[7].Actor != "manager" || mgrDec.Agent != "claude" || mgrDec.Model != "opus" ||
		mgrDec.Kind != "settle" || mgrDec.ItemAdded != settledIt.Added || mgrDec.ItemDone != settledIt.Done {
		t.Fatalf("manager settle row: %+v / %+v", rows[7], mgrDec)
	}
	if rows[9].Actor != "manager" || rows[9].Via != ViaManager {
		t.Fatalf("manager relay row: %+v", rows[9])
	}
	// Desktop list created no journal directory.
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", "local_test123")); !os.IsNotExist(err) {
		t.Fatalf("desktop list created a journal: %v", err)
	}
}

func TestRecordManagerOwnList(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s, err := open(config.ServerKey("/tmp/test-socket") + "-" + sessionKey(sidebar.Manager))
	if err != nil {
		t.Fatal(err)
	}
	s.boss, s.name = sidebar.Manager, sidebar.Manager
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	q := Item{Text: "Run nightly check?", Options: []string{"Run (Recommended)", "Skip"}, Type: "local_check"}
	id, err := s.WithJournalCaller(func() (string, error) { return "manager", nil }).
		WithJournalDecider("claude", "opus").Decide(q, testReason("routine check"), now)
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(now)
	if err != nil || len(l.Items) != 1 || l.Items[0].Decided == nil {
		t.Fatalf("manager list read: %+v, %v", l.Items, err)
	}
	if l.Items[0].Decided.By != DecidedManager || !l.Items[0].Decided.Unmarked {
		t.Fatalf("manager Decide stored wrong Decided: %+v", l.Items[0].Decided)
	}
	if _, was, err := s.WithReason("skip today").Overrule(id, q.Text, "Skip", "", now.Add(time.Second)); err != nil {
		t.Fatalf("overrule manager decision: %v", err)
	} else if was.By != DecidedManager {
		t.Fatalf("overruled was.By = %q, want %q", was.By, DecidedManager)
	}
	events, err := ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	_, total := Tally(events, nil, 0)
	if total.ManagerUnmarked != 1 || total.OverruledUnmark != 1 || total.BossSettled != 0 || total.OverruledBoss != 0 {
		t.Fatalf("manager Decide+Overrule tally mismatch: %+v", total)
	}
	rows := readOffRows(t, s, now.Add(2*time.Second), "settle", "overrule")
	if rows[0].Project != "manager" || rows[0].Actor != "manager" || rows[0].Via != "cli" {
		t.Fatalf("manager settle provenance: %+v", rows[0])
	}
	var dec decisionData
	if err := json.Unmarshal(rows[0].Data, &dec); err != nil {
		t.Fatal(err)
	}
	if dec.Kind != "decide" || dec.Agent != "claude" || dec.Model != "opus" {
		t.Fatalf("manager settle data: %+v", dec)
	}
	var ov overruleData
	if err := json.Unmarshal(rows[1].Data, &ov); err != nil {
		t.Fatal(err)
	}
	if ov.DecisionSeq != 1 || ov.Pick != "Skip" {
		t.Fatalf("manager overrule data: %+v", ov)
	}
}

func TestRecordTrap1ManagerChangesAllowedWithBotOff(t *testing.T) {
	now := time.Now()
	q := Item{Text: "Go?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"}
	for name := range managerChanges(Store{}, now) {
		if name == "relay rewritten" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(false)
			if _, err := s.Add(q, now); err != nil {
				t.Fatal(err)
			}
			if err := managerChanges(s, now)[name](); err != nil {
				t.Fatalf("bot off manager %s refused: %v", name, err)
			}
		})
	}
}

func TestRecordUnknownRowTypesAndDecisionTypes(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if _, err := s.Add(Item{Text: "First?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	// Append an unknown row type and a future decision_type outside todo.Types directly to events.jsonl.
	path := botLog(s)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	extra := []openbot.Event{
		{Seq: 2, At: now.Add(time.Second), Type: "rating", Project: "trial", Actor: "user", Via: "cli", AskKey: "k1", Rev: 1, Item: 1, Data: json.RawMessage(`{"decision_seq":1,"verdict":"agree"}`)},
		{Seq: 3, At: now.Add(2 * time.Second), Type: "ask", Project: "trial", Actor: "boss:boss-trial", Via: "cli", AskKey: "k2", Rev: 1, Item: 99, Data: json.RawMessage(`{"question":"Future?","options":[],"context":[],"details":"","obvious":"","link":"","decision_type":"draft","state":"open"}`)},
	}
	for _, e := range extra {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate list rewritten without openbot so recovery rebuilds from journal including unknown rows.
	legacyOverwrite(t, s)
	rows, err := s.ReadJournal(now.Add(3 * time.Second))
	if err != nil {
		t.Fatalf("ReadJournal rejected unknown row/decision_type: %v", err)
	}
	if len(rows) < 3 || rows[1].Type != "rating" || !strings.Contains(string(rows[2].Data), `"decision_type":"draft"`) {
		t.Fatalf("unexpected rows: %+v", rows)
	}
}

func TestRecordTokenStripping(t *testing.T) {
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	ghp := "ghp_1234567890abcdef1234567890abcdef1234"
	opaque := "aB3dE6gH9jK2mN5pQ8rS1tU4vW7xY0zA"
	paddedB64 := "AbCdEf1234567890GhIjKlMnOpQr=="
	it := Item{
		Text:    "Check links?",
		Options: []string{"Yes (Recommended)", "No"},
		Link:    "https://user:pass@example.org/pr/1?view=full&sha=4d3dad4279d6a49fb4e6fa5731c11889655a137a&x=" + opaque + "&custom_token=abc&sig=xyz&access_token=semi;val#" + paddedB64,
		Context: []string{
			"See https://example.org/doc?a=" + jwt + "&issue_key=DEV-123;access_token=semi_ctx#issuecomment-42 for notes.",
			"Uppercase HTTPS://example.org/upper?access_token=upper_secret&view=full#" + paddedB64 + " end.",
			"Direct token " + ghp + " and Bearer AbCdEf1234567890XyZ kept text",
		},
		Details: "Check https://example.org/run#" + jwt + " and HTTPS://example.org/ok?page=2&access_token=bad%ZZ;extra=1&my_secret=123#section-1 and https://example.org/b64#" + paddedB64 + ".",
	}
	snap := snapshot(it, "open")
	for _, secret := range []string{
		"user:pass", opaque, "custom_token", "sig=xyz", "semi;val", "semi_ctx",
		"upper_secret", "bad%ZZ", paddedB64, ghp, jwt, "my_secret=123", "AbCdEf1234567890XyZ",
	} {
		for field, val := range map[string]string{"Link": snap.Link, "Context": strings.Join(snap.Context, "\n"), "Details": snap.Details} {
			if strings.Contains(val, secret) {
				t.Errorf("%s leaked secret %q: %s", field, secret, val)
			}
		}
	}
	// Also verify query-like fragments (raw, percent-encoded, and mixed-encoding) keep non-secret keys while dropping secret ones.
	for name, tc := range map[string]struct {
		raw     string
		secrets []string
		keep    string
	}{
		"raw query fragment":         {"https://example.org/pr/2?view=full#p=" + ghp + "&tab=files", []string{ghp}, "#tab=files"},
		"encoded bare fragment":      {"https://example.org/pr/3?view=full#access_token%3Denc_secret_1", []string{"enc_secret_1"}, "view=full"},
		"encoded multi fragment":     {"https://example.org/pr/4#tab%3Dfiles%26access_token%3Denc_secret_2", []string{"enc_secret_2"}, "#tab=files"},
		"mixed encoded fragment":     {"https://example.org/pr/5#tab=files&access_token%3Denc_secret_3", []string{"enc_secret_3"}, "#tab=files"},
		"mixed raw+encoded fragment": {"https://example.org/pr/6#token=raw_secret&tab%3Dfiles%26access_token%3Denc_secret", []string{"raw_secret", "enc_secret"}, "#tab=files"},
		"mixed semicolon fragment":   {"https://example.org/pr/7#token=raw_secret&tab%3Dfiles%3Baccess_token%3Denc_secret", []string{"raw_secret", "enc_secret"}, "#tab=files"},
		"invalid escape + encoded":   {"https://example.org/pr/8#token=raw_secret&bad%ZZ%26access_token%3Denc_secret", []string{"raw_secret", "enc_secret"}, "https://example.org/pr/8"},
		"mixed encoded query":        {"https://example.org/pr/9?token=raw_secret&tab%3Dfiles%26access_token%3Denc_secret", []string{"raw_secret", "enc_secret"}, "tab=files"},
		"preserve benign %20":        {"https://example.org/pr/10#token=raw_secret&note=hello%20world", []string{"raw_secret"}, "#note=hello%20world"},
	} {
		s := snapshot(Item{
			Text: "Frag?", Options: []string{"Yes", "No"},
			Link:    tc.raw,
			Context: []string{"Link " + tc.raw + " ok"},
			Details: "See " + tc.raw + " here",
		}, "open")
		for field, got := range map[string]string{"Link": s.Link, "Context": s.Context[0], "Details": s.Details} {
			for _, secret := range tc.secrets {
				if strings.Contains(got, secret) {
					t.Errorf("%s %s = %q (leaked %q)", name, field, got, secret)
				}
			}
			if !strings.Contains(got, tc.keep) {
				t.Errorf("%s %s = %q (must keep %q)", name, field, got, tc.keep)
			}
		}
	}
	for _, keep := range []struct{ field, got, want string }{
		{"Link view", snap.Link, "view=full"},
		{"Link sha", snap.Link, "sha=4d3dad4279d6a49fb4e6fa5731c11889655a137a"},
		{"Context issue_key", snap.Context[0], "issue_key=DEV-123"},
		{"Context benign frag", snap.Context[0], "#issuecomment-42"},
		{"Context prose", snap.Context[0], "for notes."},
		{"Context upper view", snap.Context[1], "view=full"},
		{"Context kept text", snap.Context[2], "kept text"},
		{"Details benign param", snap.Details, "page=2"},
		{"Details benign frag", snap.Details, "#section-1"},
	} {
		if !strings.Contains(keep.got, keep.want) {
			t.Errorf("%s lost %q in %q", keep.field, keep.want, keep.got)
		}
	}
}

func BenchmarkRecordJournalWrite(b *testing.B) {
	for _, rows := range []int{5000, 20000} {
		b.Run(fmt.Sprintf("%d_rows", rows), func(b *testing.B) {
			b.Setenv("XDG_STATE_HOME", b.TempDir())
			b.Setenv("XDG_CONFIG_HOME", b.TempDir())
			s, err := BotStore("bench", "/tmp/bench-socket")
			if err != nil {
				b.Fatal(err)
			}
			now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
			if _, err := s.Add(Item{Text: "Seed"}, now); err != nil {
				b.Fatal(err)
			}
			// Populate events.jsonl with realistic ask+answer pairs up to rows.
			logPath := botLog(s)
			var buf bytes.Buffer
			snap := snapshot(Item{
				Text:    "Deploy service release?",
				Options: []string{"Deploy | pushes to prod (Recommended)", "Wait | hold until tomorrow"},
				Context: []string{"CI passed on main", "Two reviewers approved"},
				Details: "Standard release checklist completed.",
				Type:    "work_order",
			}, "open")
			askRaw, _ := json.Marshal(snap)
			for i := 1; i <= rows; i += 2 {
				key := fmt.Sprintf("ASK%08d", i)
				t0 := now.Add(-time.Duration(rows-i+10) * time.Minute)
				e1 := openbot.Event{Seq: uint64(i), At: t0, Type: "ask", Project: "bench", Actor: "boss:boss-bench", Via: "cli", AskKey: key, Rev: 1, Item: i, Data: askRaw}
				l1, _ := json.Marshal(e1)
				buf.Write(append(l1, '\n'))
				if i+1 <= rows {
					ansRaw, _ := json.Marshal(answerData{Pick: "Deploy", Snapshot: snap, ItemAdded: t0.Unix(), ItemDone: t0.Add(time.Minute).Unix()})
					e2 := openbot.Event{Seq: uint64(i + 1), At: t0.Add(time.Minute), Type: "answer", Project: "bench", Actor: "user", Via: ViaPage, AskKey: key, Rev: 1, Item: i, Data: ansRaw}
					l2, _ := json.Marshal(e2)
					buf.Write(append(l2, '\n'))
				}
			}
			if err := os.WriteFile(logPath, buf.Bytes(), 0o600); err != nil {
				b.Fatal(err)
			}
			// Drop list openbot so ReadJournal rebuilds acknowledged checkpoint & Asks map accurately.
			data, err := os.ReadFile(s.path)
			if err != nil {
				b.Fatal(err)
			}
			var f file
			if err := json.Unmarshal(data, &f); err != nil {
				b.Fatal(err)
			}
			f.OpenBot = nil
			raw, _ := json.Marshal(f)
			if err := os.WriteFile(s.path, raw, 0o600); err != nil {
				b.Fatal(err)
			}
			if _, err := s.ReadJournal(now); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := range b.N {
				q := Item{Text: fmt.Sprintf("Bench %d?", i), Options: []string{"Yes (Recommended)", "No"}}
				if _, err := s.Add(q, now.Add(time.Duration(i+1)*time.Second)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
