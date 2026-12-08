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
	rows := readBotRows(t, s, now, "ask", "ask", "ask_changed")
	if rows[1].Item != 2 || rows[2].AskKey != old.AskKey || !strings.Contains(string(rows[2].Data), `"state":"withdrawn"`) {
		t.Fatalf("list was not compared again: %+v", rows)
	}
}

func TestOpenBotDoesNotSeedDecisionsAgain(t *testing.T) {
	s, enable := botProjectFixture(t, "trial")
	enable(true)
	now := time.Now()
	if _, err := s.Decide(Item{Text: "Once?", Options: []string{"Yes (Recommended)", "No"}}, "Agreed", now); err != nil {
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
	baseline := readBotRows(t, other, now, "ask")
	if baseline[0].Via != "baseline" {
		t.Fatalf("first read after repair: %+v", baseline[0])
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
	if _, err := s.Decide(q, "Agreed", now); err != nil {
		t.Fatal(err)
	}
	enable(true)
	q.Text = "First writer?"
	id, err := s.Add(q, now)
	if err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, now, "ask", "settle", "ask")
	if rows[0].Via != "baseline" || rows[2].Actor != "boss:boss-trial" || rows[2].Via != "cli" {
		t.Fatalf("wrong first-write baseline or actor: %+v", rows)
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
	if _, err := s.AnswerPick(id, "Old?", "Yes", "", "", 0, now); err != nil {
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
	if _, err := s.Decide(ask("Decide?"), "Resolved while off", now); err != nil {
		t.Fatal(err)
	}
	add("New?")
	enable(true)
	rows := readBotRows(t, s, now, "ask", "ask", "ask_changed", "ask", "ask_changed")
	if got := rows[2]; got.AskKey != initial[0].AskKey || got.Rev != 2 || !bytes.Contains(got.Data, []byte("Updated while off")) {
		t.Fatalf("edited ask: %+v", got)
	}
	if got := rows[3]; got.Rev != 1 || !bytes.Contains(got.Data, []byte("New?")) {
		t.Fatalf("new ask: %+v", got)
	}
	if got := rows[4]; got.AskKey != initial[1].AskKey || got.Rev != 2 || !bytes.Contains(got.Data, []byte(`"state":"withdrawn"`)) {
		t.Fatalf("answered ask: %+v", got)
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
	id, err := s.Decide(Item{Text: "While offline?", Options: []string{"Yes (Recommended)", "No"}}, "Agreed", now)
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
	if _, err := s.Decide(q, "Agreed", settled); err != nil {
		t.Fatal(err)
	}
	rows := readBotRows(t, s, settled, "ask", "settle")
	if !rows[1].At.Equal(settled) || !rows[1].At.After(rows[0].At) {
		t.Fatalf("live settle timestamp: %+v", rows)
	}
}
