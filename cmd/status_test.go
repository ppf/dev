package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/closelist"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/wait"
)

var statusNow = time.Date(2026, 12, 18, 9, 5, 0, 0, time.Local)

func clockAt(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, time.Local)
}

func statusLimits() []selector.PoolLimits {
	window := func(state string, pct float64, reset time.Time) selector.Limit {
		return selector.Limit{State: state, RemainingPct: &pct, ResetAt: &reset, At: &statusNow}
	}
	none := selector.Limit{State: selector.LimitNotReported}
	return []selector.PoolLimits{
		{Pool: "claude", Name: "Claude", FiveHour: none, Week: window(selector.LimitOK, 64.9, clockAt(24, 19, 0))},
		{Pool: "codex", Name: "Codex", FiveHour: selector.Limit{State: selector.LimitUnknown}, Week: window(selector.LimitLow, 4, clockAt(19, 14, 35))},
		{Pool: "agy-claude", Name: "Hidden", FiveHour: none, Week: none},
	}
}

// statusList is a list as todoAll gives it, its items placed among workers.
func statusList(boss string, closed bool, workers []sidebar.Session, items ...todo.Shown) bossList {
	l := todo.List{Items: items}
	l.SetStatus(todo.Owner{Name: boss, Closed: closed, Workers: workers})
	return bossList{Boss: boss, Closed: closed, List: l}
}

// overdueDay is the mockup's third case: something overdue on a closed boss's list, idle sessions with their reasons.
func overdueDay() statusData {
	on := func(name string) *todo.Session { return &todo.Session{ID: name, Name: name} }
	blog := statusList("boss-blog", false, []sidebar.Session{
		{Name: "blog-szablony", ID: "blog-szablony", Agent: agent.Claude, State: agent.Waiting, Deciding: true},
		{Name: "blog-szukanie", ID: "blog-szukanie", Agent: agent.Claude, State: agent.Idle},
	}, todo.Shown{ID: 15, Text: "Szablony wpisów", On: "blog-szablony", Session: on("blog-szablony")},
		todo.Shown{ID: 17, Text: "Szybsze szukanie", On: "blog-szukanie", Session: on("blog-szukanie")})
	sklep := statusList("boss-sklep", false, nil,
		todo.Shown{ID: 1, Text: "Zrób eksport", On: todo.Boss},
		todo.Shown{ID: 2, Text: "Odłożone: raport", On: todo.Boss},
		todo.Shown{ID: 3, Text: "Parked: mail", On: todo.Boss},
		todo.Shown{ID: 4, Text: "Po nowym roku", On: todo.Boss, StartAt: clockAt(30, 0, 0).Unix()},
		todo.Shown{ID: 5, Text: "Testowa", On: todo.Boss, Quiet: true})
	kurs := statusList("boss-kurs", true, nil,
		todo.Shown{ID: 7, Text: "Zatwierdź program\x1b[2J kursu\u202e", Until: clockAt(18, 0, 0).Unix(), Overdue: true},
		todo.Shown{ID: 9, Text: "Odpisz prowadzącej", Until: clockAt(18, 12, 0).Unix()},
		todo.Shown{ID: 10, Text: "Kiedyś", Until: clockAt(20, 0, 0).Unix()},
		todo.Shown{ID: 12, Text: "Przypomnienie", On: todo.Boss, Until: clockAt(18, 15, 30).Unix()})
	mapa := statusList("boss-mapa", true, nil, todo.Shown{ID: 1, Text: "Legenda", On: todo.Boss})
	rest := func(name, by string, boss bool, state string, since time.Time) control.Agent {
		return control.Agent{Session: name, StartedBy: by, Boss: boss, State: state, Since: since, Label: "Claude", Model: "opus", Effort: "medium"}
	}
	asking := rest("blog-szablony", "boss-blog", false, agent.Waiting, clockAt(18, 8, 51))
	asking.Deciding = true
	return statusData{
		lists: []bossList{blog, sklep, kurs, mapa}, listsOK: true, agentsOK: true,
		dialogs: []serve.LiveDialog{{Session: "blog-szablony", Title: "Uruchomić\x1b[2J eksport?"}, {Session: "obok", Title: "Uruchomić\nmigrację?"}},
		agents: []control.Agent{
			rest("manager", "", true, agent.Working, clockAt(18, 9, 4)), rest("boss-blog", "manager", true, agent.Idle, clockAt(18, 8, 51)),
			asking, rest("blog-szukanie", "boss-blog", false, agent.Idle, clockAt(18, 6, 20)),
			rest("boss-sklep", "manager", true, agent.Idle, clockAt(18, 5, 58)), rest("obok", "", false, "", time.Time{}),
		},
		closing: []closelist.Result{
			{Session: "boss-blog", Verdict: "refused", Reason: "has workers"},
			{Session: "blog-szukanie", Verdict: closelist.CheckFailed, Reason: "cannot check open PRs"},
			{Session: "boss-sklep", Verdict: "refused", Reason: "open thread", Detail: "m204", With: "manager"},
			{Session: "stara", Verdict: "report only", Reason: closelist.NoAgent},
		},
		closedAt: map[string]time.Time{"boss-kurs": clockAt(17, 19, 49)},
		limits:   statusLimits(),
	}
}

func TestStatusOverdueDay(t *testing.T) {
	got := printStatus(buildStatus(overdueDay(), statusNow), 0, false)
	want := `Status z 9:05 · czeka na Ciebie: 5 (1 po terminie, 1 na dziś, 2 pytania z terminala, 1 bez terminu na dziś)

Dla Ciebie
  po terminie od wczoraj  boss-kurs #7   Zatwierdź program kursu\u202E (boss zamknięty)
  pytanie z terminala     blog-szablony  Uruchomić eksport?
  pytanie z terminala     obok           Uruchomić migrację?
  dziś do 12:00           boss-kurs #9   Odpisz prowadzącej (boss zamknięty)
  + 1 bez terminu na dziś: dev todo --all --waiting

Bossowie
  manager     pracuje od 9:04
  boss-blog   bezczynny od 8:51 · otwarty, bo ma workerów
    blog-szablony  czeka na Ciebie od 8:51  #15 Szablony wpisów, opus medium
    blog-szukanie  bezczynny od 6:20        #17 Szybsze szukanie, opus medium
  boss-sklep  bezczynny od 5:58 · otwarty, bo wątek m204 do managera jest niezamknięty
              1 własna nieodłożona pozycja
  boss-kurs   zamknięty od wczoraj 19:49 · 4 otwarte pozycje; #12 odhaczy się sama dziś o 15:30

Bez bossa
  obok  stan nieznany  opus medium

Zamknięci z otwartymi pozycjami: boss-mapa (1). Nic na dziś.

Zostało limitu: Claude tydzień 64% · Codex 5 h brak danych, tydzień 4%, mało, odnowi się jutro 14:35
⚠ blog-szukanie: nie sprawdzono, czy można zamknąć (nie odczytano PR z GitHuba)
⚠ stara: sesja otwarta, ale agent zakończył pracę albo go nie widać
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// At 60 columns no line is wider, names stay whole and only what is overdue is coloured.
func TestStatusNarrow(t *testing.T) {
	got := printStatus(buildStatus(overdueDay(), statusNow), 60, true)
	for line := range strings.Lines(got) {
		if w := ansi.StringWidth(strings.TrimSuffix(line, "\n")); w > 60 {
			t.Errorf("%d columns: %q", w, line)
		}
	}
	for _, want := range []string{
		"  \x1b[31mpo terminie od wczoraj\x1b[0m · boss-kurs #7 (boss zamknięty)\n    Zatwierdź program kursu",
		"  boss-sklep · bezczynny od 5:58\n    otwarty, bo wątek m204 do managera jest niezamknięty\n    1 własna nieodłożona pozycja\n",
		"    blog-szukanie · bezczynny od 6:20\n      #17 Szybsze szukanie, opus medium\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "\x1b[31m"); n != 1 {
		t.Errorf("%d coloured marks, want 1", n)
	}
}

func TestStatusQuietDay(t *testing.T) {
	d := statusData{
		lists: []bossList{statusList("boss-blog", false, nil, todo.Shown{ID: 1, Text: "Porządki", On: todo.Boss}),
			statusList("boss-kurs", true, nil, todo.Shown{ID: 1, Text: "Plan", On: todo.Boss}), statusList("boss-pusty", true, nil)},
		listsOK: true, agentsOK: true,
		agents: []control.Agent{{Session: "boss-blog", Boss: true, State: agent.Idle, Since: clockAt(18, 8, 50)},
			{Session: "manager", Boss: true, State: agent.Idle}},
		closing: []closelist.Result{{Session: "boss-blog", Verdict: "not yet", Reason: closelist.IdleShort},
			{Session: "manager", Verdict: "report only", Reason: "manager has its own rules"}},
	}
	want := `Status z 9:05 · nic na Ciebie nie czeka

Spokojnie: manager i boss-blog bezczynni, nikt nie pracuje.
boss-blog: otwarty, bo bezczynny krócej niż 30 min (od 8:50).
  1 własna nieodłożona pozycja
Zamknięci z otwartymi pozycjami: boss-kurs (1). Nic na dziś.
`
	if got := printStatus(buildStatus(d, statusNow), 0, false); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The states no mockup case has.
func TestStatusStates(t *testing.T) {
	until := clockAt(18, 14, 35)
	a := func(change func(*control.Agent)) control.Agent {
		a := control.Agent{Session: "w", State: agent.Idle, Since: clockAt(16, 9, 0)}
		change(&a)
		return a
	}
	for _, tt := range []struct {
		a           control.Agent
		state, text string
	}{
		{a(func(a *control.Agent) { a.ResumeAt = strconv.FormatInt(until.Unix(), 10) }), stateLimit, "stoi na limicie do 14:35"},
		{a(func(a *control.Agent) { a.Note = "failed: API error" }), stateError, "błąd od 16.12 9:00"},
		{a(func(a *control.Agent) { a.Wait = &wait.Wait{Until: until} }), stateWaiting, "ma zaplanowane czekanie do 14:35"},
		{a(func(a *control.Agent) { a.AllWorking = 2 }), stateOnWorker, "czeka na swoich workerów"},
		{a(func(a *control.Agent) { a.State = agent.Waiting }), agent.Idle, "bezczynny od 16.12 9:00"},
	} {
		s := statusSessionOf(tt.a, nil, statusNow)
		if got := stateText(s, statusNow); s.State != tt.state || got != tt.text {
			t.Errorf("%s %q, want %s %q", s.State, got, tt.state, tt.text)
		}
	}
}

// A date alone is kept as the midnight ending it.
func TestStatusDeadlines(t *testing.T) {
	for _, tt := range []struct {
		at    time.Time
		today bool
		text  string
	}{
		{clockAt(18, 9, 0), false, "9:00"}, {clockAt(18, 0, 0), false, "wczoraj"}, {clockAt(17, 0, 0), false, "16.12"},
		{clockAt(18, 12, 0), true, "dziś do 12:00"}, {clockAt(19, 0, 0), true, "dziś"}, {clockAt(19, 0, 1), false, ""},
	} {
		if got := endsToday(tt.at.Unix(), statusNow); got != tt.today {
			t.Errorf("%v today: %v", tt.at, got)
		}
		got := ""
		switch {
		case tt.today:
			got = dueToday(tt.at, statusNow)
		case tt.at.Before(statusNow):
			got = dayOrClock(tt.at, statusNow)
		}
		if got != tt.text {
			t.Errorf("%v = %q, want %q", tt.at, got, tt.text)
		}
	}
}

var closeReasonSource = regexp.MustCompile(`return (?:refused|report|later), "([^"]+)"|return "([a-zA-Z][^"]+)", nil|FinishRefusal\{"([^"]+)"`)

// Every reason of closelist has its Polish words, but the failed checks.
func TestStatusCloseReasons(t *testing.T) {
	for _, file := range []string{"../internal/closelist/list.go", "../internal/control/rest.go", "../internal/inbox/finished.go", "../internal/inbox/inbox.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range closeReasonSource.FindAllStringSubmatch(string(src), -1) {
			reason := m[1] + m[2] + m[3]
			if reason != "" && reason != "working" && reason != "manager has its own rules" && reason != "started by itself" && closeReasons[reason] == "" {
				t.Errorf("%s: %q has no Polish words", file, reason)
			}
		}
	}
	if got := closeReason("item #12 still open"); got != "pozycja #12 jest nieodhaczona" {
		t.Error(got)
	}
	if got := closeReason("something\x1b[31m new"); got != "something new" {
		t.Error(got)
	}
}

// When the close check runs out of time, what it read stays and only the resting sessions it didn't get to are named.
func TestStatusCloseCheckCutShort(t *testing.T) {
	d := overdueDay()
	d.closing, d.unchecked = d.closing[:1], "brak odpowiedzi po 15s"
	r := buildStatus(d, statusNow)
	got := printStatus(r, 0, false)
	for _, want := range []string{"boss-blog   bezczynny od 8:51 · otwarty, bo ma workerów\n", "  boss-sklep  bezczynny od 5:58\n",
		"⚠ blog-szukanie, boss-sklep: nie sprawdzono, czy można zamknąć (brak odpowiedzi po 15s)\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if len(r.Errors) != 1 {
		t.Errorf("errors %q", r.Errors)
	}
}

func TestStatusWords(t *testing.T) {
	for n, want := range map[int]string{1: "1 decyzja", 3: "3 decyzje", 5: "5 decyzji", 12: "12 decyzji", 22: "22 decyzje", 111: "111 decyzji"} {
		if got := counted(n, "decyzja", "decyzje", "decyzji"); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if got := whyOpen(&statusClose{Verdict: "refused", Reason: "open thread", Detail: "m204", With: "boss-blog", Awaits: true}); got != "otwarty, bo czeka na odpowiedź bossa blog (wątek m204)" {
		t.Error(got)
	}
	// A closed boss whose item is on the user's list isn't said to have nothing for today
	d := statusData{lists: []bossList{statusList("boss-kurs", true, nil, todo.Shown{ID: 9, Text: "Odpisz", Until: clockAt(18, 12, 0).Unix()})}, listsOK: true, agentsOK: true}
	if got := printStatus(buildStatus(d, statusNow), 0, false); !strings.Contains(got, "boss-kurs (1). Poza listą wyżej nic na dziś.\n") {
		t.Error(got)
	}
}

// A source that fails or hangs is named, and what it would have said is never shown as nothing.
func TestStatusSourceFails(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("TMUX_PANE", "")
	old := [...]time.Duration{statusReadLimit, statusCloseLimit}
	t.Cleanup(func() { statusReadLimit, statusCloseLimit = old[0], old[1] })
	for _, tt := range []struct {
		name  string
		limit time.Duration
		call  func(release chan struct{}) (string, error)
		why   string
	}{
		{"fails", time.Minute, func(chan struct{}) (string, error) { return "", errors.New("boom") }, "boom"},
		{"hangs", 50 * time.Millisecond, func(release chan struct{}) (string, error) { <-release; return "", errors.New("late") }, "brak odpowiedzi po 50ms"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			withFakeTodoTmux(t, func([]string) (string, error) { return tt.call(release) })
			statusReadLimit, statusCloseLimit = tt.limit, tt.limit
			got := run(t, "", "status")
			for _, want := range []string{"nie wiadomo, co na Ciebie czeka", "⚠ nie odczytano list bossów, coś może czekać na Ciebie (", "⚠ nie odczytano pytań z terminala",
				"⚠ nie odczytano stanu sesji (", "⚠ nie sprawdzono wszystkich sesji, czy można je zamknąć (", tt.why, "Zostało limitu: "} {
				if !strings.Contains(got, want) {
					t.Errorf("no %q in:\n%s", want, got)
				}
			}
			for _, not := range []string{"nic na Ciebie nie czeka", "Spokojnie"} {
				if strings.Contains(got, not) {
					t.Errorf("%q in:\n%s", not, got)
				}
			}
			var r statusReport
			if err := json.Unmarshal([]byte(run(t, "", "status", "--json")), &r); err != nil || r.NeedsYou != nil || len(r.Errors) < 4 {
				t.Errorf("json %+v, %v", r, err)
			}
		})
	}
}

// With no tmux server the lists come from disk, the count is dev todo --all --waiting's, and a closed boss has its time.
func TestStatusFromDisk(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	t.Setenv(agent.OpenBotMarkerEnv, "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("PATH", t.TempDir())
	a, err := todo.BotStore("a", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, a, todo.Item{Text: "Ship it?", Options: []string{"Yes", "No"}})
	addItem(t, a, todo.Item{Text: "Check the phone"})
	path, err := inbox.LastSessionPath(socket, "boss-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("# boss-a: last session\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if waiting := run(t, "", "todo", "--all", "--waiting"); !strings.HasPrefix(waiting, "Czeka na Ciebie: 2\n") {
		t.Fatal(waiting)
	}
	var r statusReport
	if err := json.Unmarshal([]byte(run(t, "", "status", "--json")), &r); err != nil {
		t.Fatal(err)
	}
	if r.NeedsYou == nil || r.NeedsYou.Total != 2 || r.NeedsYou.Decisions != 1 || r.NeedsYou.Later != 1 {
		t.Errorf("needs %+v", r.NeedsYou)
	}
	if len(r.Bosses) != 1 || r.Bosses[0].State != stateClosed || r.Bosses[0].Since == nil || r.Bosses[0].OpenItems != 2 {
		t.Errorf("bosses %+v", r.Bosses)
	}
	if !slices.ContainsFunc(r.Errors, func(e string) bool { return strings.HasPrefix(e, "tmux nie działa") }) {
		t.Errorf("errors %q", r.Errors)
	}
}

// The Codex manager's tool shows no more of a project whose asks go to OpenBot (vitay) than its todo_list does.
func TestManagerMCPStatusKeepsOpenBotAsksOut(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	verify := verifyLiveCodexManagerMCP
	t.Cleanup(func() { verifyLiveCodexManagerMCP = verify })
	verifyLiveCodexManagerMCP = func() error { return nil }
	for k, v := range map[string]string{agent.OpenBotMarkerEnv: "", "TMUX_PANE": "%4", agent.MarkerEnv: agent.Codex, agent.CodexManagerEnv: "", "PATH": t.TempDir()} {
		t.Setenv(k, v)
	}
	withConfig(t, "[[project]]\nname = 'vitay'\npath = '/tmp/vitay'\nbot = true\n")
	s, err := todo.BotStore("vitay", socket)
	if err != nil {
		t.Fatal(err)
	}
	ask := addItem(t, s, todo.Item{Text: "Secret ask?", Options: []string{"Secret yes", "No"}, Context: []string{"Secret context"}})
	addItem(t, s, todo.Item{Text: "Waits on it", On: todo.Boss})
	if ask == 0 {
		t.Fatal("no ask")
	}
	for _, args := range []map[string]any{{}, {"json": true}} {
		call := func(tool string, args map[string]any) string {
			rep := mcpCall(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})[0]
			text, isErr := mcpToolResult(t, rep)
			if isErr {
				t.Fatal(text)
			}
			return text
		}
		got := call("status", args)
		if strings.Contains(got, "Secret") {
			t.Errorf("status %v shows the ask:\n%s", args, got)
		}
		if len(args) == 0 && (!strings.Contains(got, "czeka na Ciebie: 1 (1 w OpenBot)") || !strings.Contains(got, "+ 1 pytanie w OpenBot")) {
			t.Errorf("status doesn't count it:\n%s", got)
		}
		if list := call("todo_list", map[string]any{"all": true, "waiting": true}); !strings.HasPrefix(list, "Czeka na Ciebie: 1\n") || strings.Contains(list, "Secret") {
			t.Errorf("todo_list: %s", list)
		}
	}
}

// A dialog a hidden ask stands for is not shown as a loose one.
func TestStatusHiddenAskHoldsDialog(t *testing.T) {
	held := statusList("boss-x", false, nil, todo.Shown{ID: 1, Text: "Q", Options: []string{"A"}, Asking: true})
	dialogs := []serve.LiveDialog{{Session: sidebar.Manager, Tool: agent.AskUserQuestion}, {Session: "w", Tool: "Bash"}}
	if got := loosePromptsKept(statusLists{all: []bossList{held}}, dialogs); len(got) != 1 || got[0].Session != "w" {
		t.Errorf("kept %+v", got)
	}
}
