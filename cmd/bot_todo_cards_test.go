package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/todo"
)

func cardsEnv(t *testing.T) (string, string) {
	t.Helper()
	useBotMarker(t, agent.BotMarkerEnv)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	withConfig(t, `[[project]]
name = "scoped"
path = "/tmp/scoped"
bot_todo_history = true

[[project]]
name = "closed"
path = "/tmp/closed"
bot_todo_history = true

[[project]]
name = "dev"
path = "/tmp/dev"
`)
	old := botDesktopStates
	t.Cleanup(func() { botDesktopStates = old })
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no server at %s: %v", socket, err)
	}
	withFakeTodoTmux(t, func(args []string) (string, error) { t.Fatalf("unexpected tmux call: %v", args); return "", nil })
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo")
	return socket, dir
}

func readCards(t *testing.T, by string, args ...string) cardReport {
	t.Helper()
	out, stderr, err := execute(t, "", append([]string{"bot", "todo", "cards", "--by", by}, args...)...)
	var r cardReport
	if err != nil || stderr != "" || json.Unmarshal([]byte(out), &r) != nil || r.By != by || r.Cards == nil {
		t.Fatalf("cards %v: %q, %q, %v", args, out, stderr, err)
	}
	return r
}

func TestBotTodoCardsReader(t *testing.T) {
	socket, _ := cardsEnv(t)
	add := func(project, by string) string {
		t.Helper()
		s, err := todo.BotStore(project, socket)
		if err != nil {
			t.Fatal(err)
		}
		it, err := s.AddBot(todo.Item{Text: by, Details: "details", Origin: &todo.Origin{Kind: "bot", Name: by}}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return it.UID
	}
	want := map[string]string{"boss-scoped": add("scoped", "Reader"), "boss-closed": add("closed", "Reader")}
	foreign := add("scoped", "Other")
	got := readCards(t, "Reader").Cards
	if len(got) != len(want) {
		t.Fatalf("reader saw %+v", got)
	}
	for _, c := range got {
		if c.UID == "" || c.UID != want[c.List] {
			t.Fatalf("unexpected card %+v", c)
		}
		delete(want, c.List)
	}
	if cards := readCards(t, "Reader", "--uid", foreign).Cards; len(cards) != 1 || cards[0] != (todo.BotCard{UID: foreign, State: "unknown"}) {
		t.Fatalf("foreign uid: %+v", cards)
	}
}

func TestBotTodoCardsNoServer(t *testing.T) {
	socket, dir := cardsEnv(t)
	s, err := todo.BotStore("scoped", socket)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().Add(-48 * time.Hour)
	const by = "Planista"
	add := func(store todo.Store, text, name string, at time.Time) todo.Item {
		t.Helper()
		it, err := store.AddBot(todo.Item{Text: text, Details: "details", Origin: &todo.Origin{Kind: "bot", Name: name}}, at)
		must(err)
		return it
	}
	removed := add(s, "same title", by, start)
	must(s.WithJournalActor("operator", "cli").Clear(start))
	done := add(s, "same title", by, start.Add(time.Minute))
	if done.UID == removed.UID || done.ID != removed.ID {
		t.Fatal("expected a reused number with a new uid")
	}
	must(s.WithResult("shipped").Done([]int{done.ID}, start.Add(2*time.Minute)))
	closer := todo.Origin{Kind: "bot", Name: "Czyściciel"}
	closeCard := func(it todo.Item, at time.Time) {
		t.Helper()
		must(s.DoneBot(todo.Shown{UID: it.UID, ID: it.ID, Text: it.Text, On: it.On, Added: it.Added}, todo.BotClose{Text: it.Text, By: closer, Reason: "already fixed"}, at))
	}
	closed := add(s, "obsolete", by, start.Add(3*time.Minute))
	closeCard(closed, start.Add(4*time.Minute))
	recent := time.Now().Add(-time.Hour)
	finished := add(s, "recent", by, recent)
	must(s.ByUser().WithResult("confirmed").Done([]int{finished.ID}, recent.Add(time.Minute)))
	open := add(s, "reopened", by, recent.Add(2*time.Minute))
	closeCard(open, recent.Add(3*time.Minute))
	reopened, err := s.Reopen(open.ID, open.Text, recent.Add(4*time.Minute))
	must(err)
	if reopened.UID != open.UID {
		t.Fatal("uid changed on reopen")
	}
	foreign := add(s, "another bot's card", closer.Name, recent.Add(5*time.Minute))
	other, err := todo.BotStore("dev", socket)
	must(err)
	outside := add(other, "outside scope", by, recent)
	must(other.WithResult("hidden").Done([]int{outside.ID}, recent))
	old := add(other, "outside, over a day ago", by, start)
	must(other.WithResult("hidden").Done([]int{old.ID}, start))
	before := todoChecksums(t, dir)
	r := readCards(t, by, "--uid", open.UID, "--uid", done.UID, "--uid", removed.UID, "--uid", closed.UID, "--uid", finished.UID, "--uid", "missing")
	if r.Truncated || r.TallySince != start.Unix() || len(r.Cards) != 6 {
		t.Fatalf("report %+v", r)
	}
	for i, want := range []struct{ uid, state, source, actor, result, text string }{
		{open.UID, "open", "list", "", "", open.Text},
		{finished.UID, "done", "finished", "you", "confirmed", finished.Text},
		{closed.UID, "closed_by_bot", "tally", "bot:" + closer.Name, "already fixed", ""},
		{done.UID, "done", "tally", "boss-scoped", "shipped", ""},
		{removed.UID, "removed", "tally", "operator", "", ""},
		{"missing", "unknown", "", "", "", ""},
	} {
		c := r.Cards[i]
		if c.UID != want.uid || c.State != want.state || c.Source != want.source || c.DoneBy != want.actor || c.Result != want.result || c.Text != want.text {
			t.Errorf("card %d: %+v, want %+v", i, c, want)
		}
	}
	if c := r.Cards[2]; c.ClosedBy == nil || *c.ClosedBy != closer || c.DoneAt != start.Add(4*time.Minute).Unix() {
		t.Errorf("closure %+v", c)
	}
	if got := readCards(t, by, "--list", "boss-scoped").Cards; len(got) != 5 {
		t.Errorf("scope: %+v", got)
	}
	if got := readCards(t, by, "--state", "done", "--since", "1", "--list", "boss-scoped").Cards; len(got) != 1 || got[0].UID != finished.UID {
		t.Errorf("filters: %+v", got)
	}
	for _, tc := range []struct{ by, uid string }{{by, foreign.UID}, {by, old.UID}, {closer.Name, closed.UID}, {closer.Name, open.UID}} {
		got := readCards(t, tc.by, "--uid", tc.uid).Cards
		if len(got) != 1 || got[0] != (todo.BotCard{UID: tc.uid, State: "unknown"}) {
			t.Errorf("leaked card: %+v", got)
		}
	}
	if got := readCards(t, closer.Name).Cards; len(got) != 1 || got[0].UID != foreign.UID {
		t.Errorf("closer saw %+v", got)
	}
	if !maps.Equal(before, todoChecksums(t, dir)) {
		t.Fatal("cards changed todo files")
	}
}

func TestBotTodoCardsLegacyAndErrors(t *testing.T) {
	socket, dir := cardsEnv(t)
	name := config.ServerKey(socket) + "-boss-scoped.json"
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().Add(-time.Hour).Unix()
	write(name, fmt.Sprintf(`{"boss":"boss-scoped","items":[{"id":1,"text":"old","added":%d,"origin":{"name":"Planista"}}]}`, at))
	write("checks/"+name, "{")
	write("tally.jsonl", fmt.Sprintf(`{"kind":"bot-added","boss":"boss-scoped","id":1,"hash":%q,"origin":{"name":"Planista"},"at":%d}
{"kind":"bot-added","boss":"boss-scoped","id":2,"hash":"abc","origin":{"name":"Planista"},"at":%d}
{"kind":"bot-closed","boss":"boss-scoped","id":2,"hash":"abc","origin":{"name":"other"},"reason":"old reason","at":%d}
{"kind":"bot-done","boss":"boss-scoped","id":2,"hash":"abc","origin":{"name":"Planista"},"at":%d}
{"kind":"bot-added","boss":"boss-scoped","id":3,"hash":"xyz","origin":{"name":"Planista"},"at":%d}
`, todo.TextHash("old"), at, at-1, at, at, at-2))
	before := todoChecksums(t, dir)
	cards := readCards(t, "Planista").Cards
	if len(cards) != 3 || cards[0].Match != "id+hash" || cards[0].UID != "" || cards[0].State != "open" || cards[1].State != "closed_by_bot" || cards[1].Result != "old reason" || cards[2].State != "unknown" {
		t.Fatalf("legacy: %+v", cards)
	}
	if !maps.Equal(before, todoChecksums(t, dir)) {
		t.Fatal("created lock or repaired broken checks")
	}
	for _, p := range []string{"done/" + name, name, "tally.jsonl"} {
		write(p, "{")
		out, _, err := execute(t, "", "bot", "todo", "cards", "--by", "Planista", "--uid", "missing")
		botErr(t, out, err, 1)
		if p == name {
			write(p, "{}")
		} else {
			write(p, "[]")
		}
	}
}

func TestBotTodoCardsAccessAndFlags(t *testing.T) {
	_, dir := cardsEnv(t)
	for _, name := range []string{"", "a\nb", strings.Repeat("x", 41)} {
		out, _, err := execute(t, "", "bot", "todo", "cards", "--by", name)
		botErr(t, out, err, 2)
	}
	for _, args := range []string{"--state bad", "--since 0", "--since 2026-02-31", "--uid=", "--list manager", "extra"} {
		out, _, err := execute(t, "", append([]string{"bot", "todo", "cards", "--by", "Planista"}, strings.Fields(args)...)...)
		botErr(t, out, err, 2)
	}
	if got := readCards(t, "Planista").Cards; len(got) != 0 {
		t.Fatal(got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty read created todo directory: %v", err)
	}
}

func TestBotTodoCardsWindow(t *testing.T) {
	_, dir := cardsEnv(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	at := time.Now().AddDate(0, 0, -45)
	for i := range 501 {
		fmt.Fprintf(&log, `{"kind":"bot-added","boss":"boss-scoped","id":%d,"uid":"c-%08d","origin":{"name":"Planista"},"at":%d}`+"\n", i+1, i, at.Unix()+int64(i))
	}
	if err := os.WriteFile(filepath.Join(dir, "tally.jsonl"), []byte(log.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if got := readCards(t, "Planista").Cards; len(got) != 0 {
		t.Fatalf("default window: %d", len(got))
	}
	r := readCards(t, "Planista", "--since", at.Format(time.DateOnly))
	if !r.Truncated || len(r.Cards) != 500 || r.Cards[0].ID != 501 || r.Cards[499].ID != 2 {
		t.Fatalf("truncation: %d cards", len(r.Cards))
	}
	if got := readCards(t, "Planista", "--uid", "c-00000000").Cards; len(got) != 1 || got[0].ID != 1 {
		t.Errorf("explicit uid: %+v", got)
	}
}

func TestBotTodoCardsScopeBeforeRead(t *testing.T) {
	socket, dir := cardsEnv(t)
	prefix := config.ServerKey(socket) + "-boss-"
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	checkError := func() {
		t.Helper()
		out, _, err := execute(t, "", "bot", "todo", "cards", "--by", "Planista")
		botErr(t, out, err, 1)
	}
	// What history would read of projects without it isn't opened
	write("done/"+prefix+"dev.json", "{")
	write("desktop-local_other.json", "{")
	botDesktopStates = func([]string) (map[string]desktop.State, error) { return map[string]desktop.State{}, nil }
	write("tally.jsonl", `{"boss":"boss-dev","kind":"bot-done","id":"broken"}`+"\n")
	if got := readCards(t, "Planista", "--uid", "missing").Cards; len(got) != 1 || got[0].State != "unknown" {
		t.Fatal(got)
	}
	write("tally.jsonl", `{"boss":"boss-scoped","kind":"bot-done","id":"broken"}`+"\n")
	checkError()
	write("tally.jsonl", "")
	write(prefix+"scoped.json", "{")
	checkError()
	write(prefix+"scoped.json", "{}")
	// App sessions not read: their cards are left out, and it says so
	botDesktopStates = func([]string) (map[string]desktop.State, error) { return nil, errors.New("records unreadable") }
	write("desktop-local_other.json", "{}")
	if out, _, err := execute(t, "", "bot", "todo", "cards", "--by", "Planista"); err != nil || !strings.Contains(out, `"error":"app sessions not read, so their cards are left out: records unreadable"`) {
		t.Errorf("records unread: %v %q", err, out)
	}
}

func TestBotTodoCardsLegacyRenumber(t *testing.T) {
	for _, action := range []string{"reopen", "merge", "distinct"} {
		t.Run(action, func(t *testing.T) {
			socket, _ := cardsEnv(t)
			s, err := todo.BotStore("scoped", socket)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().Add(-time.Hour)
			const by = "Czyściciel"
			it := todo.Item{Text: "legacy", Origin: &todo.Origin{Kind: "bot", Name: by}}
			id, err := s.Add(it, now)
			if err != nil {
				t.Fatal(err)
			}
			dst := s
			if action == "distinct" {
				other, err := todo.BotStore("dev", socket)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := other.Add(it, now); err != nil {
					t.Fatal(err)
				}
				if err := s.Clear(now); err != nil {
					t.Fatal(err)
				}
				if got := readCards(t, by).Cards; len(got) != 2 {
					t.Fatalf("collapsed separate cards: %+v", got)
				}
				return
			}
			if action == "reopen" {
				if err := s.Done([]int{id}, now); err != nil {
					t.Fatal(err)
				}
				if err := s.Clear(now); err != nil {
					t.Fatal(err)
				}
			} else {
				dst, err = todo.BotStore("dev", socket)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := dst.Add(todo.Item{Text: "ordinary"}, now); err != nil {
				t.Fatal(err)
			}
			if action == "reopen" {
				_, err = s.Reopen(id, it.Text, now.Add(time.Minute))
			} else {
				_, err = dst.TakeOver(s, now.Add(time.Minute))
			}
			if err != nil {
				t.Fatal(err)
			}
			got := readCards(t, by).Cards
			if len(got) != 1 || got[0].ID != 2 || got[0].List != dst.Boss() || got[0].State != "open" || got[0].AddedAt != now.Unix() {
				t.Fatalf("want only the renumbered card, got %+v", got)
			}
		})
	}
}
