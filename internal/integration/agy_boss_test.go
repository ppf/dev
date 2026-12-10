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
	cfg := t.TempDir()
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"),
		"[[project]]\nname = \"p\"\npath = \""+repo+"\"\nagents = [\"agy\"]\n\n[[project]]\nname = \"q\"\npath = \""+plain+"\"\n")
	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))

	_, errOut, status := runDev(env, "", "boss", "q", "--background", "--agent", "agy", "--no-serve")
	check(t, "disallowed agy project", status+" "+errOut, "1 ❌ project q doesn't allow agy (its agents entry in projects.toml allows claude)\n")
	_, errOut, status = runDev(env, "", "boss", "--agent", "agy")
	check(t, "manager requires agy hooks", status+" "+errOut,
		"1 ❌ agy runs no dev state --agy hooks for PreInvocation, Stop, PreToolUse: an agy manager gets no rules, memory, inbox, or dialog relay without PreInvocation, Stop, and PreToolUse\n")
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

	// Coordinator Stop with fullyIdle:false still settles idle (unlike a worker) so Deliver can paste notes.
	hook("working", `{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-agy-boss","lastUserInput":"wait","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	stopBG, _ := hook("idle", `{"hookEventName":"Stop","fullyIdle":false,"conversationId":"conv-agy-boss","terminationReason":"NO_TOOL_CALL","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	check(t, "coordinator fullyIdle:false empty when inbox drained", stopBG, "")
	check(t, "coordinator stays idle on fullyIdle:false", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")

	// Fresh SessionStart on a new conversation records idle, session, transcript, @dev_version, and injects rules without PreInvocation duplicating them.
	d.T("set-option", "-pu", "-t", pane, "@dev_agy_init")
	d.T("set-option", "-pu", "-t", pane, "@dev_version")
	ssOut, _ := hook("idle", `{"hookEventName":"SessionStart","conversationId":"conv-agy-ss","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	if !strings.Contains(ssOut, "You run on agy") {
		t.Fatalf("SessionStart unexpected: %q", ssOut)
	}
	check(t, "SessionStart state", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")
	check(t, "SessionStart session", d.T("show-option", "-pqv", "-t", pane, "@agent_session"), "conv-agy-ss")
	check(t, "SessionStart init", d.T("show-option", "-pqv", "-t", pane, "@dev_agy_init"), "conv-agy-ss")
	if d.T("show-option", "-pqv", "-t", pane, "@dev_version") == "" {
		t.Fatal("SessionStart did not record @dev_version")
	}
	preAfterSS, _ := hook("working", `{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-agy-ss","lastUserInput":"hi","transcriptPath":"`+transcript+`","cwd":"`+repo+`"}`)
	check(t, "PreInvocation after SessionStart does not duplicate rules", preAfterSS, "")
}

// TestAgyManager verifies dev boss --agent agy: hook requirement, single-manager guard,
// single-source CLAUDE.md + manager memory injection on PreInvocation, and Stop inbox drain.
func TestAgyManager(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	agyStub(t, stubs)
	cfg := tempDir(t)
	mgrDir := filepath.Join(cfg, "dev", "manager")
	// PreInvocation + Stop without PreToolUse must be refused because ask_question relay needs PreToolUse.
	writeFile(t, filepath.Join(mgrDir, ".agents/hooks.json"),
		`{"dev":{"PreInvocation":[{"type":"command","command":"dev state --agy working"}],"Stop":[{"type":"command","command":"dev state --agy idle"}]}}`)
	writeFile(t, filepath.Join(mgrDir, "CLAUDE.md"), "# Manager Personal Rules\nMARKER_SINGLE_SOURCE_RULES\n")
	writeFile(t, filepath.Join(cfg, "dev", "memory", "manager", "topic.md"), "---\ndescription: test manager memory\n---\nMARKER_MANAGER_MEM\n")
	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))

	_, errOut, status := runDev(env, "", "boss", "--agent", "agy", "--no-serve")
	check(t, "agy manager refuses missing PreToolUse hook", status+" "+errOut,
		"1 ❌ agy runs no dev state --agy hooks for PreToolUse: an agy manager gets no rules, memory, inbox, or dialog relay without PreInvocation, Stop, and PreToolUse\n")

	// Installing PreToolUse satisfies all manager hook requirements.
	writeFile(t, filepath.Join(mgrDir, ".agents/hooks.json"),
		`{"dev":{"PreInvocation":[{"type":"command","command":"dev state --agy working"}],"Stop":[{"type":"command","command":"dev state --agy idle"}],"PreToolUse":[{"type":"command","command":"dev state --agy working"}]}}`)

	// First start leaves trust dialog; user confirms; second start reports ready.
	_, errOut, status = runDev(env, "", "boss", "--agent", "agy", "--model", "gemini-3.8-flash-high", "--no-serve", "--timeout", "30s")
	check(t, "first agy manager leaves trust dialog", status+" "+strconv.FormatBool(strings.Contains(errOut, "asks whether to trust "+mgrDir)), "1 true")
	check(t, "manager agent option", d.T("show-option", "-qv", "-t", "=manager:", "@dev_boss_agent"), "agy")
	check(t, "manager model option", d.T("show-option", "-qv", "-t", "=manager:", "@dev_model"), "gemini-3.8-flash-high")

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
		return strings.Contains(string(raw), "trusted "+mgrDir+"\n")
	})
	waitFor(t, "manager input box", func() bool { return strings.Contains(d.T("capture-pane", "-p", "-t", pane), "? for shortcuts") })
	_, errOut, status = runDev(env, "", "boss", "--agent", "agy", "--model", "gemini-3.8-flash-high", "--no-serve", "--timeout", "30s")
	check(t, "agy manager start after trust", status+" "+errOut, "0 ")

	// Never two managers at once: switching agent while running is refused.
	_, errOut, status = runDev(env, "", "boss", "--agent", "claude", "--no-serve")
	check(t, "claude refused while agy manager runs", status+" "+errOut, "1 ❌ boss manager runs agy, not claude: --agent only applies to a new boss\n")

	// PreInvocation #0 injects manager rules, CLAUDE.md, and manager memory.
	transcript := filepath.Join(t.TempDir(), "mgr.jsonl")
	writeFile(t, transcript, `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"ready"}`+"\n")
	hEnv := append(slices.Clone(env), "TMUX_PANE="+pane)
	pre0, eOut, st := runDev(hEnv, `{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-agy-mgr","lastUserInput":"hi","transcriptPath":"`+transcript+`","cwd":"`+mgrDir+`"}`, "state", "--agy", "working")
	if st != "0" {
		t.Fatalf("PreInvocation #0 exit %s: %s", st, eOut)
	}
	var preOut struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(pre0), &preOut); err != nil || len(preOut.InjectSteps) != 1 {
		t.Fatalf("PreInvocation #0 unexpected: %q (%v)", pre0, err)
	}
	msg := preOut.InjectSteps[0].SystemMessage.SystemMessage
	check(t, "injects agy manager rules", strconv.FormatBool(strings.Contains(msg, "You run on agy (Antigravity CLI)")), "true")
	check(t, "injects single-source CLAUDE.md", strconv.FormatBool(strings.Contains(msg, "MARKER_SINGLE_SOURCE_RULES")), "true")
	check(t, "injects manager memory", strconv.FormatBool(strings.Contains(msg, "topic: test manager memory")), "true")

	// --go is refused for agy manager (requires hand-on card + --approval).
	d.T("new-session", "-d", "-s", "boss-demo", sleeper(t, "claude"), "600")
	d.T("set-option", "-t", "=boss-demo:", "@dev_herd", "1")
	demoPane := d.T("display", "-t", "=boss-demo:", "-p", "#{pane_id}")
	waitFor(t, "boss-demo running", func() bool { return d.T("display", "-t", demoPane, "-p", "#{pane_current_command}") == "claude" })
	d.T("set-option", "-p", "-t", demoPane, "@dev_boss_pane", "coordinator")
	runDev(append(slices.Clone(env), "TMUX_PANE="+demoPane), `{"hook_event_name":"SessionStart","session_id":"demo-s1","source":"startup"}`, "state", "idle")
	_, errOut, status = runDev(hEnv, "", "agent", "prompt", "boss-demo", "--kind", "work", "--go", "do thing", "do thing")
	check(t, "--go refused on agy manager", status+" "+errOut,
		"1 ❌ --go: the user has said nothing here yet: "+inbox.PutUpCard+"\n")
}
