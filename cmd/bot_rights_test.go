package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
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
		it := todo.Item{Text: "old card of " + list, Details: "d", Origin: &todo.Origin{Kind: "bot", Name: "Planner"}}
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

// Every action answers two bots of different names alike, refused or not (show and start: TestBotTodoStartAnyBot).
func TestBotNameOpensNothing(t *testing.T) {
	names := []string{"Planner", "Cleaner"}
	for name, config := range map[string]string{"on": rightsConfig(allSwitches, ""), "off": rightsConfig("", "")} {
		t.Run(name, func(t *testing.T) {
			answers := map[string][]string{}
			for _, by := range names {
				stores := rightsEnv(t, config)
				id := openID(t, stores["boss-dev"])
				for _, c := range []struct {
					stdin string
					args  []string
				}{
					{"", []string{"todo", "add", "dev", "New", "--details", "d"}},
					{"", []string{"todo", "lists"}},
					{"", []string{"todo", "cards", "--uid", "none"}},
					{"", []string{"todo", "done", id, "--list", "boss-dev", "--text", "open card of boss-dev", "--reason", "stale now"}},
					{triageInput("boss-dev", "local_dev"), []string{"triage", "send", "--request-id", "r1", "--input", "-"}},
					{"", []string{"triage", "get", "tb1"}},
					{"", []string{"triage", "list"}},
				} {
					out, _, err := execute(t, c.stdin, append(append([]string{"bot"}, c.args...), "--by", by)...)
					what := strings.Join(c.args[:2], " ")
					if wantOff := name == "off" && what != "todo cards"; (exitCode(err) == 3) != wantOff {
						t.Errorf("%s as %s: %v %q", what, by, err, out)
					}
					out = strings.ReplaceAll(volatile.ReplaceAllString(out, "~"), by, "BOT")
					answers[what] = append(answers[what], strconv.Itoa(exitCode(err))+" "+strings.ReplaceAll(out, "Planner", "BOT"))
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
				if got := botErr(t, out, err, 3); !strings.Contains(got, "bot_todo_done is off for project") && !strings.Contains(got, "in no project") {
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
			if got := botErr(t, out, err, 3); !strings.Contains(got, "project not known: records unreadable") {
				t.Errorf("triage send, records unread: %q", got)
			}
			if out, err = bot("", "triage", "list"); err != nil || strings.Contains(out, "tb1") || !strings.Contains(out, "may be missing: records unreadable") {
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
			if got := botErr(t, out, err, 3); !strings.Contains(got, `bot_todo_done is off for project "`+tc.on+`"`) {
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
