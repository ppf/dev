package cmd

import (
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/wait"
)

func TestBossLine(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 40, 0, 0, time.Local)
	unix := func(day, hour, minute int) string {
		return strconv.FormatInt(time.Date(2026, 12, day, hour, minute, 0, 0, time.Local).Unix(), 10)
	}
	until := func(hour, minute int) *wait.Wait {
		return &wait.Wait{Until: time.Date(2026, 12, 12, hour, minute, 0, 0, time.Local), Reason: "Codex 5h limit"}
	}
	item := func(text, worker, status string, added int) string {
		return `{"text":"` + text + `","status":"` + status + `","added":` + strconv.Itoa(added) + `,"needs_you":` + strconv.FormatBool(status == "blocked") +
			`,"assignee":{"kind":"worker","name":"` + worker + `"}}`
	}
	ask := func(text string) string {
		return `{"text":"` + text + `","status":"decide","needs_you":true,"options":["a","b"],"assignee":{"kind":"you"}}`
	}
	const plain = `{"text":"Buy milk","status":"yours","assignee":{"kind":"you"}}`
	const moved = `{"text":"Merge it","status":"check","needs_you":true,"assignee":{"kind":"you"}}`
	const late = `{"text":"Started late","status":"starting","needs_you":true,"assignee":{"kind":"boss","name":"boss"}}`
	const doing = `{"text":"Reading the logs","status":"working","doing":{"text":"x","at":5},"assignee":{"kind":"boss","name":"boss"}}`
	finished := func(at, text, options string) string {
		return `{"text":"` + text + `","done_at":` + at + options + `}`
	}
	const codexLimit = "failed: rate_limit (Codex usage limit, resets 13:55); next: claude (take over with dev agent start --from w1)"
	worker := func(name, state string) control.Agent {
		return control.Agent{Session: name, StartedBy: "boss", Label: "Claude", State: state}
	}
	noted := func(label, note string) control.Agent {
		w := worker("w1", agent.Idle)
		w.Label, w.Note, w.Since = label, note, now.Add(-time.Hour)
		return w
	}
	type agents = []control.Agent
	line := func(kind, text string, more int, titles ...string) *serve.BossLine {
		return &serve.BossLine{Kind: kind, Text: text, More: more, Titles: titles}
	}

	tests := []struct {
		name     string
		boss     control.Agent
		workers  agents
		items    string
		finished string
		want     *serve.BossLine
	}{
		{name: "working: the newest item first, one per worker, any column; more from the count",
			boss: control.Agent{AllWorking: 3}, workers: agents{worker("w1", agent.Working), worker("w2", agent.Working), worker("w3", agent.Working)},
			items: item("Old of w1", "w1", "working", 1) + "," + item("Newer of w1", "w1", "check", 2) + "," + item("Of w2", "w2", "working", 3) + "," + ask("Which?"),
			want:  line("working", "", 2, "Of w2", "Newer of w1")},
		{name: "the boss in its own turn still shows its workers' item", boss: control.Agent{State: agent.Working, AllWorking: 1},
			workers: agents{worker("w1", agent.Working)}, items: item("Of w1", "w1", "working", 1) + "," + doing, want: line("working", "", 0, "Of w1")},
		{name: "the boss in a planned wait while a worker works", boss: control.Agent{AllWorking: 1, Wait: until(13, 57)},
			workers: agents{worker("w1", agent.Working)}, items: item("Of w1", "w1", "working", 1), want: line("working", "", 0, "Of w1")},
		{name: "a boss under it, resting while its workers work", boss: control.Agent{AllWorking: 2}, workers: agents{{Session: "sub", StartedBy: "boss", Boss: true, State: agent.Idle, WorkersWorking: 2, AllWorking: 2}},
			items: item("Of sub", "sub", "working", 1), want: line("working", "", 1, "Of sub")},
		{name: "a boss under it on a question while its worker works", boss: control.Agent{AllWorking: 1}, workers: agents{{Session: "sub", StartedBy: "boss", Boss: true, State: agent.Idle, Note: "asks: VPN?", AllWorking: 1}},
			items: item("Of sub", "sub", "working", 1), want: line("working", "", 0, "Of sub")},
		{name: "a boss under it in its own turn, beside a worker", boss: control.Agent{AllWorking: 1}, workers: agents{{Session: "sub", StartedBy: "boss", Boss: true, State: agent.Working}, worker("w1", agent.Working)},
			items: item("Of sub", "sub", "working", 2) + "," + item("Of w1", "w1", "working", 1), want: line("working", "", 1, "Of sub", "Of w1")},
		{name: "no worker: what the boss does itself", boss: control.Agent{State: agent.Working}, items: plain + "," + doing, want: line("working", "", 0, "Reading the logs")},
		{name: "workers on no item", boss: control.Agent{AllWorking: 2}, workers: agents{worker("w1", agent.Working), worker("w2", agent.Working)},
			items: plain, want: line("state", "working · 2 workers", 0)},
		{name: "working on nothing known", boss: control.Agent{State: agent.Working}, want: line("state", "working", 0)},

		{name: "asks, a permission prompt and a failed worker count; plain, moved and late items don't",
			workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Waiting, Deciding: true}, {Session: "w2", StartedBy: "boss", State: agent.Idle, Note: "failed: server_error"}},
			items:   ask("Which?") + "," + plain + "," + moved + "," + late + "," + item("Of w2", "w2", "blocked", 1),
			want:    line("asks", "Czeka na Ciebie: 3", 0, "Which?", "w1", "Of w2")},
		{name: "an ask put off waits from its day", items: strings.Replace(ask("Later?"), `"text"`, `"start_at":`+strconv.FormatInt(now.Add(time.Hour).Unix(), 10)+`,"text"`, 1) + "," + ask("Which?"),
			want: line("asks", "Czeka na Ciebie: 1", 0, "Which?")},
		{name: "a worker in state error", workers: agents{worker("w1", "error")}, want: line("asks", "Czeka na Ciebie: 1", 0, "w1")},
		{name: "a worker's prompt its boss passes on is one", boss: control.Agent{State: agent.Waiting, Deciding: true, Questions: []control.Question{{Question: "Allow it?"}}},
			workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Waiting, Deciding: true}}, want: line("asks", "Czeka na Ciebie: 1", 0, "w1")},
		{name: "the boss's own question", boss: control.Agent{State: agent.Waiting, Deciding: true, Questions: []control.Question{{Question: "Allow it?"}}},
			want: line("asks", "Czeka na Ciebie: 1", 0, "Allow it?")},
		{name: "the boss's permission prompt beside an ask", boss: control.Agent{State: agent.Waiting, Deciding: true}, items: ask("Which?"),
			want: line("asks", "Czeka na Ciebie: 2", 0, "Which?")},
		{name: "the boss's turn ended on a question", boss: control.Agent{Note: "asks: VPN?"}, want: line("asks", "Czeka na Ciebie: 1", 0)},
		{name: "the same question as an ask", boss: control.Agent{Note: "asks: VPN?"}, items: ask("VPN?"), want: line("asks", "Czeka na Ciebie: 1", 0, "VPN?")},
		{name: "a prompt after an old limit", workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Waiting, Deciding: true, Label: "Codex", Note: codexLimit}},
			want: line("asks", "Czeka na Ciebie: 1", 0, "w1")},
		{name: "quiet items count nowhere", items: strings.Replace(ask("Test?"), "{", `{"quiet":true,`, 1), finished: finished(unix(12, 11, 0), "Test", `,"quiet":true`), want: nil},
		{name: "the boss's own permission prompt", boss: control.Agent{State: agent.Waiting, Deciding: true}, want: line("asks", "Czeka na Ciebie: 1", 0)},
		{name: "a question its boss answers isn't the user's", workers: agents{noted("Claude", "asks: Which way?")}, items: item("Of w1", "w1", "asks", 1), want: nil},
		{name: "a question its boss left unanswered is", workers: agents{noted("Claude", "asks: Which way? (unanswered for 1h)")},
			items: item("Of w1", "w1", "blocked", 1), want: line("asks", "Czeka na Ciebie: 1", 0, "Of w1")},

		{name: "Codex limit with its reset", workers: agents{noted("Codex", codexLimit)}, items: item("Whole review", "w1", "blocked", 1),
			finished: finished(unix(12, 10, 17), "Done one", ""), want: line("limit", "limit · reset 13:55", 0, "Whole review")},
		{name: "limit with no reset", workers: agents{noted("Codex", strings.Replace(codexLimit, "resets 13:55", "reset time unknown", 1))},
			items: item("Whole review", "w1", "blocked", 1), want: line("limit", "limit", 0, "Whole review")},
		{name: "limit dev resumes, another day", workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Idle, ResumeAt: unix(15, 9, 1)}}, want: line("limit", "limit · reset 15.12 09:01", 0)},
		{name: "an old limit: its own reset, not a new one", workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Idle, Label: "Codex", Note: codexLimit, Since: now.Add(-24 * time.Hour)}},
			want: line("limit", "limit · reset wczoraj 13:55", 0)},
		{name: "a past reset doesn't hide one ahead", workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Idle, ResumeAt: unix(12, 9, 10)}, {Session: "w2", StartedBy: "boss", State: agent.Idle, ResumeAt: unix(12, 14, 0)}},
			want: line("limit", "limit · reset 14:00", 0)},
		{name: "a known reset, then an unknown one", workers: agents{{Session: "w2", StartedBy: "boss", State: agent.Idle, ResumeAt: unix(12, 14, 0)}, noted("Codex", "failed: rate_limit (Codex usage limit, reset time unknown)")},
			want: line("limit", "limit · reset 14:00", 0)},
		{name: "limits: the first reset known", workers: agents{noted("Codex", "failed: rate_limit (Codex usage limit, reset time unknown)"),
			{Session: "w2", StartedBy: "boss", State: agent.Idle, ResumeAt: unix(12, 15, 0)}, {Session: "w3", StartedBy: "boss", State: agent.Idle, ResumeAt: unix(12, 14, 0)}},
			want: line("limit", "limit · reset 14:00", 0)},
		{name: "a limit beside a question: the question", workers: agents{noted("Codex", codexLimit)}, items: ask("Which?") + "," + item("Whole review", "w1", "blocked", 1),
			want: line("asks", "Czeka na Ciebie: 1", 0, "Which?")},

		{name: "planned wait: the first to end", workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Idle, Wait: until(14, 40)}, {Session: "w2", StartedBy: "boss", State: agent.Idle, Wait: until(13, 57)}},
			items: item("Of w1", "w1", "waiting", 1), finished: finished(unix(12, 10, 17), "Done one", ""), want: line("wait", "Czeka do 13:57", 0, "Of w1")},
		{name: "a planned wait that is over", workers: agents{{Session: "w1", StartedBy: "boss", State: agent.Idle, Wait: until(12, 30)}}, want: nil},
		{name: "the boss's own planned wait", boss: control.Agent{Wait: until(13, 57)}, want: line("wait", "Czeka do 13:57", 0)},

		{name: "the last finished item, not an answered question", items: plain,
			finished: finished(unix(12, 11, 0), "Which?", `,"options":["a"]`) + "," + finished(unix(12, 10, 30), "Expired", `,"done_by":"until"`) + "," + finished(unix(12, 10, 17), "Done one", "") + "," + finished(unix(12, 9, 0), "Older", ""),
			want:     line("done", "Gotowe 10:17", 0, "Done one")},
		{name: "finished yesterday", finished: finished(unix(11, 18, 20), "Done one", ""), want: line("done", "Gotowe wczoraj 18:20", 0, "Done one")},
		{name: "nothing to say", items: plain, want: nil},

		{name: "the boss's own limit", boss: control.Agent{ResumeAt: unix(12, 13, 55)}, items: ask("Which?"), want: line("limit", "limit · reset 13:55", 0)},
		{name: "the boss's own error", boss: control.Agent{Note: "failed: exit 1"}, items: ask("Which?"), want: line("state", "error", 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lists []bossItems
			raw := `[{"boss":"other","items":[` + ask("Not ours") + `]},{"boss":"boss","items":[` + tt.items + `],"finished":[` + tt.finished + `]}]`
			if err := json.Unmarshal([]byte(raw), &lists); err != nil {
				t.Fatal(err)
			}
			tt.boss.Session, tt.boss.Boss = "boss", true
			if tt.boss.State == "" {
				tt.boss.State = agent.Idle
			}
			all := append(agents{tt.boss, {Session: "stranger", State: agent.Waiting, Deciding: true}}, tt.workers...)
			bosses := runningBossesFromAgents(all, now)
			setBossLines(bosses, all, lists, now, func(s string) string { return s })
			if got := bosses[0].Line; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("line = %+v, want %+v", got, tt.want)
			}
			if bosses[0].State == "idle" && tt.boss.AllWorking > 0 {
				t.Error("idle while its workers work")
			}
		})
	}
}

// A list that wasn't read is said, one that isn't there is empty. Titles leave the Mac scrubbed.
func TestSetBossLinesUnreadAndScrub(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 40, 0, 0, time.Local)
	agents := []control.Agent{{Session: "boss", Boss: true, State: agent.Idle}}
	for name, ls := range map[string][]bossItems{"none read": nil, "unread": {{Boss: "boss", Error: "list not read"}},
		"empty": {}, "closed namesake": {{Boss: "boss", Closed: true, Items: []bossItem{{Text: "x", Status: "decide"}}}}} {
		bosses := runningBossesFromAgents(agents, now)
		setBossLines(bosses, agents, ls, now, strings.ToUpper)
		want := map[string]*serve.BossLine{"none read": {Kind: "state", Text: "Lista nieodczytana"}, "unread": {Kind: "state", Text: "Lista nieodczytana"}}[name]
		if l := bosses[0].Line; !reflect.DeepEqual(l, want) {
			t.Errorf("%s: line = %+v, want %+v", name, l, want)
		}
	}

	ls := []bossItems{{Boss: "boss", Items: []bossItem{{Text: "read ~/x", Status: "decide"}}}}
	bosses := runningBossesFromAgents(agents, now)
	setBossLines(bosses, agents, ls, now, strings.ToUpper)
	if got := bosses[0].Line.Titles; !reflect.DeepEqual(got, []string{"READ ~/X"}) {
		t.Errorf("titles = %q, want them scrubbed", got)
	}
}

func TestManagerWorkerRows(t *testing.T) {
	agents := []control.Agent{
		{Session: "boss-dev", Boss: true},
		{Session: "dev-api", Project: "dev", StartedBy: "boss-dev", State: agent.Idle, Label: "Codex"},
		{Session: "late", StartedBy: "boss-dev", State: agent.Working, Model: "opus", Effort: "high", ActiveAt: 90, StuckSince: 100, Progress: &progress.Progress{Of: &[2]int{3, 5}}},
		{Session: "held-up", StartedBy: "boss-dev", State: agent.Waiting, Deciding: true, StuckSince: 100, Progress: &progress.Progress{Now: "tests"}},
		{Session: "docs", StartedBy: "boss-dev", Label: "Agy"},
		{Session: "app-test", Project: "app", StartedBy: "boss-dev", State: agent.Waiting},
		{Session: "ui-test", Project: "ui", StartedBy: "boss-dev", State: agent.Waiting, Deciding: true},
		{Session: "held", StartedBy: "boss-dev", State: agent.Idle, Wait: &wait.Wait{Until: time.Now().Add(time.Hour)}},
		{Session: "ask", StartedBy: "boss-dev", State: agent.Idle, Note: "asks: Merge? (unanswered for 1h)"},
		{Session: "blocked", StartedBy: "boss-dev", State: agent.Idle, Note: "asks: Merge?"},
		{Session: "dev-docs", Project: "dev", StartedBy: "boss-dev", State: agent.Idle},
		{Session: "boss-other", StartedBy: "boss-dev", Boss: true},
	}
	item := bossItem{Text: "review", Assignee: todo.Assignee{Kind: "worker", Name: "dev-api"}}
	quiet := item
	quiet.Text, quiet.Added, quiet.Quiet = "private", 1, true
	now := time.Now()
	bosses := runningBossesFromAgents(agents, now)
	blocked := bossItem{Status: todo.StatusBlocked, Assignee: todo.Assignee{Kind: "worker", Name: "blocked"}}
	setBossLines(bosses, agents, []bossItems{{Boss: "boss-dev", Items: []bossItem{item, quiet, blocked}}}, now, strings.ToUpper)
	want := []serve.RunningWorker{
		{Name: "api", State: "idle", Agent: "Codex", Task: "REVIEW"},
		{Name: "late", State: "working", Model: "opus", Effort: "high", ActiveAt: 90, StuckSince: 100, StepsDone: 3, Steps: 5},
		{Name: "held-up", State: "waiting"},
		{Name: "docs", State: "unknown", Agent: "Agy"},
		{Name: "app-test", State: "idle"},
		{Name: "ui-test", State: "waiting"},
		{Name: "held", State: "waiting"},
		{Name: "ask", State: "waiting"},
		{Name: "blocked", State: "waiting"},
		{Name: "dev-docs", State: "idle"},
	}
	if !reflect.DeepEqual(bosses[0].Workers, want) {
		t.Errorf("workers = %+v, want %+v", bosses[0].Workers, want)
	}
}

// The /manager state takes the lines from the board's own lists.
func TestManagerStateBossLine(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	stopped := time.Now().AddDate(0, 0, -2)
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-vitay", "1"), nil
		case "display-message":
			switch {
			case args[len(args)-1] == "#{@agent_since}" && args[len(args)-2] == "%3":
				return strconv.FormatInt(stopped.Unix(), 10) + "\n", nil
			case strings.Contains(args[len(args)-1], "socket_path"):
				return tmux.FormatRow("/tmp/tmux-1/default", "boss-vitay", "1", "$1", "1700000000"), nil
			}
		case "list-panes":
			rows := ""
			for _, set := range []map[string]string{
				{"session_name": "boss-vitay", "session_id": "$1", "pane_id": "%1", "@dev_herd": "1", "@agent_state": "idle"},
				{"session_name": "vitay-mail", "session_id": "$2", "pane_id": "%2", "@dev_started_by": "$1", "@agent_state": "working",
					"@agent_active": "200", control.OptStuckSince: "200", "@dev_progress": `{"of":[3,5]}`, "@dev_model": "opus"},
				{"session_name": "boss-x", "session_id": "$3", "pane_id": "%3", "@dev_herd": "1", "@agent_state": "idle",
					"@dev_boss_note": "failed: rate_limit: You've hit your session limit · resets " + stopped.Format("3:04pm")}} {
				set["window_index"], set["pane_current_command"], set["@agent_cmd"] = "1", "claude", "claude"
				fields := strings.Split(strings.TrimSuffix(args[len(args)-1], tmux.Sep), tmux.Sep)
				row := make([]string, len(fields))
				for i, f := range fields {
					row[i] = set[strings.Trim(f, "#{}")]
				}
				rows += tmux.FormatRow(row...)
			}
			return rows, nil
		}
		return "", nil
	})
	s, err := todo.ForPane(c, tmux.SessionTarget("boss-vitay"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "Draft the reply", On: "vitay-mail", Session: &todo.Session{ID: "$2", Name: "vitay-mail"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	noDialogs := func() ([]serve.LiveDialog, error) { return nil, nil }
	lists := boardLists(c, io.Discard, time.Now)
	for name, tt := range map[string]struct {
		lists func() (json.RawMessage, error)
		want  serve.BossLine
	}{
		"read":   {lists, serve.BossLine{Kind: "working", Titles: []string{"Draft the reply"}}},
		"unread": {func() (json.RawMessage, error) { return nil, errors.New("no lists") }, serve.BossLine{Kind: "state", Text: "working · 1 worker"}},
	} {
		st, err := managerStateWithLimitFn(c, tt.lists, noDialogs)(10)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Bosses) != 2 || st.Bosses[0].Line == nil || !reflect.DeepEqual(*st.Bosses[0].Line, tt.want) {
			t.Errorf("%s: bosses = %+v, want the first with %+v", name, st.Bosses, tt.want)
		}
		wantWorker := serve.RunningWorker{Name: "vitay-mail", State: "working", Agent: "Claude", Model: "opus", ActiveAt: 200, StuckSince: 200, StepsDone: 3, Steps: 5}
		if name == "read" {
			wantWorker.Task = "Draft the reply"
		}
		if !reflect.DeepEqual(st.Bosses[0].Workers, []serve.RunningWorker{wantWorker}) || len(st.Bosses[1].Workers) != 0 {
			t.Errorf("%s: wrong worker details or owner: %+v", name, st.Bosses)
		}
		if got, want := st.Bosses[1].Label, "limit · reset "+stopped.Format("2.01 15:04"); got != want {
			t.Errorf("%s: an old limit's label = %q, want %q", name, got, want)
		}
	}
}
