package todo

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
)

func botLog(s Store) string {
	return filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", s.botProject(), "events.jsonl")
}

func legacyOverwrite(t *testing.T, s Store) {
	t.Helper()
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	for _, it := range list.Items {
		delete(it, "openbot")
	}
	obj["items"], err = json.Marshal(list.Items)
	if err != nil {
		t.Fatal(err)
	}
	delete(obj, "openbot")
	data, err = json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpenBotRecoversLegacyOrMissingList(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "legacy overwrite"
		if missing {
			name = "missing list"
		}
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(true)
			now := time.Now()
			if _, err := s.Add(Item{Text: "Was open?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatal(err)
			}
			old := readBotRows(t, s, now, "ask")[0]
			if missing {
				if err := os.Remove(s.path); err != nil {
					t.Fatal(err)
				}
			} else {
				legacyOverwrite(t, s)
			}
			if _, err := s.Add(Item{Text: "New work"}, now); err != nil {
				t.Fatal(err)
			}
			var withdrawal int
			var kinds = []string{"ask", "ask_changed"}
			if !missing {
				kinds, withdrawal = []string{"ask", "ask", "ask_changed"}, 2
			} else {
				withdrawal = 1
			}
			rows := readBotRows(t, s, now, kinds...)
			if rows[withdrawal].AskKey != old.AskKey || rows[withdrawal].Rev != 2 ||
				!bytes.Contains(rows[withdrawal].Data, []byte(`"state":"withdrawn"`)) {
				t.Fatalf("old key was not retired: %+v", rows)
			}
			if !missing && rows[1].AskKey == old.AskKey {
				t.Fatalf("legacy ask was reissued with the old key: %+v", rows[1])
			}
		})
	}
}

func TestOpenBotOutageKeepsListWritesAndOrder(t *testing.T) {
	for _, mode := range []string{"append", "missing", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(true)
			now := time.Now()
			id, err := s.Add(Item{Text: "Pick?", Options: []string{"Yes", "No"}}, now)
			if err != nil {
				t.Fatal(err)
			}
			path := botLog(s)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			writer := s
			switch mode {
			case "append":
				writer.journalHooks = &journalHooks{fault: func(phase string) error {
					if phase == "append" {
						return errors.New("injected append failure")
					}
					return nil
				}}
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				bad := bytes.Replace(original, []byte("Pick?"), []byte("Bork?"), 1)
				if err := os.WriteFile(path, bad, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := writer.AnswerPick(id, "Pick?", "Yes", "", "", 0, now); err != nil {
				t.Fatalf("user answer during %s: %v", mode, err)
			}
			if _, err := writer.Add(Item{Text: "Work"}, now); err != nil {
				t.Fatalf("work during %s: %v", mode, err)
			}
			if _, err := writer.Add(Item{Text: "Next?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatalf("next ask during %s: %v", mode, err)
			}
			if _, err := writer.BotRead(0, 100, now); err == nil {
				t.Fatal("bot read succeeded against the broken journal")
			}
			if err := os.WriteFile(path, original, 0o600); err != nil {
				t.Fatal(err)
			}
			readBotRows(t, s, now, "ask", "answer", "ask")
			readBotRows(t, s, now, "ask", "answer", "ask")
		})
	}
}

func TestOpenBotWrongServerDoesNotBindOrBlock(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	other, err := BotStore("trial", "/tmp/other-socket")
	if err != nil {
		t.Fatal(err)
	}
	if page, err := other.BotRead(0, 0, now); err != nil || !page.Enabled || !page.Empty || page.Tail != 0 {
		t.Fatalf("status of a server with no list: %+v, %v", page, err)
	}
	if _, err := os.Stat(filepath.Dir(other.path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("status created list state: %v", err)
	}
	if _, err := s.Add(Item{Text: "Real?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := other.BotRead(0, 0, now); !errors.Is(err, openbot.ErrSource) {
		t.Fatalf("status on another server without a list: %v", err)
	}
	if _, err := other.Add(Item{Text: "Private?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatalf("other server's list write was refused: %v", err)
	}
	if _, err := other.BotRead(0, 100, now); !errors.Is(err, openbot.ErrSource) {
		t.Fatalf("other server's events: %v", err)
	}
	readBotRows(t, s, now, "ask")
}

func TestOpenBotReopenIsFirstWriteAfterCutback(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	id, err := s.Add(Item{Text: "Pick?", Options: []string{"Yes", "No"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	enable(false)
	if err := s.ByUser().Done([]int{id}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	enable(true)
	if _, err := s.Reopen(id, "Pick?", now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "ask", "ask_changed", "ask_changed")
	for i, row := range rows {
		if row.AskKey != rows[0].AskKey || row.Rev != uint64(i+1) {
			t.Fatalf("duplicate or changed ask identity: %+v", rows)
		}
	}
}

func TestOpenBotTornSecondBatchRow(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	for _, name := range []string{"First", "Second"} {
		if _, err := s.Add(Item{Text: name}, now); err != nil {
			t.Fatal(err)
		}
	}
	writer := s.WithBossTick(func() (bool, error) { return true, nil })
	writer.journalHooks.fault = func(phase string) error {
		if phase == "ack" {
			return errors.New("injected acknowledgement fault")
		}
		return nil
	}
	if err := writer.Done([]int{1, 2}, now); err != nil {
		t.Fatal(err)
	}
	path := botLog(s)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.IndexByte(data, '\n') + 1
	if cut < 1 || cut+10 >= len(data) {
		t.Fatalf("expected two complete rows: %s", data)
	}
	if err := os.WriteFile(path, data[:cut+10], 0o600); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "done", "done")
	if rows[0].Item != 1 || rows[1].Item != 2 {
		t.Fatalf("batch replay changed the order: %+v", rows)
	}
}

func TestOpenBotTornRowAfterLegacyOverwrite(t *testing.T) {
	for _, acknowledged := range []bool{false, true} {
		s, enable := botProjectFixture(t, "trial")
		enable(true)
		now := time.Now()
		writer := s
		add := func(text string) {
			t.Helper()
			if _, err := writer.Add(Item{Text: text, Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatal(err)
			}
		}
		add("First?")
		first := readBotRows(t, s, now, "ask")[0]
		if !acknowledged {
			writer.journalHooks = &journalHooks{fault: func(phase string) error {
				if phase == "ack" {
					return errors.New("injected acknowledgement fault")
				}
				return nil
			}}
		}
		add("Second?")
		data, err := os.ReadFile(botLog(s))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(botLog(s), data[:len(data)-10], 0o600); err != nil {
			t.Fatal(err)
		}
		if acknowledged {
			if _, err := s.BotRead(0, 500, now); err == nil {
				t.Fatal("a torn acknowledged row was cut")
			}
			continue
		}
		legacyOverwrite(t, s)
		rows := readBotRows(t, s, now, "ask", "ask", "ask", "ask_changed")
		if rows[0].AskKey != first.AskKey || rows[3].AskKey != first.AskKey || rows[1].Item != 1 || rows[2].Item != 2 {
			t.Fatalf("recovered rows: %+v", rows)
		}
		readBotRows(t, s, now, "ask", "ask", "ask", "ask_changed")
	}
}

func TestOpenBotComparesListAfterBindingIsRestored(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	if _, err := s.Add(Item{Text: "Answered meanwhile?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	old := readBotRows(t, s, now, "ask")[0]
	binding := filepath.Join(filepath.Dir(botLog(s)), "source")
	right, err := os.ReadFile(binding)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binding, []byte("other-server.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(1, "Answered meanwhile?", "Yes", "", ViaPage, 0, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "New meanwhile?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binding, right, 0o600); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "ask", "ask", "ask_changed", "answer")
	if rows[1].Item != 2 || rows[2].AskKey != old.AskKey || !strings.Contains(string(rows[2].Data), `"state":"withdrawn"`) ||
		!strings.Contains(string(rows[3].Data), `"baseline":true`) {
		t.Fatalf("list was not compared and caught up: %+v", rows)
	}
}

func TestOpenBotDoesNotSeedDecisionsAgain(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	if _, err := s.Decide(Item{Text: "Once?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, testReason("Agreed"), now); err != nil {
		t.Fatal(err)
	}
	readBotRows(t, s, now, "settle")
	enable(false)
	if _, err := s.BotRead(0, 0, now); err != nil {
		t.Fatal(err)
	}
	enable(true)
	if _, err := s.Add(Item{Text: "Ordinary work"}, now); err != nil {
		t.Fatal(err)
	}
	readBotRows(t, s, now, "settle")
}

func TestOpenBotPendingSurvivesDisabledTakeOverAndFreshList(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	ask := Item{Text: "Already published?", Options: []string{"Yes", "No"}}
	if _, err := s.Add(ask, now); err != nil {
		t.Fatal(err)
	}
	writer := s
	writer.journalHooks = &journalHooks{fault: func(phase string) error {
		if phase == "append" {
			return errors.New("injected append failure")
		}
		return nil
	}}
	ask.Text = "Still pending?"
	if _, err := writer.Add(ask, now); err != nil {
		t.Fatal(err)
	}
	enable(false)
	taker, err := BotStore("taker", "/tmp/test-socket")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taker.TakeOver(s, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	enable(true)
	s.created = now.Add(2 * time.Second).Unix()
	if _, err := s.Add(Item{Text: "Fresh work"}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "ask", "ask", "ask_changed", "ask_changed")
	if !bytes.Contains(rows[1].Data, []byte("Still pending?")) {
		t.Fatalf("pending ask was lost: %+v", rows)
	}
}

func TestOpenBotMissingConfigAndLinkCredentials(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	id, err := s.Add(Item{Text: "Private link?", Options: []string{"Yes (Recommended)", "No"},
		Context: []string{"Keep context"}, Details: "Keep details",
		Link: "https://example:password@example.org/path?sig=signed&client_secret=private&view=full#access_token=secret"}, now)
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "dev", "projects.toml")
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(id, "Private link?", "Yes", "", "", 0, now); err != nil {
		t.Fatalf("answer with missing config: %v", err)
	}
	if _, err := s.BotRead(0, 100, now); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("bot read with missing config: %v", err)
	}
	other, err := BotStore("other", "/tmp/test-socket")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Add(Item{Text: "New list?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatalf("first write with missing config: %v", err)
	}
	if other.BotOn() || !s.BotOn() {
		t.Fatal("only the enrolled list should be treated as on")
	}
	if _, err := other.TakeOver(s, now); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("take-over from an enrolled list with missing config: %v", err)
	}
	enable(true)
	rows := readBotRows(t, s, now, "ask", "answer")
	if rows[0].Actor != "boss:boss-trial" {
		t.Fatalf("wrong actor: %+v", rows[0])
	}
	var payload askSnapshot
	if err := json.Unmarshal(rows[0].Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Link != "https://example.org/path?view=full" || !payload.Options[0].Recommended ||
		payload.Details != "Keep details" || strings.Join(payload.Context, "") != "Keep context" {
		t.Fatalf("unexpected ask snapshot: %+v", payload)
	}
	botProjects(t, map[string]bool{"trial": true, "other": true})
	recorded := readBotRows(t, other, now, "ask")
	if recorded[0].Via != "cli" {
		t.Fatalf("first write during missing config: %+v", recorded[0])
	}
}

func TestOpenBotWriteFirstReenrolmentAndClear(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Now()
	q := Item{Text: "Before enrolment?", Options: []string{"Yes (Recommended)", "No"}}
	if _, err := s.Add(q, now); err != nil {
		t.Fatal(err)
	}
	q.Text = "Historical?"
	qDec := q
	qDec.Type = "work_order"
	if _, err := s.Decide(qDec, testReason("Agreed"), now); err != nil {
		t.Fatal(err)
	}
	enable(true)
	q.Text = "First writer?"
	id, err := s.Add(q, now)
	if err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "ask", "settle", "ask")
	if rows[0].Via != "cli" || rows[2].Actor != "boss:boss-trial" || rows[2].Via != "cli" {
		t.Fatalf("wrong bot-off recording or actor: %+v", rows)
	}
	q.Options = []string{"Yes | more detail (Recommended)", "No"}
	if _, err := s.ReplaceAsk(id, q, now); err != nil {
		t.Fatal(err)
	}
	rows = readBotRows(t, s, now, "ask", "settle", "ask", "ask_changed")
	if rows[3].Actor != "boss:boss-trial" {
		t.Fatalf("wrong actor on changed ask: %+v", rows[3])
	}
	enable(false)
	if _, err := s.BotRead(0, 0, now); err != nil {
		t.Fatal(err)
	}
	enable(true)
	if err := s.Set([]string{"Ordinary work"}, now); err != nil {
		t.Fatal(err)
	}
	readBotRows(t, s, now, "ask", "settle", "ask", "ask_changed", "ask_changed", "ask_changed", "ask_changed", "ask_changed")
	if _, err := s.Add(q, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Clear(now); err != nil {
		t.Fatal(err)
	}
	rows = readBotRows(t, s, now, "ask", "settle", "ask", "ask_changed", "ask_changed", "ask_changed", "ask_changed", "ask_changed", "ask", "ask_changed")
	for _, i := range []int{6, 7, 9} {
		if !bytes.Contains(rows[i].Data, []byte(`"state":"withdrawn"`)) {
			t.Fatalf("clear or set did not withdraw row %d: %+v", i+1, rows[i])
		}
	}
}

func TestOpenBotPausedWriteWithFailedDirectorySync(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open a directory without read permission")
	}
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	id, err := s.Add(Item{Text: "Continue?", Options: []string{"Yes", "No"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	enable(false)
	dir := filepath.Dir(s.path)
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if _, err := s.AnswerPick(id, "Continue?", "Yes", "", "", 0, now); err != nil {
		t.Fatalf("answer was saved before directory sync but reported as failed: %v", err)
	}
	f, err := s.read()
	if err != nil || len(f.Items) != 1 || f.Items[0].Answer != "Yes" {
		t.Fatalf("saved answer: %+v, %v", f.Items, err)
	}
}

func TestOpenBotQueuesBeforeJournalCanBeCreated(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	block := filepath.Dir(filepath.Dir(botLog(s)))
	if err := os.MkdirAll(filepath.Dir(block), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(block, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := s.Add(Item{Text: "Continue?", Options: []string{"Yes", "No"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(id, "Continue?", "Yes", "", "", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	readBotRows(t, s, now, "ask", "answer")
}

func TestOpenBotReopenUnseenAskStartsWithAsk(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Now()
	id, err := s.Add(Item{Text: "Old?", Options: []string{"Yes", "No"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an older dev ticking (withdrawing) the ask without recording a journal.
	if err := s.ByUser().Done([]int{id}, now); err != nil {
		t.Fatal(err)
	}
	legacyOverwrite(t, s)
	if err := os.RemoveAll(botDir(s)); err != nil {
		t.Fatal(err)
	}
	enable(true)
	if _, err := s.Reopen(id, "Old?", now); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "ask")
	if rows[0].Rev != 1 || rows[0].Actor != "user" {
		t.Fatalf("reopened unseen ask: %+v", rows[0])
	}
}

func TestOpenBotReenrolsOnlyOpenAsksAfterOffChanges(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	ask := func(text string) Item { return Item{Text: text, Options: []string{"Yes (Recommended)", "No"}} }
	add := func(text string) int {
		t.Helper()
		id, err := s.Add(ask(text), now)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	edit, answer := add("Edit?"), add("Answer?")
	initial := readBotRows(t, s, now, "ask", "ask")
	enable(false)
	if _, err := s.ReplaceAsk(edit, Item{Details: "Updated while off"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(answer, "Answer?", "Yes", "", ViaPage, 0, now); err != nil {
		t.Fatal(err)
	}
	decItem := ask("Decide?")
	decItem.Type = "work_order"
	if _, err := s.Decide(decItem, testReason("Resolved while off"), now); err != nil {
		t.Fatal(err)
	}
	add("New?")
	enable(true)
	// Bot-off recorded edit, answer, decide, and new ask live; turning bot back on re-revs open asks via baseline.
	rows := readBotRows(t, s, now, "ask", "ask", "ask_changed", "answer", "settle", "ask", "ask_changed", "ask_changed")
	if got := rows[2]; got.AskKey != initial[0].AskKey || got.Rev != 2 || !bytes.Contains(got.Data, []byte("Updated while off")) {
		t.Fatalf("edited ask: %+v", got)
	}
	if got := rows[3]; got.AskKey != initial[1].AskKey || got.Type != "answer" {
		t.Fatalf("answered ask: %+v", got)
	}
	if got := rows[5]; got.Rev != 1 || !bytes.Contains(got.Data, []byte("New?")) {
		t.Fatalf("new ask: %+v", got)
	}
	if got := rows[6]; got.AskKey != initial[0].AskKey || got.Rev != 3 || got.Via != "baseline" {
		t.Fatalf("re-enabled ask rev bump: %+v", got)
	}
	if got := rows[7]; got.AskKey != rows[5].AskKey || got.Rev != 2 || got.Via != "baseline" {
		t.Fatalf("re-enabled new ask rev bump: %+v", got)
	}
}

func TestOpenBotTakeOverListingRefusesEnrolledLists(t *testing.T) {
	taker, enable := botProjectFixture(t, "trial")
	now := time.Now()
	source, err := BotStore("earlier", "/tmp/test-socket")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Add(Item{Text: "Open work"}, now); err != nil {
		t.Fatal(err)
	}
	looks := Looks{
		Socket:   "/tmp/test-socket",
		Sessions: func() ([]string, error) { return nil, nil },
		Project:  func(string) string { return "trial" },
	}
	for _, enrolled := range []bool{false, true} {
		enable(enrolled)
		candidates, err := Candidates(taker, "trial", looks, true, now)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range candidates {
			if c.List != source.boss {
				continue
			}
			found = true
			if c.Takeable == enrolled || enrolled && (c.Refusal() == nil || !strings.Contains(c.WhyNot, "OpenBot is enabled")) {
				t.Fatalf("enrolled=%v: %+v", enrolled, c)
			}
		}
		if !found {
			t.Fatal("source missing from candidates")
		}
	}
}

func TestOpenBotRebasesPendingOverruleAfterLegacyOverwrite(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	if _, err := s.Add(Item{Text: "Original?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	path := botLog(s)
	prefix, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	legacyOverwrite(t, s)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	id, err := s.Decide(Item{Text: "While offline?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, testReason("Agreed"), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Overrule(id, "While offline?", "No", "", now); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, prefix, 0o600); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "ask", "ask", "settle", "overrule", "ask_changed")
	var data overruleData
	if err := json.Unmarshal(rows[3].Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.DecisionSeq != rows[2].Seq || rows[3].AskKey != rows[2].AskKey {
		t.Fatalf("overrule did not follow its renumbered settle: %+v", rows)
	}
}

func TestOpenBotRefusesUnverifiedAgentOnly(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	unknown := errors.New("tmux coordinator unavailable")
	agent := s.WithJournalCaller(func() (string, error) { return "", unknown })
	q := Item{Text: "Verify actor?", Options: []string{"Yes", "No"}}
	if _, err := agent.Add(q, now); !errors.Is(err, unknown) {
		t.Fatalf("unverified agent write: %v", err)
	}
	if _, err := s.WithJournalActor("user", "cli").Add(q, now); err != nil {
		t.Fatal(err)
	}
	row := readBotRows(t, s, now, "ask")[0]
	if row.Actor != "user" {
		t.Fatalf("unexpected actor: %+v", row)
	}
}

func TestOpenBotLiveSettleOccursAfterItsAsk(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	start := time.Now().Truncate(time.Second)
	q := Item{Text: "Settle?", Options: []string{"Yes (Recommended)", "No"}}
	if _, err := s.Add(q, start.Add(100*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	settled := start.Add(600 * time.Millisecond)
	qDec := q
	qDec.Type = "work_order"
	if _, err := s.Decide(qDec, testReason("Agreed"), settled); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, settled, "ask", "settle")
	if !rows[1].At.Equal(settled) || !rows[1].At.After(rows[0].At) {
		t.Fatalf("live settle timestamp: %+v", rows)
	}
}

func TestRecordBotOffNeverBlocksOnFaults(t *testing.T) {
	t.Run("agent without pane records unknown for untyped and refuses typed explicitly", func(t *testing.T) {
		s, enable := botProjectFixture(t, "trial")
		enable(false)
		now := time.Now()
		noPane := s.WithJournalCaller(func() (string, error) { return "", errors.New("the agent has no tmux pane") })
		if _, err := noPane.Add(Item{Text: "No pane?", Options: []string{"Yes (Recommended)", "No"}}, now); err != nil {
			t.Fatalf("bot off refused untyped ask without pane: %v", err)
		}
		if _, err := noPane.Decide(Item{Text: "No pane decide?", Options: []string{"Yes (Recommended)", "No"}}, testReason("ok"), now); err == nil || !strings.Contains(err.Error(), "missing --type") {
			t.Fatalf("untyped decide without pane: want missing --type, got %v", err)
		}
		// Typed asks keep explicit type-ownership refusal when caller cannot be verified as the list's own boss.
		typed := Item{Text: "Typed no pane?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"}
		if _, err := noPane.Add(typed, now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "only the list's own boss") {
			t.Fatalf("typed ask without pane: want Refused type ownership, got %v", err)
		}
		if _, err := noPane.Decide(typed, testReason("ok"), now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "only the list's own boss") {
			t.Fatalf("typed decide without pane: want Refused type ownership, got %v", err)
		}
		rows := readOffRows(t, s, now, "ask")
		if rows[0].Actor != "unknown" {
			t.Fatalf("actor = %q, want unknown", rows[0].Actor)
		}
	})

	t.Run("bossTick failure skips work ticks and logs", func(t *testing.T) {
		s, enable := botProjectFixture(t, "trial")
		enable(false)
		now := time.Now()
		id, err := s.Add(Item{Text: "Work"}, now)
		if err != nil {
			t.Fatal(err)
		}
		failing := s.WithBossTick(func() (bool, error) { return false, errors.New("tmux gone") })
		if err := failing.Done([]int{id}, now.Add(time.Second)); err != nil {
			t.Fatalf("bossTick error blocked bot-off Done: %v", err)
		}
		readOffRows(t, s, now.Add(2*time.Second))
	})

	t.Run("unreadable and read-only journal keep list working and recover", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores file permissions")
		}
		for _, mode := range []os.FileMode{0o000, 0o400} {
			s, enable := botProjectFixture(t, "trial")
			enable(false)
			now := time.Now()
			if _, err := s.Add(Item{Text: "Before?", Options: []string{"Yes", "No"}}, now); err != nil {
				t.Fatal(err)
			}
			path := botLog(s)
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AnswerPick(1, "Before?", "Yes", "", "", 0, now.Add(time.Second)); err != nil {
				_ = os.Chmod(path, 0o600)
				t.Fatalf("mode %o blocked write: %v", mode, err)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			readOffRows(t, s, now.Add(2*time.Second), "ask", "answer")
		}
	})

	t.Run("other server journal does not record or pile up", func(t *testing.T) {
		s, enable := botProjectFixture(t, "trial")
		enable(false)
		now := time.Now()
		if _, err := s.Add(Item{Text: "Server 1?", Options: []string{"Yes", "No"}}, now); err != nil {
			t.Fatal(err)
		}
		other, err := BotStore("trial", "/tmp/other-socket")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Add(Item{Text: "Server 2?", Options: []string{"Yes", "No"}}, now); err != nil {
			t.Fatalf("other server write blocked: %v", err)
		}
		f, err := other.read()
		if err != nil || f.OpenBot != nil {
			t.Fatalf("other server piled up state: %+v, %v", f.OpenBot, err)
		}
		readOffRows(t, s, now, "ask")
	})

	t.Run("corrupt message outbox does not block bot-off recording", func(t *testing.T) {
		s, enable := botProjectFixture(t, "trial")
		enable(false)
		now := time.Now()
		msgPath := openbot.MessagePath(filepath.Dir(filepath.Dir(s.path)), "tmp_test-socket")
		if err := os.MkdirAll(filepath.Dir(msgPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(msgPath, []byte("{broken json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Decide(Item{Text: "Proceed?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, testReason("agreed"), now); err != nil {
			t.Fatalf("corrupt message outbox blocked bot-off Decide: %v", err)
		}
		readOffRows(t, s, now, "settle")
	})

	t.Run("WithFault phases recover with bot off", func(t *testing.T) {
		for _, phase := range []string{"list", "append", "ack", "torn"} {
			s, enable := botProjectFixture(t, "trial")
			enable(false)
			now := time.Now()
			if _, err := s.Add(Item{Text: "Init"}, now); err != nil {
				t.Fatal(err)
			}
			testErr := errors.New("fault " + phase)
			faulty := s.WithFault(func(at string) error {
				if at == phase || phase == "torn" && at == "append" {
					return testErr
				}
				return nil
			})
			_, err := faulty.Add(Item{Text: "Durable?", Options: []string{"Yes", "No"}}, now)
			if phase == "list" {
				if !errors.Is(err, testErr) {
					t.Fatalf("list fault: %v", err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("phase %s: %v", phase, err)
			}
			if phase == "torn" {
				f, err := s.read()
				if err != nil || len(f.OpenBot.Pending) != 1 {
					t.Fatalf("pending: %+v, %v", f.OpenBot, err)
				}
				b, _ := json.Marshal(f.OpenBot.Pending[0])
				if err := os.WriteFile(botLog(s), b[:len(b)/2], 0o600); err != nil {
					t.Fatal(err)
				}
			}
			readOffRows(t, s, now, "ask")
		}
	})
}

func TestRecordCatchUpBesideLegacyWriter(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// 1. New dev records a boss decision and a user answer.
	decID, err := s.Decide(Item{Text: "First decision?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, testReason("agreed"), now)
	if err != nil {
		t.Fatal(err)
	}
	askID, err := s.Add(Item{Text: "User question?", Options: []string{"A (Recommended)", "B"}}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(askID, "User question?", "A", "", ViaPage, 0, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	readOffRows(t, s, now.Add(3*time.Second), "settle", "ask", "answer")

	// 2. Simulate v0.123.0 overwriting list + done: strips openbot, adds an unrecorded decision and an unrecorded user answer.
	legacyOverwrite(t, s)
	f, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	oldDec := Item{
		ID: 10, Text: "Old binary decision?", Options: []string{"Keep (Recommended)", "Drop"},
		Added: now.Add(4 * time.Second).Unix(), Created: now.Add(4 * time.Second).Unix(),
		Done: now.Add(5 * time.Second).Unix(), DoneBy: "boss-trial", Answer: "Keep",
		Decided: &Decided{By: DecidedBoss, Pick: "Keep (Recommended)", Over: []string{"Drop"}, Why: "legacy reason", At: now.Add(5 * time.Second).Unix()},
	}
	oldAns := Item{
		ID: 11, Text: "Old binary answer?", Options: []string{"One (Recommended)", "Two"},
		Added: now.Add(6 * time.Second).Unix(), Created: now.Add(6 * time.Second).Unix(),
		Done: now.Add(7 * time.Second).Unix(), DoneBy: DoneByYou, Answer: "Two", Via: ViaPage,
	}
	f.Items = append(f.Items, oldDec)
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDone([]Item{oldAns}); err != nil {
		t.Fatal(err)
	}

	// 3. Read-time catch-up appends both missing rows with baseline=true and at=done, without duplicating existing ones.
	rows := readOffRows(t, s, now.Add(8*time.Second), "settle", "ask", "answer", "settle", "answer")
	if !rows[3].At.Equal(now.Add(5*time.Second)) || !strings.Contains(string(rows[3].Data), `"baseline":true`) {
		t.Fatalf("caught-up decision: %+v", rows[3])
	}
	if !rows[4].At.Equal(now.Add(7*time.Second)) || !strings.Contains(string(rows[4].Data), `"baseline":true`) ||
		!strings.Contains(string(rows[4].Data), `"question":"Old binary answer?"`) {
		t.Fatalf("caught-up answer: %+v", rows[4])
	}
	// Repeating read or write adds no duplicates.
	readOffRows(t, s, now.Add(9*time.Second), "settle", "ask", "answer", "settle", "answer")

	// 4. Legacy drops openbot again; overruling decID finds seq 1 by identity and does NOT duplicate settle.
	legacyOverwrite(t, s)
	if _, _, err := s.Overrule(decID, "First decision?", "No", "", now.Add(10*time.Second)); err != nil {
		t.Fatalf("overrule after legacy overwrite: %v", err)
	}
	rows = readOffRows(t, s, now.Add(11*time.Second), "settle", "ask", "answer", "settle", "answer", "overrule")
	var ov overruleData
	if err := json.Unmarshal(rows[5].Data, &ov); err != nil {
		t.Fatal(err)
	}
	if ov.DecisionSeq != 1 || ov.Pick != "No" {
		t.Fatalf("overrule after legacy overwrite: %+v", ov)
	}

	// 5. Legacy overwrites AGAIN after the overrule: catch-up must NOT duplicate the overruled item as an answer.
	legacyOverwrite(t, s)
	readOffRows(t, s, now.Add(12*time.Second), "settle", "ask", "answer", "settle", "answer", "overrule")
}

func TestRecordTakeOverBotOff(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inDone bool
		legacy bool
		merge  bool
	}{
		{name: "settlement on list"},
		{name: "settlement in done", inDone: true},
		{name: "settlement after legacy rewrite", legacy: true},
		{name: "settlement in done after legacy rewrite", inDone: true, legacy: true},
		{name: "merge aged settlement after legacy rewrite", legacy: true, merge: true},
		{name: "merge settlement in done after legacy rewrite", inDone: true, legacy: true, merge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(false)
			old, err := BotStore("earlier", "/tmp/test-socket")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
			if tc.merge {
				if _, err := s.Add(Item{Text: "Existing target work"}, now); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := old.Add(Item{Text: "Still open?", Options: []string{"Yes (Recommended)", "No"}}, now); err != nil {
				t.Fatal(err)
			}
			if _, err := old.Decide(Item{Text: "Earlier decision?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, testReason("done"), now.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if tc.inDone {
				// Advance past doneShown so the settlement moves to old's done/ file before takeover.
				if _, err := old.Add(Item{Text: "Later work"}, now.Add(doneShown+2*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.legacy {
				// Strip openbot metadata from both list and done/ as v0.123.0 does.
				legacyOverwrite(t, old)
				if done, err := old.readDone(false); err == nil && len(done) > 0 {
					for i := range done {
						done[i].OpenBot = nil
					}
					if err := old.saveDone(done); err != nil {
						t.Fatal(err)
					}
				}
			}
			takeAt := now.Add(doneShown + 3*time.Second)
			taken, err := s.TakeOver(old, takeAt)
			if err != nil {
				t.Fatalf("bot-off takeover: %v", err)
			}
			if taken.Merged != tc.merge {
				t.Fatalf("taken.Merged = %v, want %v", taken.Merged, tc.merge)
			}
			// Earlier rows stay intact in the old project's journal.
			readOffRows(t, old, takeAt.Add(time.Second), "ask", "settle")
			// Open asks go on under the new project's journal without copying already-recorded settlements.
			openID := 1
			if tc.merge {
				openID = 2
			}
			if _, err := s.AnswerPick(openID, "Still open?", "Yes", "", ViaPage, 0, takeAt.Add(2*time.Second)); err != nil {
				t.Fatalf("answer taken-over ask: %v", err)
			}
			rows := readOffRows(t, s, takeAt.Add(3*time.Second), "ask", "answer")
			if rows[0].Project != "trial" || rows[0].Rev != 1 || rows[1].AskKey != rows[0].AskKey {
				t.Fatalf("taken-over open ask in new project: %+v", rows)
			}
		})
	}
}

func TestRecordCatchUpLegacyOverruleLinkedToOriginalSettle(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	id, err := s.Decide(Item{Text: "Launch now?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, testReason("ready"), now)
	if err != nil {
		t.Fatal(err)
	}
	origRows := readOffRows(t, s, now, "settle")

	// Simulate v0.123.0 overruling the decision: clears Decided and OpenBot, writes replacement item + tally entry.
	overruleAt := now.Add(10 * time.Second)
	f, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	f.OpenBot = nil
	f.Items = []Item{{
		ID: id, Text: "Launch now?", Options: []string{"Yes (Recommended)", "No"},
		Added: overruleAt.Unix(), Created: now.Unix(), Done: overruleAt.Unix(),
		DoneBy: DoneByYou, Answer: "No",
	}}
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var tallyFile file
	tallyFile.note(s, f.Items[0], TallyOverruled, TallyBoss, overruleAt)
	if err := appendEvents(tallyFile.events); err != nil {
		t.Fatal(err)
	}

	// New dev write triggers catch-up: must record an overrule linked to settle #1, not an ordinary answer.
	if _, err := s.Add(Item{Text: "Follow-up work"}, overruleAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	rows := readOffRows(t, s, overruleAt.Add(2*time.Second), "settle", "overrule")
	if rows[1].AskKey != origRows[0].AskKey || rows[1].Rev != origRows[0].Rev || !rows[1].At.Equal(overruleAt) {
		t.Fatalf("legacy overrule provenance: %+v (orig %+v)", rows[1], origRows[0])
	}
	var ov overruleData
	if err := json.Unmarshal(rows[1].Data, &ov); err != nil {
		t.Fatal(err)
	}
	if ov.DecisionSeq != 1 || ov.FormerItem != id || ov.Was != "Yes" || ov.Pick != "No" || !ov.Baseline {
		t.Fatalf("legacy overrule payload: %+v", ov)
	}
	// Repeating reads/writes must not duplicate.
	readOffRows(t, s, overruleAt.Add(3*time.Second), "settle", "overrule")

	t.Run("renumbered replacement links original settlement not colliding item id", func(t *testing.T) {
		s, enable := botProjectFixture(t, "trial")
		enable(false)
		t1 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Second)
		q := Item{Text: "Launch now?", Options: []string{"Yes (Recommended)", "No"}}
		q.Type = "work_order"
		id1, err := s.Decide(q, testReason("first"), t1)
		if err != nil {
			t.Fatal(err)
		}
		id2, err := s.Decide(q, testReason("second"), t2)
		if err != nil {
			t.Fatal(err)
		}
		if id1 != 1 || id2 != 2 {
			t.Fatalf("expected ids 1, 2; got %d, %d", id1, id2)
		}
		origRows := readOffRows(t, s, t2, "settle", "settle")

		// Both move to done/, then a work item reuses ID 1.
		t3 := t2.Add(doneShown + 2*time.Second)
		workID, err := s.Add(Item{Text: "Reuse id 1"}, t3)
		if err != nil || workID != 1 {
			t.Fatalf("expected reused id 1, got %d (%v)", workID, err)
		}

		// Simulate v0.123.0 overruling original item #1: removes item #1 from done/ (leaving item #2 in done/),
		// assigns replacement item ID 2 (since ID 1 is taken) with Created = t1, and writes tally entry for ID 2.
		overruleAt := t3.Add(time.Second)
		doneItems, err := s.readDone(false)
		if err != nil {
			t.Fatal(err)
		}
		var keptDone []Item
		for _, d := range doneItems {
			if d.ID != 1 {
				d.OpenBot = nil
				keptDone = append(keptDone, d)
			}
		}
		if err := s.saveDone(keptDone); err != nil {
			t.Fatal(err)
		}
		f, err := s.read()
		if err != nil {
			t.Fatal(err)
		}
		f.OpenBot = nil
		rep := Item{
			ID: 2, Text: "Launch now?", Options: q.Options,
			Added: overruleAt.Unix(), Created: t1.Unix(), Done: overruleAt.Unix(),
			DoneBy: DoneByYou, Answer: "No",
		}
		f.Items = append(f.Items, rep)
		f.Next = 3
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		var tallyFile file
		tallyFile.note(s, rep, TallyOverruled, TallyBoss, overruleAt)
		if err := appendEvents(tallyFile.events); err != nil {
			t.Fatal(err)
		}

		// Catch-up must link the overrule to settlement #1 (seq 1, FormerItem 1), NOT settlement #2.
		rows := readOffRows(t, s, overruleAt.Add(time.Second), "settle", "settle", "overrule")
		var ov overruleData
		if err := json.Unmarshal(rows[2].Data, &ov); err != nil {
			t.Fatal(err)
		}
		if ov.DecisionSeq != 1 || ov.FormerItem != 1 || rows[2].AskKey != origRows[0].AskKey {
			t.Fatalf("renumbered legacy overrule linked to wrong decision: row=%+v ov=%+v (want seq 1 key %s)",
				rows[2], ov, origRows[0].AskKey)
		}
	})

	t.Run("same-second double overrule preserves each settlement link", func(t *testing.T) {
		for _, reverseOrder := range []bool{false, true} {
			name := "item 1 then item 2"
			if reverseOrder {
				name = "item 2 then item 1"
			}
			t.Run(name, func(t *testing.T) {
				s, enable := botProjectFixture(t, "trial")
				enable(false)
				t1 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
				q := Item{Text: "Launch now?", Options: []string{"Yes (Recommended)", "No"}}
				q.Type = "work_order"
				id1, err := s.Decide(q, testReason("first"), t1)
				if err != nil {
					t.Fatal(err)
				}
				id2, err := s.Decide(q, testReason("second"), t1)
				if err != nil {
					t.Fatal(err)
				}
				if id1 != 1 || id2 != 2 {
					t.Fatalf("expected ids 1, 2; got %d, %d", id1, id2)
				}
				origRows := readOffRows(t, s, t1, "settle", "settle")

				// Simulate v0.123.0 overruling both decisions before catch-up runs.
				ov1At, ov2At := t1.Add(2*time.Second), t1.Add(3*time.Second)
				if reverseOrder {
					ov1At, ov2At = t1.Add(3*time.Second), t1.Add(2*time.Second)
				}
				rep1 := Item{
					ID: 1, Text: q.Text, Options: q.Options,
					Added: ov1At.Unix(), Created: t1.Unix(), Done: ov1At.Unix(),
					DoneBy: DoneByYou, Answer: "No",
				}
				rep2 := Item{
					ID: 2, Text: q.Text, Options: q.Options,
					Added: ov2At.Unix(), Created: t1.Unix(), Done: ov2At.Unix(),
					DoneBy: DoneByYou, Answer: "No",
				}
				f, err := s.read()
				if err != nil {
					t.Fatal(err)
				}
				f.OpenBot = nil
				f.Items = []Item{rep1, rep2}
				raw, err := json.Marshal(f)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s.path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				var tallyFile file
				tallyFile.note(s, rep1, TallyOverruled, TallyBoss, ov1At)
				tallyFile.note(s, rep2, TallyOverruled, TallyBoss, ov2At)
				if err := appendEvents(tallyFile.events); err != nil {
					t.Fatal(err)
				}

				rows := readOffRows(t, s, t1.Add(4*time.Second), "settle", "settle", "overrule", "overrule")
				for _, r := range rows[2:] {
					var ov overruleData
					if err := json.Unmarshal(r.Data, &ov); err != nil {
						t.Fatal(err)
					}
					wantSeq := uint64(r.Item)
					wantKey := origRows[r.Item-1].AskKey
					if ov.DecisionSeq != wantSeq || ov.FormerItem != r.Item || r.AskKey != wantKey {
						t.Fatalf("overrule for item %d swapped link: row=%+v ov=%+v (want seq %d key %s)",
							r.Item, r, ov, wantSeq, wantKey)
					}
				}
			})
		}
	})

	t.Run("same-second renumbered overrule does not collide with surviving settlement", func(t *testing.T) {
		s, enable := botProjectFixture(t, "trial")
		enable(false)
		t1 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Second)
		q := Item{Text: "Repeat check?", Options: []string{"Run (Recommended)", "Skip"}}
		q.Type = "work_order"
		if _, err := s.Decide(q, testReason("first"), t1); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Decide(q, testReason("second"), t2); err != nil {
			t.Fatal(err)
		}
		origRows := readOffRows(t, s, t2, "settle", "settle")

		// Settlement #2 stays in done/ with (ID=2, Added=t2, Done=t2).
		// Work item takes ID=1; v0.123.0 overrules #1 at the SAME second t2, producing replacement
		// item (ID=2, Added=t2, Done=t2, Created=t1, Decided=nil, Answer="Skip").
		f, err := s.read()
		if err != nil {
			t.Fatal(err)
		}
		surviving := f.Items[1]
		surviving.OpenBot = nil
		if err := s.saveDone([]Item{surviving}); err != nil {
			t.Fatal(err)
		}
		rep := Item{
			ID: 2, Text: q.Text, Options: q.Options,
			Added: t2.Unix(), Created: t1.Unix(), Done: t2.Unix(),
			DoneBy: DoneByYou, Answer: "Skip",
		}
		f.OpenBot = nil
		f.Items = []Item{
			{ID: 1, Text: "Work item", Added: t2.Unix()},
			rep,
		}
		f.Next = 3
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		var tallyFile file
		tallyFile.note(s, rep, TallyOverruled, TallyBoss, t2)
		if err := appendEvents(tallyFile.events); err != nil {
			t.Fatal(err)
		}

		rows := readOffRows(t, s, t2.Add(time.Second), "settle", "settle", "overrule")
		var ov overruleData
		if err := json.Unmarshal(rows[2].Data, &ov); err != nil {
			t.Fatal(err)
		}
		if ov.DecisionSeq != 1 || ov.FormerItem != 1 || rows[2].AskKey != origRows[0].AskKey {
			t.Fatalf("same-second renumbered overrule linked wrong: row=%+v ov=%+v (want seq 1 key %s)",
				rows[2], ov, origRows[0].AskKey)
		}
		// Repeating read must not duplicate.
		readOffRows(t, s, t2.Add(2*time.Second), "settle", "settle", "overrule")
	})
}

func TestRecordOutageOverruleAfterLegacyOverwriteDoesNotDuplicateSettle(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	id, err := s.Decide(Item{Text: "Ship it?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"}, testReason("agreed"), now)
	if err != nil {
		t.Fatal(err)
	}
	orig := readOffRows(t, s, now, "settle")[0]

	// Legacy overwrite drops both list and item openbot refs, then journal becomes read-only (0400).
	legacyOverwrite(t, s)
	path := botLog(s)
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	// Overrule during outage still succeeds on the list.
	if _, _, err := s.Overrule(id, "Ship it?", "No", "", now.Add(time.Second)); err != nil {
		t.Fatalf("overrule during outage: %v", err)
	}
	// Restore journal permissions and recover: must NOT duplicate settle #1.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	rows := readOffRows(t, s, now.Add(2*time.Second), "settle", "overrule")
	var ov overruleData
	if err := json.Unmarshal(rows[1].Data, &ov); err != nil {
		t.Fatal(err)
	}
	if ov.DecisionSeq != 1 || rows[1].AskKey != orig.AskKey || rows[1].Rev != orig.Rev {
		t.Fatalf("recovered overrule did not link original settle #1: %+v / %+v", rows[1], ov)
	}
}

func TestRecordTightensPreexistingJournalModes(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(false)
	dir := botDir(s)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := botLog(s)
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(logPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "Mode check?", Options: []string{"Yes", "No"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want fs.FileMode
	}{
		{filepath.Dir(dir), 0o700},
		{dir, 0o700},
		{logPath, 0o600},
		{filepath.Join(dir, "source"), 0o600},
	} {
		st, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("stat %s: %v", tc.path, err)
		}
		if got := st.Mode().Perm(); got != tc.want {
			t.Errorf("%s mode = %04o, want %04o", tc.path, got, tc.want)
		}
	}
}
