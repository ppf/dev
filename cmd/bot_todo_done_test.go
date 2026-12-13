package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/triage"
)

const botDoneConfig = `bot_todo_done_agents = ["Czyściciel"]

[[project]]
name = "dev"
path = "/tmp/dev"

[[project]]
name = "optout"
path = "/tmp/optout"
bot_todo_done = false
`

// botDoneEnv is an OpenBot caller with botDoneConfig, no tmux server but sessions (each a live session's name, with
// "=<list>:<n>" its --item mark), desktop app sessions running as running says, and no PR looked up.
func botDoneEnv(t *testing.T, sessions []string, running map[string]bool) string {
	t.Helper()
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	withConfig(t, botDoneConfig)
	withFakeTodoTmux(t, func(args []string) (string, error) {
		if args[0] == "list-sessions" && sessions != nil {
			var out string
			for _, n := range sessions {
				name, item, _ := strings.Cut(n, "=")
				out += tmux.FormatRow(name, item)
			}
			return out, nil
		}
		return "", &tmux.Error{Stderr: "no server running on /tmp/tmux-test", Err: errors.New("exit status 1")}
	})
	old := botDesktopStates
	botDesktopStates = func(ids []string) (map[string]desktop.State, error) {
		out := map[string]desktop.State{}
		for _, id := range ids {
			out[id] = desktop.State{Running: running[id]}
		}
		return out, nil
	}
	oldView := viewPR
	viewPR = func(string) (sidebar.PRView, error) { return sidebar.PRView{}, errors.New("gh: not in this test") }
	t.Cleanup(func() { botDesktopStates, viewPR = old, oldView })
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	return socket
}

func addItem(t *testing.T, s todo.Store, it todo.Item) int {
	t.Helper()
	id, err := s.Add(it, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// botErr is out's error after a bot command failed with code, refusing a commit.
func botErr(t *testing.T, out string, err error, code int) string {
	t.Helper()
	if err == nil || exitCode(err) != code {
		t.Fatalf("exit = %d (%v), want %d; stdout=%q", exitCode(err), err, code, out)
	}
	var resp struct {
		Error     string `json:"error"`
		Committed *bool  `json:"committed"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("stdout %q: %v", out, err)
	}
	if code != 1 && (resp.Committed == nil || *resp.Committed) {
		t.Fatalf("stdout %q: want committed false", out)
	}
	return resp.Error
}

func TestBotTodoDoneGuards(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	ask := addItem(t, s, todo.Item{Text: "Proceed?", Options: []string{"Yes", "No"}})
	plain := addItem(t, s, todo.Item{Text: "Old task", Details: "x"})
	opt, err := todo.BotStore("optout", socket)
	if err != nil {
		t.Fatal(err)
	}
	optID := addItem(t, opt, todo.Item{Text: "Opted out", Details: "x"})
	done := func(args ...string) []string {
		return append([]string{"bot", "todo", "done"}, args...)
	}
	n := strconv.Itoa
	for _, tc := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"not allowlisted", done(n(plain), "--list", "boss-dev", "--by", "Planista", "--text", "Old task", "--reason", "stale now"), 3, "not in bot_todo_done_agents"},
		{"manager list", done("1", "--list", "Manager", "--by", "Czyściciel", "--text", "x", "--reason", "stale now"), 3, "manager's list"},
		{"bad list", done("1", "--list", "dev", "--by", "Czyściciel", "--text", "x", "--reason", "stale now"), 2, "want boss-<project>"},
		{"no list file", done("1", "--list", "boss-ghost", "--by", "Czyściciel", "--text", "x", "--reason", "stale now"), 3, "no list boss-ghost"},
		{"no desktop list file", done("1", "--list", "local_ghost", "--by", "Czyściciel", "--text", "x", "--reason", "stale now"), 3, "no list local_ghost"},
		{"short reason", done(n(plain), "--list", "boss-dev", "--by", "Czyściciel", "--text", "Old task", "--reason", "no"), 2, "at least 5"},
		{"no text", done(n(plain), "--list", "boss-dev", "--by", "Czyściciel", "--reason", "stale now"), 2, "--text"},
		{"two items", done("1", "2", "--list", "boss-dev", "--by", "Czyściciel", "--text", "x", "--reason", "stale now"), 2, "accepts 1 arg"},
		{"title changed", done(n(plain), "--list", "boss-dev", "--by", "Czyściciel", "--text", "Old", "--reason", "stale now"), 3, "look at the list again"},
		{"question", done(n(ask), "--list", "boss-dev", "--by", "Czyściciel", "--text", "Proceed?", "--reason", "stale now"), 3, "question with options"},
		{"opted out", done(n(optID), "--list", "boss-optout", "--by", "Czyściciel", "--text", "Opted out", "--reason", "stale now"), 3, "bot_todo_done is off"},
	} {
		for _, marker := range []string{agent.OpenBotMarkerEnv, agent.BotMarkerEnv} {
			t.Run(marker+"/"+tc.name, func(t *testing.T) {
				useBotMarker(t, marker)
				out, _, err := execute(t, "", tc.args...)
				if got := botErr(t, out, err, tc.code); !strings.Contains(got, tc.want) {
					t.Errorf("error %q, want %q", got, tc.want)
				}
			})
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "desktop-local_ghost.json.lock")); err == nil {
		t.Error("a missing list's lock file was made")
	}
	t.Setenv(agent.OpenBotMarkerEnv, "")
	out, _, err := execute(t, "", done(n(plain), "--list", "boss-dev", "--by", "Czyściciel", "--text", "Old task", "--reason", "stale now")...)
	if got := botErr(t, out, err, 3); !strings.Contains(got, "requires a bot caller") {
		t.Errorf("without a bot marker: %q", got)
	}
}

func TestBotTodoDoneRefusesWorkInProgress(t *testing.T) {
	socket := botDoneEnv(t, []string{"dev-worker"}, map[string]bool{"local_w1": true})
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	live := addItem(t, s, todo.Item{Text: "On a live worker", On: "dev-worker", Session: &todo.Session{ID: "dev-worker", Name: "dev-worker"}})
	desk, err := todo.Desktop("local_boss")
	if err != nil {
		t.Fatal(err)
	}
	deskLive := addItem(t, desk, todo.Item{Text: "On a running app worker", On: "w1", Session: &todo.Session{ID: "local_w1", Name: "w1"}})
	for _, tc := range []struct {
		list, text string
		id         int
	}{{"boss-dev", "On a live worker", live}, {"local_boss", "On a running app worker", deskLive}} {
		out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(tc.id), "--list", tc.list, "--by", "Czyściciel", "--text", tc.text, "--reason", "stale now")
		if got := botErr(t, out, err, 3); !strings.Contains(got, "in progress") {
			t.Errorf("%s: error %q, want in progress", tc.list, got)
		}
	}

	// Sessions not read: a card on someone fails closed
	withFakeTodoTmux(t, func([]string) (string, error) { return "", errors.New("tmux hung") })
	out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(live), "--list", "boss-dev", "--by", "Czyściciel", "--text", "On a live worker", "--reason", "stale now")
	if got := botErr(t, out, err, 3); !strings.Contains(got, "sessions not read") {
		t.Errorf("sessions unread: %q", got)
	}
}

func TestBotTodoDoneClosesOnClosedBossAndDesktopList(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	gone := addItem(t, s, todo.Item{Text: "Stale on a gone worker", On: "dev-old", Session: &todo.Session{ID: "dev-old", Name: "dev-old"}})
	desk, err := todo.Desktop("local_old")
	if err != nil {
		t.Fatal(err)
	}
	deskID := addItem(t, desk, todo.Item{Text: "Old app task", Details: "x"})

	lists, _, err := execute(t, "", "bot", "todo", "lists", "--by", "Czyściciel")
	var page struct {
		Lists []botListRow `json:"lists"`
	}
	if err != nil || json.Unmarshal([]byte(lists), &page) != nil || !slices.ContainsFunc(page.Lists, func(r botListRow) bool {
		return r.List == "boss-dev" && r.State == todo.StateClosed && len(r.Items) == 1 && r.Items[0].Closable
	}) {
		t.Fatalf("lists without tmux: %v, %s", err, lists)
	}

	out, stderr, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(gone), "--list", "boss-dev", "--by", "Czyściciel", "--text", "Stale on a gone worker", "--reason", "merged in #438")
	if err != nil || stderr != "" {
		t.Fatalf("done: %v, stderr %q, stdout %q", err, stderr, out)
	}
	var resp struct {
		ID        int          `json:"id"`
		List      string       `json:"list"`
		ClosedBy  *todo.Origin `json:"closed_by"`
		Reason    string       `json:"reason"`
		Committed bool         `json:"committed"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.ID != gone || resp.List != "boss-dev" || !resp.Committed ||
		resp.ClosedBy == nil || resp.ClosedBy.Name != "Czyściciel" || resp.Reason != "merged in #438" {
		t.Fatalf("response %q: %+v %v", out, resp, err)
	}
	if out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(deskID), "--list", "local_old", "--by", "Czyściciel", "--text", "Old app task", "--reason", "not needed now"); err != nil {
		t.Fatalf("desktop done: %v %q", err, out)
	}
	for _, st := range []todo.Store{s, desk} {
		l, err := st.Read(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.Done }); i < 0 || l.Items[i].ClosedBy == nil || !strings.HasPrefix(l.Items[i].DoneBy, "bot:") {
			t.Errorf("%s: items %+v, want one closed by the bot", st.Boss(), l.Items)
		}
	}
	events, err := todo.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(slices.DeleteFunc(events, func(e todo.Event) bool { return e.Kind != todo.TallyBotClosed })); n != 2 {
		t.Errorf("bot-closed events = %d, want 2", n)
	}
	// The user takes it back, though it was on a worker
	t.Setenv(agent.OpenBotMarkerEnv, "")
	if it, err := s.Reopen(gone, "Stale on a gone worker", time.Now()); err != nil || it.ClosedBy != nil {
		t.Fatalf("Reopen = %+v, %v", it, err)
	}
}

func TestBotTodoLists(t *testing.T) {
	socket := botDoneEnv(t, []string{"boss-dev", "dev-worker"}, nil)
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, s, todo.Item{Text: "Free", Details: "x"})
	addItem(t, s, todo.Item{Text: "Busy", On: "dev-worker", Session: &todo.Session{ID: "dev-worker", Name: "dev-worker"}})
	desk, err := todo.Desktop("local_abc")
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, desk, todo.Item{Text: "App task", Details: "x"})
	empty, err := todo.BotStore("optout", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, empty, todo.Item{Text: "Opted out", Details: "x"})

	out, _, err := execute(t, "", "bot", "todo", "lists", "--by", "Czyściciel")
	if err != nil {
		t.Fatalf("lists: %v %q", err, out)
	}
	var got struct {
		Lists []botListRow `json:"lists"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	rows := map[string]botListRow{}
	for _, r := range got.Lists {
		rows[r.List] = r
	}
	dev := rows["boss-dev"]
	if dev.State != todo.StateRunning || dev.Project != "dev" || len(dev.Items) != 2 || !dev.Items[0].Closable || dev.Items[1].Closable || dev.Items[0].Created == 0 {
		t.Errorf("boss-dev = %+v", dev)
	}
	if r := rows["local_abc"]; r.Kind != todo.KindDesktop || r.State != todo.StateStopped || len(r.Items) != 1 {
		t.Errorf("local_abc = %+v", r)
	}
	if r := rows["boss-optout"]; r.State != todo.StateClosed || len(r.Items) != 1 || r.Items[0].Closable {
		t.Errorf("boss-optout = %+v", r)
	}
	out, _, err = execute(t, "", "bot", "todo", "lists", "--by", "Planista")
	if got := botErr(t, out, err, 3); !strings.Contains(got, "bot_todo_done_agents") {
		t.Errorf("not allowlisted: %q", got)
	}
}

func TestBotTodoDoneOffWithoutAllowlist(t *testing.T) {
	botDoneEnv(t, nil, nil)
	withConfig(t, "[[project]]\nname = \"dev\"\npath = \"/tmp/dev\"\nbot_todo = true\n")
	out, _, err := execute(t, "", "bot", "todo", "done", "1", "--list", "boss-dev", "--by", "Czyściciel", "--text", "x", "--reason", "stale now")
	if got := botErr(t, out, err, 3); !strings.Contains(got, "not in bot_todo_done_agents") {
		t.Errorf("error %q", got)
	}
}

func TestBotTriageSendGetAndManagerVerdict(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	cards := `[{"project":"dev","list":"boss-dev","id":4,"title":"Old","created_at":"2026-11-28","due":"","done_when":"PR merged","why_uncertain":"no change for 11 days"},
{"project":"dev","list":"local_abc","id":2,"title":"App","created_at":"2026-11-20","due":"2026-12-01","done_when":"","why_uncertain":"past due"}]`
	send := func(stdin, req string) (string, error) {
		out, _, err := execute(t, stdin, "bot", "triage", "send", "--by", "Czyściciel", "--request-id", req, "--input", "-")
		return out, err
	}
	out, err := send(cards, "clean-1")
	if err != nil {
		t.Fatalf("send: %v %q", err, out)
	}
	var resp struct {
		BatchID   string `json:"batch_id"`
		Status    string `json:"status"`
		Count     int    `json:"count"`
		Again     bool   `json:"again"`
		Delivery  string `json:"delivery"`
		Committed bool   `json:"committed"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.BatchID != "tb1" || resp.Count != 2 || resp.Again || resp.Delivery != "pending" || !resp.Committed {
		t.Fatalf("send = %q (%+v)", out, resp)
	}
	pendingNotes := func() int {
		t.Helper()
		paths, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "inbox", "pending-manager-*.json"))
		n := 0
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			n += strings.Count(string(data), "dev agent triage show tb1")
		}
		return n
	}
	if n := pendingNotes(); n != 1 {
		t.Fatalf("pending notes for the manager = %d, want 1", n)
	}
	out, err = send(cards, "clean-1")
	if err != nil || !strings.Contains(out, `"again":true`) || pendingNotes() != 1 {
		t.Fatalf("retry: %v %q, notes %d", err, out, pendingNotes())
	}
	out, err = send(strings.Replace(cards, `"Old"`, `"Older"`, 1), "clean-1")
	if got := botErr(t, out, err, 3); !strings.Contains(got, "other cards") {
		t.Errorf("other cards: %q", got)
	}
	out, err = send(strings.Replace(cards, `"due":"",`, ``, 1), "clean-2")
	if got := botErr(t, out, err, 2); !strings.Contains(got, "due is missing") {
		t.Errorf("missing field: %q", got)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "manager.json")); err == nil {
		t.Error("the manager's list was written")
	}

	// The manager, in its coordinator pane, reads and answers it
	t.Setenv(agent.OpenBotMarkerEnv, "")
	t.Setenv("TMUX_PANE", "")
	if _, _, err := execute(t, "", "agent", "triage", "list"); err == nil || !strings.Contains(err.Error(), "manager's coordinator pane") {
		t.Fatalf("outside the manager: %v", err)
	}
	old := triageTmux
	triageTmux = func() *tmux.Client { return fakeBossTmux("", socket, "manager", "$1", "100", "%1", "", true) }
	t.Cleanup(func() { triageTmux = old })
	t.Setenv("TMUX_PANE", "%1")
	out, _, err = execute(t, "", "agent", "triage", "show", "tb1")
	if err != nil || !strings.Contains(out, "dev boss-dev #4: Old") || !strings.Contains(out, "why unsure: past due") {
		t.Fatalf("show: %v %q", err, out)
	}
	verdicts := `[{"list":"boss-dev","id":4,"verdict":"nieaktualne","note":"merged in #438"},{"list":"local_abc","id":2,"verdict":"zostaje"}]`
	if out, _, err := execute(t, `[{"list":"boss-dev","id":4,"verdict":"nieaktualne"}]`, "agent", "triage", "verdict", "tb1", "--input", "-"); err == nil {
		t.Fatalf("a verdict missing a card was taken: %q", out)
	}
	out, _, err = execute(t, verdicts, "agent", "triage", "verdict", "tb1", "--input", "-")
	if err != nil || !strings.Contains(out, "tb1 answered: 1 nieaktualne, 1 zostaje") {
		t.Fatalf("verdict: %v %q", err, out)
	}

	// The bot reads the verdicts
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	out, _, err = execute(t, "", "bot", "triage", "get", "tb1", "--by", "Czyściciel")
	var b triage.Batch
	if err != nil || json.Unmarshal([]byte(out), &b) != nil || b.Status != triage.StatusAnswered || len(b.Verdicts) != 2 || b.Verdicts[0].Verdict != triage.Stale {
		t.Fatalf("get: %v %q", err, out)
	}
	if b.ReadAt == 0 {
		t.Errorf("get left the verdicts unread: %+v", b)
	}
	// A late retry of the answered batch makes none and tells the manager nothing
	out, err = send(cards, "clean-1")
	if err != nil || !strings.Contains(out, `"again":true`) || !strings.Contains(out, `"delivery":"none"`) || pendingNotes() != 1 {
		t.Fatalf("retry after the answer: %v %q, notes %d", err, out, pendingNotes())
	}
	out, _, err = execute(t, "", "bot", "triage", "list", "--by", "Czyściciel")
	if err != nil || !strings.Contains(out, `"id":"tb1"`) {
		t.Fatalf("list: %v %q", err, out)
	}
	out, _, err = execute(t, "", "bot", "triage", "get", "tb9", "--by", "Czyściciel")
	botErr(t, out, err, 3)
	// OpenBot can't run the manager's side
	if out, _, err := execute(t, verdicts, "agent", "triage", "verdict", "tb1", "--input", "-"); err == nil || exitCode(err) != 3 {
		t.Fatalf("OpenBot ran dev agent triage: %v %q", err, out)
	}
}

// A list is the one stored under exactly the name given: another spelling the volume or the name's cleaning would map
// to its file is no list, so an opted-out project's can't be closed on by it.
func TestBotTodoDoneTakesOnlyTheCanonicalList(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	opt, err := todo.BotStore("optout", socket)
	if err != nil {
		t.Fatal(err)
	}
	optID := addItem(t, opt, todo.Item{Text: "Opted out", Details: "x"})
	desk, err := todo.Desktop("local_old")
	if err != nil {
		t.Fatal(err)
	}
	deskID := addItem(t, desk, todo.Item{Text: "Old app task", Details: "x"})
	for _, tc := range []struct {
		list, text string
		id         int
	}{{"boss-OPTOUT", "Opted out", optID}, {"local_old!", "Old app task", deskID}, {"local_OLD", "Old app task", deskID}} {
		out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(tc.id), "--list", tc.list, "--by", "Czyściciel", "--text", tc.text, "--reason", "stale now")
		if got := botErr(t, out, err, 3); !strings.Contains(got, "no list "+tc.list) {
			t.Errorf("%s: error %q, want no list", tc.list, got)
		}
	}
	for _, st := range []todo.Store{opt, desk} {
		if l, _ := st.Read(time.Now()); slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return it.Done }) {
			t.Fatalf("%s: a close by another spelling ticked an item", st.Boss())
		}
	}
}

// A desktop list's project comes from its app session's record: an opted-out one's is refused, a record not read is
// refused, and a list with no record left (an orphan) is closed on.
func TestBotTodoDoneDesktopProject(t *testing.T) {
	botDoneEnv(t, nil, nil)
	desk, err := todo.Desktop("local_opt")
	if err != nil {
		t.Fatal(err)
	}
	id := addItem(t, desk, todo.Item{Text: "App task", Details: "x"})
	done := func() (string, error) {
		out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(id), "--list", "local_opt", "--by", "Czyściciel", "--text", "App task", "--reason", "stale now")
		return out, err
	}
	botDesktopStates = func([]string) (map[string]desktop.State, error) {
		return map[string]desktop.State{"local_opt": {OriginCwd: "/tmp/optout"}}, nil
	}
	if out, err := done(); !strings.Contains(botErr(t, out, err, 3), "bot_todo_done is off") {
		t.Errorf("opted out: %q", out)
	}
	botDesktopStates = func([]string) (map[string]desktop.State, error) { return nil, errors.New("records unreadable") }
	if out, err := done(); !strings.Contains(botErr(t, out, err, 3), "project not known") {
		t.Errorf("records unread: %q", out)
	}
	botDesktopStates = func([]string) (map[string]desktop.State, error) { return map[string]desktop.State{}, nil }
	if out, err := done(); err != nil {
		t.Fatalf("orphan: %v %q", err, out)
	}
}

// A linked PR's state is looked up at the close: a cached closed state with the lookup failing, or the PR open
// again, is refused; closed now, the item closes.
func TestBotTodoDoneLooksUpThePRNow(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	link := "https://github.com/ppf/dev/pull/438"
	id := addItem(t, s, todo.Item{Text: "Ship #438", Link: link})
	// The last good lookup saw it closed; the next failed
	for _, v := range []func(string) (sidebar.PRView, error){
		func(string) (sidebar.PRView, error) { return sidebar.PRView{State: "CLOSED"}, nil },
		func(string) (sidebar.PRView, error) { return sidebar.PRView{}, errors.New("gh: timeout") },
	} {
		if err := s.Lookup(time.Now(), 0, 0, v); err != nil {
			t.Fatal(err)
		}
	}
	if sh := botShown(t, s, id); sh.PRState != todo.PRClosed {
		t.Fatalf("cached state %q, want closed", sh.PRState)
	}
	done := func() (string, error) {
		out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(id), "--list", "boss-dev", "--by", "Czyściciel", "--text", "Ship #438", "--reason", "closed unmerged")
		return out, err
	}
	viewPR = func(string) (sidebar.PRView, error) { return sidebar.PRView{}, errors.New("gh: timeout") }
	if out, err := done(); !strings.Contains(botErr(t, out, err, 1), "state not looked up") {
		t.Errorf("lookup failing: %q", out)
	}
	viewPR = func(string) (sidebar.PRView, error) { return sidebar.PRView{State: "OPEN"}, nil }
	if out, err := done(); !strings.Contains(botErr(t, out, err, 3), "its PR is open") {
		t.Errorf("reopened PR: %q", out)
	}
	viewPR = func(string) (sidebar.PRView, error) { return sidebar.PRView{State: "CLOSED"}, nil }
	if out, err := done(); err != nil {
		t.Fatalf("closed now: %v %q", err, out)
	}
}

// botShown is item id of s as read now.
func botShown(t *testing.T, s todo.Store, id int) todo.Shown {
	t.Helper()
	l, err := s.Read(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id })
	if i < 0 {
		t.Fatalf("no item %d", id)
	}
	return l.Items[i]
}

// A worker started with --item on a card, before the card names it, keeps the card open: its list's worker, or one
// whose list isn't known; another list's worker on the same number doesn't. An unlinked older card on a worker's
// name in another case is the board's match too.
func TestBotTodoDoneRefusesItemWorkersAndLegacyNames(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	id := addItem(t, s, todo.Item{Text: "Fresh task", Details: "x"})
	legacy, err := s.Add(todo.Item{Text: "Old named task", On: "Dev-Worker"}, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	n := strconv.Itoa
	done := func(id int, text string) (string, error) {
		out, _, err := execute(t, "", "bot", "todo", "done", n(id), "--list", "boss-dev", "--by", "Czyściciel", "--text", text, "--reason", "stale now")
		return out, err
	}
	for _, mark := range []string{"boss-dev:" + n(id), ":" + n(id)} {
		botDoneEnvSessions(t, "dev-w1="+mark)
		if out, err := done(id, "Fresh task"); !strings.Contains(botErr(t, out, err, 3), "dev-w1 works on it") {
			t.Errorf("--item %s: %q", mark, out)
		}
	}
	botDoneEnvSessions(t, "dev-worker")
	if out, err := done(legacy, "Old named task"); !strings.Contains(botErr(t, out, err, 3), "dev-worker runs") {
		t.Errorf("legacy name: %q", out)
	}
	// Sessions not read: even a card on no one fails closed, a worker may have it by --item
	withFakeTodoTmux(t, func([]string) (string, error) { return "", errors.New("tmux hung") })
	if out, err := done(id, "Fresh task"); !strings.Contains(botErr(t, out, err, 3), "sessions not read") {
		t.Errorf("sessions unread: %q", out)
	}
	// No tmux at all: no worker runs
	withFakeTodoTmux(t, func([]string) (string, error) { return "", fmt.Errorf("tmux: %w", exec.ErrNotFound) })
	if out, err := done(legacy, "Old named task"); err != nil {
		t.Fatalf("no tmux: %v %q", err, out)
	}
	botDoneEnvSessions(t, "dev-w2=boss-other:"+n(id))
	if out, err := done(id, "Fresh task"); err != nil {
		t.Fatalf("another list's worker: %v %q", err, out)
	}
}

// botDoneEnvSessions is botDoneEnv's tmux with sessions live instead.
func botDoneEnvSessions(t *testing.T, sessions ...string) {
	t.Helper()
	withFakeTodoTmux(t, func(args []string) (string, error) {
		if args[0] == "list-sessions" {
			var out string
			for _, s := range sessions {
				name, item, _ := strings.Cut(s, "=")
				out += tmux.FormatRow(name, item)
			}
			return out, nil
		}
		return "", &tmux.Error{Stderr: "no server running on /tmp/tmux-test", Err: errors.New("exit status 1")}
	})
}

// The user takes a bot's close back on every list it closes on: a closed boss's while tmux runs no session, and an
// app session's with no record left; also once more than keptMax other items finished after it.
func TestBotClosedReopenedOnOfflineLists(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	gone := addItem(t, s, todo.Item{Text: "On a gone worker", On: "dev-old", Session: &todo.Session{ID: "dev-old", Name: "dev-old"}})
	desk, err := todo.Desktop("local_orphan")
	if err != nil {
		t.Fatal(err)
	}
	deskID := addItem(t, desk, todo.Item{Text: "Orphan task", Details: "x"})
	for _, tc := range []struct {
		list, text string
		id         int
	}{{"boss-dev", "On a gone worker", gone}, {"local_orphan", "Orphan task", deskID}} {
		if out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(tc.id), "--list", tc.list, "--by", "Czyściciel", "--text", tc.text, "--reason", "stale now"); err != nil {
			t.Fatalf("%s done: %v %q", tc.list, err, out)
		}
	}
	for i := range 51 {
		n := addItem(t, s, todo.Item{Text: "Ordinary " + strconv.Itoa(i), Details: "x"})
		if err := s.Done([]int{n}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(agent.OpenBotMarkerEnv, "")
	for _, tc := range []struct {
		list, text string
		id         int
	}{{"boss-dev", "On a gone worker", gone}, {"local_orphan", "Orphan task", deskID}} {
		out, _, err := execute(t, "", "todo", "reopen", tc.list, strconv.Itoa(tc.id), "--question", tc.text)
		if err != nil || !strings.Contains(out, "reopened") {
			t.Errorf("%s reopen: %v %q", tc.list, err, out)
		}
	}
}

// A bot's close reads as such in dev todo's and dev todo show --print's line (who and why), in the list's JSON, and the
// page's Reopen takes it back, on a closed boss's and a desktop app list.
func TestBotClosedShownAndPageReopen(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	s, err := todo.BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	gone := addItem(t, s, todo.Item{Text: "On a gone worker", On: "dev-old", Session: &todo.Session{ID: "dev-old", Name: "dev-old"}})
	desk, err := todo.Desktop("local_orphan")
	if err != nil {
		t.Fatal(err)
	}
	deskID := addItem(t, desk, todo.Item{Text: "Orphan task", Details: "x"})
	cases := []struct {
		list, text string
		id         int
		store      todo.Store
	}{{"boss-dev", "On a gone worker", gone, s}, {"local_orphan", "Orphan task", deskID, desk}}
	for _, tc := range cases {
		if out, _, err := execute(t, "", "bot", "todo", "done", strconv.Itoa(tc.id), "--list", tc.list, "--by", "Czyściciel", "--text", tc.text, "--reason", "merged in #438"); err != nil {
			t.Fatalf("%s done: %v %q", tc.list, err, out)
		}
	}
	t.Setenv(agent.OpenBotMarkerEnv, "")
	const said = "closed by bot · Czyściciel: merged in #438"
	for _, tc := range cases {
		l, err := tc.store.Read(time.Now())
		if err != nil || len(l.Items) != 1 {
			t.Fatalf("%s: %+v %v", tc.list, l.Items, err)
		}
		var shown bytes.Buffer
		printShown(&shown, l.Items[0], false, time.Now())
		if line := todoLine(l.Items[0], time.Now()); !strings.Contains(line, said) || !strings.Contains(shown.String(), said) {
			t.Errorf("%s: dev todo %q, show --print %q, want %q", tc.list, line, shown.String(), said)
		}
		b, _ := json.Marshal(l)
		if !strings.Contains(string(b), `"closed_by":{"kind":"bot","name":"Czyściciel"}`) {
			t.Errorf("%s JSON lacks closed_by: %s", tc.list, b)
		}
	}
	for _, tc := range cases {
		if err := pageReopenWith(todoTmux(), io.Discard, tc.list, tc.id, tc.text, nil); err != nil {
			t.Fatalf("page reopen of %s's bot close: %v", tc.list, err)
		}
		if l, err := tc.store.Read(time.Now()); err != nil || l.Items[0].Done || l.Items[0].ClosedBy != nil {
			t.Errorf("%s after page reopen: %+v %v", tc.list, l.Items, err)
		}
	}
}
