//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
)

func TestOpenBotPrivateJournal(t *testing.T) {
	tmp := t.TempDir()
	state, config := filepath.Join(tmp, "state"), filepath.Join(tmp, "config")
	setBot := func(on bool) {
		t.Helper()
		writeFile(t, filepath.Join(config, "dev", "projects.toml"),
			fmt.Sprintf("[[project]]\nname = \"trial\"\npath = %q\nbot = %t\n", tmp, on))
	}
	setBot(false)
	s := newServer(t, "set -g base-index 1\nset -g @dev_restored 1\nset -g @dev_notify off\nset -g @resurrect-dir "+
		shellQuote(filepath.Join(tmp, "resurrect"))+"\n", "DEV_PROOF=1", "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+config)
	claude := sleeper(t, "claude")
	s.T("new-session", "-d", "-s", "boss-trial", claude, "600")
	s.T("set-option", "-t", "=boss-trial:", "@dev_herd", "1")
	pane := s.T("display", "-p", "-t", "=boss-trial:", "#{pane_id}")
	s.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
	call := func(pane, mark, input string, args ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE="+mark, "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=")
		cmd.Stdin = strings.NewReader(input)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("dev %v: %v\n%s\n%s", args, err, out, stderr.String())
		}
		return string(out)
	}
	boss := func(args ...string) string { return call(pane, "1", "", args...) }
	user := func(args ...string) string { return call("", "", "", args...) }
	call(pane, "1", `{"hook_event_name":"SessionStart","source":"startup"}`, "state", "idle")
	call(pane, "1", `{"hook_event_name":"UserPromptSubmit"}`, "state", "working")
	boss("todo", "ask", "Already on the board?", "--option", "Keep (Recommended)", "--option", "Drop")
	check(t, "off status", user("bot", "status", "trial"), "{\"bot\":false}\n")
	if _, err := os.Stat(filepath.Join(state, "dev", "openbot", "trial", "events.jsonl")); err != nil {
		t.Fatalf("off project did not record journal: %v", err)
	}

	setBot(true)
	check(t, "enrolled status", user("bot", "status", "trial"), "{\"bot\":true,\"boss\":\"boss-trial\",\"tail\":1}\n")
	boss("todo", "ask", "Run checks?", "--type", "other", "--option", "Run | old (Recommended)", "--option", "Wait")
	boss("todo", "ask", "--replaces", "2", "--option", "Run | new (Recommended)", "--option", "Wait")

	url, browser := startServe(t, s, "TMUX_PANE=", "CLAUDECODE=")
	post := func(route, body string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url+route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-Page", "1")
		req.Header.Set("Origin", strings.TrimSuffix(url, "/"))
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			var data json.RawMessage
			_ = json.NewDecoder(resp.Body).Decode(&data)
			t.Fatalf("%s: %d %s", route, resp.StatusCode, data)
		}
	}
	post("v1/answer", `{"boss":"boss-trial","id":2,"question":"Run checks?","option":"Run","reason":"Checks first"}`)
	s.T("new-session", "-d", "-s", "trial-worker", claude, "600")
	s.T("set-option", "-t", "=trial-worker:", "@dev_started_by", "boss-trial")
	worker := s.T("display", "-p", "-t", "=trial-worker:", "#{pane_id}")
	call(worker, "1", `{"hook_event_name":"UserPromptSubmit"}`, "state", "working")
	boss("todo", "add", "Record completed task", "--no-details")
	boss("todo", "done", "3", "--result", "Checked")
	boss("todo", "add", "Worker reports another task", "--no-details")
	call(worker, "1", "", "todo", "--boss", "boss-trial", "done", "4")

	read := func(args ...string) ([]openbot.Event, uint64) {
		t.Helper()
		out := user(append([]string{"bot", "events", "trial"}, args...)...)
		var res struct {
			Events []openbot.Event `json:"events"`
			Next   uint64          `json:"next_after"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("read: %v %q", err, out)
		}
		return res.Events, res.Next
	}
	rows, next := read("--after", "0")
	want := []string{"ask", "ask", "ask_changed", "answer", "done"}
	if len(rows) != len(want) || next != 5 {
		t.Fatalf("events: %+v, next %d", rows, next)
	}
	for i, typ := range want {
		if rows[i].Type != typ || rows[i].Seq != uint64(i+1) {
			t.Fatalf("event %d: %+v", i+1, rows[i])
		}
	}
	if rows[0].Via != "cli" || rows[1].Actor != "boss:boss-trial" || rows[2].Actor != "boss:boss-trial" ||
		rows[1].AskKey == "" || rows[1].AskKey != rows[2].AskKey ||
		rows[2].Rev != 2 || rows[3].Rev != 2 || rows[3].Via != "page" || rows[3].Device == nil || !strings.Contains(string(rows[3].Data), `"reason":"Checks first"`) ||
		!strings.HasPrefix(rows[3].Device.Label, "test (127.0.0.1:") || string(rows[4].Data) != `{"text":"Record completed task","result":"Checked"}` ||
		rows[4].Actor != "boss:boss-trial" {
		t.Fatalf("unexpected journal provenance: %+v", rows)
	}
	pairedDevice := rows[3].Device.Label
	rows, next = read("--after", "1", "--limit", "2")
	if len(rows) != 2 || rows[0].Seq != 2 || next != 3 {
		t.Fatalf("paged events: %+v, next %d", rows, next)
	}
	rows, next = read("--after", "5")
	if rows == nil || len(rows) != 0 || next != 5 {
		t.Fatalf("empty tail: %+v, next %d", rows, next)
	}
	t.Log("private tmux: baseline, ask, option-only edit, paired page answer, coordinator tick while worker active")

	post("v1/reopen", `{"boss":"boss-trial","id":2,"text":"Run checks?"}`)
	user("todo", "answer", "--question", "Run checks?", "boss-trial", "2", "Wait")
	boss("todo", "ask", "Pick now?", "--type", "other", "--option", "Now (Recommended)", "--option", "Later",
		"--knew", "all checks passed", "--decided", "Checks are complete", "--basis", "agreed plan", "--unless", "new failure")
	if err := serve.SetRates(filepath.Join(state, "dev", "serve"), pairedDevice, true); err != nil {
		t.Fatal(err)
	}
	post("v1/overrule", `{"boss":"boss-trial","id":5,"text":"Pick now?","option":"Later","reason":"After the demo"}`)
	rows, next = read("--after", "5")
	if len(rows) != 4 || next != 9 || rows[0].Type != "ask_changed" || rows[0].Via != "page" ||
		rows[0].Device == nil || rows[1].Type != "answer" || rows[1].Via != "cli" ||
		rows[2].Type != "settle" || !strings.Contains(string(rows[2].Data), `"kind":"decide"`) ||
		rows[3].Type != "overrule" || rows[3].Device == nil || !strings.Contains(string(rows[3].Data), `"decision_seq":8`) ||
		!strings.Contains(string(rows[3].Data), `"reason":"After the demo"`) {
		t.Fatalf("reopen, shell answer, Decide and page Overrule: %+v, next %d", rows, next)
	}

	s.T("new-session", "-d", "-s", "manager", claude, "600")
	s.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	manager := s.T("display", "-p", "-t", "=manager:", "#{pane_id}")
	call(manager, "1", `{"hook_event_name":"SessionStart","source":"startup"}`, "state", "idle")
	s.T("set-option", "-t", "=boss-trial:", "@dev_started_by", "manager")
	told := func(text string) bool {
		t.Helper()
		out, err := exec.Command("grep", "-rlF", text, filepath.Join(state, "dev", "inbox")).Output()
		return err == nil && len(out) != 0
	}
	toldUp := func(id int, text string) bool {
		t.Helper()
		return told(fmt.Sprintf(`#%d ☑ answered: \"%s\"`, id, text))
	}
	refused := func(pane, want string, args ...string) {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE=1", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("dev %v: %v, want %q\n%s", args, err, want, out)
		}
	}
	refused(pane, "give it --type", "todo", "ask", "Untyped?", "--option", "Yes", "--option", "No")
	refused(pane, "one of local_check", "todo", "ask", "Unknown?", "--option", "Yes", "--option", "No", "--type", "cash")
	boss("todo", "ask", "Settle it?", "--type", "work_order", "--option", "Continue (Recommended)", "--option", "Hold",
		"--obvious", "Already agreed")
	const toBot = "asks go to OpenBot"
	refused(manager, toBot, "todo", "answer", "boss-trial", "6", "Continue", "--via", "manager", "--recommended", "--question", "Settle it?", "--knew", "facts", "--why", "obvious", "--basis", "plan", "--unless", "changed")
	refused(manager, toBot, "todo", "asking", "boss-trial", "6", "--question", "Settle it?")
	refused(manager, toBot, "todo", "--boss", "boss-trial", "done", "6")
	refused(manager, toBot, "todo", "--boss", "boss-trial", "clear")
	refused(manager, toBot, "todo", "--boss", "boss-trial", "ask", "--replaces", "6", "--details", "Changed")
	refused(manager, "only the list's own boss", "todo", "--boss", "boss-trial", "ask", "--replaces", "6", "--type", "money")
	if out := call(manager, "1", "", "todo", "--all"); strings.Contains(out, "Settle it?") {
		t.Fatalf("the manager still finds the ask:\n%s", out)
	}
	// OpenBot's marker reads the ask anywhere; the neutral one only outside a dev agent, never in the manager's session
	for _, row := range []struct {
		claude, marker string
		sees           bool
	}{{"1", "OPENBOT_AGENT_PROCESS=1", true}, {"", "DEV_BOT_PROCESS=1", true}, {"1", "DEV_BOT_PROCESS=1", false}} {
		cmd := exec.Command(devBin, "todo", "--all")
		cmd.Env = s.scriptEnv("TMUX_PANE="+manager, "CLAUDECODE="+row.claude, "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=", "DEV_BOT_PROCESS=", row.marker)
		if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(out), "Settle it?") != row.sees {
			t.Fatalf("CLAUDECODE=%q %s: sees the ask %v, want %v: %v\n%s", row.claude, row.marker, !row.sees, row.sees, err, out)
		}
	}
	if out := user("todo", "--all"); !strings.Contains(out, "Settle it?") {
		t.Fatalf("the user's list lacks the ask:\n%s", out)
	}
	user("todo", "answer", "boss-trial", "6", "Continue", "--question", "Settle it?", "--why", "As agreed")
	boss("todo", "ask", "Relay the pick?", "--type", "other", "--option", "Continue", "--option", "Hold")
	added := time.Now().Unix()
	waitFor(t, "dialog after the ask", func() bool { return time.Now().Unix() > added })
	// A dialog opened while the switch was off can't answer once it is on
	setBot(false)
	if out := call(manager, "1", "", "todo", "--all"); !strings.Contains(out, "Relay the pick?") {
		t.Fatalf("bot off: the manager lacks the ask:\n%s", out)
	}
	call(manager, "1", "", "todo", "asking", "boss-trial", "7", "--question", "Relay the pick?")
	setBot(true)
	call(manager, "1", `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"boss-trial #7: Relay the pick?"}],"answers":{"boss-trial #7: Relay the pick?":"Hold"}}}`, "state", "working")
	refused(manager, toBot, "todo", "answer", "boss-trial", "7", "Hold", "--via", "manager", "--question", "Relay the pick?")
	user("todo", "answer", "boss-trial", "7", "Hold", "--question", "Relay the pick?")
	boss("todo", "ask", "Answer on manager page?", "--type", "other", "--option", "Yes", "--option", "No")
	managerPage := clearPage{t: t, state: state, url: url}
	browser = managerPage.paired(serve.ScopeBoard, serve.ScopeManager)
	post("v1/manager/answer", `{"boss":"boss-trial","id":8,"question":"Answer on manager page?","option":"Yes","reason":"From the phone"}`)
	rows, next = read("--after", "9")
	if len(rows) != 6 || next != 15 || rows[1].Type != "answer" || rows[1].Actor != "user" ||
		!strings.Contains(string(rows[1].Data), `"reason":"As agreed"`) || !strings.Contains(string(rows[0].Data), `"decision_type":"work_order"`) ||
		rows[3].Type != "answer" || rows[3].Actor != "user" || rows[3].Rev != 1 ||
		rows[5].Type != "answer" || rows[5].Via != "page" || rows[5].Device == nil ||
		!strings.Contains(string(rows[5].Data), `"reason":"From the phone"`) {
		t.Fatalf("asks the manager is kept out of: %+v, next %d", rows, next)
	}
	boss("todo", "add", "Page tick", "--no-details")
	post("v1/done", `{"boss":"boss-trial","id":9,"text":"Page tick"}`)
	boss("todo", "add", "Manager tick", "--no-details")
	call(manager, "1", "", "todo", "--boss", "boss-trial", "done", "10")
	s.T("new-session", "-d", "-s", "boss-other", claude, "600")
	s.T("set-option", "-t", "=boss-other:", "@dev_herd", "1")
	foreign := s.T("display", "-p", "-t", "=boss-other:", "#{pane_id}")
	call(foreign, "1", `{"hook_event_name":"SessionStart","source":"startup"}`, "state", "idle")
	boss("todo", "add", "Other boss tick", "--no-details")
	call(foreign, "1", "", "todo", "--boss", "boss-trial", "done", "11")
	s.T("set-option", "-t", "=boss-other:", "@dev_started_by", "manager")
	call(foreign, "1", "", "todo", "ask", "Another project?", "--type", "local_check", "--option", "Yes (Recommended)", "--option", "No", "--obvious", "Agreed")
	if !told("Another project? (options: ") || told("Settle it? (options: ") || told("Relay the pick? (options: ") {
		t.Fatal("the manager was told of an ask that goes to OpenBot, or not of another project's")
	}
	call(manager, "1", "", "todo", "answer", "boss-other", "1", "Yes", "--via", "manager", "--recommended", "--question", "Another project?", "--knew", "facts", "--why", "obvious", "--basis", "plan", "--unless", "changed")
	call(foreign, "1", "", "todo", "ask", "Tell the manager?", "--option", "Yes", "--option", "No")
	user("todo", "answer", "boss-other", "2", "Yes", "--question", "Tell the manager?")
	if !toldUp(2, "Tell the manager?") || toldUp(7, "Relay the pick?") {
		t.Fatal("the manager was told of the user's answer to an ask that goes to OpenBot, or not of another project's")
	}
	if rows, next = read("--after", "15"); len(rows) != 0 || next != 15 {
		t.Fatalf("a page, manager or other boss tick leaked into the journal: %+v", rows)
	}

	boss("todo", "ask", "CLI reopen?", "--type", "other", "--option", "Yes", "--option", "No")
	user("todo", "answer", "boss-trial", "12", "Yes", "--question", "CLI reopen?")
	user("todo", "reopen", "boss-trial", "12", "--question", "CLI reopen?")
	boss("todo", "ask", "CLI overrule?", "--type", "other", "--option", "Yes (Recommended)", "--option", "No", "--knew", "facts", "--decided", "Agreed", "--basis", "plan", "--unless", "changed")
	user("todo", "overrule", "boss-trial", "13", "No", "--question", "CLI overrule?", "--why", "Not this week")
	rows, next = read("--after", "15")
	if len(rows) != 5 || next != 20 || rows[2].Type != "ask_changed" || rows[2].Actor != "user" ||
		rows[2].Via != "cli" || rows[4].Type != "overrule" || rows[4].Via != "cli" ||
		!strings.Contains(string(rows[4].Data), `"reason":"Not this week"`) {
		t.Fatalf("CLI reopen or overrule missing: %+v, next %d", rows, next)
	}

	if oldBin := os.Getenv("DEV_TEST_OPENBOT_LEGACY_BINARY"); oldBin != "" {
		old := exec.Command(oldBin, "todo", "add", "Work written by v0.123.0", "--no-details")
		old.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE=1", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=")
		if out, err := old.CombinedOutput(); err != nil {
			t.Fatalf("v0.123.0 list write: %v\n%s", err, out)
		}
		rows, next = read("--after", "20")
		if len(rows) != 4 || next != 24 || rows[0].Type != "ask" || rows[1].Type != "ask" ||
			rows[2].Type != "ask_changed" || rows[3].Type != "ask_changed" {
			t.Fatalf("v0.123.0 write lost the journal: %+v, next %d", rows, next)
		}
		t.Log("real v0.123.0 wrote the enrolled list between reads; the journal continued")
	}
	if os.Geteuid() == 0 {
		return // root can still write the chmod-protected journal
	}
	logPath := filepath.Join(state, "dev", "openbot", "trial", "events.jsonl")
	if err := os.Chmod(logPath, 0o400); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(logPath, 0o600) }()
	out := boss("todo", "ask", "While unwritable?", "--type", "other", "--option", "Yes", "--option", "No")
	var id int
	if _, err := fmt.Sscanf(out, "asked %d", &id); err != nil {
		t.Fatalf("cannot read new ask's number from %q: %v", out, err)
	}
	user("todo", "answer", "boss-trial", fmt.Sprint(id), "Yes", "--question", "While unwritable?")
	locked := exec.Command(devBin, "bot", "events", "trial", "--after", fmt.Sprint(next))
	locked.Env = s.scriptEnv("TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=")
	if _, err := locked.Output(); err == nil {
		t.Fatal("bot events succeeded with the journal unwritable")
	}
	if err := os.Chmod(logPath, 0o600); err != nil {
		t.Fatal(err)
	}
	rows, _ = read("--after", fmt.Sprint(next))
	if len(rows) != 2 || rows[0].Type != "ask" || rows[1].Type != "answer" || rows[0].AskKey != rows[1].AskKey {
		t.Fatalf("rows queued while unwritable: %+v", rows)
	}
	t.Log("the unwritable journal refused bot reads; both list writes recovered in order once chmod was restored")
}
