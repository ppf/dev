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
	if _, err := os.Stat(filepath.Join(state, "dev", "openbot")); !os.IsNotExist(err) {
		t.Fatalf("off project has journal state: %v", err)
	}

	setBot(true)
	check(t, "enrolled status", user("bot", "status", "trial"), "{\"bot\":true,\"boss\":\"boss-trial\",\"tail\":1}\n")
	boss("todo", "ask", "Run checks?", "--option", "Run | old (Recommended)", "--option", "Wait")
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
	post("v1/answer", `{"boss":"boss-trial","id":2,"question":"Run checks?","option":"Run"}`)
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
	if rows[0].Via != "baseline" || rows[1].AskKey == "" || rows[1].AskKey != rows[2].AskKey ||
		rows[2].Rev != 2 || rows[3].Rev != 2 || rows[3].Via != "page" || rows[3].Device == nil ||
		!strings.HasPrefix(rows[3].Device.Label, "test (127.0.0.1:") || string(rows[4].Data) != `{"text":"Record completed task","result":"Checked"}` ||
		rows[4].Actor != "boss:boss-trial" {
		t.Fatalf("unexpected journal provenance: %+v", rows)
	}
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
	boss("todo", "ask", "Pick now?", "--option", "Now (Recommended)", "--option", "Later",
		"--decided", "Checks are complete")
	post("v1/overrule", `{"boss":"boss-trial","id":5,"text":"Pick now?","option":"Later"}`)
	rows, next = read("--after", "5")
	if len(rows) != 4 || next != 9 || rows[0].Type != "ask_changed" || rows[0].Via != "page" ||
		rows[0].Device == nil || rows[1].Type != "answer" || rows[1].Via != "cli" ||
		rows[2].Type != "settle" || !strings.Contains(string(rows[2].Data), `"kind":"decide"`) ||
		rows[3].Type != "overrule" || rows[3].Device == nil || !strings.Contains(string(rows[3].Data), `"decision_seq":8`) {
		t.Fatalf("reopen, shell answer, Decide and page Overrule: %+v, next %d", rows, next)
	}

	s.T("new-session", "-d", "-s", "manager", claude, "600")
	s.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	manager := s.T("display", "-p", "-t", "=manager:", "#{pane_id}")
	call(manager, "1", `{"hook_event_name":"SessionStart","source":"startup"}`, "state", "idle")
	boss("todo", "ask", "Settle it?", "--option", "Continue (Recommended)", "--option", "Hold",
		"--obvious", "Already agreed")
	call(manager, "1", "", "todo", "answer", "boss-trial", "6", "Continue", "--via", "manager",
		"--recommended", "--question", "Settle it?")
	boss("todo", "ask", "Relay the pick?", "--option", "Continue", "--option", "Hold")
	added := time.Now().Unix()
	waitFor(t, "dialog after the ask", func() bool { return time.Now().Unix() > added })
	call(manager, "1", `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"boss-trial #7: Relay the pick?"}],"answers":{"boss-trial #7: Relay the pick?":"Hold"}}}`, "state", "working")
	call(manager, "1", "", "todo", "answer", "boss-trial", "7", "Hold", "--via", "manager", "--question", "Relay the pick?")
	boss("todo", "ask", "Answer on manager page?", "--option", "Yes", "--option", "No")
	managerPage := clearPage{t: t, state: state, url: url}
	browser = managerPage.paired(serve.ScopeBoard, serve.ScopeManager)
	post("v1/manager/answer", `{"boss":"boss-trial","id":8,"question":"Answer on manager page?","option":"Yes"}`)
	rows, next = read("--after", "9")
	if len(rows) != 6 || next != 15 || rows[1].Type != "settle" || rows[1].Actor != "manager" ||
		rows[3].Type != "answer" || rows[3].Via != "manager" || !strings.Contains(string(rows[3].Data), `"quote":"Hold"`) ||
		rows[5].Type != "answer" || rows[5].Via != "page" || rows[5].Device == nil {
		t.Fatalf("manager writing paths: %+v, next %d", rows, next)
	}
}
