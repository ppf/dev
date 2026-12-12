//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
)

// TestAgyBoss verifies dev boss <project> --agent agy: allow-list & manager refusals, idle readiness,
// PreInvocation injection of boss rules & start list, and Stop continuation on pending inbox notes.
func TestAgyBoss(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	agyStub(t, stubs)
	repo, plain := tempDir(t), tempDir(t)
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	writeFile(t, filepath.Join(repo, ".agents/hooks.json"),
		`{"dev":{"PreInvocation":[{"type":"command","command":"dev state --agy working"}],"Stop":[{"type":"command","command":"dev state --agy idle"}]}}`)
	cfg := tempDir(t)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"),
		"[[project]]\nname = \"p\"\npath = \""+repo+"\"\nagents = [\"agy\"]\n\n[[project]]\nname = \"q\"\npath = \""+plain+"\"\n")
	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))

	_, errOut, status := runDev(env, "", "boss", "q", "--background", "--agent", "agy", "--no-serve")
	check(t, "disallowed agy project", status+" "+errOut, "1 ❌ project q doesn't allow agy (its agents entry in projects.toml allows claude)\n")
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "agy", "--model", "bogus", "--no-serve", "--timeout", "30s")
	check(t, "unknown agy model", status+" "+errOut,
		"1 ❌ unknown --model \"bogus\" for agy, want one agy models lists: gemini-3.8-flash-low, gemini-3.8-flash-high\n")

	// First start in an existing folder not yet trusted leaves the trust dialog for the user (trust=false).
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "agy", "--model", "gemini-3.8-flash-high", "--no-serve", "--timeout", "30s")
	check(t, "first agy boss leaves trust dialog", status+" "+strconv.FormatBool(strings.Contains(errOut, "asks whether to trust "+repo)), "1 true")
	check(t, "agent option", d.T("show-option", "-qv", "-t", "=boss-p:", "@dev_boss_agent"), "agy")
	check(t, "model option", d.T("show-option", "-qv", "-t", "=boss-p:", "@dev_model"), "gemini-3.8-flash-high")

	pane := ""
	for _, l := range strings.Split(d.T("list-panes", "-t", "=boss-p:1", "-F", "#{pane_id}\t#{@dev_boss_pane}\t#{@agent_state}"), "\n") {
		if f := strings.Split(l, "\t"); len(f) == 3 && f[1] == "coordinator" {
			pane = f[0]
		}
	}
	if pane == "" {
		t.Fatal("no coordinator pane")
	}
	watch := func() {
		t.Helper()
		if err := inbox.Watch(d.tmux, control.RealClock, pane); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(d.tmp, "state"))
	watch()
	time.Sleep(500 * time.Millisecond) // the stub would log an Enter by now
	raw, _ := os.ReadFile(d.stubLog)
	check(t, "its previews leave the trust dialog to the user", d.T("show-option", "-pqv", "-t", pane, "@agent_state")+strconv.FormatBool(strings.Contains(string(raw), "trusted ")), "false")
	// User confirms the trust dialog: its previews record it idle (as for a boss opened attached), and re-running passes.
	d.T("send-keys", "-t", pane, "Enter")
	waitFor(t, "trust accepted in stub", func() bool {
		raw, _ := os.ReadFile(d.stubLog)
		return strings.Contains(string(raw), "trusted "+repo+"\n")
	})
	waitFor(t, "its input box", func() bool { return strings.Contains(d.T("capture-pane", "-p", "-t", pane), "? for shortcuts") })
	watch()
	check(t, "idle by its previews", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "agy", "--model", "gemini-3.8-flash-high", "--no-serve", "--timeout", "30s")
	check(t, "agy boss start after trust", status+" "+errOut, "0 ")
	check(t, "idle once box shows", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")
	promptFile := d.T("show-option", "-pqv", "-t", pane, "@dev_agy_prompt")
	if promptFile == "" {
		t.Fatal("missing @dev_agy_prompt")
	}
	if data, err := os.ReadFile(promptFile); err != nil || !strings.Contains(string(data), "You run on agy (Antigravity CLI)") {
		t.Fatalf("prompt file %s invalid: %v %q", promptFile, err, string(data))
	}
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "claude", "--no-serve")
	check(t, "another agent refused for running boss", status+" "+errOut, "1 ❌ boss boss-p runs agy, not claude: --agent only applies to a new boss\n")

	// Simulate agy coordinator hooks firing via dev state --agy.
	transcript := filepath.Join(t.TempDir(), "boss.jsonl")
	writeFile(t, transcript, `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"working on it"}`+"\n")
	hook := func(state, body string) (string, string) {
		t.Helper()
		hEnv := append(slices.Clone(env), "TMUX_PANE="+pane)
		out, eOut, st := runDev(hEnv, body, "state", "--agy", state)
		if st != "0" {
			t.Fatalf("state --agy %s exit %s: %s", state, st, eOut)
		}
		return out, eOut
	}

	pre0, _ := hook("working", `{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-agy-boss","lastUserInput":"hello","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	var preOut struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(pre0), &preOut); err != nil || len(preOut.InjectSteps) != 1 || !strings.Contains(preOut.InjectSteps[0].SystemMessage.SystemMessage, "You run on agy") {
		t.Fatalf("PreInvocation #0 unexpected: %q (%v)", pre0, err)
	}
	check(t, "init recorded", d.T("show-option", "-pqv", "-t", pane, "@dev_agy_init"), "conv-agy-boss")

	pre1, _ := hook("working", `{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"conv-agy-boss","lastUserInput":"hello","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	check(t, "PreInvocation #1 empty when no inbox", pre1, "")

	// Start a worker under boss-p and finish a turn so a note queues for boss-p while working.
	wDir := tempDir(t)
	d.T("new-session", "-d", "-s", "p-w", "-c", wDir, sleeper(t, "claude"), "600")
	d.T("set-option", "-t", "=p-w:", "@dev_started_by", "boss-p")
	wPane := d.T("display", "-t", "=p-w:", "-p", "#{pane_id}")
	waitFor(t, "worker running", func() bool { return d.T("display", "-t", wPane, "-p", "#{pane_current_command}") == "claude" })
	runDev(append(slices.Clone(env), "TMUX_PANE="+wPane), `{"hook_event_name":"UserPromptSubmit","session_id":"w1","prompt":"hi"}`, "state", "working")
	runDev(append(slices.Clone(env), "TMUX_PANE="+wPane), `{"hook_event_name":"Stop","session_id":"w1","last_assistant_message":"ok"}`, "state", "idle")

	stop1, _ := hook("idle", `{"hookEventName":"Stop","conversationId":"conv-agy-boss","continuationActive":false,"terminationReason":"NO_TOOL_CALL","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	var cont struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(stop1), &cont); err != nil || cont.Decision != "continue" || !strings.Contains(cont.Reason, "p-w finished: ok") {
		t.Fatalf("Stop continue unexpected: %q (%v)", stop1, err)
	}
	check(t, "boss remains working when Stop continues", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "working")

	stop2, _ := hook("idle", `{"hookEventName":"Stop","conversationId":"conv-agy-boss","continuationActive":false,"terminationReason":"NO_TOOL_CALL","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	check(t, "Stop empty after drain", stop2, "")
	check(t, "boss settles idle once drained", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")
}

// TestAgyManager verifies dev boss --agent agy: hook requirement in manager dir, trust dialog, readiness,
// manager-agy prompt injection, PreInvocation startup, and Stop continuation on boss inbox notes.
func TestAgyManager(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	agyStub(t, stubs)
	cfg := tempDir(t)
	managerDir := filepath.Join(cfg, "dev", "manager")
	if err := os.MkdirAll(managerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "")
	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))

	_, errOut, status := runDev(env, "", "boss", "--agent", "agy", "--no-serve")
	check(t, "manager requires agy hooks", status+" "+errOut,
		"1 ❌ agy runs no dev state --agy hooks (PreInvocation and Stop): an agy boss gets no inbox without them\n")

	writeFile(t, filepath.Join(managerDir, ".agents/hooks.json"),
		`{"dev":{"PreInvocation":[{"type":"command","command":"dev state --agy working"}],"Stop":[{"type":"command","command":"dev state --agy idle"}]}}`)

	_, errOut, status = runDev(env, "", "boss", "--agent", "agy", "--model", "gemini-3.8-flash-high", "--no-serve", "--timeout", "30s")
	check(t, "first agy manager leaves trust dialog", status+" "+strconv.FormatBool(strings.Contains(errOut, "asks whether to trust "+managerDir)), "1 true")
	check(t, "agent option", d.T("show-option", "-qv", "-t", "=manager:", "@dev_boss_agent"), "agy")
	check(t, "model option", d.T("show-option", "-qv", "-t", "=manager:", "@dev_model"), "gemini-3.8-flash-high")

	pane := ""
	for _, l := range strings.Split(d.T("list-panes", "-t", "=manager:1", "-F", "#{pane_id}\t#{@dev_boss_pane}"), "\n") {
		if f := strings.Split(l, "\t"); len(f) == 2 && f[1] == "coordinator" {
			pane = f[0]
		}
	}
	if pane == "" {
		t.Fatal("no manager coordinator pane")
	}

	d.T("send-keys", "-t", pane, "Enter")
	waitFor(t, "manager trust accepted", func() bool {
		raw, _ := os.ReadFile(d.stubLog)
		return strings.Contains(string(raw), "trusted "+managerDir+"\n")
	})
	waitFor(t, "manager input box", func() bool { return strings.Contains(d.T("capture-pane", "-p", "-t", pane), "? for shortcuts") })
	t.Setenv("XDG_STATE_HOME", filepath.Join(d.tmp, "state"))
	if err := inbox.Watch(d.tmux, control.RealClock, pane); err != nil {
		t.Fatal(err)
	}

	out, errOut, status := runDev(env, "", "boss", "--agent", "agy", "--model", "gemini-3.8-flash-high", "--no-serve", "--timeout", "30s")
	check(t, "agy manager start after trust", status+" "+errOut, "0 ")
	check(t, "manager running output", out, "manager running: dev goto manager\n")
	check(t, "manager idle", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")

	promptFile := d.T("show-option", "-pqv", "-t", pane, "@dev_agy_prompt")
	if promptFile == "" {
		t.Fatal("missing @dev_agy_prompt")
	}
	if data, err := os.ReadFile(promptFile); err != nil ||
		!strings.Contains(string(data), "You are the manager of the user's dev bosses") ||
		!strings.Contains(string(data), "You run on agy (Antigravity CLI)") {
		t.Fatalf("manager prompt file %s invalid: %v", promptFile, err)
	}
	_, errOut, status = runDev(env, "", "boss", "--agent", "claude", "--no-serve")
	check(t, "claude refused for running agy manager", status+" "+errOut,
		"1 ❌ boss manager runs agy, not claude: --agent only applies to a new boss\n")

	transcript := filepath.Join(t.TempDir(), "manager.jsonl")
	writeFile(t, transcript, `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"managing"}`+"\n")
	hook := func(state, body string) string {
		t.Helper()
		hEnv := append(slices.Clone(env), "TMUX_PANE="+pane)
		out, eOut, st := runDev(hEnv, body, "state", "--agy", state)
		if st != "0" {
			t.Fatalf("state --agy %s exit %s: %s", state, st, eOut)
		}
		return out
	}
	pre0 := hook("working", `{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-agy-mgr","lastUserInput":"status?","transcriptPath":"`+transcript+`","cwd":"`+managerDir+`"}`)
	if !strings.Contains(pre0, "You are the manager of the user's dev bosses") || !strings.Contains(pre0, "You run on agy") {
		t.Fatalf("PreInvocation #0 missing manager rules: %q", pre0)
	}
	check(t, "init recorded", d.T("show-option", "-pqv", "-t", pane, "@dev_agy_init"), "conv-agy-mgr")

	// Start a child boss under manager and queue an ask/failed note up to manager.
	bDir := tempDir(t)
	d.T("new-session", "-d", "-s", "boss-app", "-c", bDir, sleeper(t, "claude"), "600")
	d.T("set-option", "-t", "=boss-app:", "@dev_herd", "1")
	d.T("set-option", "-t", "=boss-app:", "@dev_started_by", "manager")
	bPane := d.T("display", "-t", "=boss-app:", "-p", "#{pane_id}")
	waitFor(t, "child boss running", func() bool { return d.T("display", "-t", bPane, "-p", "#{pane_current_command}") == "claude" })
	runDev(append(slices.Clone(env), "TMUX_PANE="+bPane), `{"hook_event_name":"UserPromptSubmit","session_id":"b1","prompt":"hi"}`, "state", "working")
	runDev(append(slices.Clone(env), "TMUX_PANE="+bPane), `{"hook_event_name":"Stop","session_id":"b1","last_assistant_message":"Which port?"}`, "state", "idle")

	stop1 := hook("idle", `{"hookEventName":"Stop","conversationId":"conv-agy-mgr","continuationActive":false,"terminationReason":"NO_TOOL_CALL","transcriptPath":"`+transcript+`","cwd":"`+managerDir+`"}`)
	var cont struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(stop1), &cont); err != nil || cont.Decision != "continue" || !strings.Contains(cont.Reason, "boss-app asks: Which port?") {
		t.Fatalf("manager Stop continue unexpected: %q (%v)", stop1, err)
	}
}
