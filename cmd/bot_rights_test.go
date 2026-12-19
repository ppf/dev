package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/triage"
)

// rightsConfig is projects dev and vitay, each with the switch lines given.
func rightsConfig(dev, vitay string) string {
	return "[[project]]\nname = 'dev'\npath = '/tmp/dev'\n" + dev + "\n[[project]]\nname = 'vitay'\npath = '/tmp/vitay'\n" + vitay + "\n"
}

const allSwitches = "bot_todo = true\nbot_todo_done = true\nbot_todo_history = true"

// rightsEnv is botDoneEnv with the config and app sessions local_dev, local_vitay and local_none (in no project's
// folder), and on each of the five lists an open card and one finished two days ago, both made by Planner.
func rightsEnv(t *testing.T, config string) map[string]todo.Store {
	t.Helper()
	return rightsEnvBy(t, config, "Planner")
}

// rightsEnvBy is rightsEnv with the cards made by by.
func rightsEnvBy(t *testing.T, config, by string) map[string]todo.Store {
	t.Helper()
	socket := botDoneEnv(t, nil, nil)
	withConfig(t, config)
	botDesktopStates = func(ids []string) (map[string]desktop.State, error) {
		out := map[string]desktop.State{}
		for _, id := range ids {
			out[id] = desktop.State{OriginCwd: map[string]string{"local_dev": "/tmp/dev/sub", "local_vitay": "/tmp/vitay", "local_none": "/tmp/elsewhere"}[id]}
		}
		return out, nil
	}
	stores := map[string]todo.Store{}
	for _, project := range []string{"dev", "vitay"} {
		s, err := todo.BotStore(project, socket)
		if err != nil {
			t.Fatal(err)
		}
		stores["boss-"+project] = s
	}
	for _, id := range []string{"local_dev", "local_vitay", "local_none"} {
		s, err := todo.Desktop(id)
		if err != nil {
			t.Fatal(err)
		}
		stores[id] = s
	}
	for list, s := range stores {
		old := time.Now().Add(-48 * time.Hour)
		it := todo.Item{Text: "old card of " + list, Details: "d", Origin: &todo.Origin{Kind: "bot", Name: by}}
		id, err := s.Add(it, old)
		if err == nil {
			err = s.WithResult("result of "+list).Done([]int{id}, old.Add(time.Minute))
		}
		if err == nil {
			it.Text = "open card of " + list
			_, err = s.Add(it, time.Now())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return stores
}

func openID(t *testing.T, s todo.Store) string {
	t.Helper()
	l, err := s.Read(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return !it.Done })
	if i < 0 {
		t.Fatalf("no open card: %+v", l.Items)
	}
	return strconv.Itoa(l.Items[i].ID)
}

// triageInput is a batch of one card on each list, every one claiming project dev.
func triageInput(lists ...string) string {
	var cards []string
	for _, l := range lists {
		cards = append(cards, `{"project":"dev","list":"`+l+`","id":1,"title":"card on `+l+`","created_at":"2026-12-01","due":"","done_when":"","why_uncertain":"old"}`)
	}
	return "[" + strings.Join(cards, ",") + "]"
}

var volatile = regexp.MustCompile(`"uid":"[^"]*"|"gen":"[^"]*"|\b\d{10}\b`)

// Every action answers two bots of different names alike, refused or not, each asking for its own card two days old
// (show and start: TestBotTodoStartAnyBot).
func TestBotNameOpensNothing(t *testing.T) {
	names := []string{"Planner", "Cleaner"}
	for name, config := range map[string]string{"on": rightsConfig(allSwitches, ""), "off": rightsConfig("", "")} {
		t.Run(name, func(t *testing.T) {
			answers := map[string][]string{}
			for _, by := range names {
				stores := rightsEnvBy(t, config, by)
				id := openID(t, stores["boss-dev"])
				uid := oldBotCard(t, stores["boss-dev"], by)
				for _, c := range []struct {
					stdin string
					args  []string
				}{
					{"", []string{"todo", "add", "dev", "New", "--details", "d"}},
					{"", []string{"todo", "lists"}},
					{"", []string{"todo", "cards", "--uid", uid}},
					{"", []string{"todo", "done", id, "--list", "boss-dev", "--text", "open card of boss-dev", "--reason", "stale now"}},
					{triageInput("boss-dev", "local_dev"), []string{"triage", "send", "--request-id", "r1", "--input", "-"}},
					{"", []string{"triage", "get", "tb1"}},
					{"", []string{"triage", "list"}},
				} {
					out, _, err := execute(t, c.stdin, append(append([]string{"bot"}, c.args...), "--by", by)...)
					what := strings.Join(c.args[:2], " ")
					code, want := 0, 0
					if err != nil {
						code = exitCode(err)
					}
					if name == "off" && what != "todo cards" {
						want = 3
					}
					if code != want {
						t.Errorf("%s as %s: exit %d, want %d: %v %q", what, by, code, want, err, out)
					}
					// History on: its own old card, done; off: unknown, as dev todo --all shows none two days old
					if wantState := map[string]string{"on": `"state":"done"`, "off": `"state":"unknown"`}[name]; what == "todo cards" && !strings.Contains(out, wantState) {
						t.Errorf("cards as %s: %q, want %s", by, out, wantState)
					}
					out = strings.ReplaceAll(volatile.ReplaceAllString(out, "~"), by, "BOT")
					answers[what] = append(answers[what], strconv.Itoa(code)+" "+out)
				}
			}
			for what, got := range answers {
				if got[0] != got[1] {
					t.Errorf("%s: %s got\n%s%s got\n%s", what, names[0], got[0], names[1], got[1])
				}
			}
		})
	}
}

// oldBotCard is the uid of a card by made on s two days ago and done since.
func oldBotCard(t *testing.T, s todo.Store, by string) string {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour)
	it, err := s.AddBot(todo.Item{Text: "own old card", Details: "d", Origin: &todo.Origin{Kind: "bot", Name: by}}, old)
	if err == nil {
		err = s.WithResult("shipped").Done([]int{it.ID}, old.Add(time.Minute))
	}
	if err != nil || it.UID == "" {
		t.Fatalf("own old card: %+v, %v", it, err)
	}
	return it.UID
}

// A project's switches open that project only, and its app sessions' lists by their folder, never by what the bot
// says; a list in no project is refused with every switch on.
func TestBotSwitchesOpenOneProject(t *testing.T) {
	for _, tc := range []struct{ on, off, config string }{
		{"dev", "vitay", rightsConfig(allSwitches, "")},
		{"vitay", "dev", rightsConfig("", allSwitches)},
		{"dev", "vitay", "bot_all = true\n" + rightsConfig(allSwitches, "")},
	} {
		t.Run(tc.on, func(t *testing.T) {
			stores := rightsEnv(t, tc.config)
			onLists, offLists := []string{"boss-" + tc.on, "local_" + tc.on}, []string{"boss-" + tc.off, "local_" + tc.off, "local_none"}
			bot := func(stdin string, args ...string) (string, error) {
				out, _, err := execute(t, stdin, append(append([]string{"bot"}, args...), "--by", "Planner")...)
				return out, err
			}

			out, err := bot("", "todo", "add", tc.off, "New", "--details", "d")
			if got := botErr(t, out, err, 3); !strings.Contains(got, `bot_todo is off for project "`+tc.off+`"`) {
				t.Errorf("add: %q", got)
			}

			out, err = bot("", "todo", "lists")
			for _, l := range onLists {
				if err != nil || !strings.Contains(out, "open card of "+l) {
					t.Errorf("lists lacks %s: %v %q", l, err, out)
				}
			}
			for _, l := range offLists {
				if strings.Contains(out, l) {
					t.Errorf("lists shows %s: %q", l, out)
				}
			}

			// The full history where it is on; elsewhere what dev todo --all shows
			cards := readCards(t, "Planner").Cards
			states := map[string][]string{}
			for _, c := range cards {
				states[c.List] = append(states[c.List], c.State)
			}
			want := map[string][]string{onLists[0]: {"open", "done"}, onLists[1]: {"open", "done"}, offLists[0]: {"open"}}
			if !reflect.DeepEqual(states, want) {
				t.Errorf("cards = %v, want %v", states, want)
			}

			// A batch with one card outside is refused whole, whatever project the card claims
			for i, l := range append(slices.Clone(offLists), "manager", tc.on, "boss-ghost") {
				out, err = bot(triageInput(onLists[0], l), "triage", "send", "--request-id", "mixed-"+strconv.Itoa(i), "--input", "-")
				if got := botErr(t, out, err, 3); !strings.Contains(got, "off for project") && !strings.Contains(got, "in no project") {
					t.Errorf("triage send %s: %q", l, got)
				}
			}
			if out, err = bot(triageInput(onLists...), "triage", "send", "--request-id", "ok", "--input", "-"); err != nil || !strings.Contains(out, `"batch_id":"tb1"`) {
				t.Fatalf("triage send: %v %q", err, out)
			}
			if out, err = bot("", "triage", "list"); err != nil || !strings.Contains(out, "tb1") {
				t.Errorf("triage list: %v %q", err, out)
			}

			for _, l := range offLists {
				out, err = bot("", "todo", "done", openID(t, stores[l]), "--list", l, "--text", "open card of "+l, "--reason", "stale now")
				if got := botErr(t, out, err, 3); got != "no list "+l {
					t.Errorf("done on %s: %q", l, got)
				}
			}
			for _, l := range onLists {
				if out, err = bot("", "todo", "done", openID(t, stores[l]), "--list", l, "--text", "open card of "+l, "--reason", "stale now"); err != nil {
					t.Errorf("done on %s: %v %q", l, err, out)
				}
			}

			// App sessions not read: a batch with their cards is refused, and list says some may be missing
			old := botDesktopStates
			botDesktopStates = func([]string) (map[string]desktop.State, error) { return nil, errors.New("records unreadable") }
			out, err = bot(triageInput(onLists...), "triage", "send", "--request-id", "unread", "--input", "-")
			if got := botErr(t, out, err, 3); !strings.Contains(got, "project not known: app sessions not read") {
				t.Errorf("triage send, records unread: %q", got)
			}
			if out, err = bot("", "triage", "list"); err != nil || strings.Contains(out, "tb1") || !strings.Contains(out, "app sessions not read, so batches with their cards may be missing") {
				t.Errorf("triage list, records unread: %v %q", err, out)
			}
			botDesktopStates = old

			ts, _, err := triageStore(todoTmux())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ts.Answer("tb1", []triage.Verdict{{List: onLists[0], ID: 1, Verdict: triage.Keep}, {List: onLists[1], ID: 1, Verdict: triage.Keep}}, time.Now()); err != nil {
				t.Fatal(err)
			}
			// The batch is out of reach once only the other project is on, and not marked read by the try
			flipped := rightsConfig("", allSwitches)
			if tc.on == "vitay" {
				flipped = rightsConfig(allSwitches, "")
			}
			withConfig(t, flipped)
			if out, err = bot("", "triage", "list"); err != nil || strings.Contains(out, "tb1") {
				t.Errorf("triage list with %s off: %v %q", tc.on, err, out)
			}
			out, err = bot("", "triage", "get", "tb1")
			if got := botErr(t, out, err, 3); got != `no triage batch "tb1"` {
				t.Errorf("triage get: %q", got)
			}
			if b, err := ts.Get("tb1"); err != nil || b.ReadAt != 0 {
				t.Errorf("a refused get marked it read: %+v, %v", b, err)
			}
		})
	}
}

// Each old key in the file: every command it stood for refuses, naming it and the switch to set; the others go on.
func TestOldBotKeysRefuse(t *testing.T) {
	type call struct {
		args []string
		key  string // the switch
	}
	add := call{[]string{"todo", "add", "dev", "New", "--details", "d"}, "bot_todo"}
	cards := call{[]string{"todo", "cards"}, "bot_todo_history"}
	tidy := []call{
		{[]string{"todo", "lists"}, "bot_todo_done"},
		{[]string{"todo", "done", "1", "--list", "boss-dev", "--text", "x", "--reason", "stale now"}, "bot_todo_done"},
		{[]string{"triage", "send", "--request-id", "r", "--input", "-"}, "bot_todo_done"},
		{[]string{"triage", "get", "tb1"}, "bot_todo_done"},
		{[]string{"triage", "list"}, "bot_todo_done"},
	}
	for _, tc := range []struct {
		old, config string
		refused, on []call
	}{
		{"bot_todo_done_agents", "bot_todo_done_agents = ['Planner']\n" + rightsConfig(allSwitches, ""), append(tidy, cards), []call{add}},
		{"bot_todo_read_agents", "bot_todo_read_agents = []\n" + rightsConfig(allSwitches, ""), []call{cards}, []call{add, tidy[0]}},
		{"bot_todo_agents", rightsConfig(allSwitches+"\nbot_todo_agents = 'Planner'", ""), []call{add}, []call{tidy[0], cards}},
		{"bot_todo_agents", "bot_todo_agents = []\n" + rightsConfig(allSwitches, ""), []call{add, cards}, tidy[:1]},
	} {
		t.Run(tc.old, func(t *testing.T) {
			rightsEnv(t, tc.config)
			run := func(c call) (string, error) {
				out, _, err := execute(t, "[]", append(append([]string{"bot"}, c.args...), "--by", "Planner")...)
				return out, err
			}
			for _, c := range tc.refused {
				out, err := run(c)
				if got := botErr(t, out, err, 3); !strings.Contains(got, "old key "+tc.old+": remove it and set "+c.key+" = true") {
					t.Errorf("%v: %q", c.args, got)
				}
			}
			for _, c := range tc.on {
				if out, err := run(c); err != nil {
					t.Errorf("%v: %v %q", c.args, err, out)
				}
			}
			// Held back in its own project only: today's reads there, and told why
			if tc.old == "bot_todo_agents" && !strings.HasPrefix(tc.config, "bot_todo_agents") {
				r := readCards(t, "Planner")
				lists := map[string]int{}
				for _, c := range r.Cards {
					lists[c.List]++
				}
				if r.TallySince != 0 || !reflect.DeepEqual(lists, map[string]int{"boss-dev": 1, "boss-vitay": 1}) ||
					!strings.Contains(r.Error, `project "dev": bot_todo_history is off while projects.toml has the old key bot_todo_agents`) {
					t.Errorf("cards = %+v", r)
				}
			}
		})
	}
}

// With every switch off, cards is the bot's own cards as dev todo --all --json gives any bot, and nothing more.
func TestBotCardsWithoutHistoryAreTodaysReads(t *testing.T) {
	stores := rightsEnv(t, rightsConfig("", ""))
	for _, list := range []string{"boss-dev", "boss-vitay", "local_dev"} {
		for i, result := range []string{"", "shipped"} {
			at := time.Now().Add(-time.Duration(i+1) * time.Hour)
			it, err := stores[list].AddBot(todo.Item{Text: "recent " + strconv.Itoa(i) + " of " + list, Details: "d", Origin: &todo.Origin{Kind: "bot", Name: "Planner"}}, at)
			if err == nil && result != "" {
				err = stores[list].WithResult(result).Done([]int{it.ID}, at.Add(time.Minute))
			}
			if err == nil && result == "" && list == "boss-vitay" {
				err = stores[list].DoneBot(botShown(t, stores[list], it.ID), todo.BotClose{Text: it.Text, By: todo.Origin{Kind: "bot", Name: "Cleaner"}, Reason: "stale now"}, at.Add(time.Minute))
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	useBotMarker(t, agent.BotMarkerEnv)
	var lists []bossList
	out, _, err := execute(t, "", "todo", "--all", "--json")
	if err != nil || json.Unmarshal([]byte(out), &lists) != nil {
		t.Fatalf("todo --all: %v %q", err, out)
	}
	var want []todo.BotCard
	for _, l := range lists {
		add := func(uid, text string, id int, added, done int64, by, result string, origin, closedBy *todo.Origin) {
			if origin == nil || origin.Name != "Planner" {
				return
			}
			c := todo.BotCard{UID: uid, List: l.Boss, ID: id, Hash: todo.TextHash(text), Match: "uid", State: "open", AddedAt: added, Text: text, Source: "list"}
			if uid == "" {
				c.Match = "id+hash"
			}
			if done != 0 {
				c.State, c.DoneAt, c.DoneBy, c.Result, c.Source = "done", done, by, result, "finished"
			}
			if closedBy != nil {
				c.State, c.ClosedBy = "closed_by_bot", closedBy
			}
			want = append(want, c)
		}
		for _, it := range l.Items {
			add(it.UID, it.Text, it.ID, cmp.Or(it.Created, it.Added), it.DoneAt, it.DoneBy, it.Result, it.Origin, it.ClosedBy)
		}
		for _, f := range l.Finished {
			add(f.UID, f.Text, f.ID, 0, f.DoneAt, f.DoneBy, f.Result, f.Origin, f.ClosedBy)
		}
	}
	r := readCards(t, "Planner")
	byText := func(a, b todo.BotCard) int { return strings.Compare(a.Text, b.Text) }
	slices.SortFunc(want, byText)
	slices.SortFunc(r.Cards, byText)
	if len(want) != 6 || !slices.ContainsFunc(want, func(c todo.BotCard) bool { return c.State == "closed_by_bot" }) || !reflect.DeepEqual(r.Cards, want) || r.TallySince != 0 {
		t.Errorf("cards = %+v\nwant %+v", r, want)
	}
}

// Starting a boss warns once, in one line, of old keys; none without them.
func TestBossStartWarnsOfOldBotKeys(t *testing.T) {
	t.Setenv("DEV_NO_SERVE", "1")
	for config, want := range map[string]string{
		"bot_todo_done_agents = ['Planner']\nbot_todo_read_agents = ['Planner']\n" + rightsConfig("", ""): "bot_todo_done_agents, bot_todo_read_agents",
		rightsConfig(allSwitches, ""): "",
	} {
		botDoneEnv(t, nil, nil)
		t.Setenv(agent.OpenBotMarkerEnv, "")
		withConfig(t, config)
		// Refused right after, so nothing starts: the project allows Claude only
		_, stderr, err := execute(t, "", "boss", "dev", "--background", "--agent", agent.Agy)
		if err == nil || !strings.Contains(err.Error(), "doesn't allow agy") {
			t.Fatalf("boss dev --agent agy: %v", err)
		}
		if want == "" && strings.Contains(stderr, "projects.toml") || want != "" && strings.Count(stderr, "⚠ projects.toml: "+want) != 1 {
			t.Errorf("stderr %q, want %q once", stderr, want)
		}
	}
}

// folderEnv is botDoneEnv in a real temporary folder root, with config (root for @) and app sessions at the folders
// given (root for @), each list with an open card by Planner.
func folderEnv(t *testing.T, config string, sessions map[string]string) string {
	t.Helper()
	botDoneEnv(t, nil, nil)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	withConfig(t, strings.ReplaceAll(config, "@", root))
	botDesktopStates = func(ids []string) (map[string]desktop.State, error) {
		out := map[string]desktop.State{}
		for _, id := range ids {
			out[id] = desktop.State{OriginCwd: strings.ReplaceAll(sessions[id], "@", root)}
		}
		return out, nil
	}
	for id := range sessions {
		s, err := todo.Desktop(id)
		if err == nil {
			_, err = s.Add(todo.Item{Text: "open card of " + id, Details: "d", Origin: &todo.Origin{Kind: "bot", Name: "Planner"}}, time.Now())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// A folder whose project isn't certain opens nothing: a deleted folder behind a link, a .. or relative path, another
// letter case. A deleted folder plainly inside a project is that project's.
func TestBotFolderLookupFailsClosed(t *testing.T) {
	config := "[[project]]\nname = 'dev'\npath = '@/work/dev'\n" + allSwitches +
		"\n[[project]]\nname = 'vitay'\npath = '@/repos/vitay'\n[[project]]\nname = 'third'\npath = '@/work/dev/Third'\n"
	sessions := map[string]string{
		"local_link": "@/work/dev/link/sub",
		"local_dots": "@/work/dev/link/../gone",
		"local_rel":  "work/dev/x",
		"local_case": "@/work/dev/third/x",
		"local_ok":   "@/work/dev/gone/x",
	}
	root := folderEnv(t, config, sessions)
	mkdirs(t, root, "work/dev/Third", "repos/vitay")
	if err := os.Symlink(filepath.Join(root, "repos/vitay"), filepath.Join(root, "work/dev/link")); err != nil {
		t.Fatal(err)
	}
	bot := func(stdin string, args ...string) (string, error) {
		out, _, err := execute(t, stdin, append(append([]string{"bot"}, args...), "--by", "Planner")...)
		return out, err
	}
	out, err := bot("", "todo", "lists")
	if err != nil || !strings.Contains(out, "local_ok") {
		t.Fatalf("lists: %v %q", err, out)
	}
	cards := readCards(t, "Planner").Cards
	for id := range sessions {
		if id == "local_ok" {
			continue
		}
		if strings.Contains(out, id) {
			t.Errorf("lists shows %s: %q", id, out)
		}
		if slices.ContainsFunc(cards, func(c todo.BotCard) bool { return c.List == id }) {
			t.Errorf("cards shows %s: %+v", id, cards)
		}
		if out, err := bot("", "todo", "done", "1", "--list", id, "--text", "open card of "+id, "--reason", "stale now"); exitCode(err) != 3 {
			t.Errorf("done on %s: %v %q", id, err, out)
		}
		if out, err := bot(triageInput(id), "triage", "send", "--request-id", id, "--input", "-"); exitCode(err) != 3 {
			t.Errorf("triage send %s: %v %q", id, err, out)
		}
	}
	// Two projects on one folder: neither
	withConfig(t, strings.ReplaceAll(config+"[[project]]\nname = 'twin'\npath = '@/work/dev'\n", "@", root))
	if out, err := bot("", "todo", "lists"); err != nil || strings.Contains(out, "local_ok") {
		t.Errorf("lists with a twin project: %v %q", err, out)
	}
	// A project path relative or not read: no folder is certain
	t.Chdir(filepath.Join(root, "work/dev"))
	withConfig(t, strings.ReplaceAll(config+"[[project]]\nname = 'rel'\npath = 'rel'\n", "@", root))
	if out, err := bot("", "todo", "lists"); err != nil || strings.Contains(out, "local_ok") {
		t.Errorf("lists with a relative path: %v %q", err, out)
	}
	withConfig(t, strings.ReplaceAll(config+"[[project]]\nname = 'home'\npath = '~/x'\n", "@", root))
	t.Setenv("HOME", "")
	if out, err := bot("", "todo", "lists"); err != nil || strings.Contains(out, "local_ok") {
		t.Errorf("lists with a path not read: %v %q", err, out)
	}
}

// Switches and folders come from one read of projects.toml: a change between reads opens nothing neither allows.
func TestBotFolderLookupUsesTheSwitchesRead(t *testing.T) {
	before := "[[project]]\nname = 'dev'\npath = '@/a'\n" + allSwitches + "\n[[project]]\nname = 'vitay'\npath = '@/b'\n"
	after := "[[project]]\nname = 'dev'\npath = '@/b'\n"
	root := folderEnv(t, before, map[string]string{"local_b": "@/b"})
	mkdirs(t, root, "a", "b")
	states := botDesktopStates
	botDesktopStates = func(ids []string) (map[string]desktop.State, error) {
		withConfig(t, strings.ReplaceAll(after, "@", root))
		return states(ids)
	}
	for _, args := range [][]string{
		{"todo", "lists"},
		{"todo", "done", "1", "--list", "local_b", "--text", "open card of local_b", "--reason", "stale now"},
		{"todo", "cards"},
	} {
		withConfig(t, strings.ReplaceAll(before, "@", root))
		out, _, err := execute(t, "", append(append([]string{"bot"}, args...), "--by", "Planner")...)
		if args[1] == "done" && exitCode(err) != 3 || args[1] != "done" && (err != nil || strings.Contains(out, "local_b")) {
			t.Errorf("%v: %v %q", args, err, out)
		}
	}
}

// Nothing a bot reads names a project or list it has no switch for: refusals answer as for what is absent, notes say
// nothing of which. Where it has a switch in the project, the refusal still names the switch to set.
func TestBotRefusalsNameNothingOff(t *testing.T) {
	stores := rightsEnv(t, rightsConfig("bot_todo_done = true", ""))
	bot := func(stdin string, args ...string) string {
		out, _, _ := execute(t, stdin, append(append([]string{"bot"}, args...), "--by", "Planner")...)
		return out
	}
	hidden := regexp.MustCompile(`vitay|local_none`)
	absent := func(out, list string) string { return strings.ReplaceAll(out, list, "X") }

	ts, _, err := triageStore(todoTmux())
	if err != nil {
		t.Fatal(err)
	}
	want := absent(bot("", "triage", "get", "tb9"), "tb9")
	for i, list := range []string{"boss-vitay", "local_vitay", "local_none"} {
		cards, err := triage.ParseCards([]byte(triageInput(list)))
		if err != nil {
			t.Fatal(err)
		}
		b, _, err := ts.Send("held-"+strconv.Itoa(i), "Planner", cards, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if got := absent(bot("", "triage", "get", b.ID), b.ID); got != want {
			t.Errorf("triage get of a batch on %s: %q, want as absent %q", list, got, want)
		}
	}
	for _, list := range []string{"boss-vitay", "local_vitay", "local_none"} {
		got := bot("", "todo", "done", openID(t, stores[list]), "--list", list, "--text", "open card of "+list, "--reason", "stale now")
		if want := absent(bot("", "todo", "done", "1", "--list", "local_ghost", "--text", "x", "--reason", "stale now"), "local_ghost"); absent(got, list) != want {
			t.Errorf("done on %s: %q, want as absent %q", list, got, want)
		}
		if got := bot(triageInput(list), "triage", "send", "--request-id", "s-"+list, "--input", "-"); hidden.MatchString(strings.ReplaceAll(got, list, "X")) {
			t.Errorf("triage send %s: %q", list, got)
		}
	}

	// App sessions not read, the reason naming them: notes say only that some are left out
	old := botDesktopStates
	botDesktopStates = func(ids []string) (map[string]desktop.State, error) {
		return nil, errors.New("records of " + strings.Join(ids, ", ") + " unreadable")
	}
	for _, args := range [][]string{{"todo", "lists"}, {"triage", "list"}} {
		if got := bot("", args...); hidden.MatchString(got) || !strings.Contains(got, `"error"`) {
			t.Errorf("%v, app sessions not read: %q", args, got)
		}
	}
	if got := absent(bot("", "triage", "get", "tb2"), "tb2"); got != want {
		t.Errorf("triage get of a batch on an app session, records unread: %q, want as absent %q", got, want)
	}
	botDesktopStates = old

	// Guidance where the bot has a switch in the project
	withConfig(t, rightsConfig("bot_todo_done = true", "bot_todo = true"))
	if got := bot("", "todo", "done", openID(t, stores["boss-vitay"]), "--list", "boss-vitay", "--text", "open card of boss-vitay", "--reason", "stale now"); !strings.Contains(got, `bot_todo_done is off for project \"vitay\"`) {
		t.Errorf("done on boss-vitay with bot_todo on there: %q", got)
	}

	// A hidden or unread card hides the batch whatever card comes first; send keeps the hint for the card it may see
	withConfig(t, rightsConfig("bot_todo = true", "")+"[[project]]\nname = 'other'\npath = '/tmp/other'\nbot_todo_done = true\n")
	hint := `bot_todo_done is off for project \"dev\"`
	unread := func(ids []string) (map[string]desktop.State, error) { return nil, errors.New("unreadable") }
	for i, lists := range [][]string{{"boss-dev", "boss-vitay"}, {"boss-vitay", "boss-dev"}, {"boss-dev", "local_vitay"}, {"local_vitay", "boss-dev"}} {
		botDesktopStates = old
		if strings.HasPrefix(lists[0], "local_") || strings.HasPrefix(lists[1], "local_") {
			botDesktopStates = unread
		}
		cards, err := triage.ParseCards([]byte(triageInput(lists...)))
		if err != nil {
			t.Fatal(err)
		}
		b, _, err := ts.Send("mixed-"+strconv.Itoa(i), "Planner", cards, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := execute(t, "", "bot", "triage", "get", b.ID, "--by", "Planner")
		if got := absent(out, b.ID); got != want || exitCode(err) != 3 {
			t.Errorf("triage get of a batch on %v: %v %q, want as absent %q", lists, err, got, want)
		}
		out, _, err = execute(t, triageInput(lists...), "bot", "triage", "send", "--request-id", "m-"+strconv.Itoa(i), "--input", "-", "--by", "Planner")
		if !strings.Contains(out, hint) || exitCode(err) != 3 {
			t.Errorf("triage send of %v: %v %q, want the hint %s", lists, err, out, hint)
		}
	}
	botDesktopStates = old

	// An old key holding back a project the bot has no switch in: cards doesn't name it
	withConfig(t, rightsConfig(allSwitches, "bot_todo_agents = []"))
	if r := readCards(t, "Planner"); hidden.MatchString(r.Error) {
		t.Errorf("cards error: %q", r.Error)
	}
}

// Folder → project fails closed on what it can't prove: per folder, and for every folder when a project path isn't
// certain.
func TestBotFoldersTable(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := func(p string) string { return filepath.Join(root, p) }
	mkdirs(t, root, "work/dev/Third", "work/dev/sub", "work/dev/caf\u00e9", "repos/vitay")
	for link, to := range map[string]string{
		"work/dev/live": r("repos/vitay"), "work/dev/dead": r("repos/gone"), "work/dev/loop": r("work/dev/loop"),
		"alias": r("work/dev/sub"), "deadroot": r("nowhere"),
	} {
		if err := os.Symlink(to, r(link)); err != nil {
			t.Fatal(err)
		}
	}
	base := []config.Project{
		{Name: "dev", Path: r("work/dev")}, {Name: "vitay", Path: r("repos/vitay")},
		{Name: "third", Path: r("work/dev/Third")}, {Name: "cafe", Path: r("work/dev/caf\u00e9")},
	}
	for _, c := range []struct{ dir, want string }{
		{r("work/dev/x"), "dev"},
		{r("work/dev/gone/x"), "dev"},
		{r("repos/vitay/x"), "vitay"},
		{r("work/dev/live/x"), "vitay"},
		{r("work/dev/Third/x"), "third"},
		{r("work/dev/dead/sub"), ""},
		{r("work/dev/dead"), ""},
		{r("work/dev/loop/x"), ""},
		{root + "/work/dev/../dev/x", ""},
		{"work/dev/x", ""},
		{r("work/dev/third/x"), ""},
		{r("work/dev/cafe\u0301/x"), ""},
		{r("elsewhere/x"), ""},
		{"", ""},
	} {
		if got := botFolders(base)(c.dir); got != c.want {
			t.Errorf("folder %q: %q, want %q", c.dir, got, c.want)
		}
	}
	twin := botFolders(append(slices.Clone(base), config.Project{Name: "twin", Path: r("work/dev")}))
	if got, other := twin(r("work/dev/x")), twin(r("repos/vitay/x")); got != "" || other != "vitay" {
		t.Errorf("two projects on one folder: %q in it, %q elsewhere", got, other)
	}
	whole := botFolders(append(slices.Clone(base), config.Project{Name: "whole", Path: "/"}))
	if got, deeper := whole(r("elsewhere/x")), whole(r("work/dev/x")); got != "whole" || deeper != "dev" {
		t.Errorf("project on /: %q elsewhere, %q in dev", got, deeper)
	}
	for _, c := range []struct{ name, path string }{
		{"relative", "rel"},
		{"dot", "./rel"},
		{"dotdot", root + "/alias/../vitay"},
		{"dotdot inside", root + "/work/../work/dev/sub"},
		{"dangling link", r("deadroot/p")},
		{"loop", r("work/dev/loop/p")},
		{"home not read", "~/x"},
		{"home dotdot", "~/../x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "home not read" {
				t.Setenv("HOME", "")
			}
			find := botFolders(append(slices.Clone(base), config.Project{Name: "extra", Path: c.path}))
			for _, dir := range []string{r("work/dev/x"), r("work/dev/vitay"), r("repos/vitay/x")} {
				if got := find(dir); got != "" {
					t.Errorf("project path %q, folder %q: %q, want none", c.path, dir, got)
				}
			}
		})
	}
}

// unixTimes are the second-resolution times two environments made a moment apart may differ in.
var unixTimes = regexp.MustCompile(`\b1\d{9}\b`)

// orderFree is JSON out with every array sorted: cards made in the same second may come in either order.
func orderFree(t *testing.T, out string) string {
	var v any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return out
	}
	var sortAll func(any) any
	sortAll = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			for k, sub := range v {
				v[k] = sortAll(sub)
			}
		case []any:
			keys := make([]string, len(v))
			for i, sub := range v {
				b, _ := json.Marshal(sortAll(sub))
				keys[i] = string(b)
			}
			slices.Sort(keys)
			return keys
		}
		return v
	}
	b, err := json.Marshal(sortAll(v))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// bot_decision_ratings opens no list, card or triage read: a bot sees the same with it as with no switch on.
func TestBotDecisionRatingsOpensNoReads(t *testing.T) {
	reads := func(config string) []string {
		rightsEnv(t, config)
		var outs []string
		for _, args := range [][]string{{"todo", "lists"}, {"todo", "cards"}, {"triage", "list"}, {"todo", "done", "1", "--list", "boss-dev", "--text", "x", "--reason", "stale now"}} {
			out, _, _ := execute(t, "", append(append([]string{"bot"}, args...), "--by", "Planner")...)
			outs = append(outs, orderFree(t, unixTimes.ReplaceAllString(out, "0")))
		}
		return outs
	}
	if off, on := reads(rightsConfig("", allSwitches)), reads(rightsConfig("bot_decision_ratings = true", allSwitches)); !reflect.DeepEqual(off, on) {
		t.Errorf("with bot_decision_ratings on dev:\n%q\nwith no switch:\n%q", on, off)
	}
}
